package splatoon3

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openpak/npln/titles/splatoon-3/npln"
	"github.com/openpak/npln/titles/splatoon-3/rotation"
)

func TestScheduleJSON(t *testing.T) {
	now := time.Now().UTC()
	current.Store(rotation.Generate(now, 72, 24, 1))
	defer current.Store(nil)
	rec := httptest.NewRecorder()
	serveSchedule(rec, httptest.NewRequest("GET", "/api/v1/schedule.json", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	var s apiSchedule
	if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil {
		t.Fatal(err)
	}
	if s.Game != "s3" || len(s.Vs) == 0 || len(s.Coop) == 0 || len(s.Vs[0].Modes) != 5 {
		t.Fatalf("unexpected body: %+v", s)
	}
	for _, m := range s.Vs[0].Modes[1:] {
		if m.Rule < 1 || m.Rule > 4 || len(m.Stages) != 2 {
			t.Fatalf("ranked mode %+v", m)
		}
	}
	bad := httptest.NewRecorder()
	serveSchedule(bad, httptest.NewRequest("GET", "/api/v1/schedule.json?from=x", nil))
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("bad from: %d", bad.Code)
	}
}

func TestFestAdminAPI(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NPLN_ROTATION", filepath.Join(dir, "rotation.json"))
	npln.Fests.Reset()
	defer npln.Fests.Reset()

	mux := http.NewServeMux()
	routes(mux)

	call := func(method, path, key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if key != "" {
			req.Header.Set("X-Internal-Key", key)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// Unconfigured admin key returns 404.
	if rec := call("POST", "/internal/v1/fests/validate", "anything", `{}`); rec.Code != http.StatusNotFound {
		t.Fatalf("unset key: want 404, got %d", rec.Code)
	}

	t.Setenv("NPLN_FEST_ADMIN_KEY", "s3-admin-secret")
	if rec := call("PUT", "/internal/v1/fests", "wrong", `{}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad key: want 401, got %d", rec.Code)
	}

	now := time.Now().UTC()
	payload, _ := json.Marshal(npln.FestDef{
		ID:               "JUEA-00201",
		Keys:             &npln.FestKeys{NoticeKey: "test-notice", StartKey: "test-start", TeamAlphaKey: "a", TeamBravoKey: "b", TeamCharlieKey: "c", ResultWinningTeamKey: "result"},
		Regions:          []string{"us", "eu"},
		GameData:         "juea-ability",
		GameDataRevision: "204e19c6",
		Teams:            []string{"alpha", "bravo", "charlie"},
		Open:             now.Add(-time.Hour),
		Start:            now.Add(time.Hour),
		Mid:              now.Add(2 * time.Hour),
		End:              now.Add(3 * time.Hour),
		Close:            now.Add(4 * time.Hour),
	})

	if rec := call("POST", "/internal/v1/fests/validate", "s3-admin-secret", string(payload)); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "test-notice") {
		t.Fatalf("validate: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call("POST", "/internal/v1/fests/validate", "s3-admin-secret", `{"id":"x"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad validate: %d %s", rec.Code, rec.Body.String())
	}

	if rec := call("PUT", "/internal/v1/fests", "s3-admin-secret", string(payload)); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "test-notice") {
		t.Fatalf("upsert: %d %s", rec.Code, rec.Body.String())
	}

	list := call("GET", "/api/v1/fests.json", "", "")
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), "JUEA-00201") {
		t.Fatalf("list: %d %s", list.Code, list.Body.String())
	}

	partRec := call("GET", "/internal/v1/fests/JUEA-00201/participants", "s3-admin-secret", "")
	if partRec.Code != http.StatusOK || partRec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(partRec.Body.String(), `"game":"s3"`) {
		t.Fatalf("participants: %d %s", partRec.Code, partRec.Body.String())
	}
	if rec := call("GET", "/internal/v1/fests/missing/participants", "s3-admin-secret", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("missing fest participants: want 404, got %d", rec.Code)
	}

	if rec := call("DELETE", "/internal/v1/fests/JUEA-00201", "s3-admin-secret", ""); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call("DELETE", "/internal/v1/fests/JUEA-00201", "s3-admin-secret", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("delete missing: %d %s", rec.Code, rec.Body.String())
	}
}

func TestEventsAdminAndScheduleAPI(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NPLN_ROTATION", filepath.Join(dir, "rotation.json"))
	npln.Events.Reset()
	defer npln.Events.Reset()

	now := time.Now().UTC().Truncate(time.Hour)
	current.Store(rotation.Generate(now, 72, 24, 1))
	defer current.Store(nil)

	mux := http.NewServeMux()
	routes(mux)

	call := func(method, path, key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if key != "" {
			req.Header.Set("X-Internal-Key", key)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	if rec := call("POST", "/internal/v1/events/validate", "anything", `{}`); rec.Code != http.StatusNotFound {
		t.Fatalf("unset key: want 404, got %d", rec.Code)
	}
	t.Setenv("NPLN_FEST_ADMIN_KEY", "s3-admin-secret")
	if rec := call("PUT", "/internal/v1/events", "wrong", `{}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad key: want 401, got %d", rec.Code)
	}

	brBody, _ := json.Marshal(npln.EventEnvelope{
		Kind: npln.EventKindBigRun,
		BigRun: &npln.BigRunDef{
			ID: "BR-API-1", Title: "Wahoo Big Run", Stage: 100, Boss: "Triple",
			GoldBorder: 140, SilverBorder: 115, BronzeBorder: 90, IsSpecial: true,
			Start: now.Add(-time.Hour), End: now.Add(5 * time.Hour),
		},
	})
	if rec := call("POST", "/internal/v1/events/validate", "s3-admin-secret", string(brBody)); rec.Code != http.StatusOK {
		t.Fatalf("validate big_run: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call("PUT", "/internal/v1/events", "s3-admin-secret", string(brBody)); rec.Code != http.StatusOK {
		t.Fatalf("upsert big_run: %d %s", rec.Code, rec.Body.String())
	}

	chBody, _ := json.Marshal(npln.EventEnvelope{
		Kind: npln.EventKindChallenge,
		Challenge: &npln.ChallengeDef{
			ID: "CH-API-1", Title: "Trizooka", EventTypeID: "UltraShotFestival",
			Rule: 1, Stages: []int32{1, 2},
			Start: now.Add(-time.Hour), End: now.Add(4 * time.Hour),
			Slots: []npln.ChallengeSlot{{Start: now.Add(-time.Hour), End: now.Add(2 * time.Hour)}},
		},
	})
	if rec := call("PUT", "/internal/v1/events", "s3-admin-secret", string(chBody)); rec.Code != http.StatusOK {
		t.Fatalf("upsert challenge: %d %s", rec.Code, rec.Body.String())
	}

	evRec := call("GET", "/api/v1/events.json", "", "")
	if evRec.Code != http.StatusOK || !strings.Contains(evRec.Body.String(), "BR-API-1") || !strings.Contains(evRec.Body.String(), "CH-API-1") {
		t.Fatalf("events.json: %d %s", evRec.Code, evRec.Body.String())
	}

	schedRec := call("GET", "/api/v1/schedule.json", "", "")
	if schedRec.Code != http.StatusOK || !strings.Contains(schedRec.Body.String(), `"kind":"big_run"`) || !strings.Contains(schedRec.Body.String(), `"UltraShotFestival"`) {
		t.Fatalf("schedule.json: %d %s", schedRec.Code, schedRec.Body.String())
	}

	partRec := call("GET", "/internal/v1/events/big_run/BR-API-1/participants", "s3-admin-secret", "")
	if partRec.Code != http.StatusOK || partRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("participants: %d %s", partRec.Code, partRec.Body.String())
	}
	if rec := call("DELETE", "/internal/v1/events/big_run/BR-API-1", "s3-admin-secret", ""); rec.Code != http.StatusOK {
		t.Fatalf("delete big_run: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call("DELETE", "/internal/v1/events/big_run/BR-API-1", "s3-admin-secret", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("delete missing: %d %s", rec.Code, rec.Body.String())
	}
}

func TestLeaderboardsJSON(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NPLN_ROTATION", filepath.Join(dir, "rotation.json"))
	npln.Leaderboards.Reset()
	npln.GlobalCounters.Reset()
	defer func() {
		npln.Leaderboards.Reset()
		npln.GlobalCounters.Reset()
	}()

	npln.Leaderboards.RecordScore("categories/BigRun/seasons/br-1", "u-alice", "Alice", 160)
	npln.Leaderboards.RecordScore("categories/BigRun/seasons/br-1", "u-bob", "Bob", 140)
	npln.GlobalCounters.Add("counters/BigRun/seasons/br-1", 300, []string{"u-alice", "u-bob"})

	mux := http.NewServeMux()
	routes(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/leaderboards.json", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Game           string                      `json:"game"`
		Charts         []npln.LeaderboardChartView `json:"charts"`
		GlobalCounters []npln.GlobalCounterView    `json:"global_counters"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Game != "s3" || len(out.Charts) != 1 || len(out.Charts[0].Top) != 2 || out.Charts[0].Top[0].Score != 160 {
		t.Fatalf("unexpected charts: %+v", out.Charts)
	}
	if len(out.GlobalCounters) != 1 || out.GlobalCounters[0].Count != 300 || out.GlobalCounters[0].HolderCount != 2 {
		t.Fatalf("unexpected global_counters: %+v", out.GlobalCounters)
	}
}

func TestGesoTownAPI(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NPLN_UGC_FILE", filepath.Join(dir, "ugcstore.pb"))
	t.Setenv("NX_INTERNAL_KEY", "s3-internal-secret")
	t.Setenv("NPLN_FEST_ADMIN_KEY", "")

	// Mock nx-baas identity server so PID -> BAAS -> UID resolves cleanly.
	baasSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Internal-Key") != "s3-internal-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"pid":          1800055501,
			"baas_user_id": "fedcba9876543210",
		})
	}))
	defer baasSrv.Close()
	t.Setenv("NX_INTERNAL_URL", baasSrv.URL)

	mux := http.NewServeMux()
	routes(mux)
	call := func(method, path, key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if key != "" {
			req.Header.Set("X-Internal-Key", key)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	if rec := call("GET", "/internal/v1/s3/gesotown/1800055501", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing key: got %d want 401", rec.Code)
	}
	if rec := call("GET", "/internal/v1/s3/gesotown/1800055501", "s3-internal-secret", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"order":null`) {
		t.Fatalf("initial GET: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call("PUT", "/internal/v1/s3/gesotown/1800055501", "s3-internal-secret", `{"gear_kind":1,"gear_id":5010,"main_skill":104,"price":1,"source":"rewards","label":"Forge Inkling Parka (Ninja Squid)"}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"gear_id":5010`) {
		t.Fatalf("PUT order: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call("GET", "/internal/v1/s3/gesotown/1800055501", "s3-internal-secret", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"main_skill":104`) {
		t.Fatalf("GET after PUT: %d %s", rec.Code, rec.Body.String())
	}
	// Second PUT queues behind the active order rather than replacing it.
	if rec := call("PUT", "/internal/v1/s3/gesotown/1800055501", "s3-internal-secret", `{"gear_kind":0,"gear_id":5000,"main_skill":13,"price":1,"source":"rewards","item_id":"splatoon-3-head-studio-headphones","label":"Studio Headphones (Intensify Action)"}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"gear_id":5010`) || !strings.Contains(rec.Body.String(), `"queue":[`) || !strings.Contains(rec.Body.String(), `"gear_id":5000`) {
		t.Fatalf("second PUT should queue: %d %s", rec.Code, rec.Body.String())
	}
	// Bad queue index returns 400.
	if rec := call("DELETE", "/internal/v1/s3/gesotown/1800055501?index=9", "s3-internal-secret", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("out-of-range DELETE index: got %d want 400", rec.Code)
	}
	// DELETE active promotes queued item 5000.
	if rec := call("DELETE", "/internal/v1/s3/gesotown/1800055501", "s3-internal-secret", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"gear_id":5000`) {
		t.Fatalf("DELETE active should promote queued order: %d %s", rec.Code, rec.Body.String())
	}
	// DELETE final active leaves order:null.
	if rec := call("DELETE", "/internal/v1/s3/gesotown/1800055501", "s3-internal-secret", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"order":null`) {
		t.Fatalf("DELETE final order: %d %s", rec.Code, rec.Body.String())
	}
}

func TestGesoTownAPISSOPrincipalID(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NPLN_UGC_FILE", filepath.Join(dir, "ugcstore.pb"))
	t.Setenv("NX_INTERNAL_KEY", "s3-internal-secret")
	t.Setenv("NPLN_FEST_ADMIN_KEY", "")

	// Mock nx-baas that only recognizes the minted PID or the 16-hex baas_user_id.
	// 0x0123456789abcdef == 81985529216486895 (what OpenPak SSO emits as switch_pid).
	const (
		mintedPID uint64 = 1800077701
		baasHex          = "0123456789abcdef"
		ssoPID           = "81985529216486895"
	)
	baasSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Internal-Key") != "s3-internal-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var q struct {
			PID        uint64 `json:"pid"`
			BaasUserID string `json:"baas_user_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&q)
		if q.PID == mintedPID || q.BaasUserID == baasHex {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"pid":          mintedPID,
				"baas_user_id": baasHex,
			})
			return
		}
		http.Error(w, `{"error":"unknown pid"}`, http.StatusNotFound)
	}))
	defer baasSrv.Close()
	t.Setenv("NX_INTERNAL_URL", baasSrv.URL)

	mux := http.NewServeMux()
	routes(mux)
	call := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("X-Internal-Key", "s3-internal-secret")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// Unknown PID still returns 404.
	if rec := call("GET", "/internal/v1/s3/gesotown/999999", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown pid: got %d want 404 (%s)", rec.Code, rec.Body.String())
	}

	// Order placed via SSO decimal baas_user_id resolves and shares state with the minted PID.
	if rec := call("PUT", "/internal/v1/s3/gesotown/"+ssoPID, `{"gear_kind":1,"gear_id":1000,"main_skill":1,"price":1,"source":"rewards","label":"White Tee"}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"gear_id":1000`) {
		t.Fatalf("PUT via ssoPID: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call("GET", "/internal/v1/s3/gesotown/1800077701", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"gear_id":1000`) {
		t.Fatalf("GET via mintedPID should see same order: %d %s", rec.Code, rec.Body.String())
	}
}
