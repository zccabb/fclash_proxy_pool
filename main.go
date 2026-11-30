package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"time"
)

type proxy struct {
	Type  string   `json:"type"`
	Now   string   `json:"now"`
	All   []string `json:"all"`
	Alive bool     `json:"alive"`
}

type proxyResponse struct {
	Proxies map[string]proxy `json:"proxies"`
}

type api struct {
	base   string
	token  string
	client *http.Client
}

func newAPI(address, token string) (*api, error) {
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("-api must be an http(s) origin, e.g. http://127.0.0.1:9090")
	}
	// Never send local controller calls through the system proxy.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	client := &http.Client{
		Timeout:   8 * time.Second,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return &api{base: strings.TrimRight(address, "/"), token: token, client: client}, nil
}

func (a *api) request(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, a.base+path, body)
	if err != nil {
		return nil, err
	}
	if a.token != "" {
		req.Header.Set("Authorization", "Bearer "+a.token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return a.client.Do(req)
}

func (a *api) proxies(ctx context.Context) (map[string]proxy, error) {
	resp, err := a.request(ctx, http.MethodGet, "/proxies", nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, responseError(resp)
	}
	var data proxyResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&data); err != nil {
		return nil, fmt.Errorf("decode /proxies: %w", err)
	}
	if data.Proxies == nil {
		return nil, errors.New("/proxies response has no proxies map")
	}
	return data.Proxies, nil
}

func (a *api) selectProxy(ctx context.Context, group, name string) error {
	body, _ := json.Marshal(map[string]string{"name": name})
	resp, err := a.request(ctx, http.MethodPut, "/proxies/"+url.PathEscape(group), bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		return responseError(resp)
	}
	return nil
}

