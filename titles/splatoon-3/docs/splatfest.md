# Splatoon 3 Splatfest (`toyohr.v1.FestService`)

Everything below is built from the proto and the notes in provenance.md. Test on Harbor first,
one RPC at a time.

## Defining a fest

When `NPLN_DATABASE_URL` is configured, fest definitions are persisted in Postgres
(`npln.blobs`, kind `fests`, key `all`); any pre-existing `fests.json` is imported once on
startup. Without `NPLN_DATABASE_URL`, definitions are read from `fests.json` on the state
volume (`NPLN_FEST_FILE`; default next to `rotation.json`, so `/app/state/fests.json`,
re-read when the file changes).

When `NPLN_FEST_ADMIN_KEY` is set, the health listener (`HEALTH_LISTEN`, `:21013`) also
serves internal management endpoints (authenticated with `X-Internal-Key`, `404` when unset)
so Pakka can validate, schedule/update, and cancel fests:

- `POST /internal/v1/fests/validate` — validate a definition without persisting it
- `PUT /internal/v1/fests` — validate and upsert a fest definition (including optional phase decryption `keys`)
- `DELETE /internal/v1/fests/{id}` — remove a scheduled fest definition
- `GET /internal/v1/fests/{id}/participants` — return linked BAAS participants and unlinked count (`Cache-Control: no-store`) for OpenPak Rewards grants

Format is documented at the top of `npln/festfile.go`. A definition with times not strictly
ordered `open < start < mid < end < close` is skipped with a log line. Example replaying the
captured pack in the prod BCAT dataset:

```json
{"fests":[{"id":"JUEA-00201","regions":[],"game_data":"juea-ability",
  "game_data_revision":"204e19c6...(from summary.yml)","teams":["alpha","bravo","charlie"],
  "open":"2026-11-07T00:00:00Z","start":"2026-11-08T00:00:00Z","mid":"2026-11-08T12:00:00Z",
  "end":"2026-11-09T00:00:00Z","close":"2026-11-09T06:00:00Z"}]}
```

## What is served

| RPC | Behaviour |
| --- | --- |
| `SelectFestSchedule` | the earliest-ending fest that is past `open`, not past `close`, in the requested region; else an empty response (what the game reads between fests). Name `tenants/t/festSchedules/{id}`, fest `tenants/t/fests/{id}`, `fest_game_data(_revision)` from the file, timetable, `fest_publishments` per region (open..close). |
| `CreateFestEntry` | stores the caller's team and BAAS user id once per fest (first choice wins, a repeat returns it) in `npln.blobs` (`festentries`/`all`, or `festentries.json`) and emits `splatfests_joined` (`s3:<id>`); unknown team = INVALID_ARGUMENT; no fest / closed = FAILED_PRECONDITION. Entry name `tenants/t/fests/{f}/entries/{callerUserId}`. |
| `GetFestEntry` | the caller's entry for the fest in the name, else NOT_FOUND (headers frame first, Nintendo-shaped). The entry id the client sends is ignored. |
| `GetFestResult` | computed from stored votes (`festentries`) and completed Splatfest referee verdicts (`festtallies`), returned after `mid` (`HonsaiMidterm` + `Yobisai`) and `end` (`HonsaiFinal` + `Overall`); NOT_FOUND before `mid`. |
| `GetFestDecryptionKey` | when optional `keys` are configured on the definition, returns phase-gated keys (`open` -> `notice_key`; `start` -> `start_key` + team keys; `end` -> `result_winning_team_key` + `winning_team`), else NOT_FOUND. |

Final match referee verdicts (`status == 1` with `fest_id`) update persistent per-fest tallies (`npln.blobs` `festtallies`/`all` or `festtallies.json`, deduplicated by `request_id`) and emit `splatfests_joined` (`s3:<id>`) and `splatfest_matches.s3` to OpenPak Rewards.

## Console tests still needed

1. Does the lobby accept a non-empty `SelectFestSchedule` (no 2162-0001 abort)? Which field formats
   does it parse (`target`, `fest_regions` casing, `fest_publishments` map key)?
2. What does `CreateFestEntry` send as `fest_team` (bare `alpha` or a resource name) and `parent`?
   The server stores whatever arrives; `hasTeam` compares the last path segment.
3. What `GetFestEntry` name does the client send, and does NOT_FOUND before choosing proceed to
   the team-pick screen?
4. Whether a missing key blocks the lobby or only the fest screen.
5. Region strings in `SelectFestScheduleRequest.region`.
