package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLANProxyHTTPAndCONNECT(t *testing.T) {
	current := "Node 1"
	var selected []string
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			t.Errorf("unexpected controller method %s", r.Method)
		}
	}))
	defer controller.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			if r.URL.String() != "http://example.invalid/test" || r.Header.Get("Proxy-Authorization") != "" {
				t.Errorf("unexpected upstream HTTP request: %s %s", r.Method, r.URL.String())
			}
			w.Write([]byte("upstream response"))
			return
		}
		conn, buffered, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		fmt.Fprint(buffered, "HTTP/1.1 200 Connection Established\r\n\r\n")
		buffered.Flush()
		io.Copy(conn, buffered)
	}))
	defer upstream.Close()
	a, err := newAPI(controller.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	upstreamURL, _ := url.Parse(upstream.URL)
	service := httptest.NewServer(&proxyService{api: a, group: "Proxy", upstream: upstreamURL})
	defer service.Close()
	serviceURL, _ := url.Parse(service.URL)
	transport := &http.Transport{Proxy: http.ProxyURL(serviceURL), DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	for _, wantNode := range []string{"Node 2", "Node 1"} {
		response, err := client.Get("http://example.invalid/test")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if response.StatusCode != http.StatusOK || response.Header.Get("X-Proxy-Node") != wantNode || string(body) != "upstream response" {
			t.Fatalf("HTTP response status=%d, node=%q, body=%q", response.StatusCode, response.Header.Get("X-Proxy-Node"), body)
		}
	}

	conn, err := net.Dial("tcp", strings.TrimPrefix(service.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprint(conn, "CONNECT example.invalid:443 HTTP/1.1\r\nHost: example.invalid:443\r\n\r\n")
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || response.Header.Get("X-Proxy-Node") != "Node 2" {
		t.Fatalf("CONNECT status=%d, node=%q", response.StatusCode, response.Header.Get("X-Proxy-Node"))
	}
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	echo := make([]byte, 4)
	if _, err := io.ReadFull(reader, echo); err != nil || string(echo) != "ping" {
		t.Fatalf("CONNECT echo=%q, err=%v", echo, err)
	}
	if !reflect.DeepEqual(selected, []string{"Node 2", "Node 1", "Node 2"}) {
		t.Fatalf("selected=%v", selected)
	}
}

func TestSelectNextWaitsForObservedSelection(t *testing.T) {
	current := "Node 1"
	staleReads := 0
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			current = "Node 2"
			w.WriteHeader(http.StatusNoContent)
			return
		}
		observed := current
		if current == "Node 2" && staleReads == 0 {
			observed = "Node 1"
			staleReads++
		}
		json.NewEncoder(w).Encode(proxyResponse{Proxies: map[string]proxy{
			"Proxy":  {Type: "Selector", Now: observed, All: []string{"Node 1", "Node 2"}},
			"Node 1": {Type: "Snell", Alive: true},
			"Node 2": {Type: "Snell", Alive: true},
		}})
	}))
	defer controller.Close()
	a, err := newAPI(controller.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	svc := &proxyService{api: a, group: "Proxy"}
	selected, err := svc.selectNext(context.Background())
	if err != nil || selected != "Node 2" || staleReads != 1 {
		t.Fatalf("selected=%q staleReads=%d err=%v", selected, staleReads, err)
	}
}

func TestSingaporeUsesFirstHealthyWithoutRepeatedSwitches(t *testing.T) {
	firstAlive := true
	current := ""
	var switched []string
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if r.URL.Path != "/proxies/Proxy-SG" {
				t.Errorf("unexpected switched group: %s", r.URL.Path)
			}
			current = body["name"]
			switched = append(switched, current)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		json.NewEncoder(w).Encode(proxyResponse{Proxies: map[string]proxy{
			"Proxy-SG": {Type: "Selector", Now: current, All: []string{"新加坡 1", "新加坡 2"}},
			"新加坡 1":    {Type: "Snell", Alive: firstAlive},
			"新加坡 2":    {Type: "Snell", Alive: true},
		}})
	}))
	defer controller.Close()
	a, err := newAPI(controller.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	svc := &proxyService{api: a, group: "Proxy-SG", contains: "新加坡", preferFirst: true}
	for _, want := range []string{"新加坡 1", "新加坡 1"} {
		selected, err := svc.selectNext(context.Background())
		if err != nil || selected != want {
			t.Fatalf("selected=%q want=%q err=%v", selected, want, err)
		}
	}
	firstAlive = false
	for _, want := range []string{"新加坡 2", "新加坡 2"} {
		selected, err := svc.selectNext(context.Background())
		if err != nil || selected != want {
			t.Fatalf("selected=%q want=%q err=%v", selected, want, err)
		}
	}
	if !reflect.DeepEqual(switched, []string{"新加坡 1", "新加坡 2"}) {
		t.Fatalf("switches=%v", switched)
	}
}

