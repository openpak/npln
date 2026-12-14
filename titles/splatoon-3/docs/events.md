# Splatoon 3 Live Events (Big Run, Eggstra Work & Challenges)

OpenPak implements Splatoon 3 (`0100C2500FC20000`) Big Run (`CoopSchedule.BigRun`), Eggstra Work (`CoopSchedule.TeamContest`), and Challenges (`LeagueSchedule`), plus the supporting `nn.npln.toyohr.v1.CoopScenario` service and `GameRecord` tag RPCs (`InitializeTag`, `GetTag`, `SelectTags`). Wire layouts and client limits are verified against Splatoon 3 v11.3.0 (`main` NSO) and descriptors in [provenance.md](provenance.md); real-hardware and Harbor online match verification remain open.

## Persistence & configuration

When `NPLN_DATABASE_URL` is configured, definitions, tallies, scenario short codes, and Challenge tags are persisted in Postgres `npln.blobs`:

| Blob kind | Key | Fallback file when DB unset | Notes |
| --- | --- | --- | --- |
| `events` | `all` | `NPLN_EVENTS_FILE` (default `events.json` next to `NPLN_ROTATION`) | Auto-imported once on startup when moving to Postgres |
| `eventtallies` | `all` | `NPLN_EVENT_TALLIES` (default `eventtallies.json` next to `NPLN_EVENTS_FILE`) | Per-event participant shift/match counts, best score, deduplicated by `request_id` |
| `coop_scenarios` | `all` | `coopscenarios.json` next to `NPLN_ROTATION` | Deterministic 16-character short codes mapped to UGC document paths |
| `league_tags` | `all` | `leaguetags.json` next to `NPLN_ROTATION` | Challenge tag records for `InitializeTag` / `GetTag` / `SelectTags` |

Account erasure (`DELETE /internal/accounts/{account_id}/data`) deletes player entries in `eventtallies`, prunes player IDs from `league_tags`, and removes `coop_scenarios` codes whose UGC document path belongs to `/users/<uid>/`.

## Validation rules & wire behaviour

### Big Run (`kind: "big_run"`)
- `stage`: Big Run stage ID from `{100, 102, 103, 104, 105, 106, 107}` (`CoopSceneInfo`).
- `boss`: `SakelienGiant`, `SakeRope`, `SakeJaw`, `Triple`, or `Random` (defaults to `SakelienGiant`).
- `main_weapons`: 4 entries (defaults to `[-1, -1, -1, -1]`).
- `kuma_weapon`: >= `-1` (defaults to `-1`), plus optional `kuma_weapons` attribute array.
- `reward_type`: `Head`, `Clothes`, or `Shoes`; `reward_gear_id` in `21000..21999`; optional `rewards` (`<= 4`).
- `gold_border`, `silver_border`, `bronze_border`: `gold >= silver >= bronze >= 1` (defaults `135 / 110 / 85`), encoded in `BigRunParams.RewardBorders` + `BigRunParams.IsSpecial`.
- Any overlapping normal Salmon Run windows in `SelectCoopSchedules` list 1 are trimmed/split around Big Runs so list 1 contains at most 10 non-overlapping shifts.

### Eggstra Work (`kind: "eggstra_work"`)
- `stage`: Salmon Run stage ID from `{1, 2, 4, 6, 7, 8, 9}`.
- `ContestParams` attributes: `SpecialAry` (length 4), `RandomAry` (length 4), `WaveAry` (length 5, each in `-1..18`).
- Emits all wire fields `1..8` of `CoopSchedule.TeamContest` in list 2 after normal/Big Run shifts (up to 5 shifts stored; results stay visible 31 days after `end`).

### Challenges (`kind: "challenge"`)
- `event_type_id`: required, 1..64 bytes (`Attributes["EventTypeId"]`).
- `rule`: `0..5` (Turf War / Ranked rules), `stages`: 2 distinct IDs in `1..26`.
- Optional `url` / `url_for_qr` <= 256 bytes (`Attributes["Url"]`, `Attributes["UrlForQr"]`).
- `slots`: 1..6 non-overlapping `[start, end]` intervals within `[event.start, event.end]`.
- `SelectLeagueSchedules` serves at most 2 stored Challenges with at most 1 live at a time.

## Rewards & referee tracking

Match verdicts reported to `Referee` (see `titles/stardew-valley/npln/referee.go`) trigger `Events.RecordVerdict` asynchronously:
- Co-op verdicts (`coop_mode` / `shift_id` matching an active or recent Big Run or Eggstra Work window) record shifts and `golden_ikura_num` scores and emit `s3_big_run_shifts` or `s3_eggstra_work_shifts` to OpenPak Rewards.
- Challenge verdicts (`league_part_id` referencing `leagueSchedules/{id}/slots/...` or `event_type_id`) record per-team participant scores and emit `s3_challenge_matches` to OpenPak Rewards.

## Internal management endpoints (`NPLN_FEST_ADMIN_KEY`)

When `NPLN_FEST_ADMIN_KEY` is set, `HEALTH_LISTEN` (`:21013`) serves (`X-Internal-Key`, constant-time SHA-256 comparison, `404` when unset, `Cache-Control: no-store` on participant exports):
- `POST /internal/v1/events/validate` — validate an `EventEnvelope` (`big_run`, `eggstra_work`, or `challenge`) with zero persistence writes
- `PUT /internal/v1/events` — validate and upsert an event definition (checks overlap with existing events)
- `DELETE /internal/v1/events/{kind}/{id}` — remove a scheduled event definition
- `GET /internal/v1/events/{kind}/{id}/participants` — return linked BAAS subjects + `unlinked` count for OpenPak Rewards grants

## Console / Harbor verification status

1. All schedule, `CoopScenario`, `GameRecord` tag, referee tally, Rewards emission, account erasure, and internal HTTP endpoints are covered by unit tests (`titles/splatoon-3/...`).
2. Live production health, `/api/v1/events.json`, `/api/v1/schedule.json`, and `/internal/v1/events/validate` are verified after deploy.
3. End-to-end Harbor/console entry into live Big Run, Eggstra Work, and Challenge lobbies and post-match referee verdict delivery on prod still require console/Harbor playtest confirmation.
