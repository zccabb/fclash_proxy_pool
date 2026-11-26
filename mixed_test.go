package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sync"
	"testing"
	"time"
)

func TestMixedPortHTTPAndSOCKS(t *testing.T) {
	var stateMu sync.Mutex
	current := "Node 1"
	var selected []string
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stateMu.Lock()
		defer stateMu.Unlock()
		if r.Method == http.MethodPut {
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			current = body["name"]
			selected = append(selected, current)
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
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			w.Write([]byte("http-ok"))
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
	service := &proxyService{api: a, group: "Proxy", upstream: upstreamURL}
	rawListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mixed := newMixedListener(ctx, rawListener, service)
	mixed.start()
	server := &http.Server{Handler: service}
	go server.Serve(mixed)
	defer server.Close()
	defer mixed.Close()
	address := rawListener.Addr().String()

	proxyURL, _ := url.Parse("http://" + address)
	transport := &http.Transport{Proxy: http.ProxyURL(proxyURL), DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	response, err := client.Get("http://example.invalid/test")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusOK || string(body) != "http-ok" || response.Header.Get("X-Proxy-Node") != "Node 2" {
		t.Fatalf("HTTP response status=%d body=%q node=%q", response.StatusCode, body, response.Header.Get("X-Proxy-Node"))
	}

	for _, test := range []struct {
		name     string
		request  []byte
		response []byte
	}{
		{"SOCKS5 domain", append([]byte{5, 1, 0, 3, 15}, append([]byte("example.invalid"), 1, 187)...), []byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0}},
		{"SOCKS5 IPv6", append([]byte{5, 1, 0, 4}, append(net.ParseIP("2001:db8::1").To16(), 1, 187)...), []byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0}},
		{"SOCKS4a", append([]byte{4, 1, 1, 187, 0, 0, 0, 1, 0}, append([]byte("example.invalid"), 0)...), []byte{0, 0x5a, 0, 0, 0, 0, 0, 0}},
		{"SOCKS4 IPv4", []byte{4, 1, 1, 187, 1, 2, 3, 4, 0}, []byte{0, 0x5a, 0, 0, 0, 0, 0, 0}},
	} {
		t.Run(test.name, func(t *testing.T) {
			conn, err := net.Dial("tcp", address)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(3 * time.Second))
			if test.request[0] == 5 {
				conn.Write([]byte{5, 1, 0})
				greeting := make([]byte, 2)
				if _, err := io.ReadFull(conn, greeting); err != nil || !bytes.Equal(greeting, []byte{5, 0}) {
					t.Fatalf("greeting=%v err=%v", greeting, err)
				}
			}
			if _, err := conn.Write(test.request); err != nil {
				t.Fatal(err)
			}
			reply := make([]byte, len(test.response))
			if _, err := io.ReadFull(conn, reply); err != nil || !bytes.Equal(reply, test.response) {
				t.Fatalf("reply=%v err=%v", reply, err)
			}
			conn.Write([]byte("ping"))
			if test.name == "SOCKS5 domain" {
				conn.(*net.TCPConn).CloseWrite()
			}
			echo := make([]byte, 4)
			if _, err := io.ReadFull(conn, echo); err != nil || string(echo) != "ping" {
				t.Fatalf("echo=%q err=%v", echo, err)
			}
		})
	}
	connectConn, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	connectConn.SetDeadline(time.Now().Add(3 * time.Second))
	fmt.Fprint(connectConn, "CONNECT example.invalid:443 HTTP/1.1\r\nHost: example.invalid:443\r\n\r\n")
	connectReader := bufio.NewReader(connectConn)
	connectResponse, err := http.ReadResponse(connectReader, &http.Request{Method: http.MethodConnect})
	if err != nil || connectResponse.StatusCode != http.StatusOK || connectResponse.Header.Get("X-Proxy-Node") != "Node 1" {
		t.Fatalf("HTTP CONNECT response=%v err=%v", connectResponse, err)
	}
	connectConn.Write([]byte("ping"))
	connectEcho := make([]byte, 4)
	if _, err := io.ReadFull(connectReader, connectEcho); err != nil || string(connectEcho) != "ping" {
		t.Fatalf("HTTP CONNECT echo=%q err=%v", connectEcho, err)
	}
	connectConn.Close()

	unsupported, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	unsupported.SetDeadline(time.Now().Add(3 * time.Second))
	unsupported.Write([]byte{5, 1, 0})
	greeting := make([]byte, 2)
	io.ReadFull(unsupported, greeting)
	unsupported.Write([]byte{5, 3, 0, 1, 0, 0, 0, 0, 0, 0}) // UDP ASSOCIATE
	unsupportedReply := make([]byte, 10)
	if _, err := io.ReadFull(unsupported, unsupportedReply); err != nil || unsupportedReply[1] != 7 {
		t.Fatalf("UDP reply=%v err=%v", unsupportedReply, err)
	}
	unsupported.Close()

	stateMu.Lock()
	defer stateMu.Unlock()
	if !reflect.DeepEqual(selected, []string{"Node 2", "Node 1", "Node 2", "Node 1", "Node 2", "Node 1"}) {
		t.Fatalf("selected=%v", selected)
	}
}
