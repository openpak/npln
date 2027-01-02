// Package jamboree is Super Mario Party Jamboree (0100965017338000) on the shared NPLN host.
//
// Tenant t-adf89f68-lp1 from Kinnay's NintendoClients wiki, "NPLN Servers" (PRD Wave 3). Deployed
// 2026-09-18 on Stardew's service set with everything Dinkum taught (switch-nex/npln notes):
//   - UGC enabled because v2.4.0 reads and commits a profile document immediately after IssueToken.
//   - ConfigProperties enabled so sessions carry _BaseConfigName / _AliasSuffix and Gamesync mcn
//     serves Jamboree's own config name.
//   - Matchmaker enabled for Worldwide / Koopathlon / Bowser Kaboom Squad / Minigame Bay random
//     matchmaking (BqP{1,2,4,8,20}MatchmakingConfigs and BqP4NoEasePaticipantConfigs).
//   - LeaderboardService (UpdateHolder / RegisterScore / BrowseLeaderboard) registered for
//     bq::RankingFiber online rankings and mode entry.
package jamboree

import (
	"net"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	host "github.com/openpak/npln"
	"github.com/openpak/npln/titles/plateup/lbpb"
	"github.com/openpak/npln/titles/stardew-valley/npln"
	"github.com/openpak/npln/titles/stardewset"
)

// TitleID is the Switch application id.
const TitleID = "0100965017338000"

// DefaultTenant is Jamboree's NPLN tenant.
const DefaultTenant = "tenants/t-adf89f68-lp1"

// Title is this game's entry in the shared NPLN host: tenant port 21100, session 22250
// (ports.md).
var Title = buildTitle()

func buildTitle() host.Title {
	base := stardewset.Title("super-mario-party-jamboree", TitleID, ":21100", ":21101", ":22250", DefaultTenant, npln.Options{
		ConfigProperties: true,
		Matchmaker:       true,
		UGC:              true,
		UploadRelay:      "jamboree",
	})
	origNew := base.NewServer
	base.NewServer = func(creds credentials.TransportCredentials, lis net.Listener) (*grpc.Server, error) {
		srv, err := origNew(creds, lis)
		if err != nil {
			return nil, err
		}
		lbpb.RegisterWireService(srv, Leaderboards)
		return srv, nil
	}
	return base
}
