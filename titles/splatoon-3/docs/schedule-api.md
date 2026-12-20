# Splatoon 3 read API (for the shared SplatNet site)

Plain HTTP, read-only, on the container's health listener (`HEALTH_LISTEN`, `:21013`), internal
network only: `http://openpak-splatoon-3:21013`. Not routed through Traefik. Nothing here is secret
and nothing is writable. Both answers come from the same loaded rotation and fest file the game is
served from, so the site and the console agree.

## `GET /api/v1/schedule.json[?from=RFC3339][&to=RFC3339]`

Default window: from two hours ago (the running slot) to 48 h ahead. `400` on a malformed time,
`503` while no rotation is loaded.

```json
{
  "game": "s3", "generated_at": "...", "set_id": "openpak-1790000000", "valid_until": "...",
  "vs": [{"start": "...", "end": "...", "modes": [
      {"kind": "regular",        "rule": 0, "rule_name": "turf_war",    "stages": [3, 9]},
      {"kind": "bankara_series", "rule": 2, "rule_name": "tower_control","stages": [..]},
      {"kind": "bankara_open",   "rule": 4, "rule_name": "clam_blitz",  "stages": [..]},
      {"kind": "x",              "rule": 1, "rule_name": "splat_zones", "stages": [..]},
      {"kind": "league",         "rule": 3, "rule_name": "rainmaker",   "stages": [..]}]}],
  "coop":   [{"kind","id","title","start","end","shift_id","stage","boss","kuma_weapon","main_weapons","gold_border","silver_border","bronze_border"}],
  "challenges": [{"id","title","event_type_id","rule","rule_name","stages","start","end","slots":[{"start","end"}]}],
  "season": [{"start","end"}]
}
```

- `vs` is 2-hour slots. Rule ids are the public SplatNet 3 ordering: 0 turf war, 1 splat zones,
  2 tower control, 3 rainmaker, 4 clam blitz. Ranked rules per slot come from `RankedRules`, the
  same function the gRPC service uses.
- `stages` are the game's numeric stage ids; the site owns the id -> name/image table.
- `coop.kind` is `normal`, `big_run`, or `eggstra_work`. `big_run` and `eggstra_work` carry `id`, `title`, and event-specific metadata (`gold_border`/`silver_border`/`bronze_border` on `big_run`); overlapping `normal` shifts are trimmed around `big_run` windows so list 1 matches `SelectCoopSchedules`.
- `coop.main_weapons` -1 = random, `kuma_weapon` -1 = random Grizzco weapon.
- `challenges` carries upcoming/live Challenge (`LeagueSchedule`) events overlapping the requested window.
- The rotation is OpenPak-generated (not Nintendo's real rotation), renewed in memory hourly and
  rewritten to disk when it runs within 7 days of its end. `valid_until` is the end of the last slot.
- Normalised mapping for the site: `Rotation.slots[i] = {start, end, modes[]}`; `kind` maps to
  `regular | ranked(series/open) | x | league`; `coop` is a separate list.

## `GET /api/v1/fests.json`

```json
{"game": "s3", "fests": [{"id": "JUEA-00201", "state": "live", "regions": ["us"],
  "game_data": "juea-ability", "game_data_revision": "...", "teams": ["alpha","bravo","charlie"],
  "times": {"open","start","mid","end","close"}, "entries_per_team": {"alpha": 12},
  "matches": 1, "team_matches": {"alpha": 1}, "team_wins": {"alpha": 1}, "leader": "alpha"}]}
```

`state`: `scheduled` (before open, not served to consoles) | `announced` (open..start) | `live`
(start..end) | `final` (end..close) | `closed` | `unavailable` (current phase keys missing, excluded from game schedules). Empty `fests` when none is defined.

## `GET /api/v1/events.json`

Returns all configured Big Run, Eggstra Work, and Challenge definitions together with computed `phase` (`scheduled | live | results | closed`), shift/match totals, participant counts, and top recorded score:

```json
{"game": "s3", "big_runs": [...], "eggstra_works": [...], "challenges": [...]}
```

Empty arrays when none are configured.

## `GET /api/v1/leaderboards.json`

Returns zero-PII top-100 summaries of recorded Splatoon 3 leaderboard charts (X Battle, Challenges, Big Run, Eggstra Work) alongside Big Run global Golden Egg counter totals and unique contributor counts:

```json
{"game": "s3", "charts": [{"chart": "categories/BigRun/seasons/...", "total_count": 2, "top": [{"rank": 1, "tied_rank": 1, "score": 160, "nickname": "Alice", "updated_at": "..."}]}],
 "global_counters": [{"season": "counters/BigRun/seasons/...", "count": 300, "holder_count": 2, "start_time": "...", "end_time": "...", "updated_at": "..."}]}
```

Empty arrays when no scores or counters are recorded yet.

## Internal Splatfest & event management endpoints (`NPLN_FEST_ADMIN_KEY`)

When `NPLN_FEST_ADMIN_KEY` is set, the same internal listener also serves (authenticated via `X-Internal-Key`; `404` when unset):
- Splatfests: `POST /internal/v1/fests/validate`, `PUT /internal/v1/fests`, `DELETE /internal/v1/fests/{id}`, `GET /internal/v1/fests/{id}/participants` ([splatfest.md](splatfest.md)).
- Live events: `POST /internal/v1/events/validate`, `PUT /internal/v1/events`, `DELETE /internal/v1/events/{kind}/{id}`, `GET /internal/v1/events/{kind}/{id}/participants` (`Cache-Control: no-store`). See [events.md](events.md).

## Internal GesoTown gear order endpoints (`NX_INTERNAL_KEY`)

Authenticated via `X-Internal-Key` matching `NX_INTERNAL_KEY` (or `NPLN_FEST_ADMIN_KEY`), `Cache-Control: no-store`, used by OpenSplat's `/splatoon3` GesoTown & Rewards Gear Shop. `{pid}` accepts either the decimal Switch NEX principal ID emitted by OpenPak SSO (the 16-hex `baas_user_id` parsed as `uint64`) or `nx-baas`'s minted `18xxxxxxxx` PID:

- `GET /internal/v1/s3/gesotown/{pid}` — syncs newly owned `splatoon-3` items from OpenPak Rewards (`GET /internal/v1/adapter/inventory`, ETag-cached), promotes the queue if the active slot is empty, and returns `{"pid", "uid", "order": {"gear_kind", "gear_id", "main_skill", "price", "source", "label", "item_id", "game_ref", "ordered_at"} | null, "queue": [...]}`.
- `PUT /internal/v1/s3/gesotown/{pid}` — validates the order (`gear_kind` 0=Head, 1=Clothes, 2=Shoes; `price >= 1`) and writes it directly to `users/<uid>/orders/order` in `Ugcstore` when no order is active, or appends it to the persisted per-player delivery queue (`npln.blobs` kind `gesotown_queue` / fallback `gesotown_queue.json`) when an order is already pending. When the console reads `users/<uid>/orders/order`, newly redeemed Rewards items are auto-enqueued; when the console picks up or cancels the active order via `CommitDocuments(DeleteDocument)`, the next queued item is promoted immediately.
- `DELETE /internal/v1/s3/gesotown/{pid}` — cancels the active GesoTown order and immediately promotes the next queued item (if any). Optional query parameters: `?index=<n>` removes one queued item by 0-based index, `?scope=queue` clears the waiting queue while keeping the active order, and `?scope=all` clears both the active order and waiting queue.
