package main

import (
	"bufio"
	"io"
	"net"
	"testing"
	"time"
)

// After the upstream closes, a client that keeps its socket open must not
// pin the proxy's outbound TCP socket indefinitely.
func TestUpstreamCloseReleasesTunnel(t *testing.T) {
	pair := func() (*net.TCPConn, *net.TCPConn) {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		a, err := net.Dial("tcp4", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { a.Close() })
		b, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { b.Close() })
		return a.(*net.TCPConn), b.(*net.TCPConn)
	}
	client, inbound := pair()
	upstream, remote := pair()
	wrapped := &bufferedConn{Conn: inbound, reader: bufio.NewReader(inbound)}
	done := make(chan struct{})
	go func() {
		relayTunnel(wrapped, wrapped, upstream, upstream)
		upstream.Close()
		wrapped.Close()
		close(done)
	}()
	if _, err := remote.Write([]byte("last bytes")); err != nil {
		t.Fatal(err)
	}
	remote.Close()
	client.SetReadDeadline(time.Now().Add(8 * time.Second))
	body, err := io.ReadAll(client)
	if err != nil || string(body) != "last bytes" {
		t.Fatalf("body=%q err=%v", body, err)
	}
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		t.Fatal("upstream FIN left the tunnel open")
	}
}
