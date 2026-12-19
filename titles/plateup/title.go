// Package plateup hosts PlateUp! on the shared NPLN server.
//
// Switch builds 1.5.2 (content version 1572864) and 1.6.0-A44A (content version
// 1703936) select NPLN for matchmaking/Gamesync, QUIC peer transport, and weekly
// speedrun leaderboards; Photon is disabled for platform type 6 (Switch). See
// docs/online-flow.md for the measured call paths. The tenant was captured from
// Switch TLS SNI on 2026-10-12.
package plateup

import (
	"net"
	"net/http"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	host "github.com/openpak/npln"
	"github.com/openpak/npln/titles/plateup/lbpb"
	"github.com/openpak/npln/titles/stardewset"
)

// TitleID is the Switch application id.
const TitleID = "01003F901A83E000"

// DefaultTenant was observed immediately after this application's aauth call.
const DefaultTenant = "tenants/t-a8f1d737-lp1"

// Title starts PlateUp!'s Auth/Friends/Presence/GameSession/Gamesync service set
// together with its nn.npln.leaderboard.v1.LeaderboardService (weekly speedrun
// rankings) and read-only /api/v1/leaderboards.json health-listener endpoint.
// Ports are reserved in the port plan (https://docs.openpak.org/contributors/ports/).
var Title = buildTitle()

func buildTitle() host.Title {
	base := stardewset.Title("plateup", TitleID, ":21128", ":21129", ":24560", DefaultTenant)
	origNew := base.NewServer
	base.NewServer = func(creds credentials.TransportCredentials, lis net.Listener) (*grpc.Server, error) {
		srv, err := origNew(creds, lis)
		if err != nil {
			return nil, err
		}
		lbpb.RegisterWireService(srv, Leaderboards)
		return srv, nil
	}
	origRoutes := base.Routes
	base.Routes = func(mux *http.ServeMux) {
		if origRoutes != nil {
			origRoutes(mux)
		}
		mux.HandleFunc("GET /api/v1/leaderboards.json", serveLeaderboards)
	}
	return base
}