func TestTwoPortsUseSeparateGroupsAndUpstreams(t *testing.T) {
	var mu sync.Mutex
	current := map[string]string{"Proxy": "Node 1", "Proxy-SG": ""}
	var switched []string
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPut {
			group := strings.TrimPrefix(r.URL.Path, "/proxies/")
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			current[group] = body["name"]
			switched = append(switched, group+":"+body["name"])
			w.WriteHeader(http.StatusNoContent)
			return
		}
		json.NewEncoder(w).Encode(proxyResponse{Proxies: map[string]proxy{
			"Proxy":    {Type: "Selector", Now: current["Proxy"], All: []string{"Node 1", "Node 2"}},
			"Proxy-SG": {Type: "Selector", Now: current["Proxy-SG"], All: []string{"新加坡 1", "新加坡 2"}},
			"Node 1":   {Type: "Snell", Alive: true},
			"Node 2":   {Type: "Snell", Alive: true},
			"新加坡 1":    {Type: "Snell", Alive: true},
			"新加坡 2":    {Type: "Snell", Alive: true},
		}})
	}))
	defer controller.Close()
	mainUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "main") }))
	defer mainUpstream.Close()
	sgUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "singapore") }))
	defer sgUpstream.Close()
	a, err := newAPI(controller.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	reserve := func() string {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		address := listener.Addr().String()
		listener.Close()
		return address
	}
	mainAddress, sgAddress := reserve(), reserve()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- serveListeners(ctx, a, listenerConfig{group: "Proxy", upstream: mainUpstream.URL, listen: mainAddress}, listenerConfig{group: "Proxy-SG", contains: "新加坡", upstream: sgUpstream.URL, listen: sgAddress, preferFirst: true})
	}()
	deadline := time.Now().Add(3 * time.Second)
	for _, address := range []string{mainAddress, sgAddress} {
		for {
			conn, err := net.DialTimeout("tcp", address, 100*time.Millisecond)
			if err == nil {
				conn.Close()
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("listener %s did not start: %v", address, err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	request := func(address, wantBody string) {
		proxyURL, _ := url.Parse("http://" + address)
		transport := &http.Transport{Proxy: http.ProxyURL(proxyURL), DisableKeepAlives: true}
		defer transport.CloseIdleConnections()
		client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
		response, err := client.Get("http://example.invalid/test")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if response.StatusCode != http.StatusOK || string(body) != wantBody {
			t.Fatalf("port %s: status=%d body=%q", address, response.StatusCode, body)
		}
	}
	request(mainAddress, "main")
	request(sgAddress, "singapore")
	request(mainAddress, "main")
	request(sgAddress, "singapore")
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(switched, []string{"Proxy:Node 2", "Proxy-SG:新加坡 1", "Proxy:Node 1"}) {
		t.Fatalf("switches=%v", switched)
	}
}

func TestMissingSingaporeGroupKeepsMainPortRunning(t *testing.T) {
	var mu sync.Mutex
	current := "Node 1"
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPut {
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			current = body["name"]
			w.WriteHeader(http.StatusNoContent)
			return
		}
		json.NewEncoder(w).Encode(proxyResponse{Proxies: map[string]proxy{
			"Proxy":  {Type: "Selector", Now: current, All: []string{"Node 1", "Node 2"}},
			"Node 1": {Type: "Snell", Alive: true},
			"Node 2": {Type: "Snell", Alive: true},
		}})
	}))
	defer controller.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "main works") }))
	defer upstream.Close()
	a, err := newAPI(controller.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	reserve := func() string {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		address := listener.Addr().String()
		listener.Close()
		return address
	}
	mainAddress, sgAddress := reserve(), reserve()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- serveListeners(ctx, a, listenerConfig{group: "Proxy", upstream: upstream.URL, listen: mainAddress}, listenerConfig{group: "Proxy-SG", contains: "新加坡", upstream: upstream.URL, listen: sgAddress, preferFirst: true})
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", mainAddress, 100*time.Millisecond)
		if err == nil {
			conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("main listener did not start: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	proxyURL, _ := url.Parse("http://" + mainAddress)
	transport := &http.Transport{Proxy: http.ProxyURL(proxyURL), DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
	response, err := client.Get("http://example.invalid/test")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusOK || string(body) != "main works" {
		t.Fatalf("main response status=%d body=%q", response.StatusCode, body)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
