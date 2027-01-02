# Changelog — npln

> **Current Switch client: Harbor**, at
> `~/REPOS/Openpak/emulators/harbor`. Harbor is an independent
> OpenPak project based on Eden. Citron, Ryujinx (desktop and Android), and
> the former OpenPak Eden checkouts have been removed. References to those
> forks below record historical evidence only: do not run their commands,
> reinstall them, or select them for current work. Use Harbor's README and
> current handoff for builds and testing; old results do not establish Harbor parity.

Generated from git history on 2026-09-15. `git log` stays the source
of truth; this file is the readable summary.

## Unreleased

- **Super Mario Party Jamboree friend lobbies, room-code joins, public matchmaking, and rankings (`titles/super-mario-party-jamboree/`, `titles/stardew-valley/npln/`, `openpak/prds#568`):**
  - Match empty `StringValue("")` query filters against absent session properties in `QueryGameSessions` (`propsMismatch`), fixing 0-match results for both Friend lobbies (`SearchSessionFiber`) and Room-code joins (`SearchIdSessionFiber`) where `BqGameSessionSearchConfigs` sends `searchWord=""` while newly created sessions omit `searchWord` (non-empty `searchWord` rooms remain protected).
  - Honor Jamboree's binary-verified matchmaking capacities (`BqP1MatchmakingConfigs` = 1, `BqP2MatchmakingConfigs` = 2, `BqP4MatchmakingConfigs` / `BqP4NoEasePaticipantConfigs` = 4, `BqP8MatchmakingConfigs` = 8, `BqP20MatchmakingConfigs` = 20) in `capacityFromConfig`.
  - Enable `Matchmaker: true` on `super-mario-party-jamboree` and scope shared Matchmaker `poolKey` by `gameMode` (without splitting on `udemae` rank), unblocking Worldwide / Koopathlon / Bowser Kaboom Squad / Minigame Bay online matchmaking.
  - Register `nn.npln.leaderboard.v1.LeaderboardService` (`UpdateHolder`, `RegisterScore`, `BrowseLeaderboard`) on `super-mario-party-jamboree` with Postgres `npln.blobs` persistence (`jamboree_leaderboards`), atomic file fallback, and account erasure.

- **Splatoon 3 Salmon Run (`coop_*`) low-population partial-fill fallback (`titles/stardew-valley/npln/`, `titles/splatoon-3/`, `openpak/prds#890`):**
  - Added `Options.CoopPartialWait` to the shared NPLN `Matchmaker` (wired on `splatoon-3` via `NPLN_COOP_PARTIAL_WAIT`, default `45s`; `0`/`false`/`no`/`off` disables). When a public Salmon Run queue (`coop_regular_config`, `coop_bigrun_config`, `coop_team_contest_config`) has 1–3 players waiting for `CoopPartialWait` without filling all 4 seats, the matchmaker launches a version-isolated partial shift instead of timing out at `180 s`. Full 4-player shifts still launch immediately, and public Versus configs (`regular_match_config`, `bankara_*`, `x_match_*`, `fest_*`, `league_*`) continue to wait for all 8 players.

- **Splatoon 3 Matchmaker queue timeout (`2321-4992` fix)** (`titles/stardew-valley/npln/`, `titles/splatoon-3/README.md`): lowered `matchQueueTimeout` from `400 s` to `180 s` and capped `TrackMatchmakingTicket` wait time `10 s` ahead of any shorter incoming `grpc-timeout` deadline. Splatoon 3's client cancels `TrackMatchmakingTicket` with HTTP/2 `RST_STREAM` after ~210 s, automatically retries once, and raises communication error `2321-4992` after ~420 s when no terminal `TIMED_OUT` arrives; emitting `TIMED_OUT` at 180 s ends unfulfilled queues cleanly before the client deadline.

- **Splatoon 3 full-match matchmaking queue, Private Battle Referee quorum, and locker UGC fixes** (`titles/stardew-valley/npln/`, `titles/splatoon-3/npln/`):
  - Added `Options.WaitForFullMatch` (enabled on `splatoon-3`) to the shared `Matchmaker` so tickets stay in `SEARCHING` until a full lobby (8 for Versus/Anarchy/X/Splatfest/Challenge, 4 for Salmon Run Co-op, 2 for Tableturf) or a `Backfill` session's open seats fill atomically, or transition to `TIMED_OUT` after the ~400 s search window (or `CANCELLED` on `CancelMatchmakingTicket` / stream disconnect). Fixes solo VS and Salmon Run queues prematurely entering a 1-player Gamesync session and getting kicked after ~73 s with *"One or more players left"* instead of waiting for players and timing out cleanly.
  - Updated Gamesync Referee post-match `@@RefereeReport` handling to wait for all active match players' reports (excluding spectators and finalizing immediately if an unreported player disconnects, bounded by a 3 s grace timer) before pushing `@@RefereeResult status=1`, and to force re-deliver `status=1` to any late straggler reporter without overwriting the verdict or double-firing `OnRefereeVerdict`. Fixes members intermittently getting kicked at the end of Private Battles with *"A communication error has occurred"* when their `@@RefereeReport` trailed the first reporter by >~200 ms.
  - Authorized creator-owned UUID-keyed plaza/locker documents (`lockerPosts`, `photoPosts`, `picturePosts`, `deckPosts`) in `Ugcstore/CommitDocuments` `WriteOperation_SetAttachment` (passing `authorize` to `attachmentPath`), and implemented the Splatoon 3 Lockers protocol end-to-end: server-side `UID`/`__report_npln_user_id`/`CreateTime` stamping, 512 KiB locker doc size limit and 64-doc per-user quota (with oldest superseded locker pruning on publish), `update_time` refresh in `Locker/RegisterDocument`, concrete tenant normalization (`tenants/t-dce9377b-lp1/...` instead of `tenants/current/...`) in `Ugcstore`/`Locker` responses, and `Locker/SelectDocuments` 32-slot positional `Normal3` layout (slot `0` self, `1..4` `params["UIDs"]`, `5..15` `params["UIDsInOrder"]`, `16..31` remaining newest, empty `Document{}` for unfilled slots, deduplicated per owner `UID`), legacy `UIDsInOrder`, and 31-slot default mode.

