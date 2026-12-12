package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

// Optional PROXY protocol (v1 text and v2 binary) unwrap for connections arriving
// through Traefik's SNI-passthrough router. Only private/loopback peers are
// trusted to supply a PROXY header; public peers and headerless streams (direct
// connections, health probes, or titles without proxyProtocol enabled on
// Traefik) pass through untouched.

const proxyHeaderWait = 3 * time.Second

var proxyV2Sig = []byte("\r\n\r\n\x00\r\nQUIT\n")

type proxiedConn struct {
	net.Conn
	r      *bufio.Reader
	remote *net.TCPAddr
}

func (c *proxiedConn) Read(b []byte) (int, error) { return c.r.Read(b) }

func (c *proxiedConn) RemoteAddr() net.Addr {
	if c.remote != nil {
		return c.remote
	}
	return c.Conn.RemoteAddr()
}

func isTrustedProxyPeer(addr net.Addr) bool {
	tcp, ok := addr.(*net.TCPAddr)
	if !ok || tcp.IP == nil {
		return false
	}
	return tcp.IP.IsLoopback() || tcp.IP.IsPrivate() || tcp.IP.IsLinkLocalUnicast()
}

// unwrapProxy peeks for a PROXY v1/v2 header when raw comes from a private or
// loopback peer. If none is present, the peeked bytes stay buffered for TLS.
func unwrapProxy(raw net.Conn) (net.Conn, error) {
	if !isTrustedProxyPeer(raw.RemoteAddr()) {
		return raw, nil
	}
	br := bufio.NewReader(raw)
	_ = raw.SetReadDeadline(time.Now().Add(proxyHeaderWait))
	src, err := readProxyHeader(br)
	_ = raw.SetReadDeadline(time.Time{})
	if err != nil {
		return raw, err
	}
	return &proxiedConn{Conn: raw, r: br, remote: src}, nil
}

func readProxyHeader(br *bufio.Reader) (*net.TCPAddr, error) {
	first, err := br.Peek(1)
	if err != nil {
		return nil, err
	}
	switch first[0] {
	case 'P':
		return readProxyV1(br)
	case '\r':
		return readProxyV2(br)
	}
	return nil, nil
}

func readProxyV1(br *bufio.Reader) (*net.TCPAddr, error) {
	head, err := br.Peek(6)
	if err != nil || string(head) != "PROXY " {
		return nil, nil
	}
	var line []byte
	for len(line) < 108 {
		b, err := br.ReadByte()
		if err != nil {
			return nil, err
		}
		line = append(line, b)
		if b == '\n' {
			break
		}
	}
	f := strings.Fields(strings.TrimSpace(string(line)))
	if len(f) >= 2 && f[1] == "UNKNOWN" {
		return nil, nil
	}
	if len(f) != 6 || (f[1] != "TCP4" && f[1] != "TCP6") {
		return nil, errors.New("proxy: malformed v1 header")
	}
	ip := net.ParseIP(f[2])
	port, perr := strconv.Atoi(f[4])
	if ip == nil || perr != nil || port < 0 || port > 65535 {
		return nil, errors.New("proxy: malformed v1 address")
	}
	return &net.TCPAddr{IP: ip, Port: port}, nil
}

func readProxyV2(br *bufio.Reader) (*net.TCPAddr, error) {
	head, err := br.Peek(16)
	if err != nil || !bytes.Equal(head[:12], proxyV2Sig) {
		return nil, nil
	}
	n := int(binary.BigEndian.Uint16(head[14:16]))
	buf := make([]byte, 16+n)
	if _, err := io.ReadFull(br, buf); err != nil {
		return nil, err
	}
	verCmd, fam, body := buf[12], buf[13], buf[16:]
	if verCmd>>4 != 2 {
		return nil, errors.New("proxy: unknown v2 version")
	}
	if verCmd&0x0F == 0 {
		return nil, nil
	}
	switch fam >> 4 {
	case 1: // AF_INET
		if len(body) < 12 {
			return nil, errors.New("proxy: short v2 inet header")
		}
		return &net.TCPAddr{IP: net.IP(append([]byte(nil), body[0:4]...)), Port: int(binary.BigEndian.Uint16(body[8:10]))}, nil
	case 2: // AF_INET6
		if len(body) < 36 {
			return nil, errors.New("proxy: short v2 inet6 header")
		}
		return &net.TCPAddr{IP: net.IP(append([]byte(nil), body[0:16]...)), Port: int(binary.BigEndian.Uint16(body[32:34]))}, nil
	}
	return nil, nil
}
