package mhrise

import (
	"google.golang.org/grpc/test/bufconn"
	"testing"
)

func TestTitleService(t *testing.T) {
	lis := bufconn.Listen(1024)
	defer lis.Close()
	t.Setenv("NPLN_SESSION_LISTEN", lis.Addr().String())
	t.Setenv("NPLN_TENANT", "")
	srv, err := Title.NewServer(nil, lis)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	for _, m := range srv.GetServiceInfo()["nn.npln.messaging.v1.Messaging"].Methods {
		if m.Name == "RecvMessage" {
			return
		}
	}
	t.Fatal("missing RecvMessage")
}
