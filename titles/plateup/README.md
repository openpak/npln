# PlateUp!

Switch application `01003F901A83E000`, selected with `NPLN_TITLE=plateup` in
the shared `nplnd` binary. Tenant TLS **21128**, HTTP `/health` **21129**,
direct session/Gamesync TCP **24560**. Runs under captured
tenant **`t-a8f1d737-lp1`**.

Switch updates **1.5.2** (content version `1572864`) and **1.6.0-A44A**
(content version `1703936`, NintendoSDK `16.2.9`) use **NPLN matchmaking /
Gamesync plus QUIC peer connections** for online co-op, and **NPLN
`LeaderboardService`** (`UpdateHolder`, `RegisterScore`, `BrowseLeaderboard`)
for weekly speedrun leaderboards. Photon is another platform's transport in
these builds and is disabled on Switch (platform type 6). See
[online flow](docs/online-flow.md).

## Supported services

- `nn.npln.auth.v1.Auth` — prearranged user token issuance/refresh via `nx-baas`, with latest-version gating (`appversion.go`).
- `nn.npln.friends.v1.Friends` & `PresenceService` — friends list and online presence.
- `nn.npln.matchmaking.v1.GameSessionService` — latency probes, `CreateGameSessionCreationTicket` / `TrackGameSessionCreationTicket`, `QueryGameSessions`, `JoinGameSession`, and `AllocateIceServerSet` (STUN/TURN for QUIC P2P).
- `nn.npln.gamesync.v1.Gamesync` — direct session endpoint on TCP `24560` (`docs/__gs/{f,m,r,n,ck}`, `WriteDocuments`, `GetDocument`, `KeepUserSession`).
- `nn.npln.leaderboard.v1.LeaderboardService` — weekly speedrun leaderboards (`UpdateHolder`, `RegisterScore`, `BrowseLeaderboard` for `users`, `around`, and `range` conditions). Scores are stored in milliseconds and ranked ascending (fastest time is rank 1), persisted to Postgres `npln.blobs` (`kind = "plateup_leaderboards"`, `key = "all"`) or `$NPLN_STATE_DIR/plateup_leaderboards.json`.
- **OpenPak Rewards**:
  - `game_sessions.plateup` — emitted after 3+ minutes in an online session with 2+ players.
  - `leaderboard_new_best.plateup` — emitted when a player posts a first weekly speedrun time or beats their previous personal best on a leaderboard chart.
- **Health listener HTTP API** (`:21129`, container network only):
  - `GET /health`
  - `GET /api/v1/leaderboards.json` (zero-PII public leaderboard summary, optional `?limit=N`, max 300)
  - `DELETE /internal/accounts/{account_id}/data` (account erasure removes both holder data and all leaderboard scores)

## Run

From `platforms/switch/games/npln`, with operator-supplied values:

```sh
export NPLN_TITLE=plateup
export NPLN_TENANT=tenants/t-a8f1d737-lp1 # optional override of captured default
export CERT_FILE=/path/to/plateup.pem KEY_FILE=/path/to/plateup.key
export NPLN_JWT_KEY=/path/to/state/plateup_jwt_es256.key
export NX_INTERNAL_URL=http://openpak-nx-baas:20070
# Supply NX_INTERNAL_KEY, NPLN_TURN_SECRET, NPLN_DATABASE_URL, and
# REWARDS_EVENTS_URL / REWARDS_EVENTS_KEY in a private environment.
export NPLN_STUN_HOST="$PUBLIC_HOST" NPLN_TURN_HOST="$PUBLIC_HOST"
export NPLN_RELAY_HOST="$PUBLIC_HOST" NPLN_RELAY_PORT=24560
go run ./cmd/nplnd
```

`PUBLIC_HOST` must be reachable by both devices. Use a separate signing-key
file/volume for this title. The TURN secret must match the existing coturn
service. `NPLN_LISTEN`, `HEALTH_LISTEN` and `NPLN_SESSION_LISTEN` override
the default listener addresses.
