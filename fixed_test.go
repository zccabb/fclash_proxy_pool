package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFixedNodeSelectsExactHealthyMemberOnly(t *testing.T) {
	now, healthy, switches := "SG 10", true, 0
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			var body struct{ Name string }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			now = body.Name
			switches++
			w.WriteHeader(http.StatusNoContent)
			return
		}
		json.NewEncoder(w).Encode(proxyResponse{Proxies: map[string]proxy{
			"Proxy":  {Type: "Selector", All: []string{"SG 10", "SG 1", "DIRECT"}, Now: now},
			"SG 10":  {Type: "Snell", Alive: true},
			"SG 1":   {Type: "Snell", Alive: healthy},
			"DIRECT": {Type: "Direct", Alive: true},
			"Other":  {Type: "Snell", Alive: true},
		}})
	}))
	defer controller.Close()
	a, err := newAPI(controller.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	s := proxyService{api: a, group: "Proxy", fixedNode: "SG 1"}
	for i := 0; i < 2; i++ {
		if got, err := s.selectNext(context.Background()); err != nil || got != "SG 1" {
			t.Fatalf("selected %q, err %v", got, err)
		}
	}
	healthy = false
	for _, name := range []string{"SG 1", "SG", "sg 10", "Other", "DIRECT"} {
		s.fixedNode = name
		if got, err := s.selectNext(context.Background()); err == nil {
			t.Fatalf("unexpected selection %q for %q", got, name)
		}
	}
	if switches != 1 {
		t.Fatalf("got %d switches, want 1", switches)
	}
}
