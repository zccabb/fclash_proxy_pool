package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestLANAdminLogin(t *testing.T) {
	const host = "192.0.2.10:18100"
	m := newManager(context.Background(), &api{token: "test-only"}, filepath.Join(t.TempDir(), "ports.json"), nil)
	handler := m.handler("0.0.0.0:18100")
	request := func(method, path, body, origin string, session *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://"+host+path, strings.NewReader(body))
		r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 18100}))
		if session != nil {
			r.AddCookie(session)
		}
		r.Header.Set("Origin", origin)
		r.Header.Set("X-Proxy-Admin", "1")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	origin := "http://" + host
	for _, path := range []string{"/api/state", "/api/nodes", "/api/apply"} {
		method := "GET"
		if path == "/api/apply" {
			method = "POST"
		}
		if w := request(method, path, "", origin, nil); w.Code != 401 {
			t.Fatalf("%s: got %d, want 401", path, w.Code)
		}
	}
	if w := request("POST", "/api/login", "wrong", origin, nil); w.Code != 401 {
		t.Fatalf("wrong password: %d", w.Code)
	}
	if w := request("POST", "/api/login", "test-only", "http://elsewhere.invalid", nil); w.Code != 403 {
		t.Fatalf("cross-origin login: %d", w.Code)
	}
	w := request("POST", "/api/login", "test-only", origin, nil)
	cookies := w.Result().Cookies()
	if w.Code != 204 || len(cookies) != 1 {
		t.Fatalf("login: %d", w.Code)
	}
	c := cookies[0]
	if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Value == "test-only" {
		t.Fatal("invalid session cookie")
	}
	if w = request("GET", "/api/state", "", "", c); w.Code != 200 || strings.Contains(w.Body.String(), "test-only") {
		t.Fatalf("state: %d", w.Code)
	}
	if w = request("POST", "/api/apply", "{}", "http://elsewhere.invalid", c); w.Code != 403 {
		t.Fatalf("cross-origin apply: %d", w.Code)
	}
	if w = request("POST", "/api/logout", "", origin, c); w.Code != 204 {
		t.Fatalf("logout: %d", w.Code)
	}
	if w = request("GET", "/api/state", "", "", c); w.Code != 401 {
		t.Fatalf("logged out: %d", w.Code)
	}
}

func TestApplyConflictRestoresActiveRules(t *testing.T) {
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := free.Addr().(*net.TCPAddr).Port
	free.Close()
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	m := newManager(context.Background(), nil, filepath.Join(t.TempDir(), "ports.json"), map[string]listenerConfig{"main": {group: "Proxy", upstream: "http://127.0.0.1:17890", listen: "127.0.0.1:18080"}})
	defer m.stop()
	old := []portRule{{Port: port, Enabled: true, Binding: "main", Mode: "rotate"}}
	if err := m.apply(old, true); err != nil {
		t.Fatal(err)
	}
	bad := append(append([]portRule{}, old...), portRule{Port: occupied.Addr().(*net.TCPAddr).Port, Enabled: true, Binding: "main", Mode: "first"})
	if err := m.apply(bad, true); err == nil {
		t.Fatal("expected occupied port error")
	}
	if len(m.rules) != 1 || len(m.running) != 1 {
		t.Fatalf("rollback failed: %v", m.rules)
	}
	conn, err := net.Dial("tcp", free.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	saved, err := loadRules(m.path)
	if err != nil || len(saved) != 1 || saved[0].Port != port {
		t.Fatalf("disk: %v, %v", saved, err)
	}
}