- **Splatoon 3 idempotent `UnsetAttachment` in `Ugcstore/CommitDocuments`** (`titles/splatoon-3/`, openpak/prds#749): make `WriteOperation_UnsetAttachment` succeed idempotently when no attachment is present on an authorized document (matching the shared NPLN UGC store), fixing `2321-1536` (`codes.NotFound`) when registering Freshest Fits outfits (`users/<uid>/myCoordinates/*`) and committing Side Order `users/<uid>/sideOrder/results` with `force=false`.

- **Ugcstore `ReadMask` / `UpdateMask` Document-level path fix** (`titles/splatoon-3/`, `titles/stardew-valley/`, openpak/prds#669): handle `google.protobuf.FieldMask` Document-level paths (`"fields"`, `"*"`, `"fields.*"`, `""`, and `"fields.<path>"` prefix) in `applyReadMask` / `masked` and `UpdateMask` instead of treating `"fields"` as a key inside `Document.fields`, fixing empty `fields={}` responses on Splatoon 3 `Ugcstore/GetDocument` calls (including `users/<uid>/orders/order` GesoTown Murch/Spyke pickups and `GameRecord` attribute reads).

- **Dinkum v1.0.7.13 100% completion, instant friend presence, short-alias cleanup, and Rewards** (`titles/dinkum/`, `titles/stardew-valley/npln/`, openpak/prds#673):
  - Audited Dinkum Switch v1.0.7.13 (`0100A5A020D5E000`, NPLN 1.43.3 + `QuicConnectionP2pPlugin` on `t-35b7d576-lp1`), confirming all online flows (Hosting, Room Code visits, Friend List discovery via `NsaFriendsPresenceClient` + `GetGameSessionShortAlias` + `BatchGetGameSessions`, and Friend Invites via `nn::friends`).
  - Added immediate presence change broadcasting to shared `PresenceService/SubscribePresences` (eliminating up to 5 s polling lag when a friend starts or stops hosting) and preserved targeted `req.Presences` filtering across change pushes.
  - Evicted stale `GameSessionShortAlias` entries whenever a session closes, cancels, or re-hosts, and rejected dead sessions in `GetGameSessionShortAlias` with `NotFound`.
  - Handled Dinkum's `privateMatchmaking` (non-public, max 4) and `privateMatchmakingMax2Test` (non-public, max 2) matchmaking configs.
  - Added Dinkum Rewards session tracking (`dinkum_islands_hosted`, `dinkum_full_island_party`, and `dinkum_islands_visited` keyed by host Switch BAAS ID) via `OnSessionTick` alongside `game_sessions.dinkum`.

- **Splatoon 3 GesoTown SSO `switch_pid` resolution** (`titles/splatoon-3/`, openpak/prds#669): resolve `/internal/v1/s3/gesotown/{pid}` via `userDir.byBaas` and `nx-baas` `POST /internal/switch/identity {"baas_user_id":"<16-hex>"}` when `{pid}` is the decimal 16-hex `baas_user_id` emitted by OpenPak SSO / OpenSplat (instead of only `nx-baas`'s minted `18xxxxxxxx` PID), fixing disabled Murch/Spyke order buttons on `/splatoon3`.

- **Splatoon 3 automatic Rewards gear delivery queue** (`titles/splatoon-3/`, openpak/prds#653):
  - Auto-sync owned `splatoon-3` items from OpenPak Rewards (`GET /internal/v1/adapter/inventory` via `REWARDS_URL` / `REWARDS_EVENTS_URL` with ETag caching and lazy catalog label lookup) into a persisted per-player delivery queue (`npln.blobs` kind `gesotown_queue`, atomic `gesotown_queue.json` fallback, cleared on account erasure) whenever the console reads `users/<uid>/orders/order` or OpenSplat checks order status.
  - Automatically materialize the front of the queue into `users/<uid>/orders/order` when empty, and immediately promote the next queued item whenever Murch/Spyke deletes the active order in `CommitDocuments` (or when cancelled via `DELETE /internal/v1/s3/gesotown/{pid}`).
  - Updated `PUT /internal/v1/s3/gesotown/{pid}` to queue behind an active order instead of overwriting it, and added `?index=<n>` and `?scope=queue|all` queue management options on `DELETE /internal/v1/s3/gesotown/{pid}`.

- **Splatoon 3 Private Battle unlock, Level 4 starter boost & Private Battle XP kill switch** (`titles/splatoon-3/`, openpak/prds#624):
  - Automatically set `LobbyVersus.IsWatchedAfterFirstBattle = true` on `CreateSaveRecord`, `GetSaveRecord`, and `WriteSaveRecord` (controlled by `NPLN_S3_UNLOCK_PRIVATE`, default `true`) so Level 1 accounts can enter Private Battles and join friends without first needing an 8-player public Turf War match.
  - Raised default `NPLN_S3_STARTER_LEVEL` to `4` (configurable `1`–`10`, set `1`/`0`/`off` to disable) to bump 0-indexed `PlayerRank` to `3` (Level 4), reset per-level `PlayerRankExp`, and add the matching `WeaponLicense` delta (+3 licenses) — unlocking Salmon Run, shops, Catalog, Lockers, and Murch/Spyke right away without downgrading existing saves (and unlocking Anarchy Battles at `10`).
  - Added server-side `NPLN_S3_PRIVATE_XP` kill switch (default `true`; `0`/`false`/`no`/`off` disables) that strips Private Battle (`MatchMode = 5`) reward keys on `VersusReward` `WriteSaveRecord` calls so Private Battle XP can be switched off immediately server-side even before clients remove the ExeFS patch.

- Register Minecraft Bedrock (`0100D71004694000`, `NPLN_TITLE=minecraft-bedrock`, tenant `tenants/t-b4c1082f-lp1`, ports `21132`/`21133`/`24580`, `ConfigProperties: true`, `DefaultMaxParticipants: 8`, `RewardsMetric: "game_sessions.minecraft"`) observed live on Switch update `v1.26.71` (`openpak/prds#625`).

- **Human: Fall Flat v1.6.4 review, 8-player lobby fix, participation enforcement, and Rewards metrics** (`titles/human-fall-flat/`, `titles/stardew-valley/npln/`):
  - Verified Switch v1.6.4 (`1769472` / `0x001b0000`): upgraded to NPLN `1.43.3` + Pia `6.42.1` (`PiaUnityCore 2.14.0`, `nnSdk 20.5.15`, `Unity 6000.0.50f1`) on unchanged tenant `t-5cbc0f31-lp1` (`MainMatchmakingConfig` / `MainGameSessionSearchConfig`, `region=1`).
  - Added `Options.DefaultMaxParticipants` (set to `8` for `human-fall-flat`) so 8-player lobbies are no longer capped at Stardew's 4-player default in `CreateGameSessionCreationTicket`, `JoinGameSession`, `QueryGameSessions`, and Gamesync `maxu`.
  - Enforced `IsPublic` and `CanParticipate` on open `QueryGameSessions`, rejected non-member joins to closed (`CanParticipate=false`) sessions with `FailedPrecondition` (honoring `CloseSessionAsync` / Join-In-Progress OFF), honored `QueryGameSessionsRequest.page_size` (matching Pia's 25-lobby browse buffer), and extended Gamesync `mirrorProps` to handle nested `rs` maps on `docs/__stg/All`.
  - Added `Options.OnSessionTick` and Human: Fall Flat Rewards tracking (`human_fall_flat_sessions_hosted`, `human_fall_flat_party_sessions`, `human_fall_flat_full_house`, and `human_fall_flat_levels_played` decoded from `_Pia_SystemData` `AppData` JSON).
- **PlateUp! v1.6.0-A44A audit & weekly speedrun leaderboards** (`titles/plateup/`):
  - Audited Switch update `1.6.0-A44A` (`01003F901A83E800`, content version `1703936`, NintendoSDK `16.2.9`): confirmed unchanged NPLN transport (`t-a8f1d737-lp1`) and recovered the exact `nn.npln.leaderboard.v1.LeaderboardService` wire schema (`UpdateHolder`, `RegisterScore`, `BrowseLeaderboard`).
  - Implemented ascending speedrun leaderboards in `titles/plateup` (`lbpb` wire proto, `leaderboard.go`) with Postgres `npln.blobs` persistence (and atomic file fallback), account erasure, read-only `GET /api/v1/leaderboards.json`, and `leaderboard_new_best.plateup` OpenPak Rewards reporting on new personal bests.

## v0.21.0 — 2026-12-19

- **Splatoon 3 v12.0.1 compatibility and party delegation** (`titles/splatoon-3/`, `titles/stardew-valley/npln/`, openpak/prds#623):
  - Enable Splatoon 3 v12.0.0+ X Battle Duo by returning `"XMatchmakeV12": true` in `Schedule/SelectVsParams` (keeping `IsAbleToSendImageWithoutSns` unset so OpenVerse drawing sharing remains active).
  - Implement `GameSessionService/IssueUserDelegationToken` (ES256-signed 10-minute delegation tokens) and `GameSessionService/IssueMatchmakingIdToken`, accept `user_delegation_tokens` in `Matchmaker/CreateMatchmakingTicket` and `TrackMatchmakingTicket`, and mint `matchmaking_id_token` for all authorized party members listed in `include_id_token_users`.
  - Scope `Matchmaker` `poolKey` on Splatoon 3's binary-verified `UserDefinition.attributes` (`match_hash`, `x_rank_region`, `fest_id`, `tournament_id`, supporting integer and string values) alongside existing discriminators.
  - Wire Splatoon 3 `gatedIdentity` and account erasure into the shared `appversion.go` version gate and session isolation so outdated v11.3.0 (`002a0000`) and v12.0.1 (`002c0000`) clients never mix in rooms or matchmaking pools.
  - Initialize v12.0.0 X Battle Duo counters (`battle_count_{solo,pair}_x_*`, `total_count_{solo,pair}_{win,lose}_x_*`, `pair_decay_rate_history_x_*`) in `GameRecord/InitializeAttributes` and pass `deemed_result`, `fest_match_type`, `job_type`, and `job_type_string` through Referee verdicts.

## v0.20.0 — 2026-12-19

- **Splatoon 3 OpenPak Rewards integration & GesoTown Gear Order API** (`titles/splatoon-3/`, openpak/prds#616):
  - Emit OpenPak Rewards events for completed battles (`splatoon3_battles`), Salmon Run shifts (`splatoon3_coop_shifts`), 10x/100x/333x Splatfest battle wins (`splatoon3_special_fest_wins`), shared Battle Replays (`splatoon3_replays_shared`), plaza posts & lockers (`splatoon3_plaza_posts`), Fresh! votes (`splatoon3_ikasu_given`), and Murch/Spyke GesoTown pickups (`splatoon3_gesotown_pickups` on `users/<uid>/orders/order` deletion).
  - Added `NX_INTERNAL_KEY`-protected `GET/PUT/DELETE /internal/v1/s3/gesotown/{pid}` on the internal health listener writing Splatoon 3 v11.3.0-verified `users/<uid>/orders/order` UGC documents (`HeadGear`/`ClothesGear`/`ShoesGear` with `GearId`, `MainSkill`, and top-level `Price >= 1`) for OpenSplat `/splatoon3` GesoTown and Rewards Gear Shop deliveries.

## v0.19.2 — 2026-12-19

- **Splatoon 3 read-only leaderboards & global counters HTTP API** (`titles/splatoon-3/`, openpak/prds#614):
  - Added `GET /api/v1/leaderboards.json` on the internal health listener returning zero-PII top-100 summaries of recorded Splatoon 3 leaderboards (`charts`) and Big Run global Golden Egg totals (`global_counters`) for OpenSplat and Pakka.

## v0.19.1 — 2026-12-19

- **Switch user block list across NPLN Friends and Splatoon 3 plaza** (`titles/splatoon-3/npln/`, `titles/stardew-valley/npln/`, openpak/prds#614):
  - Read `blocks` from `nx-baas` `/internal/switch/identity` to populate `Friends/ListBlockingUsers` and `SubscribeFriendUsers` (`blocking_accounts`) on both Splatoon 3 and shared NPLN titles.
  - Exclude blocked players' documents from Splatoon 3 `Locker` and `Canola` `SelectDocuments` results.

## v0.19.0 — 2026-12-19

- **Splatoon 3 full v11.3.0 NPLN feature parity** (`proto/`, `titles/splatoon-3/`, `titles/stardew-valley/npln/`, openpak/prds#614):
  - **Matchmaking & Referee fixes**: set exact capacities for all Splatoon 3 matchmaking configs (8-player Regular/Anarchy/X/Splatfest/Challenge — fixing the prior 4-player default cap — 4-player Salmon Run Co-op, 10-player Private Battle, 2/4/8-player room joins, and 2-player Tableturf), added multi-user party matchmaking tickets (1–4 members sharing an active room placed atomically), scoped pools by Splatoon 3 queue discriminators (`game_mode`, `game_rule`, `fest_region`, `shift_id`, `league_part_id`), and added Tricolor Turf War (2/4/2 across `team1`/`team2`/`team3`) and Co-op (all `team1`) Referee team assignment.
  - **Battle Replays (`nn.npln.toyohr.v1.Replay`)**: persistent `RegisterDocument` (deterministic 16-char `R...` codes), `ResolveReplayCode` (hyphen-tolerant with Nintendo-shaped `notFound`), and `FulfillReservations`.
  - **Plaza Locker & Canola**: replaced empty stubs with a persistent `plazaIndex` backing `Locker` (`lockerPosts`, `photoPosts`) and `Canola` (`picturePosts`, `deckPosts`), friend-prioritized `SelectDocuments`, creator ownership across all four UUID-keyed plaza collections, and deduplicated `IkasuDocument` ("Fresh!") votes mirrored onto live UGC documents.
  - **GameRecord**: completed all 11 RPCs — Anarchy (`Area`/`Lift`/`Goal`/`Clam`) and X Power (`XPowerArea`/`XPowerLift`/`XPowerGoal`/`XPowerClam`) initialization, `CreateBankaraChallenge`, `CreateFestPowerMeasurement`, `PrepareBankaraPowerMeasurement`, `PrepareLeaguePowerMeasurement`, `PrepareWeaponPowerMeasurement`, `ResetUdemae`, and `PrepareTag`.
  - **Splatfest Breaking News (`FestService/SelectFestBreakingNews`)**: persist special battle wins (`10x`/`100x`/`333x`) from Splatfest Referee verdicts and serve them to the lobby/plaza.
  - **Leaderboards & Global Counters**: added persistent `nn.npln.leaderboard.v1.LeaderboardService` (`BrowseLeaderboard` Top/Range/Around with tied ranks, `RetrieveQuantileScores`) and `nn.npln.globalcounter.v1.GlobalCounterService` (`GetSeason` for Big Run Golden Egg totals and unique holders), fed automatically from Referee verdicts.
  - **UGC Store & Attachment Downloads**: full Firestore `StructuredQuery` evaluation in `RunQuery`, `IssueAttachmentUri` & `BulkIssueAttachmentUri` backed by `GET /_openpak/s3/dl/{token}` on the health listener (paired with `nx-share` v0.1.6+), `CreateDocumentShortAlias` / `GetDocumentShortAlias` / `BulkGetDocumentShortAliases`, and `ReadMask` filtering.
  - **Auth, Screening, Presence & CloudSave**: added `Auth/CreateUser`, `Auth/RefreshAnonymousUserToken`, `auth.v1.UserService` (`GetUser`, `QueryUserExternalIds`, `QueryUserShortIds`), `UserScreening/CreateReport` & `SelectSnapshot`, `ugcstore.v1.Screening`, immediate friend-presence push notifications in `SubscribePresences`, Postgres deletion in `CloudSave/DeleteSaveRecord`, and full account erasure across all new stores.

## v0.18.18 — 2026-12-18

- **Preserve Gamesync `docs/__gs/*` room fields across partial client writes** (`titles/stardew-valley/npln/`, openpak/prds#610):
  - Overlay stored partial updates onto server-synthesized `docs/__gs/{f,m,r,n,ck}` room documents in both `fields()` (reads/subscriptions) and `apply()`/`deliver()` (live pushes), preventing Monster Hunter Rise's post-create `{cp,ebf,ip}` write to `docs/__gs/m` from wiping `prp`, `pw`, `bfmax` and `bfmin` and crashing Room Options.
  - Deep-merge nested `prp` maps across partial writes, run host `mirrorProps` (now also mirroring string `pw`) before live delivery, and read live `IsPublic` / `CanParticipate` flags in `roomFieldsLocked` and `mutableFields`.

## v0.18.17 — 2026-12-18

- **Monster Hunter Rise lobby discovery and `CanParticipate` mirroring** (`titles/monster-hunter-rise/`, `titles/stardew-valley/npln/`, openpak/prds#595):
  - Track each session's matchmaking config name so `Lobby_MR_*` queries only return `Lobby4Max_MR` sessions (and never `NormalQuest14_MR_V2` quest sessions).
  - Add opt-in `Options.IndexedSessionProperties` (enabled on `monster-hunter-rise`) so `QueryGameSessions` matches shared keys strictly (`Gr`), skips unmapped named search parameters (`AssetAndReVersion`, `Guid00`–`Guid03`, rank bounds, target/quest/language) until the `0`–`14` slot mapping is measured, enforces `friendSearchAllowed` on user-scoped queries, and restricts open queries to `IsPublic && CanParticipate`.
  - Mirror boolean `cp` (`CanParticipate`) alongside `ip` (`IsPublic`) in Gamesync `mirrorProps` (ignoring non-boolean values).

## v0.18.16 — 2026-12-16

- **Super Mario Party Jamboree lobby config properties, short-alias normalization, and `QueryGameSessions` matching/diagnostics** (`titles/super-mario-party-jamboree/`, `titles/stardew-valley/npln/`, openpak/prds#568):
  - Enable `ConfigProperties: true` on `super-mario-party-jamboree` so created sessions stamp `_BaseConfigName` and `_AliasSuffix` and Gamesync serves Jamboree's own `mcn`.
  - Update `_AliasSuffix` on `CreateGameSessionShortAlias`, preserve server-stamped `_BaseConfigName`/`_AliasSuffix` across `SyncGameSession` updates when omitted, and return the normalized concrete-tenant alias resource name from `GetGameSessionShortAlias`.
  - Accept `NullValue` wildcards and `ArrayValue` scalar membership filters in `QueryGameSessions`, and emit zero-PII schema/reason logs (`cfg=`, `props=`, `reason=props(key=... have=... want=...)`) when active sessions are skipped.

## v0.18.15 — 2026-12-16

- **Idempotent `UnsetAttachment` and redacted `CommitDocuments` diagnostics** (`titles/stardew-valley/npln/`, openpak/prds#563):
  - Make `WriteOperation_UnsetAttachment` idempotent when the target document has no attachment (fixing Super Mario Party Jamboree's initial profile commit after login, which clears an absent attachment with `force=false`). Ownership checks and missing-document no-op behavior remain intact.
  - Log zero-PII rejection diagnostics (`[UGC] CommitDocuments reject op=... kind=... reason=...`) without document paths, user IDs, or upload URIs.

## v0.18.12 — 2026-12-15

- Splatoon 3 accepts Canola picture imports with durable creator ownership and
  clears missing Side Order stats attachments idempotently. Picture IDs are
  redacted in document logs. Upload grants and staged changes roll back together.

## v0.18.11 — 2026-12-15

- **Gamesync concurrent sessions, station field preservation, and `GetFestResult` path parsing** (`titles/stardew-valley/npln/`, `titles/splatoon-3/npln/`):
  - Scope `IssueToken` stale-session eviction to the same `gsid` so a player holding concurrent sessions across different rooms (e.g. Splatoon 3 party room + Matchmaker pool) no longer evicts the other room's active session or triggers `PermissionDenied` on writes.
  - Preserve server-owned `UserSession` metadata (`uid`, `att`, `tn`, `pgn`, `st`, `ltc`) when a console writes partial fields into `__pus/<uss>` or `__us/<uss>`, and propagate `Team`/`LatencyData` in `IssueToken`, `CreateGameSessionCreationTicket`, and `JoinGameSession`.
  - Parse both `tenants/{t}/festResults/{f}` and `tenants/{t}/fests/{f}/result` in Splatoon 3 `GetFestResult`.

## v0.18.10 — 2026-12-15

- **Splatoon 3 structured UGC anomaly marker** (`titles/splatoon-3/npln/`, prds#366):
  - Emit `[ANOMALY] code=splat3_ugc_commit_rejected sev=warn audience=dev` whenever `CommitDocuments` rejects a batch so `openpak-logd` aggregates rejected commits into Community Staff → Logs with zero PII.

## v0.18.9 — 2026-12-15

- **Splatoon 3 UGC `CommitDocuments` diagnostics and `UnsetAttachment` error framing** (`titles/splatoon-3/npln/`, prds#366):
  - Emit Nintendo-shaped `nn.npln.errdetails.NError` `NotFound` details on missing `UnsetAttachment` (`force=false`) instead of a bare gRPC `NotFound`, matching `GetDocument` and existence preconditions.
  - Log redacted `CommitDocuments` rejections (`op=i/N`, kind, user-redacted path, reason) without leaking user IDs or document payloads so live failures distinguish precondition misses from missing attachments.
  - Added synthetic 6-operation `CommitDocuments` fixture tests covering atomic rollback, `NError` details, log redaction, `UnsetAttachment(force=true)`, and `SetAttachment` + `TransformDocument` persistence.

## v0.18.8 — 2026-12-15

- **Hardened Gamesync and GameSessionService authorization** (`titles/stardew-valley/npln/`):
  - Require an authenticated, active session member token for Gamesync writes, merges, transforms, and deletes (`WriteDocuments`, `LazyWriteDocuments`, `CommitTransaction`), removing the unauthenticated document-path fallback.
  - Enforce per-user station/presence document ownership (`__pus/<uss>`, `__us/<uss>`): only the owning member or the room host may modify or delete them.
  - Restrict `GameSession.Properties` / `GameSession.IsPublic` mirroring (`mirrorProps`) to the room host.
  - Restrict Splatoon 3 referee writes to active room members under their own `/User/<id>` slot, refuse direct writes to server-owned `@@RefereeResult/` documents, and preserve already-finalized (`status == 1`) match verdicts.
  - Require ticket owner authentication for `TrackGameSessionCreationTicket` and `CancelGameSessionCreationTicket`, and refuse canceling tickets that have already `SUCCEEDED` so live sessions cannot be torn down through old tickets.
  - Require authenticated host (or pool member) ownership for `CreateGameSessionShortAlias`, and strip `GameSession.Password` for non-members in `QueryGameSessions`, `GetGameSession`, and `BatchGetGameSessions`.

## v0.18.3 — 2026-12-14

- Splatoon 3 now returns typed Turf War rating fields on initial VS setup.
  Repeated VS setup preserves progress and skips unchanged writes.

## v0.18.2 — 2026-12-14

- Drain the tenant, session and health listeners on SIGTERM and SIGINT with a six-second deadline.

## v0.18.1 — 2026-12-14

- Splatoon 3 keeps pack keys across schedule edits for the same festival and content revision.
  Validation and publication reject incomplete packs. Legacy events missing current phase keys
  remain visible as `unavailable` while the game can request its regular schedule.

## v0.18.0 — 2026-12-14
- **Splatoon 3 Big Run, Eggstra Work, and Challenges** (`proto/toyohr/v1/`, `titles/stardew-valley/npln/referee.go`, `titles/splatoon-3/`):
  - Added `CoopSchedule.BigRun` (`7`) and `CoopSchedule.TeamContest` (`8`, complete fields `1..8`), `CoopScenario` service (`RegisterDocument`, `ResolveCoopScenarioCode`), and `GameRecord` Challenge tag RPCs (`InitializeTag`, `GetTag`, `SelectTags`).
  - Added persistent event definitions (`BigRunDef`, `EggstraWorkDef`, `ChallengeDef`) in `npln.blobs` (`events` / `events.json`), schedule merging (`SelectCoopSchedules`, `SelectLeagueSchedules`), Co-op/Challenge referee verdict tallies (`eventtallies`), Rewards emissions (`s3_big_run_shifts`, `s3_eggstra_work_shifts`, `s3_challenge_matches`), and account erasure across tallies, scenario codes, and league tags.
  - Extended `GET /api/v1/schedule.json` (`coop[].kind`, `challenges`), added `GET /api/v1/events.json`, and exposed `NPLN_FEST_ADMIN_KEY`-gated `/internal/v1/events/{validate,,{kind}/{id},{kind}/{id}/participants}`.

## v0.17.0 — 2026-12-14
- **Splatoon 3 Splatfest results, decryption keys, Rewards & participant export** (`titles/stardew-valley/npln/`, `titles/splatoon-3/`):
  - Added asynchronous `Options.OnRefereeVerdict` callback + `BaasOf(uid)` on the shared session/referee layer and wired Splatoon 3 finished match verdicts (`status == 1`) into persistent `festtallies` (`npln.blobs` / `festtallies.json`, deduplicated by `request_id`).
  - Emit namespaced `splatfests_joined` (`s3:<id>`) and `splatfest_matches.s3` to OpenPak Rewards; erase per-player tally metadata on account erasure.
  - Served `GetFestResult` (`Yobisai`/`HonsaiMidterm`/`HonsaiFinal`/`Overall`) and phase-gated `GetFestDecryptionKey` when `keys` are configured; extended `GET /api/v1/fests.json` with match/win counts & leader, and added `GET /internal/v1/fests/{id}/participants` (`NPLN_FEST_ADMIN_KEY`).

## v0.16.0 — 2026-12-14
- **Splatoon 3 Splatfest persistence & admin API** (openpak/prds#268): persist fest definitions in Postgres (`npln.blobs`, kind `fests`, key `all`, importing any existing `fests.json` once) and expose `POST /internal/v1/fests/validate`, `PUT /internal/v1/fests`, and `DELETE /internal/v1/fests/{id}` on the internal health listener gated by `NPLN_FEST_ADMIN_KEY` (`X-Internal-Key`, `404` when unset) for Pakka orchestration.

## v0.15.2 — 2026-11-04
- **Permanent state** (openpak/prds#85): the Hydro datastore (contents and their etags) and the Messaging queues (messages waiting for an ack, RecvAck
  waiting for the sender, and the resume-token counter) are written through to Postgres (`npln.blobs`, kinds `hydro`, `msg`, `msgseq`; the
  table already exists) and loaded on start, so a restart loses nothing and etags / resume tokens continue where they were. Account erasure removes
  the durable records too. Memory only without `NPLN_DATABASE_URL`. Tests: `NPLN_TEST_DSN`.

## v0.15.1 — 2026-11-04
- Same code as v0.15.0; the tag v0.15.0 was cut on a commit that differs only in test formatting, so this is the release built from main.

## v0.15.0 — 2026-11-04
- Account erasure (openpak/prds#120). Every title container serves `DELETE /internal/accounts/{account_id}/data` on its health listener (`HEALTH_LISTEN`), `Authorization: Bearer <ACCOUNT_ERASE_KEY>` (unset: 503), answering `{"service":"npln-<title>","rows":N}`. The account's NPLN user ids are derived from its core "switch" link subjects (new read-only core client: `ACCOUNT_GRPC_ADDR`, default `openpak-account:20001`, and `ACCOUNT_INTERNAL_KEY`). One log line per erasure.
- Erased: Splatoon 3 cloud save (Postgres row and legacy file), Splatfest entries, documents under `users/<uid>/`, presence; shared sessions package: counted reward sessions (Postgres or state file), UGC documents and short codes owned by the player, Hydro contents, matchmaking tickets, the player's mailbox and the messages/acks they sent, session membership, identity/version/presence maps.
- Decision: UGC documents the player owns are deleted, not credited to a "deleted user": their bodies are opaque game data that may carry the player's identity, and the store cannot scrub them. Splatoon 3 documents outside a `users/<uid>/` path carry no owner and cannot be tied to an account; they stay.
- The endpoint erases the title running in that container (its rows and its memory); the website must call every nplnd container.

## v0.14.0 — 2026-11-03
- RPC log: one [RPC=] line per unary call with method, code and ms. Bodies stay an outline (field names and sizes, no values); full bodies only with NPLN_TRACE_BODIES=1, unset in prod; test covers flag off.

## v0.13.2 — 2026-11-03

- rewards-emit v0.3.0: with `REWARDS_EMIT_DATABASE_URL` set the reward event outbox is kept in Postgres, so queued events survive a restart.

## v0.13.1 — 2026-11-03

- Cloud save files are imported into Postgres eagerly at start, not on first load.

## v0.13.0 — 2026-11-03

- Durable records move to Postgres when `NPLN_DATABASE_URL` is set (table `npln.blobs`, one connection per unit,
  alongside the counted-session pool): Splatoon 3 cloud saves, Splatoon 3 and Stardew/Wonder user-generated
  documents (`ugcstore`), Splatoon 3 fest entries. On first start the old file is imported when Postgres has no
  record yet (idempotent, the file stays in place). Without the variable the files are used as before. JWT keys and
  the generated rotation stay files. Tests: `internal/blob`, `cloudsave_pg_test.go` (set `NPLN_TEST_DSN`).

## v0.12.0 — 2026-11-03

- Counted sessions are durable: which sessions were already reported to rewards is stored (`internal/counted`), in
  Postgres at `NPLN_DATABASE_URL` (pool of 2, table `npln.counted_sessions`) or else in
  `counted-sessions.log` under `NPLN_STATE_DIR` (default `/app/state`, the title's volume). A restart neither forgets
  nor re-reports a counted session; restart test in `rewards_test.go`. Live room, presence and ticket state is still
  in memory by design (consoles re-create it on reconnect).

## v0.11.0 — 2026-11-03

- Every hosted title with online play reports `game_sessions.<title>` to the rewards service (Stardew Valley,
  Super Mario Bros. Wonder, Terraria, Human: Fall Flat, PlateUp!, Dinkum, Core Keeper, Go-Go Town!, Bayonetta 3,
  Pokemon Scarlet/Violet and Legends: Arceus, Super Mario Party Jamboree, Monster Hunter Rise, Hamster Playground,
  Wavecade, Endless Ocean Luminous, MGS Peace Walker). Same rule as Splatoon 3: 3 minutes with another player in one
  game session, once per player and session. `NewServer` now starts the session watcher (before, only
  `RegisterSessions` did). Metrics are in rewards 0.9.0 (migration 0008). Off without `REWARDS_EVENTS_URL`/`KEY`.
- Not done: PlateUp! and Wonder leaderboards. The NPLN LeaderboardService has no recovered wire protocol in
  `proto/`, so there is nothing to persist or rank yet.

## v0.10.0 — 2026-11-03

- Splatoon 3: reports `turf_sessions.s3` to the rewards service. A player counts once per game
  session (room, private battle or matchmaker pool) after sharing it with at least one other
  player for 3 minutes (`REWARDS_SESSION_MIN`); event id and distinct key are the session id, the
  identity is the `switch` BAAS user id. Off unless `REWARDS_EVENTS_URL` and `REWARDS_EVENTS_KEY`
  are set. Other titles of the shared session package are unchanged (`Options.Rewards` is nil).

## v0.9.0 — 2026-11-01

- Splatoon 3: read-only JSON API on the health listener (`/api/v1/schedule.json`,
  `/api/v1/fests.json`) for the shared SplatNet site; see `titles/splatoon-3/docs/schedule-api.md`.
- Splatoon 3: rotation file is renewed with temp file + rename, so a root-owned file on the volume
  no longer causes "permission denied" and an hourly re-roll of the in-memory rotation.
- Splatoon 3: `FestService` serves a fest defined in `fests.json` (SelectFestSchedule,
  CreateFestEntry, GetFestEntry); GetFestResult / GetFestDecryptionKey remain documented gaps
  (`titles/splatoon-3/docs/splatfest.md`).

## Unreleased — 2026-10-13

- Integrate the standalone connectivity service in the shared NPLN ICE handler;
  deploy to all 18 title services with independent private tokens and guarded
  rollback. Preserve wire TTL/cache shapes, use verified bearer generations and
  fail closed on configured service errors. Infrastructure/TURN probes pass;
  game acceptance starts with Stardew Valley.
- Capture the presence heartbeat timer configuration before the opening reply,
  eliminating a pre-existing keepalive race exposed by the complete race suite.

## Unreleased — 2026-10-12

- Register and deploy Core Keeper (`core-keeper`, `010070201D1BA000`) under its
  Harbor-observed tenant `t-b0546eeb-lp1`, ports 21130/21131 and session 24570.
  Preserve per-session config names. PlayFab Party QoS 503 is tolerated, but
  the later console Nintendo service-account login gets five PlayFab 503s,
  coinciding with the reported authentication error. Multiplayer is blocked
  pending PlayFab login support and further validation.

- Register PlateUp! (`plateup`, `01003F901A83E000`), ports 21128/21129 and session
  24560. The captured tenant `t-a8f1d737-lp1` is deployed with an exact SNI route,
  separate TLS/signing state and public TLS/gRPC probes passing. Hardware retest
  confirmed auth/session creation/Gamesync at 17:34 UTC; second-device joining and
  gameplay remain pending. The installed Switch 1.5.2 build selects
  NPLN lobbies/Gamesync and QUIC peers, excluding Photon for Switch. Record native
  call-path evidence and a reusable IL2CPP v27 method mapper. Retail compatibility
  and the separately required LeaderboardService remain unverified.

- Register Go-Go Town! (`go-go-town`, `010095001B12A000`) on the initial Stardew service
  set, with tenant/health ports 21126/21127 and session port 24550. Capture tenant
  `t-05cbf648-lp1` from Switch hardware and deploy its own server and SNI route.
  Switch hosting, Harbor joining and two-player gameplay are confirmed; no RPC
  errors or unimplemented methods appeared in the inspected test.

- Splatoon 3 latency discovery advertises seven candidates with the protocol resource IDs,
  regions and ordering recorded in the reference audit, all using OpenPak's configured UDP
  endpoint. Other titles keep their existing one-candidate response. Hardware lobby success
  remains unconfirmed.

## v0.7.12 — 2026-10-11

- ListLatencyMeasurementServers names the STUN server (NPLN_STUN_HOST:NPLN_STUN_PORT) instead of
  an unset 127.0.0.1:18504, for every title on Stardew's service set. A real Switch probed its own
  loopback and Splatoon 3 gave up online ~6 s later with a communication error; Harbor carried on.

## v0.7.11 — 2026-10-11

- nplnd logs each connection's HTTP/2 frame counts per side, GOAWAY/RST_STREAM codes and who
  closed it ([H2] lines), to find why a real Switch running Splatoon 3 hangs up after
  ListLatencyMeasurementServers.

- TURN (coturn, `deploy/oci/Dockerfile.coturn`): Pia writes CHANNEL-NUMBER and XOR-PEER-ADDRESS
  after MESSAGE-INTEGRITY and coturn ignored them, so every Pia CHANNEL-BIND got 400 and no relay
  ever formed (captured on the box 2026-10-11, Terraria Switch <-> Harbor across two networks).
  The handlers read those attributes again; auth attributes still have to come before
  MESSAGE-INTEGRITY. The coturn commit is pinned. Deployed to the box by hand; not in the npln image.

## v0.7.10 — 2026-10-10

- Splatoon 3 Private Battle: two Harbor consoles (each in its own network household) create and
  join a room and set teams; the match start still fails (GamesyncRefereeIdTable1: the consoles'
  P2P station data for the joiner is not valid when the referee request is written).
- gamesync: a referee verdict is re-pushed from its room's store (it was overwritten by an empty
  document); the referee follows the game's -1/0/1 handshake.

## v0.7.9 — 2026-10-10

- Splatoon 3 match referee: a verdict document answers each `@@RefereeRequest` (status 0) and
  `@@RefereeReport` (status 1) on gamesync (`Options.Referee`, Splatoon 3 only). Private battle
  rooms hold 10. Both untested on consoles yet.

## v0.7.8 — 2026-10-10

- Splatoon 3 enters the lobby on a Harbor console and the Stages tab lists the rotation. Co-op
  shifts carry a monthly reward (the lobby refused a shift without one), and
  GameRecord/InitializeAttributes gives a new player zeroed coop and VS attributes.
- Not yet: Private Battle is locked for a new player ("Try some Regular Battles first!").

## v0.7.7 — 2026-10-10

- Splatoon 3 boots online and reaches the Square on a Harbor console: the toyohr boot services
  (cloud save, lobby messaging, user screening, locker, canola, maintenance), ugcstore and
  FestService, with Nintendo-shaped NOT_FOUND (NError detail) for every absent resource.
- Splatoon 3 presence KeepAlive heartbeats on a timer and never answers acks (it was a loop of
  ~2,000 heartbeats a minute).
- Splatoon 3 schedules the lobby accepts: ranked rules 1-4, no Challenge event, co-op shifts and
  season with ids from the game's own tables. The lobby still raises a communication error after
  its "maps and modes updated" notice; the cause is being traced.
- Splatoon 3 rooms, matchmaking and gamesync are now Stardew Valley's service set
  (`RegisterSessions`); untested for Splatoon 3.

## v0.7.6 — 2026-10-10

- Logs carry no personal data, for any title: no account, user, session or pid id, nickname,
  token, ticket, name, friend code or client address. An id is logged as a short per-process tag
  (`~` and six hex digits, a keyed hash), so lines about one player still match up within a run.
  Error text drops the addresses and URLs that net and url errors spell out.
- rpclog logs each message as its outline by default: the fields set, enum and bool values, the
  length of every string and bytes field. The full body, token shapes and unknown fields in hex
  need `NPLN_TRACE_BODIES=1` (and `NPLN_GS_DIAG=1` for gamesync's store dump); never set in
  production.

## v0.7.5 — 2026-10-09

- Latest version only. A login whose NSA id token names a version below the latest (nx-baas's
  `/internal/title-version`, the table aauth refuses with) gets FAILED_PRECONDITION, 2321-3072.
  An nx-baas that cannot answer refuses no one.
- Versions never share a session: rooms and Matchmaker pools keep their creator's version
  server-side, and a player of another version is not listed them, placed in them or let in by
  name. An unknown version meets everyone. Splatoon 3's own service copy is not covered yet.

## v0.7.4 — 2026-09-25

- Terraria is live: Ryujinx hosted, Eden joined, two accounts in one world, no UNIMPLEMENTED.
  Stardew Valley's service set covers the title whole, so it keeps no title-specific Options.

## v0.7.3 — 2026-09-25

- Terraria (0100E46006708000), tenant `t-455965db-lp1`, on Stardew Valley's service set; tenant
  port 21116, health 21117, session 24540. Found by a Ryujinx boot: pressing Host dialled the
  tenant, called `nn.npln.auth.v1.Auth/IssuePrearrangedUserToken`, got the catch-all's 404 and
  hung there. Its session layer is Pia over NPLN.

## v0.7.2 — 2026-09-24

- deps: grpc 1.83.2 (Dependabot)

## v0.7.1 — 2026-09-24

- Splatoon 3: the server keeps its rotation current itself. A missing file is written, and one
  within 7 days of running out is renewed 30 days ahead (checked hourly, swapped in while
  running), so the rotation no longer expires and a restart after it ran out no longer refuses to
  start. The schedule set id now changes with each renewal. `cmd/genrotation` stays for hand-made
  files.

## v0.7.0 — 2026-09-24

- NPLN services beyond Stardew's set, opt-in per title through new `npln.Options` fields, and
  on for Super Mario Bros. Wonder and METAL GEAR SOLID: Peace Walker (facts and sources in
  `titles/super-mario-bros-wonder/docs/provenance.md`; new `.proto` files under `proto/messaging`,
  `proto/ugcstore`, `proto/hydro`, written from the protocol descriptors):
  - `Matchmaker` (matchmaking.v1): tickets pooled by config, `MatchingKey` and friend room;
    `CourseMatch_*` pools hold 4, `WorldMapMatch_*` / `FriendWorldMapMatch_*` 12. Friend pools
    need `FriendGameSessionId` naming a live base room the caller is in, are private, and are
    never listed by `QueryGameSessions` nor joinable by name. A pool closes when its last member
    leaves. Tracking streams SEARCHING, PLACING, then SUCCEEDED with every member; only the
    caller's entry carries a token.
  - `Messaging` (messaging.v1): `RecvMessage` opens with a 95 s keep-alive and repeats every
    45 s; `SendMessage` to friends or session mates, resume tokens, `need_ack` messages kept
    until acked and the ack delivered to the sender.
  - `UGC` (ugcstore.v1 Ugcstore + Screening): documents stored in `NPLN_UGC_FILE` (default
    `ugcstore.json`); Firestore-style queries (Wonder's course query answers read_time alone
    when empty); writes only by a document's first writer, user-id path segments must be the
    caller's, size and count limits, atomic commits; short codes; reports logged. Attachments
    and upload URIs are not served.
  - `Hydro` (hydro.v1 Datastore): contents in memory, owner-only changes unless UPDATE is
    granted, etags, `payload` / `attributes.<n>` transforms, search, TrackContent.
  - The ban gate covers all of them (the server-wide interceptors).
- Shared session changes: `FriendMatch*` / `WorldMapMatch*` / `FriendWorldMapMatch*` rooms hold
  12 and `CourseMatch*` 4 when the ticket names no size; `Friend*` rooms are not public;
  friend pools are skipped by `QueryGameSessions` and refused by `JoinGameSession` to
  non-members; a re-hosting player no longer evicts pool sessions.
- `mcn` in gamesync `docs/__stg/All` and `docs/__gs/f` is the session's `_BaseConfigName` for a
  title with `ConfigProperties` (Wonder, Peace Walker); every other title keeps `Farm4Player`.
- Wonder now stamps `_BaseConfigName` / `_AliasSuffix` on its sessions (`ConfigProperties`).
- Docs: no title needs a client-side game patch. Wonder and Peace Walker are served with a leaf
  chained to the OpenPak CA, which the console/emulator trusts via its system store; unverified
  until booted.

- METAL GEAR SOLID: Peace Walker (Master Collection, `0100C6F01C4F8000`) on tenant
  `t-4f53195c-lp1`: `NPLN_TITLE=metal-gear-solid-peace-walker`, tenant 21114, health 21115,
  session 24530. Facts and sources in its `docs/provenance.md`. Shared session changes, for
  every title on the Stardew set:
  - A creation ticket with no size takes it from an `Mmc_<mode><n>` config name (`Mmc_CoOps2`
    holds 2); other names keep 4.
  - `QueryGameSessions` with the `FriendSearch` config is refused unless every named user is
    the caller or a friend (nx-baas friend list).
  - A search property sent without a value matches every room.
  - `npln.Options` (passed through `stardewset.Title`): `ConfigProperties` stamps
    `_BaseConfigName` / `_AliasSuffix` on created sessions; only Peace Walker sets it.

- Bans (website/docs/ban-lookup.md): new package `bans`. An account banned in the OpenPak
  admin is refused by every title with gRPC `PermissionDenied` "This OpenPak account has been
  banned". nx-baas answers `/internal/switch/identity` with 403 `account_banned` for it.
  - Sign-in (`IssueToken`, `IssuePrearrangedUserToken`, `IssueAnonymousUserToken`) refuses a
    banned account; Stardew's re-issue on an already-proven connection is refused too.
  - `RefreshToken` re-checks the account, and refuses when the check cannot be answered.
  - Every RPC carrying one of our tokens is checked (an access token by its pid, a gamesync
    session token by the user id recorded at token issue). An open stream, KeepUserSession
    among them, is re-checked every 30 s and ended when the account is banned. Active
    answers are cached for 30 s here and at most 30 s in nx-baas, so a ban lands within a
    minute. An nx-baas outage mid-session keeps the player.
  - No new environment variables: it uses `NX_INTERNAL_URL` and `NX_INTERNAL_KEY`.
  - Known, not from this change: `TestKeepAliveAnswersEveryPing` in `titles/stardew-valley/npln`
    already reports a data race under `-race`.

## v0.5.15 — 2026-09-18

- Hamster Playground (21118, session 24510) and Wavecade (21120, session 24520), both Switch 1,
  on their public tenants. NPLN session ports continue in 24000–24999 (open at the provider).

## v0.5.14 — 2026-09-18

- Six titles on the Stardew set under their public tenants, deployed before any boot:
  Super Mario Party Jamboree (21100), Pokémon Scarlet/Violet (21102, Scarlet's app_id),
  Legends: Arceus (21104), Monster Hunter Rise (21106), Bayonetta 3 (21110), Endless Ocean
  Luminous (21112). Held back: Puyo Puyo Tetris 2S (Switch 2), Hamster Playground and
  Wavecade (platform unconfirmed), Nintendo Classics (several apps, one tenant), MACHI KORO
  (no tenant).

## v0.5.13 — 2026-09-18

- Human Fall Flat's tenant is `t-5cbc0f31-lp1` (from a boot), now its default; deployed as
  `openpak-human-fall-flat`.

## v0.5.12 — 2026-09-18

- Room codes leave out Z as well: Dinkum's room-code screen refuses I, O, Z and symbols.

## v0.5.11 — 2026-09-18

- KeepAlive never answers an ack. A real console acks each heartbeat at once, and answering it
  was a heartbeat/ack storm that dropped the console's connection every few seconds, before
  it could ask for its friends' presence. Heartbeats now come from a 10 s timer.
- Room codes are 6 capital letters (no I/O), what Dinkum's room-code screen accepts; lookup
  ignores case. They were 8 lowercase hex, which could not be typed in.

## v0.5.10 — 2026-09-18

- The Stardew set serves `PresenceService/SubscribePresences` and keeps who is online and
  what they published (ported from Splatoon 3): a friend now sees a Dinkum host as hosting.
- First real console on Dinkum: TLS accepted, no certificate pinning, login and friends work.

## v0.5.9 — 2026-09-18

- Room codes are named `tenants/…/GameSessionShortAliases/<code>`, capital G. The NPLN SDK
  compares that collection name byte for byte (read from Dinkum's code) and aborted the game
  on our lowercase `gameSessionShortAliases` — the freeze right after hosting.

## v0.5.8 — 2026-09-18

- A call with a valid access token (ours) counts as proof of its user for that connection,
  like a login does. A console that reconnects after a server restart keeps its token, never
  logs in again, and was refused when it then hosted.

## v0.5.7 — 2026-09-18

- The room-code answer (`CreateGameSessionShortAlias`) names the session with the real tenant
  instead of echoing the client's `tenants/current/…`; Dinkum's NPLN SDK aborted right after
  receiving it.
- Stream messages the server sends are logged too (`[RPC<]`), not only what it receives.

## v0.5.6 — 2026-09-18

- `PresenceService/KeepAlive` opens with a heartbeat. Dinkum opens the stream and waits for
  the server; without it the presence client never connected and the game aborted as soon
  as it published its room code.

## v0.5.5 — 2026-09-18

- `IssueToken` without a provable id token is re-issued for the user the same connection
  already proved, and refused for anyone else. Dinkum sends a 32-byte non-JWT when it hosts.
- Token fields in the log also say hex/printable/binary and carry a short SHA-256
  fingerprint; still never the value.

## v0.5.4 — 2026-09-18

- Access tokens name the title they were issued for (`npln.app_id`). Every title on the
  Stardew set (Wonder, Dinkum, Human Fall Flat) was getting Stardew's id, and Dinkum refused
  to create a session (2321-5760) without making a call.

## v0.5.3 — 2026-09-18

- Every call's content is in the log by default, for every title: `[RPC>]` for each request
  and stream message, `[RPC<]` for unary answers, fields the proto does not define in hex, and
  the first message of an unimplemented call. Token fields show only length and JWT-or-not.

## v0.5.1 — 2026-09-18

- Dinkum's tenant is `t-35b7d576-lp1` (from a boot), now its default; deployed as
  `openpak-dinkum`. Login, ActivateUser and the friends stream work; TLS is not pinned.
- The Stardew set answers `PresenceService/KeepAlive`, which Dinkum opens right after
  ActivateUser (it got Unimplemented). Pings only; published presence is not kept yet.

## v0.5.0 — 2026-09-18

- Dinkum (21122, session 22230) and Human Fall Flat (21124, session 22240) registered: NPLN
  titles found in our own dumps and on no public list. Their dumps carry no tenant, so both
  refuse to start until `NPLN_TENANT` is set from a boot.
- `titles/stardewset`: Stardew's verified service set under another tenant, shared by
  Wonder, Dinkum and Human Fall Flat. Wonder's behaviour is unchanged.

## v0.3.1 — 2026-09-12



## v0.3.0 — 2026-09-11



## v0.2.0 — 2026-09-10



## v0.1.0 — 2026-09-10



## v0.1.0 — 2026-09-10

- One image for every NPLN title [0c6f8d7]
- titles/splatoon-3: import splatoon-3 with its history [017cdbd]
- titles/stardew-valley: import stardew-valley with its history [71d440c]
- npln: the shared NPLN host [0caa6ae]
- Go 1.26, the house version [04e192f]
- Go 1.26, the house version [c4e9ed6]
- Deploy from the release image; stop tracking the earlier shared docs symlink [33ddbc7]
- NPLN: the bearer is the identity, sessions leave the store as copies [470638a]
- NPLN: the bearer is the identity, and it expires [01ac876]
- Matchmaking, gamesync mailbox, and the container: the relay protocol work [0381ca0]
- STUN and TURN from the player's own region [4aeff7b]
- Settle relay-versus-simulation: it relays. Not the Fall Guys wall [36efcb9]
- Schedules: generated rotation, validated at load, code split from data [cbc99de]
- Friends and presence, both dynamic, with the PID/uid pairing [343b869]
- Settle the protocol facts; resolve tenants/current; add the provenance ledger [9440012]
- NPLN skeleton: auth against nx-baas, TLS on 21012, health on 21013 [8478458]
- seed: empty splatoon-3, AGPL-3.0-only, clean-room gate [8cdf788]
- docs: bring stardew-valley's docs in line with what is deployed [1326dae]
- Finish the move off earlier network [4a808e3]
- A health port beside the gRPC one [431392d]
- Ship a container image on tag: rootless-ready Dockerfile + ghcr release workflow [cbbb24d]
- handoff: session 14 — openpak flow verified, hardening list passed, 3 players, mailbox redelivery fix [843319d]
- npln: deliver every mailbox write, even when the bytes are unchanged [7896f63]
- handoff: session 13 — production box prep, upstream PRs, openpak via account server, citron re-test [1e80132]
- npln: have the account server prove the openpak claim; drop OPENPAK_SECRET [753bfdb]
- deploy/oci: let coturn bind relays on the local addresses [d83dc12]
- deploy: OCI/arm64 compose with patched coturn, env template, production guide, sni-router patch; handoff: production plan and mailbox-blob fix [7ac927d]
- npln: send X-Internal-Key to the account server when OPENPAK_INTERNAL_KEY is set (off-network deployments) [9c5b193]
- gamesync: stop merging the mailbox blob into member documents (rejoin drop root cause) [39271c1]
- handoff: session 12b — flaky rejoin root-caused (write-path placeholder push) and fixed; farm closes on host leave; server keepalive; account/profile recovery notes [c91d270]
- sessions: match members by uid when dropping; npln: server keepalive so vanished consoles are dropped within ~25 s [b59864b]
- gamesync: overlay server-owned ids on write-path deliveries too; close farm / drop member when a stream ends; log member-document pushes [6380077]
- handoff: session 12 — co-op confirmed working end to end; next = hardening [471016f]
- handoff: session 12 — join confirmed connected both sides; next blocker is game-layer visibility [e706f70]
- gamesync: serve server-owned ussid/ucsid/upcsid on member documents; handoff: session 12 — upcsid=0 placeholder was the join blocker, joiner now reaches session state 9 [f4754cb]
- gamesync: push DELETED when a participant leaves; handoff: session 10 — 2318-1201 decoded (Pia 0x648e connect timeout), ghost-station bug fixed, joiner never acts on host's mailbox reply [70c3735]
- handoff: syscall trace (properly correlated with live glue state) proves the P2P UDP sockets are created and bound but never connected or sent on; correct an uncorrelated false-negative trace attempt [61b7afd]
- handoff: packet capture proves the state-7 connect task never emits a single packet; not reachability/NAT, fails before the socket layer; correct one live-read pointer chain error, flag a transient misread lesson [d30a279]
- handoff: live read exonerates the SwitchNetworkGlue state machine (async connect genuinely started and still pending, not broken); bug is below it at the vtable-dispatched network calls; next = packet capture during the stall [5c27595]
- handoff: state-7 task traced to its concrete start-connect call (f1f8); both dispatches are runtime vtables, needs one live read (status field, start tick, vtable identity) [8270d57]

- … 18 earlier commits omitted (see `git log`)
