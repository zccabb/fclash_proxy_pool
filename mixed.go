package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"sync"
	"time"
)

// mixedListener sends HTTP connections to net/http and handles SOCKS on the
// same TCP port. Peeking runs in a goroutine so a slow client cannot block
// acceptance of other clients.
type mixedListener struct {
	net.Listener
	ctx       context.Context
	service   *proxyService
	httpConns chan net.Conn
	acceptErr chan error
	done      chan struct{}
	closeOnce sync.Once
}

type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

func (c *bufferedConn) CloseWrite() error {
	if tcp, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return tcp.CloseWrite()
	}
	return c.Conn.Close()
}

func newMixedListener(ctx context.Context, listener net.Listener, service *proxyService) *mixedListener {
	return &mixedListener{
		Listener:  listener,
		ctx:       ctx,
		service:   service,
		httpConns: make(chan net.Conn, 64),
		acceptErr: make(chan error, 1),
		done:      make(chan struct{}),
	}
}

func (m *mixedListener) start() { go m.acceptLoop() }

func (m *mixedListener) acceptLoop() {
	for {
		conn, err := m.Listener.Accept()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				select {
				case m.acceptErr <- err:
				default:
				}
			}
			return
		}
		go m.dispatch(conn)
	}
}

func (m *mixedListener) dispatch(conn net.Conn) {
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	reader := bufio.NewReader(conn)
	first, err := reader.Peek(1)
	if err != nil {
		conn.Close()
		return
	}
	if first[0] == 4 || first[0] == 5 {
		defer conn.Close()
		if first[0] == 4 {
			m.service.serveSOCKS4(m.ctx, conn, reader)
		} else {
			m.service.serveSOCKS5(m.ctx, conn, reader)
		}
		return
	}
	conn.SetReadDeadline(time.Time{})
	select {
	case m.httpConns <- &bufferedConn{Conn: conn, reader: reader}:
	case <-m.done:
		conn.Close()
	}
}

func (m *mixedListener) Accept() (net.Conn, error) {
	select {
	case conn := <-m.httpConns:
		return conn, nil
	case err := <-m.acceptErr:
		return nil, err
	case <-m.done:
		return nil, net.ErrClosed
	}
}

func (m *mixedListener) Close() error {
	var err error
	m.closeOnce.Do(func() {
		close(m.done)
		err = m.Listener.Close()
	})
	return err
}

func (s *proxyService) serveSOCKS5(ctx context.Context, conn net.Conn, reader *bufio.Reader) {
	version, err := reader.ReadByte()
	if err != nil || version != 5 {
		return
	}
	methodCount, err := reader.ReadByte()
	if err != nil || methodCount == 0 {
		return
	}
	methods := make([]byte, int(methodCount))
	if _, err := io.ReadFull(reader, methods); err != nil {
		return
	}
	noAuth := false
	for _, method := range methods {
		if method == 0 {
			noAuth = true
		}
	}
	if !noAuth {
		conn.Write([]byte{5, 0xff})
		return
	}
	if _, err := conn.Write([]byte{5, 0}); err != nil {
		return
	}
	request := make([]byte, 4)
	if _, err := io.ReadFull(reader, request); err != nil || request[0] != 5 || request[2] != 0 {
		return
	}
	if request[1] != 1 {
		writeSOCKS5Reply(conn, 7) // CONNECT only; no UDP ASSOCIATE/BIND.
		return
	}
	var host string
	switch request[3] {
	case 1:
		address := make([]byte, 4)
		if _, err := io.ReadFull(reader, address); err != nil {
			return
		}
		host = net.IP(address).String()
	case 3:
		length, err := reader.ReadByte()
		if err != nil || length == 0 {
			writeSOCKS5Reply(conn, 8)
			return
		}
		address := make([]byte, int(length))
		if _, err := io.ReadFull(reader, address); err != nil {
			return
		}
		host = string(address)
	case 4:
		address := make([]byte, 16)
		if _, err := io.ReadFull(reader, address); err != nil {
			return
		}
		host = net.IP(address).String()
	default:
		writeSOCKS5Reply(conn, 8)
		return
	}
	portBytes := make([]byte, 2)
	if _, err := io.ReadFull(reader, portBytes); err != nil {
		return
	}
	target := net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(portBytes))))
	conn.SetReadDeadline(time.Time{})
	upstreamConn, upstreamReader, selected, err := s.openUpstreamTunnel(ctx, target)
	if err != nil {
		fmt.Fprintf(os.Stderr, "SOCKS5 %s failed: %v\n", target, err)
		writeSOCKS5Reply(conn, 1)
		return
	}
	defer upstreamConn.Close()
	if err := writeSOCKS5Reply(conn, 0); err != nil {
		return
	}
	fmt.Fprintf(os.Stderr, "SOCKS5 %s via %s\n", target, selected)
	relayTunnel(conn, reader, upstreamConn, upstreamReader)
}

func writeSOCKS5Reply(conn net.Conn, status byte) error {
	_, err := conn.Write([]byte{5, status, 0, 1, 0, 0, 0, 0, 0, 0})
	return err
}

func (s *proxyService) serveSOCKS4(ctx context.Context, conn net.Conn, reader *bufio.Reader) {
	header := make([]byte, 8)
	if _, err := io.ReadFull(reader, header); err != nil || header[0] != 4 {
		return
	}
	if header[1] != 1 {
		writeSOCKS4Reply(conn, 0x5b) // CONNECT only.
		return
	}
	if _, err := readNullTerminated(reader, 255); err != nil { // user ID
		writeSOCKS4Reply(conn, 0x5b)
		return
	}
	host := net.IP(header[4:8]).String()
	if header[4] == 0 && header[5] == 0 && header[6] == 0 && header[7] != 0 {
		var err error
		host, err = readNullTerminated(reader, 255) // SOCKS4a domain
		if err != nil || host == "" {
			writeSOCKS4Reply(conn, 0x5b)
			return
		}
	}
	target := net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(header[2:4]))))
	conn.SetReadDeadline(time.Time{})
	upstreamConn, upstreamReader, selected, err := s.openUpstreamTunnel(ctx, target)
	if err != nil {
		fmt.Fprintf(os.Stderr, "SOCKS4 %s failed: %v\n", target, err)
		writeSOCKS4Reply(conn, 0x5b)
		return
	}
	defer upstreamConn.Close()
	if err := writeSOCKS4Reply(conn, 0x5a); err != nil {
		return
	}
	fmt.Fprintf(os.Stderr, "SOCKS4 %s via %s\n", target, selected)
	relayTunnel(conn, reader, upstreamConn, upstreamReader)
}

func readNullTerminated(reader *bufio.Reader, max int) (string, error) {
	value := make([]byte, 0, max)
	for i := 0; i < max; i++ {
		b, err := reader.ReadByte()
		if err != nil {
			return "", err
		}
		if b == 0 {
			return string(value), nil
		}
		value = append(value, b)
	}
	return "", errors.New("SOCKS field is too long")
}

func writeSOCKS4Reply(conn net.Conn, status byte) error {
	_, err := conn.Write([]byte{0, status, 0, 0, 0, 0, 0, 0})
	return err
}
