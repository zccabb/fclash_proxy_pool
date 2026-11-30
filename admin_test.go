package main

import (
	"context"
	"net"
	"path/filepath"
	"testing"
)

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
