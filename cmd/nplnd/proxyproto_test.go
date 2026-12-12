package main

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"encoding/binary"
	"io"
	"net"
	"testing"
)

func TestReadProxyV2IPv4(t *testing.T) {
	var buf bytes.Buffer
	buf.Write(proxyV2Sig)
	buf.WriteByte(0x21) // v2, PROXY
	buf.WriteByte(0x11) // AF_INET, STREAM
	_ = binary.Write(&buf, binary.BigEndian, uint16(12))
	buf.Write([]byte{203, 0, 113, 42}) // src IP
	buf.Write([]byte{10, 0, 0, 1})     // dst IP
	_ = binary.Write(&buf, binary.BigEndian, uint16(54321))
	_ = binary.Write(&buf, binary.BigEndian, uint16(443))
	buf.Write([]byte{0x16, 0x03, 0x01}) // TLS ClientHello start

	br := bufio.NewReader(&buf)
	src, err := readProxyHeader(br)
	if err != nil {
		t.Fatalf("readProxyHeader: %v", err)
	}
	if src == nil || src.IP.String() != "203.0.113.42" || src.Port != 54321 {
		t.Fatalf("got %v, want 203.0.113.42:54321", src)
	}
	rest, err := io.ReadAll(br)
	if err != nil || !bytes.Equal(rest, []byte{0x16, 0x03, 0x01}) {
		t.Fatalf("remaining bytes = %x, err = %v", rest, err)
	}
}

func TestReadProxyPassthroughTLS(t *testing.T) {
	payload := []byte{0x16, 0x03, 0x01, 0x00, 0x05}
	br := bufio.NewReader(bytes.NewReader(payload))
	src, err := readProxyHeader(br)
	if err != nil {
		t.Fatalf("readProxyHeader: %v", err)
	}
	if src != nil {
		t.Fatalf("got %v, want nil", src)
	}
	rest, err := io.ReadAll(br)
	if err != nil || !bytes.Equal(rest, payload) {
		t.Fatalf("remaining bytes = %x, err = %v", rest, err)
	}
}

func TestClientTagIgnoresPort(t *testing.T) {
	a := &net.TCPAddr{IP: net.ParseIP("203.0.113.42"), Port: 40001}
	b := &net.TCPAddr{IP: net.ParseIP("203.0.113.42"), Port: 59999}
	c := &net.TCPAddr{IP: net.ParseIP("203.0.113.43"), Port: 40001}
	if clientTag(a) != clientTag(b) {
		t.Fatalf("same IP different ports gave different tags: %s vs %s", clientTag(a), clientTag(b))
	}
	if clientTag(a) == clientTag(c) {
		t.Fatalf("different IPs collided: %s", clientTag(a))
	}
	if clientTag(nil) != "-" {
		t.Fatalf("nil addr gave %q, want -", clientTag(nil))
	}
}

func TestFormatTLSClientHelloFields(t *testing.T) {
	vers := formatTLSVersions([]uint16{tls.VersionTLS13, tls.VersionTLS12})
	if len(vers) != 2 || vers[0] != "TLS 1.3" || vers[1] != "TLS 1.2" {
		t.Fatalf("vers = %v", vers)
	}
	ciphers := formatCipherSuites([]uint16{tls.TLS_AES_128_GCM_SHA256, tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256})
	if len(ciphers) != 2 || ciphers[0] != "0x1301" || ciphers[1] != "0xc02f" {
		t.Fatalf("ciphers = %v", ciphers)
	}
}
