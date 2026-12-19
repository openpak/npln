package splatoon3

// api — JSON views and internal management endpoints on the plain health listener
// (HEALTH_LISTEN, 21013 in the container), internal network only.
//
//	GET /api/v1/schedule.json[?from=RFC3339][&to=RFC3339]
//	GET /api/v1/fests.json
//
// The schedule and fest reads are unauthenticated (read-only) so the shared SplatNet site and
// Pakka always agree with what the console is served.
//
// Internal Splatfest management routes (require NPLN_FEST_ADMIN_KEY in X-Internal-Key; answer
// 404 when the key is unset):
//
//	POST   /internal/v1/fests/validate
//	PUT    /internal/v1/fests
//	DELETE /internal/v1/fests/{id}

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/openpak/npln/titles/splatoon-3/npln"
	"github.com/openpak/npln/titles/splatoon-3/rotation"
)

// current is the rotation being served; run() stores into it and the renewal loop swaps it.
var current atomic.Pointer[rotation.File]

func routes(mux *http.ServeMux) {
	for _, method := range []string{"PUT", "POST"} {
		mux.HandleFunc(method+" /_openpak/s3/{token}", npln.ReceiveDrawing)
	}
	mux.HandleFunc("GET /_openpak/s3/dl/{token}", npln.ServeDrawing)
	mux.HandleFunc("GET /api/v1/schedule.json", serveSchedule)
	mux.HandleFunc("GET /api/v1/fests.json", serveFests)
	mux.HandleFunc("GET /api/v1/events.json", serveEvents)
	mux.HandleFunc("GET /api/v1/leaderboards.json", serveLeaderboards)
	mux.HandleFunc("POST /internal/v1/fests/validate", festAdminAuth(validateFest))
	mux.HandleFunc("PUT /internal/v1/fests", festAdminAuth(upsertFest))
	mux.HandleFunc("DELETE /internal/v1/fests/{id}", festAdminAuth(deleteFest))
	mux.HandleFunc("GET /internal/v1/fests/{id}/participants", festAdminAuth(festParticipants))
	mux.HandleFunc("POST /internal/v1/events/validate", festAdminAuth(validateEvent))
	mux.HandleFunc("PUT /internal/v1/events", festAdminAuth(upsertEvent))
	mux.HandleFunc("DELETE /internal/v1/events/{kind}/{id}", festAdminAuth(deleteEvent))
	mux.HandleFunc("GET /internal/v1/events/{kind}/{id}/participants", festAdminAuth(eventParticipants))
	mux.HandleFunc("GET /internal/v1/s3/gesotown/{pid}", gesoTownAuth(getGesoTown))
	mux.HandleFunc("PUT /internal/v1/s3/gesotown/{pid}", gesoTownAuth(putGesoTown))
	mux.HandleFunc("DELETE /internal/v1/s3/gesotown/{pid}", gesoTownAuth(deleteGesoTown))
}

var ruleNames = map[int32]string{0: "turf_war", 1: "splat_zones", 2: "tower_control", 3: "rainmaker", 4: "clam_blitz"}

type apiMode struct {
	Kind     string  `json:"kind"` // regular | bankara_series | bankara_open | x | league
	Rule     int32   `json:"rule"`
	RuleName string  `json:"rule_name"`
	Stages   []int32 `json:"stages"`
}

type apiSlot struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	Modes []apiMode `json:"modes"`
}

type apiCoop struct {
	Kind         string    `json:"kind"` // normal | big_run | eggstra_work
	ID           string    `json:"id,omitempty"`
	Title        string    `json:"title,omitempty"`
	Start        time.Time `json:"start"`
	End          time.Time `json:"end"`
	ShiftID      string    `json:"shift_id"`
	Stage        int32     `json:"stage"`
	Boss         string    `json:"boss"`
	KumaWeapon   int32     `json:"kuma_weapon"`
	Weapons      []int64   `json:"main_weapons"` // -1 = random
	GoldBorder   int64     `json:"gold_border,omitempty"`
	SilverBorder int64     `json:"silver_border,omitempty"`
	BronzeBorder int64     `json:"bronze_border,omitempty"`
}

type apiChallengeSlot struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

type apiChallenge struct {
	ID          string             `json:"id"`
	Title       string             `json:"title,omitempty"`
	EventTypeID string             `json:"event_type_id"`
	Rule        int32              `json:"rule"`
	RuleName    string             `json:"rule_name"`
	Stages      []int32            `json:"stages"`
	Start       time.Time          `json:"start"`
	End         time.Time          `json:"end"`
	Slots       []apiChallengeSlot `json:"slots"`
}

type apiSchedule struct {
	Game        string         `json:"game"`
	GeneratedAt time.Time      `json:"generated_at"`
	SetID       string         `json:"set_id"`
	ValidUntil  time.Time      `json:"valid_until"`
	Vs          []apiSlot      `json:"vs"`
	Coop        []apiCoop      `json:"coop"`
	Challenges  []apiChallenge `json:"challenges"`
	Season      []apiWindow    `json:"season"`
}

type apiWindow struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

