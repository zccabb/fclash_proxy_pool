package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

//go:embed admin.html
var adminPage []byte

func serveAdmin(ctx context.Context, a *api, address string, primary listenerConfig, optional []listenerConfig) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return errors.New("-admin must use a loopback IP, for example 127.0.0.1:18100")
	}
	ln, err := net.Listen("tcp", address)
	if err != nil {
		return fmt.Errorf("management port: %w", err)
	}
	defer ln.Close()
	rules, bindings, err := importRules(primary, optional)
	if err != nil {
		return err
	}
	m := newManager(ctx, a, "ports.json", bindings)
	stored, err := loadRules(m.path)
	if err == nil {
		rules = stored
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("read ports.json: %w", err)
	}
	if err = m.validate(rules); err != nil {
		return err
	}
	m.rules = rules
	if err = m.start(rules); err != nil {
		m.notice = "部分端口启动失败，请检查端口占用后重新应用。"
		fmt.Fprintln(os.Stderr, err)
	}
	defer func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.stop()
	}()
	server := &http.Server{Handler: m.handler(ln.Addr().String()), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, IdleTimeout: 45 * time.Second}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			server.Close()
		case <-done:
		}
	}()
	fmt.Fprintln(os.Stderr, "Management UI: http://"+ln.Addr().String())
	err = server.Serve(ln)
	close(done)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

type nodeInfo struct {
	Name  string
	Alive bool
}

func (m *manager) handler(addr string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(adminPage)
	})
	mux.HandleFunc("/api/state", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		groups := map[string]string{}
		for k, b := range m.bindings {
			groups[k] = b.group
		}
		online := map[int]bool{}
		for port := range m.running {
			online[port] = true
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"rules": m.rules, "running": online, "errors": m.failures, "groups": groups, "revision": strconv.FormatUint(m.revision, 10), "notice": m.notice})
	})
	mux.HandleFunc("/api/nodes", func(w http.ResponseWriter, r *http.Request) {
		all, err := m.api.proxies(r.Context())
		if err != nil {
			http.Error(w, "读取 FlClash 节点失败: "+err.Error(), 502)
			return
		}
		groups := map[string][]nodeInfo{}
		for key, b := range m.bindings {
			nodes := []nodeInfo{}
			for _, name := range all[b.group].All {
				n, ok := all[name]
				if ok && isConcreteNode(name, n) {
					nodes = append(nodes, nodeInfo{name, n.Alive})
				}
			}
			groups[key] = nodes
		}
		json.NewEncoder(w).Encode(groups)
	})
	mux.HandleFunc("/api/apply", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST required", 405)
			return
		}
		var body struct {
			Revision string
			Rules    []portRule
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil || dec.Decode(&struct{}{}) != io.EOF {
			http.Error(w, "配置 JSON 无效或过大", 400)
			return
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.ctx.Err() != nil {
			http.Error(w, "管理服务正在关闭", 503)
			return
		}
		if body.Revision != strconv.FormatUint(m.revision, 10) {
			http.Error(w, "另一页面已应用配置，请重新载入", 409)
			return
		}
		if err := m.apply(body.Rules, true); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	_, port, _ := net.SplitHostPort(addr)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != addr && r.Host != net.JoinHostPort("localhost", port) {
			http.Error(w, "invalid host", 403)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
		}
		if r.Method != http.MethodGet {
			if r.URL.Path != "/api/apply" || r.Method != http.MethodPost {
				http.Error(w, "method not allowed", 405)
				return
			}
			if r.Header.Get("Origin") != "http://"+r.Host || r.Header.Get("X-Proxy-Admin") != "1" {
				http.Error(w, "invalid origin", 403)
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}
