# Dinkum (`0100A5A020D5E000`)

Dinkum Switch (`v1.0.7.13`, content version `393216`, NintendoSDK `21.4.5`, NPLN `1.43.3`) runs on the shared `openpak/npln` host (`NPLN_TITLE=dinkum`).

## Network architecture

- **Tenant:** `tenants/t-35b7d576-lp1` (`t-35b7d576-lp1.lp1.t.npln.srv.nintendo.net`)
- **Ports:** gRPC `:21122`, health `:21123`, session/gamesync `:22230` (see workspace `docs/contributors/ports.md`)
- **Game transport:** Unity 6 + Mirror over `NPLNQuicTransport` (`nn.npln.p2p.QuicConnectionP2pPlugin`) using NPLN `Gamesync` and `AllocateIceServerSet` (STUN/TURN). No Pia middleware is used.
- **No third-party game servers:** No NPLN Leaderboard, GlobalCounter, UGCStore, Hydro, Messaging, or BCAT RPCs are called by the title.

## Online flows

1. **Hosting (`NPLNQuic.Server.RunSampleCode`):**
   - Matchmaking configs: `publicMatchmaking` (friends-discoverable, max 4), `privateMatchmaking` (invite/code-only, max 4), and `privateMatchmakingMax2Test` (private, max 2).
   - User attribute: `role="host"`. Session properties: `playerName` and `islandName`.
   - Mints a 6-character uppercase short alias (`CreateGameSessionShortAlias`), which is cleared when the host closes, disconnects, or re-hosts.
2. **Room Code Island Visits (`NSWLobby.JoinByRoomCode`):**
   - Resolves the 6-character code via `GetGameSessionShortAlias`, joins with `JoinGameSession`, and connects over NPLN QUIC P2P.
3. **Friend List Discovery (`NSWManager.SetPresenceHosting` / `NSWLobby.LoadFriend`):**
   - When hosting for friends, Dinkum publishes NPLN presence attributes `{"status": "host", "sessionId": "<shortAlias>"}` on `PresenceService/KeepAlive` (reset to `{"status": "idle", "sessionId": ""}` on exit).
   - Friends searching for open islands subscribe via `NsaFriendsPresenceClient`, resolve each hosting friend's `sessionId` via `GetGameSessionShortAlias`, and fetch room metadata (`playerName`, `islandName`, current/max players) via `BatchGetGameSessions`.
   - `PresenceService/SubscribePresences` pushes state transitions immediately rather than waiting for a poll cycle.
4. **Friend Invites (`NSWManager.InviteFriend` / `NSWManager.Update`):**
   - Sends the host's UTF-8 room code via `nn::friends::StartFriendInvitation` (`nx-baas` `/v2/invitation_groups` + `nx-penne`).
   - Receivers pop the room code via `TryPopFriendInvitationNotificationInfo` and join via `NSWLobby.JoinFromInvite` -> `JoinByRoomCode`.

## OpenPak Rewards

In addition to `game_sessions.dinkum` (emitted by `stardewset` after `REWARDS_SESSION_MIN` with 2+ players), `titles/dinkum/rewards.go` emits:

| Metric | Meaning | Distinct key |
| --- | --- | --- |
| `dinkum_islands_hosted` | Online island sessions hosted (2+ players for `REWARDS_SESSION_MIN`) | Game session ID |
| `dinkum_full_island_party` | Full 4-player online island sessions held for `REWARDS_SESSION_MIN` | Game session ID |
| `dinkum_islands_visited` | Distinct other players' islands visited online for `REWARDS_SESSION_MIN` | Host Switch BAAS user ID |