func mode(kind string, rule int32, stages []int32) apiMode {
	return apiMode{Kind: kind, Rule: rule, RuleName: ruleNames[rule], Stages: stages}
}

func serveSchedule(w http.ResponseWriter, r *http.Request) {
	rot := current.Load()
	if rot == nil {
		http.Error(w, `{"error":"no rotation loaded"}`, http.StatusServiceUnavailable)
		return
	}
	now := time.Now().UTC()
	from, to := now.Add(-2*time.Hour), now.Add(48*time.Hour) // the running slot, and two days ahead
	for k, dst := range map[string]*time.Time{"from": &from, "to": &to} {
		if v := r.URL.Query().Get(k); v != "" {
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				http.Error(w, `{"error":"`+k+` must be RFC3339"}`, http.StatusBadRequest)
				return
			}
			*dst = t.UTC()
		}
	}
	in := func(s, e time.Time) bool { return s.Before(to) && e.After(from) }

	out := apiSchedule{Game: "s3", GeneratedAt: now, SetID: npln.SetID(rot), ValidUntil: rot.VsEnd(),
		Vs: []apiSlot{}, Coop: []apiCoop{}, Challenges: []apiChallenge{}, Season: []apiWindow{}}
	for _, v := range rot.Vs {
		if !in(v.Start, v.End) {
			continue
		}
		rr := rotation.RankedRules(v.Start)
		s := apiSlot{Start: v.Start.UTC(), End: v.End.UTC(), Modes: []apiMode{mode("regular", 0, v.Regular)}}
		for j, b := range v.Bankara {
			kind, rule := "bankara_open", b.Rule
			if j < 2 {
				rule = rr[j]
			}
			if j == 0 {
				kind = "bankara_series"
			}
			s.Modes = append(s.Modes, mode(kind, rule, b.Stages))
		}
		s.Modes = append(s.Modes, mode("x", rr[2], v.X.Stages), mode("league", rr[3], v.League.Stages))
		out.Vs = append(out.Vs, s)
	}
	for _, c := range npln.BuildCoopShifts(rot, from, to) {
		out.Coop = append(out.Coop, apiCoop{
			Kind: c.Kind, ID: c.ID, Title: c.Title,
			Start: c.Start.UTC(), End: c.End.UTC(), ShiftID: c.ShiftID,
			Stage: c.Stage, Boss: c.Boss, KumaWeapon: c.KumaWeapon, Weapons: c.MainWeapons,
			GoldBorder: c.GoldBorder, SilverBorder: c.SilverBorder, BronzeBorder: c.BronzeBorder,
		})
	}
	for _, ch := range npln.Events.ActiveChallenges(from) {
		if !in(ch.Start, ch.End) {
			continue
		}
		slots := make([]apiChallengeSlot, len(ch.Slots))
		for i, sl := range ch.Slots {
			slots[i] = apiChallengeSlot{Start: sl.Start.UTC(), End: sl.End.UTC()}
		}
		out.Challenges = append(out.Challenges, apiChallenge{
			ID: ch.ID, Title: ch.Title, EventTypeID: ch.EventTypeID,
			Rule: ch.Rule, RuleName: ruleNames[ch.Rule], Stages: ch.Stages,
			Start: ch.Start.UTC(), End: ch.End.UTC(), Slots: slots,
		})
	}
	for _, s := range rot.Season {
		if in(s.Start, s.End) {
			out.Season = append(out.Season, apiWindow{s.Start.UTC(), s.End.UTC()})
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=300")
	_ = json.NewEncoder(w).Encode(out)
}

// serveFests lists the defined Splatfests, their state now and the entries per team.
func serveFests(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=30")
	_ = json.NewEncoder(w).Encode(map[string]any{"game": "s3", "fests": npln.Fests.View(time.Now().UTC())})
}

// serveLeaderboards lists Splatoon 3 leaderboards and Big Run global counters for OpenSplat and Pakka.
func serveLeaderboards(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=30")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"game":            "s3",
		"charts":          npln.Leaderboards.View(100),
		"global_counters": npln.GlobalCounters.View(),
	})
}

func keyEqual(a, b string) bool {
	x, y := sha256.Sum256([]byte(a)), sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(x[:], y[:]) == 1
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func festAdminAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimSpace(os.Getenv("NPLN_FEST_ADMIN_KEY"))
		if key == "" {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		if !keyEqual(r.Header.Get("X-Internal-Key"), key) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		next(w, r)
	}
}

func decodeFest(w http.ResponseWriter, r *http.Request) (npln.FestDef, bool) {
	var def npln.FestDef
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	if err := dec.Decode(&def); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json: " + err.Error()})
		return def, false
	}
	return def, true
}

func validateFest(w http.ResponseWriter, r *http.Request) {
	def, ok := decodeFest(w, r)
	if !ok {
		return
	}
	def, err := npln.Fests.ValidatePublication(def)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "fest": def})
}

func upsertFest(w http.ResponseWriter, r *http.Request) {
	def, ok := decodeFest(w, r)
	if !ok {
		return
	}
	view, err := npln.Fests.Upsert(def)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, npln.ErrBadFest) {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "fest": view})
}

func deleteFest(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	removed, err := npln.Fests.Delete(id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if !removed {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}
