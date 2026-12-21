// Package dinkum is Dinkum (0100A5A020D5E000) on the shared NPLN host.
//
// Audited against Switch v1.0.7.13 (0100A5A020D5E800, content version 393216, NintendoSDK
// 21.4.5, NPLN 1.43.3, Unity 6 + Mirror over NPLNQuicTransport / QuicConnectionP2pPlugin, no
// Pia). Tenant is t-35b7d576-lp1.lp1.t.npln.srv.nintendo.net.
//
// Online architecture (binary-verified from Assembly-CSharp + Mirror + npln.dinkum):
//   - Hosting (NPLNQuic.Server.RunSampleCode): creates an NPLN game session under
//     publicMatchmaking (friends-visible, max 4), privateMatchmaking (invite/code-only, max 4),
//     or privateMatchmakingMax2Test (max 2), with user attribute role="host" and session
//     properties playerName and islandName, then mints a 6-letter GameSessionShortAlias.
//   - Room Code visits (NSWLobby.JoinByRoomCode -> NPLNQuic.Client.TryJoinWithGameSession):
//     resolves the short alias via GetGameSessionShortAlias, calls JoinGameSession, and dials
//     Gamesync + AllocateIceServerSet for QUIC P2P.
//   - Friend List discovery (NSWManager.SetPresenceHosting / SetPresenceIdle + NSWLobby.LoadFriend):
//     hosts publish NPLN presence attributes {status="host", sessionId=<shortAlias>} (or
//     {status="idle", sessionId=""} on return to menu); searchers watch NsaFriendsPresenceClient,
//     resolve each hosting friend's short alias via GetGameSessionShortAlias, fetch room details
//     via BatchGetGameSessions (playerName, islandName, participant counts), and join by session ID.
//   - Friend Invites (NSWManager.InviteFriend + NSWManager.Update / NSWLobby.JoinFromInvite):
//     sends the UTF-8 room code through nn::friends::StartFriendInvitation (nx-baas /v2/invitation_groups)
//     and receives it via TryPopFriendInvitationNotificationInfo -> JoinByRoomCode.
//   - No NPLN Leaderboard, GlobalCounter, UGCStore, Hydro, Messaging, or BCAT services are called.
package dinkum

import (
	"github.com/openpak/npln/titles/stardew-valley/npln"
	"github.com/openpak/npln/titles/stardewset"
)

// TitleID is the Switch application id.
const TitleID = "0100A5A020D5E000"

// DefaultTenant is Dinkum's NPLN tenant (t-35b7d576-lp1.lp1.t.npln.srv.nintendo.net).
const DefaultTenant = "tenants/t-35b7d576-lp1"

// Title is this game's entry in the shared NPLN host: tenant port 21122, health 21123,
// session 22230 (ports.md). Emits per-title Rewards metrics (islands hosted, full 4-player
// island parties, and distinct players' islands visited) alongside game_sessions.dinkum.
var Title = stardewset.Title("dinkum", TitleID, ":21122", ":21123", ":22230", DefaultTenant, npln.Options{
	DefaultMaxParticipants: 4,
	OnSessionTick:          newRewardsTracker().tick,
})
