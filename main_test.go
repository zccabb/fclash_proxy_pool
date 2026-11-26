package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestCandidatesAndNext(t *testing.T) {
	all := map[string]proxy{
		"Proxy":       {Type: "Selector", Now: "SG 01", All: []string{"DIRECT", "direct", "Fake direct", "Auto", "SG 01", "SG 02", "SG 03"}},
		"DIRECT":      {Type: "DIRECT", Alive: true},
		"direct":      {Type: "Snell", Alive: true},
		"Fake direct": {Type: "direct", Alive: true},
		"Auto":        {Type: "URLTest", Alive: true, All: []string{"SG 01"}},
		"SG 01":       {Type: "Snell", Alive: true},
		"SG 02":       {Type: "Snell", Alive: false},
		"SG 03":       {Type: "Snell", Alive: true},
	}
	names, err := candidates(all, "Proxy", "sg")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(names, []string{"SG 01", "SG 03"}) {
		t.Fatalf("unexpected candidates: %v", names)
	}
	allNames, err := candidates(all, "Proxy", "")
	if err != nil || !reflect.DeepEqual(allNames, []string{"SG 01", "SG 03"}) {
		t.Fatalf("direct candidates were not excluded: %v, %v", allNames, err)
	}
	if got := next(names, "SG 01"); got != "SG 03" {
		t.Fatalf("next = %q", got)
	}
	if got := next(names, "SG 03"); got != "SG 01" {
		t.Fatalf("wrap = %q", got)
	}
}

func TestServeRejectsRuleBasedDefaultPort(t *testing.T) {
	err := serveListeners(context.Background(), nil, listenerConfig{group: "Proxy", upstream: "http://127.0.0.1:7890", listen: "127.0.0.1:0"})
	if err == nil {
		t.Fatal("expected 7890 to be rejected before serving")
	}
}

func TestRotateOnlyWritesWithApply(t *testing.T) {
	puts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("missing authorization")
		}
		switch r.Method {
		case http.MethodGet:
			if r.URL.Path != "/proxies" {
				t.Errorf("unexpected GET path %q", r.URL.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(proxyResponse{Proxies: map[string]proxy{
				"My Group": {Type: "Selector", Now: "Node 1", All: []string{"Node 1", "Node 2"}},
				"Node 1":   {Type: "Snell", Alive: true},
				"Node 2":   {Type: "Snell", Alive: true},
			}})
		case http.MethodPut:
			puts++
			if r.URL.Path != "/proxies/My Group" {
				t.Errorf("unexpected PUT path %q", r.URL.Path)
			}
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["name"] != "Node 2" {
				t.Errorf("unexpected body: %v, %v", body, err)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected method %s", r.Method)
		}
	}))
	defer server.Close()
	a, err := newAPI(server.URL, "test-token")
	if err != nil {
		t.Fatal(err)
	}
	if err := rotate(context.Background(), a, "My Group", "", false); err != nil {
		t.Fatal(err)
	}
	if puts != 0 {
		t.Fatal("dry run sent a PUT")
	}
	if err := rotate(context.Background(), a, "My Group", "", true); err != nil {
		t.Fatal(err)
	}
	if puts != 1 {
		t.Fatalf("apply sent %d PUTs, want 1", puts)
	}
}

func TestRequestSeriesUsesDifferentNodesOnMockServers(t *testing.T) {
	current := "Node 1"
	var selected []string
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			json.NewEncoder(w).Encode(proxyResponse{Proxies: map[string]proxy{
				"Proxy":  {Type: "Selector", Now: current, All: []string{"Node 1", "Node 2"}},
				"Node 1": {Type: "Snell", Alive: true},
				"Node 2": {Type: "Snell", Alive: true},
			}})
		case http.MethodPut:
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			current = body["name"]
			selected = append(selected, current)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected API method %s", r.Method)
		}
	}))
	defer apiServer.Close()
	requests := 0
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.String() != "http://example.invalid/ip" {
			t.Errorf("unexpected target %q", r.URL.String())
		}
		w.Write([]byte("mock response"))
	}))
	defer proxyServer.Close()
	a, err := newAPI(apiServer.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := requestSeries(context.Background(), a, "Proxy", "", proxyServer.URL, "http://example.invalid/ip", 2, false); err != nil {
		t.Fatal(err)
	}
	if len(selected) != 0 || requests != 0 {
		t.Fatalf("dry run wrote API=%d or sent requests=%d", len(selected), requests)
	}
	if err := requestSeries(context.Background(), a, "Proxy", "", proxyServer.URL, "http://example.invalid/ip", 2, true); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(selected, []string{"Node 2", "Node 1"}) || requests != 2 {
		t.Fatalf("selected=%v, requests=%d", selected, requests)
	}
}
