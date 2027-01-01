# splatoon-3

NPLN game server for **Splatoon 3** (`0100C2500FC20000`) on Nintendo Switch. NPLN, not NEX — same
transport family as [`stardew-valley`](../stardew-valley), a much larger service surface, and far
less of it observed.

It starts, terminates TLS on the Splatoon 3 NPLN tenant port, and implements all 83 RPCs invoked by
Splatoon 3 v12.0.1 across `nn.npln.auth.v1.Auth`, `nn.npln.auth.v1.UserService`,
`nn.npln.friends.v1.Friends`, `nn.npln.friends.v1.PresenceService` (with immediate friend-state push),
`nn.npln.toyohr.v1.Schedule` (Normal VS, `SelectVsParams` with `XMatchmakeV12: true`, Co-op Big Run & Eggstra Work, Challenges `LeagueSchedule`, Seasons),
`nn.npln.toyohr.v1.FestService` (including `SelectFestBreakingNews`),
`nn.npln.toyohr.v1.GameRecord` (Anarchy/X-Power/Co-op `InitializeAttributes` including v12 X Battle solo/pair counters, `CreateBankaraChallenge`,
`CreateFestPowerMeasurement`, `PrepareBankaraPowerMeasurement`, `PrepareLeaguePowerMeasurement`,
`PrepareWeaponPowerMeasurement`, `ResetUdemae`, `PrepareTag`/`InitializeTag`/`GetTag`/`SelectTags`),
`nn.npln.toyohr.v1.Replay` (`RegisterDocument`, `ResolveReplayCode`, `FulfillReservations`),
`nn.npln.toyohr.v1.CoopScenario`, `nn.npln.toyohr.v1.Locker` & `Canola` (persistent plaza index and
deduplicated `IkasuDocument` "Fresh!" votes), `nn.npln.toyohr.v1.CloudSave`, `UserScreening`,
`LobbyMessaging`, `nn.npln.ugcstore.v1.Ugcstore` (`RunQuery`, `IssueAttachmentUri`, `BulkIssueAttachmentUri`,
short aliases, `ReadMask`) & `Screening`, `nn.npln.leaderboard.v1.LeaderboardService`, and
`nn.npln.globalcounter.v1.GlobalCounterService`. Matchmaking (full-match queueing via `WaitForFullMatch`
holding tickets in `SEARCHING` until 8-player VS/Anarchy/X/Fest/Challenge, 4-player Co-op, or
2-player Tableturf lobbies or `Backfill` seats fill, with optional 1–3 player Salmon Run partial-fill
fallback after `NPLN_COOP_PARTIAL_WAIT` (default `45s`), timing out cleanly with `TIMED_OUT` after
180 s (or 10 s ahead of a shorter incoming `grpc-timeout` deadline) when unfulfilled; plus
10-player Private, `IssueUserDelegationToken` &
`IssueMatchmakingIdToken`, multi-user party tickets including X Battle Duo, `match_hash`/`x_rank_region`/`fest_id`/`tournament_id`
pool separation, and title-version isolation), game sessions, gamesync, and `Referee` verdict dispatch
(standard 4v4, Tricolor 2/4/2, and Co-op team1, waiting for active match players' `@@RefereeReport`
quorum with a 3 s grace timer and late-reporter re-delivery) are handled by the shared NPLN layer.

What the title actually requires is now documented rather than guessed:
[`docs/design.md`](docs/design.md) is the plan, [`docs/provenance.md`](docs/provenance.md) is the
fact ledger with a source for every claim, [`docs/splatfest.md`](docs/splatfest.md) documents Splatfests,
[`docs/events.md`](docs/events.md) documents Big Run, Eggstra Work, Challenges, `CoopScenario`, and Challenge tags, and [`docs/evidence-needed.md`](docs/evidence-needed.md)
is what still has to be found out by running something. Two things outside this repository block
the title: the pre-gRPC REST bootstrap is `nx-baas`'s and is currently wrong for Splatoon 3 in four
identified ways, and the stage rotation has to be generated or captured because it cannot be
ported. Both are in design.md.

## Run

```sh
go build ./cmd/npln
go run ./cmd/genrotation -o rotation.json   # optional: a hand-made rotation
```

The rotation is **data, not code**: generated, never captured, and read at start-up. The server
writes its own when the file is missing and renews it (30 days ahead) whenever it is within 7 days
of running out, checked hourly, so it never expires. A present, current file that would abort the
console is a refusal to start, with the offending entry named. Point `NPLN_ROTATION` at
your own file if you hold a real one.

