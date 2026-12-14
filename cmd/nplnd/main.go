// Command nplnd runs one NPLN title: TLS on the tenant port, a plain /health, and the
// title's own gRPC services. NPLN_TITLE picks the game (titles.All).
package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"google.golang.org/grpc/credentials"

	host "github.com/openpak/npln"
	"github.com/openpak/npln/internal/connectivity"
	"github.com/openpak/npln/redact"
	"github.com/openpak/npln/titles"
)

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func main() {
	name := os.Getenv("NPLN_TITLE")
	title, ok := titles.All[name]
	if !ok {
		log.Fatalf("NPLN_TITLE=%q is not a title this binary knows; one of: %s", name, strings.Join(names(), ", "))
	}
	addr := env("NPLN_LISTEN", title.Listen)

	cert, err := tls.LoadX509KeyPair(env("CERT_FILE", "npln.pem"), env("KEY_FILE", "npln.key"))
	if err != nil {
		log.Fatalf("load TLS cert: %s", redact.Err(err))
	}
	var creds credentials.TransportCredentials = credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{cert},
		// The console lists "grpc-exp" FIRST and "h2" second. Advertising only
		// h2 meant every console connection negotiated plain HTTP/2, created a
		// server transport, and was hung up on immediately without a single
		// RPC [runtime capture, 2026-09-12, after the certificate chain was
		// fixed]. grpc-exp is gRPC's own ALPN identifier and what a Nintendo
		// NPLN server answers with; offering it first is what the client asked
		// for. h2 stays for everything else, including our own probes.
		NextProtos: []string{"h2"},
		MinVersion: tls.VersionTLS12,
		GetConfigForClient: func(hi *tls.ClientHelloInfo) (*tls.Config, error) {
			var remote net.Addr
			if hi.Conn != nil {
				remote = hi.Conn.RemoteAddr()
			}
			log.Printf("[TLS] ClientHello client=%s sni=%q alpn=%v vers=%v ciphers=%v",
				clientTag(remote), hi.ServerName, hi.SupportedProtos,
				formatTLSVersions(hi.SupportedVersions), formatCipherSuites(hi.CipherSuites))
			return nil, nil
		},
	})
	creds = traceCreds{creds} // HTTP/2 frame accounting per connection (h2trace.go)
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatalf("listen %s: %s", addr, redact.Err(err))
	}
	connectivityClient, err := connectivity.FromEnvironment()
	if err != nil {
		log.Fatal("invalid shared connectivity configuration")
	}
	if connectivityClient == nil && os.Getenv("NPLN_TURN_SECRET") == "" {
		log.Fatal("NPLN_TURN_SECRET is required: it must match coturn's --static-auth-secret")
	}
	if connectivityClient != nil {
		log.Print("shared connectivity enabled for NPLN ICE allocation")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	gs, err := title.NewServer(creds, lis)
	if err != nil {
		log.Fatal(err)
	}
	health := serveHealth(env("HEALTH_LISTEN", title.HealthListen), title)
	log.Printf("%s NPLN server listening on %s (gRPC/TLS)", title.Name, addr)
	errs := make(chan error, 1)
	go func() { errs <- gs.Serve(lis) }()
	select {
	case err := <-errs:
		log.Fatalf("tenant listener stopped: %s", redact.Err(err))
	case <-ctx.Done():
	}
	stop()
	drain(6*time.Second, gs, health)
}

func serveHealth(addr string, title host.Title) *http.Server {
	service := title.Name
	if addr == "" {
		return nil
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /internal/network", connectivity.Diagnostics(service))
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","service":"` + service + `"}`))
	})
	if title.Routes != nil {
		title.Routes(mux)
	}
	host.MountErase(mux, "npln-"+service)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Printf("health: cannot listen on %s: %s", addr, redact.Err(err))
		return nil
	}
	log.Printf("health endpoint on %s (/health)", addr)
	srv := &http.Server{Handler: mux, Addr: addr}
	go func() {
		if err := srv.Serve(ln); err != http.ErrServerClosed {
			log.Printf("health: %s", redact.Err(err))
		}
	}()
	return srv
}

func clientTag(addr net.Addr) string {
	if addr == nil {
		return "-"
	}
	host := addr.String()
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return redact.Tag(host)
}

func formatTLSVersions(vers []uint16) []string {
	out := make([]string, len(vers))
	for i, v := range vers {
		out[i] = tls.VersionName(v)
	}
	return out
}

func formatCipherSuites(ciphers []uint16) []string {
	out := make([]string, len(ciphers))
	for i, c := range ciphers {
		out[i] = fmt.Sprintf("0x%04x", c)
	}
	return out
}

func names() []string {
	out := make([]string, 0, len(titles.All))
	for name := range titles.All {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}
