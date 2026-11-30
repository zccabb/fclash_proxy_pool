package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Binding selects the listen interface, Mihomo group and upstream imported from settings.json.
type portRule struct {
	Name    string   `json:"name"`
	Port    int      `json:"port"`
	Enabled bool     `json:"enabled"`
	Binding string   `json:"binding"`
	Mode    string   `json:"mode"`
	Pattern string   `json:"pattern"`
	Nodes   []string `json:"nodes"`
}
type manager struct {
	mu       sync.Mutex
	ctx      context.Context
	api      *api
	path     string
	bindings map[string]listenerConfig
	gates    map[string]*sync.Mutex
	rules    []portRule
	running  map[int]func()
	failures map[int]string
	revision uint64
	notice   string
}

func newManager(ctx context.Context, a *api, path string, bindings map[string]listenerConfig) *manager {
	m := &manager{ctx: ctx, api: a, path: path, bindings: bindings, gates: map[string]*sync.Mutex{}, running: map[int]func(){}, failures: map[int]string{}, revision: uint64(time.Now().UnixNano())}
	for _, b := range bindings {
		if m.gates[b.group] == nil {
			m.gates[b.group] = new(sync.Mutex)
		}
	}
	return m
}

func importRules(primary listenerConfig, optional []listenerConfig) ([]portRule, map[string]listenerConfig, error) {
	bindings := map[string]listenerConfig{"main": primary}
	var rules []portRule
	for _, c := range append([]listenerConfig{primary}, optional...) {
		host, port, err := net.SplitHostPort(c.listen)
		if err != nil {
			return nil, nil, err
		}
		n, err := strconv.Atoi(port)
		if err != nil {
			return nil, nil, err
		}
		bind := "main"
		mainHost, _, _ := net.SplitHostPort(primary.listen)
		if host != mainHost || c.group != primary.group || c.upstream != primary.upstream {
			bind = "profile-" + port
			bindings[bind] = c
		}
		r := portRule{Port: n, Binding: bind, Mode: "rotate", Enabled: true, Name: "轮转"}
		switch {
		case c.fixedNode != "":
			r.Name = "固定节点"
			r.Mode = "fixed"
			r.Nodes = []string{c.fixedNode}
		case c.preferFirst:
			r.Mode = "first"
			r.Name = "健康优先"
			if labels := map[int]string{18081: "新加坡", 18082: "美国", 18083: "菲律宾", 18084: "日本", 18085: "英法德", 18086: "香港"}; labels[n] != "" {
				r.Name = labels[n]
			}
		}
		if c.pattern != nil {
			r.Pattern = c.pattern.String()
		} else if c.contains != "" {
			r.Pattern = "(?i)" + regexp.QuoteMeta(c.contains)
		}
		rules = append(rules, r)
	}
	return rules, bindings, nil
}
func loadRules(path string) ([]portRule, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var rules []portRule
	if err = json.Unmarshal(bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf}), &rules); err != nil {
		return nil, err
	}
	if rules == nil {
		return nil, errors.New("ports.json 必须是规则数组")
	}
	return rules, nil
}
func saveRules(path string, rules []portRule) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".ports-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err = enc.Encode(rules); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}
func (m *manager) config(r portRule) (listenerConfig, error) {
	b, ok := m.bindings[r.Binding]
	if !ok {
		return b, errors.New("未知的上游配置")
	}
	host, _, err := net.SplitHostPort(b.listen)
	if err != nil {
		return b, err
	}
	c := listenerConfig{listen: net.JoinHostPort(host, strconv.Itoa(r.Port)), upstream: b.upstream, group: b.group}
	switch r.Mode {
	case "fixed":
		if len(r.Nodes) != 1 || r.Pattern != "" {
			return c, errors.New("固定模式须选择一个节点，不支持正则")
		}
		c.fixedNode = r.Nodes[0]
	case "first", "rotate":
		c.preferFirst = r.Mode == "first"
		if r.Pattern != "" {
			c.pattern, err = regexp.Compile(r.Pattern)
			if err != nil {
				return c, fmt.Errorf("正则无效: %w", err)
			}
		}
		if len(r.Nodes) > 0 {
			c.allowed = make(map[string]bool, len(r.Nodes))
			for _, name := range r.Nodes {
				c.allowed[name] = true
			}
			if r.Mode == "rotate" && len(c.allowed) < 2 {
				return c, errors.New("轮转须选择至少两个不同节点，或留空使用全部")
			}
		}
	default:
		return c, errors.New("未知的选点模式")
	}
	for _, name := range r.Nodes {
		if strings.TrimSpace(name) == "" || strings.ContainsAny(name, "\r\n") || isBuiltInOutbound(name) {
			return c, errors.New("节点选择无效")
		}
	}
	return c, nil
}
func (m *manager) validate(rules []portRule) error {
	if rules == nil {
		return errors.New("缺少端口规则")
	}
	seen := map[int]bool{}
	for _, r := range rules {
		if r.Port < 1 || r.Port > 65535 || seen[r.Port] {
			return fmt.Errorf("端口 %d 无效或重复", r.Port)
		}
		seen[r.Port] = true
		if _, err := m.config(r); err != nil {
			return fmt.Errorf("端口 %d: %w", r.Port, err)
		}
	}
	return nil
}
func (m *manager) stop() {
	for port, stop := range m.running {
		stop()
		delete(m.running, port)
	}
	m.failures = map[int]string{}
}
func (m *manager) start(rules []portRule) error {
	var errs []string
	for _, r := range rules {
		if !r.Enabled {
			continue
		}
		cfg, err := m.config(r)
		if err == nil {
			var stop func()
			stop, err = startManagedListener(m.ctx, m.api, cfg, m.gates[cfg.group])
			if err == nil {
				m.running[r.Port] = stop
				continue
			}
		}
		m.failures[r.Port] = err.Error()
		errs = append(errs, fmt.Sprintf("%d: %v", r.Port, err))
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "\n"))
	}
	return nil
}

