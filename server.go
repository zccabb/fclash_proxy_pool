package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

type proxyService struct {
	allowed      map[string]bool
	api          *api
	group        string
	contains     string
	upstream     *url.URL
	fixedNode    string
	pattern      *regexp.Regexp
	preferFirst  bool
	localMu      sync.Mutex
	sharedMu     *sync.Mutex
	lastRotation string
}

type listenerConfig struct {
	allowed                           map[string]bool
	group, contains, upstream, listen string
	preferFirst                       bool
	fixedNode                         string
	pattern                           *regexp.Regexp
}

// Listeners that use the same selector must serialize selection and dialing.
func serveListeners(ctx context.Context, a *api, primary listenerConfig, optional ...listenerConfig) error {
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() { cancel(); workers.Wait() }()
	gates := make(map[string]*sync.Mutex)
	for _, cfg := range optional {
		if cfg.group == primary.group && gates[cfg.group] == nil {
			gates[cfg.group] = new(sync.Mutex)
		}
	}
	startOptional := func() {
		for _, cfg := range optional {
			workers.Add(1)
			go func(cfg listenerConfig) {
				defer workers.Done()
				if err := serveListener(ctx, a, cfg, gates[cfg.group], nil); err != nil && ctx.Err() == nil {
					fmt.Fprintf(os.Stderr, "Optional listener %s unavailable: %v\n", cfg.listen, err)
				}
			}(cfg)
		}
	}
	return serveListener(ctx, a, primary, gates[primary.group], startOptional)
}

func serveListener(ctx context.Context, a *api, cfg listenerConfig, gate *sync.Mutex, onReady func()) error {
	group, contains, upstreamAddress, listen := cfg.group, cfg.contains, cfg.upstream, cfg.listen
	preferFirst := cfg.preferFirst
	upstream, err := proxyOrigin(upstreamAddress)
	if err != nil {
		return err
	}
	// Catch wrong group/filter before binding a LAN port. This is read-only.
	all, err := a.proxies(ctx)
	if err != nil {
		return err
	}
	// A fixed node may be offline when the service starts. Check it on each
	// request so the listener recovers when Mihomo reports it healthy again.
	if cfg.fixedNode == "" && cfg.pattern == nil {
		names, err := candidates(all, group, contains)
		if err != nil {
			return err
		}
		if len(names) < 2 && !preferFirst {
			return errors.New("at least two eligible nodes are required for rotation")
		}
	}
	upstreamConn, err := net.DialTimeout("tcp", upstream.Host, 2*time.Second)
	if err != nil {
		return fmt.Errorf("dedicated upstream listener %s is unavailable: %w", upstream.Host, err)
	}
	upstreamConn.Close()
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	svc := &proxyService{api: a, group: group, contains: contains, upstream: upstream, preferFirst: preferFirst, fixedNode: cfg.fixedNode, pattern: cfg.pattern, sharedMu: gate}
	mixed := newMixedListener(ctx, listener, svc)
	defer mixed.Close()
	mixed.start()
	server := &http.Server{Handler: svc, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second}
	stopDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			server.Shutdown(shutdownCtx)
		case <-stopDone:
		}
	}()
	fmt.Fprintf(os.Stderr, "LAN mixed proxy listening on %s; group=%s; upstream=%s; preferFirst=%t; configured=%s;\n", listener.Addr(), group, upstream.Host, preferFirst, listen)
	if onReady != nil {
		onReady()
	}
	err = server.Serve(mixed)
	close(stopDone)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (s *proxyService) selectionLock() *sync.Mutex {
	if s.sharedMu != nil {
		return s.sharedMu
	}
	return &s.localMu
}

func proxyOrigin(address string) (*url.URL, error) {
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "http" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("-proxy must be an HTTP proxy origin")
	}
	if u.Port() == "7890" {
		return nil, errors.New("-serve requires a dedicated upstream; the rule-based port 7890 can select DIRECT")
	}
	return u, nil
}

