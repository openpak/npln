package scarletviolet

import (
	"testing"

	mmpb "github.com/openpak/npln/proto/matchmaking/v1"
	"google.golang.org/grpc/test/bufconn"
)

func TestLinkBattleMatchmaker(t *testing.T) {
	lis := bufconn.Listen(1024)
	defer lis.Close()
	t.Setenv("NPLN_SESSION_LISTEN", lis.Addr().String())
	t.Setenv("NPLN_TENANT", "")
	srv, err := Title.NewServer(nil, lis)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	info := srv.GetServiceInfo()[mmpb.Matchmaker_ServiceDesc.ServiceName]
	for _, want := range []string{"CreateMatchmakingTicket", "TrackMatchmakingTicket"} {
		found := false
		for _, method := range info.Methods {
			if method.Name == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("Scarlet/Violet server is missing Matchmaker/%s", want)
		}
	}
}