// The caller holds mu. Validate first and only persist a fully bound configuration.
func (m *manager) apply(rules []portRule, persist bool) error {
	if err := m.validate(rules); err != nil {
		return err
	}
	m.stop()
	err := m.start(rules)
	if err == nil && persist {
		err = saveRules(m.path, rules)
	}
	if err != nil {
		m.stop()
		if restoreErr := m.start(m.rules); restoreErr != nil {
			return fmt.Errorf("应用失败: %v；恢复时部分入口失败: %v", err, restoreErr)
		}
		return fmt.Errorf("应用失败，已恢复上一版: %w", err)
	}
	m.rules = rules
	m.revision++
	m.notice = ""
	return nil
}

// Track accepted sockets, including hijacked CONNECT and SOCKS sessions, so restarting
// a port really closes the old sessions before its new policy begins accepting traffic.
type ownedListener struct {
	net.Listener
	mu     sync.Mutex
	closed bool
	conns  map[*ownedConn]bool
}
type ownedConn struct {
	net.Conn
	owner *ownedListener
}

func (c *ownedConn) Close() error {
	c.owner.mu.Lock()
	delete(c.owner.conns, c)
	c.owner.mu.Unlock()
	return c.Conn.Close()
}
func (c *ownedConn) CloseWrite() error { return c.Conn.(*net.TCPConn).CloseWrite() }
func (l *ownedListener) Accept() (net.Conn, error) {
	raw, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		raw.Close()
		return nil, net.ErrClosed
	}
	c := &ownedConn{raw, l}
	l.conns[c] = true
	return c, nil
}
func (l *ownedListener) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	err := l.Listener.Close()
	for c := range l.conns {
		c.Conn.Close()
		delete(l.conns, c)
	}
	return err
}
func startManagedListener(parent context.Context, a *api, c listenerConfig, gate *sync.Mutex) (func(), error) {
	upstream, err := proxyOrigin(c.upstream)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", c.listen)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	owned := &ownedListener{Listener: ln, conns: map[*ownedConn]bool{}}
	svc := &proxyService{api: a, group: c.group, upstream: upstream, fixedNode: c.fixedNode, preferFirst: c.preferFirst, pattern: c.pattern, allowed: c.allowed, sharedMu: gate}
	mixed := newMixedListener(ctx, owned, svc)
	server := &http.Server{Handler: svc, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
	done := make(chan struct{})
	mixed.start()
	go func() {
		defer close(done)
		if err := server.Serve(mixed); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			fmt.Fprintln(os.Stderr, "listener", c.listen, err)
		}
	}()
	fmt.Fprintf(os.Stderr, "LAN mixed proxy listening on %s; configured=%s;\n", ln.Addr(), c.listen)
	return func() { cancel(); mixed.Close(); server.Close(); <-done }, nil
}