func (s *proxyService) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		s.serveConnect(w, r)
		return
	}
	if r.URL == nil || !r.URL.IsAbs() || r.URL.Scheme != "http" || r.URL.Host == "" {
		http.Error(w, "expected an absolute HTTP proxy request or CONNECT", http.StatusBadRequest)
		return
	}
	s.serveHTTP(w, r)
}

func (s *proxyService) selectNext(ctx context.Context) (string, error) {
	all, err := s.api.proxies(ctx)
	if err != nil {
		return "", err
	}
	names, err := matchingCandidates(all, s.group, s.contains, s.pattern)
	if err != nil {
		return "", err
	}
	if s.allowed != nil {
		selected := names[:0]
		for _, name := range names {
			if s.allowed[name] {
				selected = append(selected, name)
			}
		}
		names = selected
		if len(names) == 0 {
			return "", errors.New("no healthy nodes from the configured selection")
		}
	}
	if len(names) < 2 && !s.preferFirst && s.fixedNode == "" {
		return "", errors.New("fewer than two eligible nodes remain")
	}
	previous := all[s.group].Now
	if s.lastRotation != "" {
		previous = s.lastRotation
	}
	selected := next(names, previous)
	if s.preferFirst || s.fixedNode != "" {
		selected = names[0]
		if s.fixedNode != "" {
			selected = ""
			for _, name := range names {
				if name == s.fixedNode {
					selected = name
					break
				}
			}
			if selected == "" {
				return "", fmt.Errorf("fixed node %q unavailable in group %q", s.fixedNode, s.group)
			}
		}
		if selected == all[s.group].Now {
			return selected, nil
		}
	}
	if err := s.api.selectProxy(ctx, s.group, selected); err != nil {
		return "", err
	}
	// A successful PUT is not enough evidence that a following connection sees
	// the new selection. Confirm the group's observed state before forwarding.
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	timeout := time.NewTimer(time.Second)
	defer timeout.Stop()
	for {
		state, err := s.api.proxies(ctx)
		if err != nil {
			return "", err
		}
		if state[s.group].Now == selected {
			if s.sharedMu != nil && !s.preferFirst && s.fixedNode == "" {
				s.lastRotation = selected
			}
			return selected, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-timeout.C:
			return "", fmt.Errorf("selection %q was not confirmed; current=%q", selected, state[s.group].Now)
		case <-ticker.C:
		}
	}
}

