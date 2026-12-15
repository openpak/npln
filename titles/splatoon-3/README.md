# splatoon-3

NPLN game server for **Splatoon 3** (`0100C2500FC20000`) on Nintendo Switch. NPLN, not NEX — same
transport family as [`stardew-valley`](../stardew-valley), a much larger service surface, and far
less of it observed.

It starts, terminates TLS on the Splatoon 3 NPLN tenant port, and answers
`nn.npln.auth.v1.Auth`, `nn.npln.friends.v1.Friends`, `nn.npln.friends.v1.PresenceService`,
`nn.npln.toyohr.v1.Schedule` (Normal VS, Co-op Big Run & Eggstra Work, Challenges `LeagueSchedule`, Seasons),
`nn.npln.toyohr.v1.FestService`, `nn.npln.toyohr.v1.GameRecord` (including Challenge tag RPCs),
`nn.npln.toyohr.v1.CoopScenario`, `nn.npln.ugcstore.v1.Ugcstore`, `CloudSave`, `UserScreening`, `LobbyMessaging`,
`Locker`, and `Canola`, logging any remaining method as `UNIMPLEMENTED`. Matchmaking, game sessions, gamesync, and `Referee` verdict dispatch are handled by the shared Stardew/Pia layer; other unimplemented `toyohr` RPCs are logged.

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
| `REWARDS_EVENTS_URL` / `REWARDS_EVENTS_KEY[_FILE]` | rewards events API; with both set, online sessions (3 minutes together in a room, `REWARDS_SESSION_MIN`) count as `turf_sessions.s3` |
| `NPLN_ROTATION` | rotation file, default `rotation.json` |
| `NPLN_EVENTS_FILE` | Big Run / Eggstra Work / Challenge fallback JSON file when Postgres is unset (default `events.json` next to `NPLN_ROTATION`) |
| `NPLN_EVENT_TALLIES` | live event verdict/participant tally fallback JSON file when Postgres is unset (default `eventtallies.json` next to `NPLN_EVENTS_FILE`) |
| `NPLN_FEST_ADMIN_KEY` | shared secret (`X-Internal-Key`) enabling `/internal/v1/fests/*` and `/internal/v1/events/*` management routes on `HEALTH_LISTEN` |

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

## Drawing posts

The share applet sends a screenshot to OpenVerse. The game then calls
`Ugcstore/IssueUploadUri` for a separate attachment. Run nx-share v0.1.4 or later
with access to this title's internal HTTP listener. Keep that listener private.
The console uses the existing retail share hostname for the upload.

The title accepts non-resumable uploads up to 256 KiB. URLs expire after five
minutes. A successful document commit consumes the URL and saves the attachment
with the player's UGC data. Pending uploads are lost on restart. Attachment
storage is limited to 2 MiB per player and 64 MiB per store. Canola picture
posts use a UUID in place of a user path. The first successful write binds
that post to its creator. Only that account may import its upload or change
the post. Erasing the account removes the post, ownership record and drawing.

Clearing an absent attachment on the caller's own Side Order stats succeeds
so the rest of the batch can commit. Other missing
attachments rejected by `UnsetAttachment` (`force=false`) return Nintendo's
`NError` not-found detail, and rejected `CommitDocuments` operations log the
operation index, kind, user-redacted path, and rejection reason without payload
values or user IDs alongside the structured `[ANOMALY] code=splat3_ugc_commit_rejected sev=warn audience=dev`
marker for main log aggregation. The plaza selection service still returns an empty list. A
post on OpenVerse does not establish that the drawing appeared in the plaza.
