# Protocol: npln

The shared NPLN host and, under `titles/`, every OpenPak NPLN title. One module, one image
(`ghcr.io/openpak/npln`), one tag per release; a container runs one title, chosen by
`NPLN_TITLE`. NPLN is the gRPC-over-TLS transport family Nintendo Switch titles such as
Stardew Valley and Splatoon 3 use instead of NEX.

## Services

- Services beyond Stardew's set are opt-in per title through `npln.Options`: `Matchmaker`
  (matchmaking.v1 ticket pools and friend pools), `Messaging` (messaging.v1), `UGC`
  (ugcstore.v1 Ugcstore and Screening) and `Hydro` (hydro.v1 Datastore). Wonder and Peace Walker
  take all four. Pokémon Scarlet and Violet enables UGC for document access after sign-in, and
  Super Mario Party Jamboree enables `ConfigProperties`, `Matchmaker`, `UGC` (with attachment
  uploads), plus `nn.npln.leaderboard.v1.LeaderboardService` (`UpdateHolder`, `RegisterScore`,
  `BrowseLeaderboard`, backed by Postgres `npln.blobs` with file fallback and account erasure).
  `ConfigProperties` stamps `_BaseConfigName` and `_AliasSuffix` on created sessions
  (updating `_AliasSuffix` when `CreateGameSessionShortAlias` mints a room code,
  preserving both keys across `SyncGameSession` updates that omit them, and normalizing
  `GetGameSessionShortAlias` to the concrete tenant name), and makes gamesync's `mcn`
  the session's own config name; titles without it keep Stardew's `Farm4Player`.
  `QueryGameSessions` treats empty values and `NullValue` properties as wildcards, matches
  empty `StringValue("")` filters against absent session keys (as required by Jamboree's
  `BqGameSessionSearchConfigs` sending `searchWord=""` while newly created sessions omit
  `searchWord` unless stamped by `AllowReentry`/`RecreateSessionFiber`), supports `ArrayValue`
  scalar membership queries, and logs zero-PII property schema mismatch diagnostics when
  active sessions yield zero matches. `capacityFromConfig` also honors Jamboree's binary-verified
  `BqP{1,2,4,8,20}MatchmakingConfigs` and `BqP4NoEasePaticipantConfigs` capacities, and
  `Matchmaker` scopes pools by `gameMode` without splitting on `udemae` rank.
  `IndexedSessionProperties` adapts `QueryGameSessions` for titles whose sessions store
  attributes under numeric keys while querying with named search parameters: shared keys
  present on the session still match strictly, unmapped named keys are skipped, `Lobby*`
  queries only match `Lobby*` sessions (and `Quest` queries only match `Quest` sessions),
  user-scoped queries enforce `friendSearchAllowed`, and open queries require
  `IsPublic` and `CanParticipate`.
  Gamesync overlays partial client writes to `docs/__gs/{f,m,r,n,ck}` onto the
  server-synthesized room document on both reads and live deliveries, deep-merging `prp`
  from the matchmaking `GameSession` and mirroring host updates to `ip`, `cp` and `pw`
  before delivery so partial status writes never strip lobby properties or password fields.

## Bans

`bans` locks a banned OpenPak account out of every title
([`website/docs/ban-lookup.md`](../../../website/docs/ban-lookup.md)): no token is issued or
refreshed for it, calls carrying its token are refused with `PermissionDenied`, and its open
streams end within a minute. The source is nx-baas (`/internal/switch/identity` answers 403
`account_banned`), reached with the `NX_INTERNAL_URL` / `NX_INTERNAL_KEY` every title already
has. A title wires it with `bans.Default.Unary` / `bans.Default.Stream` in its server chain.

## Schema and title layout

- `proto/` is the one NPLN schema every title shares (Stardew's tree plus Splatoon's `toyohr`
  services). One copy is required: two copies of the same `.proto` file names in one binary
  collide in the protobuf registry at start-up. Regenerate with `proto/generate.sh`.
- `titles/<game>/npln` holds that title's service implementations. Stardew and Splatoon carry
  their own auth, friends and gamesync code. Titles not yet observed run Stardew's set under
  their own tenant through `titles/stardewset` (Wonder, Dinkum, Human Fall Flat).
- Each title keeps its own README, docs and tools (`titles/stardew-valley/cmd/observer`,
  `cmd/probe`; `titles/splatoon-3/cmd/genrotation`) in its directory.

## Title IDs

Pokémon Scarlet (`0100A3D008C5C000`) and Violet (`01008F6008C5E000`) share a tenant.
The server checks the edition in the NSA ID token against these two IDs and keeps the
selected `npln.app_id` across token issuance, connection retries and refreshes.
Existing refresh tokens without an edition keep the primary Scarlet ID.