func (s *proxyService) serveHTTP(w http.ResponseWriter, r *http.Request) {
	out := r.Clone(r.Context())
	out.RequestURI = ""
	removeHopHeaders(out.Header)
	out.Header.Del("Proxy-Authorization")
	out.Close = true
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyURL(s.upstream)
	transport.DisableKeepAlives = true
	transport.ForceAttemptHTTP2 = false
	defer transport.CloseIdleConnections()
	lock := s.selectionLock()
	lock.Lock()
	selected, err := s.selectNext(r.Context())
	if err != nil {
		lock.Unlock()
		http.Error(w, "node selection failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	// Hold the lock until the upstream has accepted this HTTP request.
	resp, err := transport.RoundTrip(out)
	lock.Unlock()
	if err != nil {
		http.Error(w, "upstream proxy failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	fmt.Fprintf(os.Stderr, "HTTP %s via %s\n", r.Host, selected)
	removeHopHeaders(resp.Header)
	for name, values := range resp.Header {
		for _, value := range values {
			w.Header().Add(name, value)
		}
	}
	w.Header().Set("X-Proxy-Node", selected)
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

func (s *proxyService) serveConnect(w http.ResponseWriter, r *http.Request) {
	if !validTarget(r.Host) {
		http.Error(w, "CONNECT requires a valid host:port", http.StatusBadRequest)
		return
	}
	upstreamConn, upstreamReader, selected, err := s.openUpstreamTunnel(r.Context(), r.Host)
	if err != nil {
		http.Error(w, "upstream CONNECT failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer upstreamConn.Close()
	fmt.Fprintf(os.Stderr, "CONNECT %s via %s\n", r.Host, selected)
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "HTTP hijacking is unavailable", http.StatusInternalServerError)
		return
	}
	clientConn, clientBuffer, err := hijacker.Hijack()
	if err != nil {
		return
	}
	defer clientConn.Close()
	if _, err := fmt.Fprintf(clientBuffer, "HTTP/1.1 200 Connection Established\r\nX-Proxy-Node: %s\r\n\r\n", selected); err != nil {
		return
	}
	if err := clientBuffer.Flush(); err != nil {
		return
	}
	relayTunnel(clientConn, clientBuffer, upstreamConn, upstreamReader)
}

func (s *proxyService) openUpstreamTunnel(ctx context.Context, target string) (net.Conn, *bufio.Reader, string, error) {
	if !validTarget(target) {
		return nil, nil, "", errors.New("invalid target address")
	}
	lock := s.selectionLock()
	lock.Lock()
	defer lock.Unlock()
	selected, err := s.selectNext(ctx)
	if err != nil {
		return nil, nil, "", err
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	upstreamConn, err := dialer.DialContext(ctx, "tcp", s.upstream.Host)
	if err != nil {
		return nil, nil, "", err
	}
	upstreamConn.SetDeadline(time.Now().Add(15 * time.Second))
	_, err = fmt.Fprintf(upstreamConn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	if err != nil {
		upstreamConn.Close()
		return nil, nil, "", err
	}
	upstreamReader := bufio.NewReader(upstreamConn)
	upstreamResponse, err := http.ReadResponse(upstreamReader, &http.Request{Method: http.MethodConnect})
	if err != nil || upstreamResponse.StatusCode != http.StatusOK {
		upstreamConn.Close()
		if err != nil {
			return nil, nil, "", err
		}
		return nil, nil, "", fmt.Errorf("upstream returned HTTP %d", upstreamResponse.StatusCode)
	}
	upstreamConn.SetDeadline(time.Time{})
	return upstreamConn, upstreamReader, selected, nil
}

func validTarget(target string) bool {
	host, port, err := net.SplitHostPort(target)
	if err != nil || host == "" || strings.ContainsAny(host, "\r\n\t /\\") {
		return false
	}
	for _, char := range host {
		if char < 33 || char == 127 {
			return false
		}
	}
	portNumber, err := strconv.Atoi(port)
	return err == nil && portNumber >= 1 && portNumber <= 65535
}

func relayTunnel(clientConn net.Conn, clientReader io.Reader, upstreamConn net.Conn, upstreamReader io.Reader) {
	uploadDone := make(chan struct{})
	abort := func() {
		clientConn.Close()
		upstreamConn.Close()
	}
	go func() {
		defer close(uploadDone)
		if _, err := io.Copy(upstreamConn, clientReader); err != nil {
			abort()
			return
		}
		if tcp, ok := upstreamConn.(interface{ CloseWrite() error }); ok {
			if err := tcp.CloseWrite(); err != nil {
				abort()
			}
		}
	}()
	if _, err := io.Copy(clientConn, upstreamReader); err != nil {
		abort()
	} else {
		// Once the upstream sends FIN, give the reverse direction time to
		// finish, even if the client never acknowledges EOF by closing.
		deadline := time.Now().Add(5 * time.Second)
		clientConn.SetReadDeadline(deadline)
		upstreamConn.SetWriteDeadline(deadline)
		if tcp, ok := clientConn.(interface{ CloseWrite() error }); ok {
			if err := tcp.CloseWrite(); err != nil {
				abort()
			}
		}
	}
	<-uploadDone
}

func removeHopHeaders(headers http.Header) {
	for _, name := range strings.Split(headers.Get("Connection"), ",") {
		headers.Del(strings.TrimSpace(name))
	}
	for _, name := range []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "TE", "Trailer", "Transfer-Encoding", "Upgrade"} {
		headers.Del(name)
	}
}