| Env | Meaning |
| --- | --- |
| `NPLN_LISTEN` | gRPC/TLS listener, default `:21012` ([ports.md](https://docs.openpak.org/contributors/ports/)) |
| `HEALTH_LISTEN` | plain-HTTP `/health`, default `:21013`; empty disables it |
| `CERT_FILE` / `KEY_FILE` | TLS cert covering `t-dce9377b-lp1.lp1.t.npln.srv.nintendo.net` |
| `NX_INTERNAL_URL` | nx-baas game/internal API, default `http://127.0.0.1:20070` |
| `NX_INTERNAL_KEY` | nx-baas's `NX_INTERNAL_KEY`, sent as `X-Internal-Key` |
| `NPLN_JWT_KEY` | persisted ES256 key for the access tokens (a restart otherwise invalidates every live session) |
| `NPLN_FRIENDS_CHUNK_BYTES` | byte budget for one friend-list stream message, default 4096. The whole graph in one message is a measured crash |
| `REWARDS_EVENTS_URL` / `REWARDS_EVENTS_KEY[_FILE]` | rewards events API; with both set, online sessions (3 minutes together in a room, `REWARDS_SESSION_MIN`) count as `turf_sessions.s3`, and (unless overridden by `REWARDS_URL`) owned `splatoon-3` Rewards gear auto-queues for Murch / Spyke delivery |
| `REWARDS_URL` / `REWARDS_KEY[_FILE]` | optional override for the OpenPak Rewards API base URL and internal key used by automatic GesoTown Rewards gear delivery queuing (defaults to `REWARDS_EVENTS_URL` / `REWARDS_EVENTS_KEY[_FILE]`; set `REWARDS_URL` when `REWARDS_EVENTS_URL` points to `emitd`) |
| `NPLN_ROTATION` | rotation file, default `rotation.json` |
| `NPLN_EVENTS_FILE` | Big Run / Eggstra Work / Challenge fallback JSON file when Postgres is unset (default `events.json` next to `NPLN_ROTATION`) |
| `NPLN_EVENT_TALLIES` | live event verdict/participant tally fallback JSON file when Postgres is unset (default `eventtallies.json` next to `NPLN_EVENTS_FILE`) |
| `NPLN_FEST_ADMIN_KEY` | shared secret (`X-Internal-Key`) enabling `/internal/v1/fests/*` and `/internal/v1/events/*` management routes on `HEALTH_LISTEN` |
| `NPLN_S3_UNLOCK_PRIVATE` | default `true` (`0`/`false`/`off` disables): sets `LobbyVersus.IsWatchedAfterFirstBattle = true` on `CloudSave` create/read/write so Level 1 accounts can enter Private Battles without completing an 8-player public Turf War match first |
| `NPLN_S3_STARTER_LEVEL` | starter minimum player level (`1`–`10`, default `4` — unlocks Salmon Run, shops, Catalog, Lockers, and Murch; set `1`/`0`/`off` to disable): when `> 1`, raises 0-indexed `PlayerRank` to `level - 1`, resets `PlayerRankExp` to `0`, adds the matching `WeaponLicense` delta, and sets `LobbyVersus.IsWatchedUnlockBankaraMatch = true` when `>= 10` (never downgrades higher-level saves) |
| `NPLN_S3_PRIVATE_XP` | default `true` (`0`/`false`/`no`/`off` disables): controls whether server-side `CloudSave` accepts reward progression (`PlayerRank`, `PlayerRankExp`, `WeaponLicense`, `Money`, `HaveWeaponMap`, `HaveGear*Map`, `Season`) on `VersusReward` writes with `MatchMode = 5` (Private Battle), acting as an instant server-side kill switch for the client-side Private Battle XP patch |
| `NPLN_COOP_PARTIAL_WAIT` | default `45s` (`0`/`false`/`no`/`off` disables): how long public Salmon Run (`coop_*`, excluding private rooms) waits for 4 players under `WaitForFullMatch` before launching a version-isolated 1–3 player shift. Public VS modes always require 8 players |

Auth flow: the game sends its BAAS id_token; the `openpak` claim inside it was signed by nx-baas. This
server POSTs that claim to `/internal/switch/identity`, gets back `{pid, baas_user_id, nickname,
friends[]}`, and only then issues its own NPLN tokens. An identity nx-baas cannot prove gets
`PERMISSION_DENIED`, never a token.

`proto/` holds the auth subset of the NPLN schema and the bindings generated from it
(`proto/generate.sh`, see [`proto/NOTICE.md`](../../proto/NOTICE.md)). The schema and the identity/token
code are not title-specific and are duplicated from `stardew-valley`; design.md proposes lifting
them into one `platforms/switch/games/npln-common` module before a third NPLN title starts.

## Test

```sh
go build ./... && go vet ./... && go test ./...
```

## Clean room

Read [clean-room policy](https://docs.openpak.org/contributors/clean-room/) before writing a line. The
earlier implementation for `splatoon-3` is a source-available licence and was read **for facts only** —
ports, hostnames, endpoint paths, wire field names, error codes, flows, and what actually runs. No
code, comments, docs, structure, type or function names were copied or translated. Every fact taken
is recorded with its source in [`docs/provenance.md`](docs/provenance.md), which is what makes
"rewritten from the facts" checkable rather than a claim. Anything still unmeasured is written as
unknown, not filled in by guessing.

AGPL-3.0-only, English only, Go 1.25, no secrets in the repository.

This project is not affiliated with or endorsed by Nintendo, Splatoon 3's publisher, or any
original service provider. It contains no proprietary game code, assets, SDK material, binaries,
certificates, keys, firmware, extracted files, credentials, or raw packet captures.

## Drawing posts, lockers, and replays

The share applet sends a screenshot to OpenVerse. The game then calls
`Ugcstore/IssueUploadUri` for a separate attachment. Run `nx-share` v0.1.6 or later
with access to this title's internal HTTP listener (`HEALTH_LISTEN`) so both
attachment uploads (`/_openpak/s3/<token>`) and downloads (`/_openpak/s3/dl/<token>`
minted by `IssueAttachmentUri` / `BulkIssueAttachmentUri`) work end to end. Keep that
listener private. The console uses the existing retail share hostname for both.

The title accepts non-resumable uploads up to 256 KiB (and locker documents up to
512 KiB, capped at 64 live `lockerPosts` documents per player). URLs expire after five
minutes. A successful document commit consumes the URL and saves the attachment
with the player's UGC data. Pending uploads are lost on restart. Attachment
storage is limited to 2 MiB per player and 64 MiB per store. Plaza collections
(`picturePosts`, `deckPosts`, `lockerPosts`, `photoPosts`) use a UUID in place of a
user path; the first successful write binds the document to its creator. Only that
account may upload/set an attachment or modify the document. Commits to `lockerPosts/<uuid>`
stamp `UID`, `__report_npln_user_id`, and `CreateTime` server-side and stay unpublished until
`Locker/RegisterDocument` publishes them and refreshes `update_time`. `Ugcstore` and `Locker`
always normalize `tenants/current/...` to the concrete tenant (`tenants/t-dce9377b-lp1/...`) in
responses. `Locker/SelectDocuments` implements the 32-slot positional `Normal3` layout (slot `0`
caller's newest published locker, `1..4` `params["UIDs"]`, `5..15` `params["UIDsInOrder"]`,
`16..31` remaining newest published lockers, empty `Document{}` for unfilled slots, deduplicated
per owner `UID`), legacy `UIDsInOrder`, and default (up to 31 newest other players' lockers),
while `Canola` and `photoPosts` index registered documents persistently, prioritize friends,
and exclude blocked users; `IkasuDocument` mirrors deduplicated ("Fresh!") counts onto the
live UGC document.
`Replay` mints deterministic 16-character `R...` replay codes and serves
`ResolveReplayCode` and `FulfillReservations`. Erasing an account removes its posts,
ownership records, attachments, replay codes, votes, leaderboard scores, and global
counter holder records.

`UnsetAttachment` succeeds idempotently when no attachment is present on an
authorized document (so Freshest Fits `users/<uid>/myCoordinates/*` registration
and Side Order `stats`/`results` commits that clear optional attachments with
`force=false` commit cleanly without creating phantom documents). Ownership and
tenant checks still apply, and rejected `CommitDocuments` operations log the
operation index, kind, user-redacted path, and rejection reason without payload
values or user IDs alongside the structured `[ANOMALY] code=splat3_ugc_commit_rejected sev=warn audience=dev`
marker for main log aggregation.