Link Battle starts with `Matchmaker/CreateMatchmakingTicket`. Both editions
register the shared ticket service and use the session’s matchmaking config
in GameSync. A successful ticket request only verifies the start of the search.
Completing a battle and joining a Tera Raid still need separate hardware tests.

For Scarlet and Violet, the first entry in `matched_user_sessions` belongs
to the requesting player. Only that entry can include the requested token.
The shared room roster keeps its original order. This applies to matchmaking
tickets and leaves Union Circle room codes unchanged.

## Union Circle

GameSync serializes notifications per stream. If a subscriber falls behind
by more than 256 pending updates, the stream returns `Unavailable` so the
client can reconnect and subscribe again. A slow receiver cannot block
writes to another player.

Scarlet and Violet subscribe to the published player roster (`__pus`) and
each player's signaling mailbox (`__stu`). The initial snapshot and the
subscription share one lock. Subsequent changes come from writes, including
intentional retries of identical messages. Background refreshes skip these
targets so they cannot replay an old message or restore a departed guest
while the old connection closes.

For a hardware check, use a fresh circle code, confirm both players can
enter the world, then have the guest leave and rejoin. Repeat with the
host and guest reversed. A successful room lookup or join alone does
not verify the peer connection.

## Additional title services

Monster Hunter Rise enables `Messaging` for the authenticated `RecvMessage` stream and `IndexedSessionProperties` so named `Lobby_MR_*` queries can discover `Lobby4Max_MR` lobbies stored under numeric property keys (`0`–`14`, matching shared key `Gr` strictly and scoping open queries to public, joinable lobby sessions). Until the exact `0`–`14` slot layout is measured, server-side search filters and `Guid00`–`Guid03` Lobby ID filtering are not evaluated. Pokémon Legends: Arceus enables Hydro for BatchCreateContent and related content operations. These registrations do not establish end-to-end multiplayer compatibility.

## Wonder and Jamboree attachments

The two titles accept inline attachment writes, removals and imports in
`CommitDocuments`. Document ownership applies to every write. Non-resumable
`IssueUploadUri` grants last five minutes and accept one upload up to 256 KiB
through nx-share v0.1.5 or later. A successful commit consumes the grant.
Failed batches leave it available until expiry. The server never downloads
a caller-supplied URL.

Limits are eight pending uploads per player, 128 per process, 4 MiB of
attachments per player and 32 MiB per title. Attachments share the document
store and its erasure lifecycle. `UnsetAttachment` succeeds idempotently when no
attachment is present (ownership rules still apply and a standalone unset on a
missing document creates no document). Rejected `CommitDocuments` batches log
only the operation index, kind, and reason without paths, user IDs, or upload
URIs. Download URIs and resumable uploads remain unsupported. Keep the health
listeners private and omit upload paths from logs.

## Splatoon 3 matchmaking, referee, and attachments

The shared Matchmaker and GameSessionService honor Splatoon 3's matchmaking config
capacities (`8` for Regular, Anarchy — including `bankara_match_challenge_oneshot_config` —
X Battle, Splatfest, and Challenge configs; `4` for Salmon Run Co-op configs; `10` for
Private Battle; `2`/`4`/`8` for `join_room_*`; `2` for Tableturf `minigame_config`),
separate pools by binary-verified queue discriminators (`match_hash`, `x_rank_region`,
`fest_id`, `tournament_id`, plus `game_mode`, `game_rule`, `fest_region`, `shift_id`,
`league_part_id`), support `IssueUserDelegationToken` and `IssueMatchmakingIdToken`
with signed 10-minute delegation tokens, and place multi-user party tickets (1–4 players
authorized by delegation token or shared room) atomically into pools while minting
`matchmaking_id_token` for every authorized party member requested in
`include_id_token_users`. Splatoon 3 enforces `nx-baas`'s `/internal/title-version`
gate at login and records each user's title version so rooms and pools never mix
incompatible updates (e.g. v11.3.0 vs v12.0.1). The Referee assigns Co-op rooms to
`team1` and Tricolor Turf War rooms as 2/4/2 across `team1`/`team2`/`team3`.

Splatoon 3 serves `Ugcstore/IssueAttachmentUri` and `BulkIssueAttachmentUri`
with five-minute capability URLs (`/_openpak/s3/dl/<64 hex>`) relayed over
`nx-share` v0.1.6+ to the Splatoon 3 health listener for plaza drawings, locker
photos, and battle replay payloads (up to 256 KiB). `UnsetAttachment` succeeds
idempotently when no attachment is present on an authorized document (matching
the shared NPLN store so Freshest Fits `users/<uid>/myCoordinates/*` and Side
Order `stats`/`results` commits with `force=false` commit cleanly).