func responseError(resp *http.Response) error {
	message, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return fmt.Errorf("API returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(message)))
}

// candidates preserves the group's order and only includes live concrete nodes.
func candidates(all map[string]proxy, group, contains string) ([]string, error) {
	return matchingCandidates(all, group, contains, nil)
}

func matchingCandidates(all map[string]proxy, group, contains string, pattern *regexp.Regexp) ([]string, error) {
	g, ok := all[group]
	if !ok {
		return nil, fmt.Errorf("group %q not found; use -list to inspect names", group)
	}
	if g.Type != "Selector" {
		return nil, fmt.Errorf("group %q is %s, expected Selector", group, g.Type)
	}
	var result []string
	for _, name := range g.All {
		p, ok := all[name]
		if !ok || !p.Alive || !isConcreteNode(name, p) {
			continue
		}
		if contains != "" && !strings.Contains(strings.ToLower(name), strings.ToLower(contains)) {
			continue
		}
		if pattern != nil && !pattern.MatchString(name) {
			continue
		}
		result = append(result, name)
	}
	if len(result) == 0 {
		if pattern != nil {
			return nil, fmt.Errorf("group %q has no live concrete nodes matching regex %q", group, pattern)
		}
		return nil, fmt.Errorf("group %q has no live concrete nodes matching %q", group, contains)
	}
	return result, nil
}

func isConcreteNode(name string, p proxy) bool {
	switch strings.ToLower(p.Type) {
	case "selector", "urltest", "fallback", "loadbalance", "relay":
		return false
	}
	return len(p.All) == 0 && !isBuiltInOutbound(name) && !isBuiltInOutbound(p.Type)
}

func isBuiltInOutbound(value string) bool {
	switch strings.ToUpper(strings.TrimSpace(value)) {
	case "DIRECT", "REJECT", "REJECT-DROP", "PASS", "COMPATIBLE":
		return true
	default:
		return false
	}
}

func next(names []string, current string) string {
	for i, name := range names {
		if name == current {
			return names[(i+1)%len(names)]
		}
	}
	return names[0]
}

func rotate(ctx context.Context, a *api, group, contains string, apply bool) error {
	all, err := a.proxies(ctx)
	if err != nil {
		return err
	}
	names, err := candidates(all, group, contains)
	if err != nil {
		return err
	}
	current := all[group].Now
	target := next(names, current)
	if target == current {
		fmt.Printf("%s: only one eligible node (%s); no switch needed\n", group, current)
		return nil
	}
	if !apply {
		fmt.Printf("[DRY RUN] group=%s current=%s next=%s eligible=%d\n", group, current, target, len(names))
		return nil
	}
	if err := a.selectProxy(ctx, group, target); err != nil {
		return fmt.Errorf("switch %q to %q: %w", group, target, err)
	}
	fmt.Printf("switched group=%s from=%s to=%s\n", group, current, target)
	return nil
}

func list(ctx context.Context, a *api, group, contains string) error {
	all, err := a.proxies(ctx)
	if err != nil {
		return err
	}
	names, err := candidates(all, group, contains)
	if err != nil {
		return err
	}
	fmt.Printf("Group: %s | Current: %s | Eligible: %d\n", group, all[group].Now, len(names))
	for i, name := range names {
		mark := " "
		if name == all[group].Now {
			mark = "*"
		}
		fmt.Printf("%s %3d  %s\n", mark, i+1, name)
	}
	return nil
}

func main() {
	address := flag.String("api", "http://127.0.0.1:9090", "controller origin")
	group := flag.String("group", "Proxy", "Selector group to rotate")
	contains := flag.String("contains", "", "only rotate nodes containing this text (case insensitive)")
	interval := flag.Duration("interval", 0, "repeat interval, e.g. 30m; requires -apply")
	apply := flag.Bool("apply", false, "actually send the switch request (default: dry run)")
	showList := flag.Bool("list", false, "list eligible nodes without switching")
	requestURL := flag.String("request", "", "send an HTTP GET after selecting the next node")
	proxyURL := flag.String("proxy", "http://127.0.0.1:7890", "local HTTP or mixed proxy URL used by -request")
	count := flag.Int("count", 1, "number of sequential requests with -request")
	serve := flag.Bool("serve", false, "run a mixed HTTP/SOCKS4/SOCKS5 proxy for LAN clients")
	listen := flag.String("listen", "127.0.0.1:18080", "listen address for -serve; use 0.0.0.0:18080 for LAN")
	sgListen := flag.String("sg-listen", "", "optional Singapore mixed proxy listen address")
	sgProxy := flag.String("sg-proxy", "", "dedicated Mihomo upstream for the Singapore port")
	sgGroup := flag.String("sg-group", "", "Singapore Selector (defaults to -group)")
	sgContains := flag.String("sg-contains", "新加坡", "Singapore node name filter")
	fixedListen := flag.String("fixed-listen", "", "optional mixed proxy listen address for one exact node")
	fixedNode := flag.String("fixed-node", "", "exact node name for -fixed-listen")
	regionsFile := flag.String("regions", "", "JSON file of regional listener ports and node name regexes")
	adminListen := flag.String("admin", "", "management HTTP listen IP:port for -serve; login uses MIHOMO_SECRET")
	sgRegex := flag.String("sg-regex", "", "optional Singapore node name regex; overrides -sg-contains")
	flag.Parse()
	if *adminListen != "" && !*serve {
		fmt.Fprintln(os.Stderr, "-admin requires -serve")
		os.Exit(2)
	}
	if (*regionsFile != "" && !*serve) || (*sgRegex != "" && *sgListen == "") {
		fmt.Fprintln(os.Stderr, "-regions requires -serve; -sg-regex requires -sg-listen")
		os.Exit(2)
	}
	if (*fixedListen == "") != (*fixedNode == "") || (*fixedListen != "" && (!*serve || *fixedListen == *listen || *fixedListen == *sgListen)) {
		fmt.Fprintln(os.Stderr, "fixed node service requires -serve, a distinct -fixed-listen and -fixed-node together")
		os.Exit(2)
	}
	if *interval < 0 || (*interval > 0 && !*apply) {
		fmt.Fprintln(os.Stderr, "-interval must be positive and requires -apply")
		os.Exit(2)
	}
	if *count < 1 || (*requestURL == "" && *count != 1) || (*requestURL != "" && (*showList || *interval != 0)) {
		fmt.Fprintln(os.Stderr, "-count requires -request; -request cannot be combined with -list or -interval")
		os.Exit(2)
	}
	if *serve && (*showList || *requestURL != "" || *interval != 0 || *count != 1) {
		fmt.Fprintln(os.Stderr, "-serve cannot be combined with -list, -request, -count, or -interval")
		os.Exit(2)
	}
	if (*sgListen != "" || *sgProxy != "") && (!*serve || *sgListen == "") {
		fmt.Fprintln(os.Stderr, "Singapore service requires -serve and -sg-listen")
		os.Exit(2)
	}
	if *sgGroup == "" {
		*sgGroup = *group
	}
	if *sgProxy == "" {
		*sgProxy = *proxyURL
	}
	if *sgListen != "" && (*sgListen == *listen || (*sgGroup != *group && *sgProxy == *proxyURL) || (strings.TrimSpace(*sgContains) == "" && *sgRegex == "")) {
		fmt.Fprintln(os.Stderr, "use distinct listen addresses, a non-empty Singapore filter, and a dedicated upstream when using a separate group")
		os.Exit(2)
	}
	a, err := newAPI(*address, os.Getenv("MIHOMO_SECRET"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if *serve {
		primary := listenerConfig{group: *group, contains: *contains, upstream: *proxyURL, listen: *listen}
		var optional []listenerConfig
		if *sgListen != "" {
			expr := *sgRegex
			if expr == "" {
				expr = "(?i)" + regexp.QuoteMeta(*sgContains)
			}
			pattern, compileErr := regexp.Compile(expr)
			if compileErr != nil {
				fmt.Fprintln(os.Stderr, "-sg-regex:", compileErr)
				os.Exit(2)
			}
			optional = append(optional, listenerConfig{group: *sgGroup, pattern: pattern, upstream: *sgProxy, listen: *sgListen, preferFirst: true})
		}
		if *fixedListen != "" {
			optional = append(optional, listenerConfig{group: *group, upstream: *proxyURL, listen: *fixedListen, fixedNode: *fixedNode})
		}
		if *regionsFile != "" {
			regions, readErr := readRegions(*regionsFile, primary, optional)
			if readErr != nil {
				fmt.Fprintln(os.Stderr, readErr)
				os.Exit(2)
			}
			optional = append(optional, regions...)
		}
		if *adminListen != "" {
			err = serveAdmin(ctx, a, *adminListen, primary, optional)
		} else {
			err = serveListeners(ctx, a, primary, optional...)
		}
	} else if *requestURL != "" {
		err = requestSeries(ctx, a, *group, *contains, *proxyURL, *requestURL, *count, *apply)
	} else if *showList {
		err = list(ctx, a, *group, *contains)
	} else if *interval == 0 {
		err = rotate(ctx, a, *group, *contains, *apply)
	} else {
		fmt.Printf("Rotating %s every %s. Press Ctrl+C to stop.\n", *group, *interval)
		// First switch happens immediately; every subsequent tick reads fresh state.
		if e := rotate(ctx, a, *group, *contains, true); e != nil {
			fmt.Fprintln(os.Stderr, e)
		}
		ticker := time.NewTicker(*interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if e := rotate(ctx, a, *group, *contains, true); e != nil {
					fmt.Fprintln(os.Stderr, e)
				}
			}
		}
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
