package npln

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	toyohrpb "github.com/openpak/npln/proto/toyohr/v1"
)

func TestFestFlow(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NPLN_JWT_KEY", filepath.Join(dir, "k.key"))
	t.Setenv("NPLN_ROTATION", filepath.Join(dir, "rotation.json"))
	Fests = &festStore{}
	f := &fest{}
	now := time.Now().UTC()
	tok := mintAccessToken(0x1234, Tenant+"/users/u-abc", Tenant)
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+tok))

	// No file: future-dated idle schedule so the client enters FestState::None (1) and loads the
	// Lobby FestNone layer (DObj_VSLobbyScreen / DObj_VSLobbyScreenSignage); entry still refused.
	r, _ := f.SelectFestSchedule(ctx, &toyohrpb.SelectFestScheduleRequest{Region: "US", Target: "default"})
	assertIdleFestSchedule(t, r.GetSchedule(), Tenant, now)
	req := &toyohrpb.CreateFestEntryRequest{Parent: Tenant + "/fests/F1", FestEntry: &toyohrpb.FestEntry{FestTeam: "alpha", FestRegion: "us"}}
	if _, err := f.CreateFestEntry(ctx, req); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("want FAILED_PRECONDITION, got %v", err)
	}
	idleReq := &toyohrpb.CreateFestEntryRequest{Parent: Tenant + "/fests/" + idleFestID, FestEntry: &toyohrpb.FestEntry{FestTeam: "alpha", FestRegion: "US"}}
	if _, err := f.CreateFestEntry(ctx, idleReq); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("want FAILED_PRECONDITION for idle fest, got %v", err)
	}

	def := map[string]any{"fests": []festDef{
		{ID: "F1", Keys: &FestKeys{NoticeKey: "test-notice", StartKey: "test-start", TeamAlphaKey: "a", TeamBravoKey: "b", TeamCharlieKey: "c", ResultWinningTeamKey: "result"}, Teams: []string{"alpha", "bravo"}, GameData: "res", GameDataRevision: "rev", Regions: []string{"us"},
			Open: now.Add(-3 * time.Hour), Start: now.Add(-2 * time.Hour), Mid: now.Add(time.Hour), End: now.Add(2 * time.Hour), Close: now.Add(3 * time.Hour)},
		{ID: "BAD", Open: now, Start: now, Mid: now, End: now, Close: now},
	}}
	b, _ := json.Marshal(def)
	os.WriteFile(filepath.Join(dir, "fests.json"), b, 0o644)

	r, _ = f.SelectFestSchedule(ctx, &toyohrpb.SelectFestScheduleRequest{Region: "us"})
	s := r.GetSchedule()
	if s == nil || s.GetFest() != Tenant+"/fests/F1" || s.GetFestGameData() != "res" || s.GetTimetable().GetMidTime() == nil {
		t.Fatalf("schedule: %v", s)
	}
	if r, _ := f.SelectFestSchedule(ctx, &toyohrpb.SelectFestScheduleRequest{Region: "eu"}); r.GetSchedule().GetFest() != Tenant+"/fests/"+idleFestID {
		t.Fatalf("eu got a non-idle fest: %v", r.GetSchedule())
	}
	req.FestEntry.FestTeam = "zulu"
	if _, err := f.CreateFestEntry(ctx, req); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("bad team: %v", err)
	}
	req.FestEntry.FestTeam = "bravo"
	e, err := f.CreateFestEntry(ctx, req)
	if err != nil || e.GetFestTeam() != "bravo" {
		t.Fatalf("entry: %v %v", e, err)
	}
	req.FestEntry.FestTeam = "alpha" // first choice wins
	if e, _ = f.CreateFestEntry(ctx, req); e.GetFestTeam() != "bravo" {
		t.Fatal("entry changed")
	}
	// Survives a restart.
	Fests = &festStore{}
	if got, ok := Fests.entry("F1", "u-abc"); !ok || got.Team != "bravo" {
		t.Fatalf("not persisted: %v", got)
	}
	if v := Fests.View(now); len(v) != 1 || v[0].State != festLive || v[0].Entries["bravo"] != 1 {
		t.Fatalf("view: %+v", v)
	}
}

func TestFestAdminUpsertAndDelete(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NPLN_ROTATION", filepath.Join(dir, "rotation.json"))
	s := &festStore{}
	now := time.Now().UTC()

	bad := FestDef{ID: "F2", Teams: []string{"alpha"}, GameData: "gd", GameDataRevision: "rev",
		Open: now, Start: now.Add(time.Hour), Mid: now.Add(2 * time.Hour), End: now.Add(3 * time.Hour), Close: now.Add(4 * time.Hour)}
	if _, err := s.Upsert(bad); err == nil {
		t.Fatal("expected team count error")
	}

	good := FestDef{
		ID:               "JUEA-00201",
		Keys:             &FestKeys{NoticeKey: "test-notice", StartKey: "test-start", TeamAlphaKey: "a", TeamBravoKey: "b", TeamCharlieKey: "c", ResultWinningTeamKey: "result"},
		Regions:          []string{"US", "eu"},
		GameData:         "juea-ability",
		GameDataRevision: "204e19c6",
		Teams:            []string{"alpha", "bravo", "charlie"},
		Open:             now.Add(-time.Hour),
		Start:            now.Add(time.Hour),
		Mid:              now.Add(2 * time.Hour),
		End:              now.Add(3 * time.Hour),
		Close:            now.Add(4 * time.Hour),
	}
	v, err := s.Upsert(good)
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if v.ID != "JUEA-00201" || v.State != festAnnounced || len(v.Regions) != 2 || v.Regions[0] != "us" {
		t.Fatalf("unexpected view: %+v", v)
	}

	// Update existing definition in place and confirm restart reload sees it.
	good.Teams = []string{"alpha", "bravo"}
	good.Keys = nil // Schedule-only edit from the publisher.
	good.End = good.End.Add(10 * time.Minute)
	if dry, err := s.ValidatePublication(good); err != nil || dry.Keys != nil {
		t.Fatal("dry run failed or returned secret material")
	}
	for _, field := range []string{"id", "pack", "revision", "empty"} {
		bad := good
		switch field {
		case "id":
			bad.ID += "-different"
		case "pack":
			bad.GameData += "-different"
		case "revision":
			bad.GameDataRevision += "-different"
		case "empty":
			bad.Keys = &FestKeys{}
		}
		if _, err := s.ValidatePublication(bad); err == nil {
			t.Fatalf("dry run accepted %s", field)
		}
		if _, err := s.Upsert(bad); err == nil {
			t.Fatalf("saved %s", field)
		}
	}
	if _, err := s.Upsert(good); err != nil {
		t.Fatalf("update upsert: %v", err)
	}
	s2 := &festStore{}
	views := s2.View(now)
	if len(views) != 1 || len(views[0].Teams) != 2 {
		t.Fatalf("reloaded views: %+v", views)
	}

	restored := s2.byID(good.ID)
	if restored == nil || !restored.End.Equal(good.End) || restored.Keys == nil || restored.Keys.NoticeKey != "test-notice" || restored.Keys.ResultWinningTeamKey != "result" {
		t.Fatal("reschedule lost keys or failed to persist time")
	}
	removed, err := s2.Delete("JUEA-00201")
	if err != nil || !removed {
		t.Fatalf("delete: %v %v", removed, err)
	}
	if removed, err := s2.Delete("missing"); err != nil || removed {
		t.Fatalf("delete missing: %v %v", removed, err)
	}
	s3 := &festStore{}
	if views := s3.View(now); len(views) != 0 {
		t.Fatalf("expected empty after delete, got %+v", views)
	}
}

func TestFestUnavailablePackDoesNotBlockRegularLobby(t *testing.T) {
	t.Setenv("NPLN_ROTATION", filepath.Join(t.TempDir(), "rotation.json"))
	now := time.Now().UTC()
	d := FestDef{ID: "F1", GameData: "pack", GameDataRevision: "rev", Teams: []string{"a", "b", "c"}, Open: now.Add(-time.Hour), Start: now.Add(time.Hour), Mid: now.Add(2 * time.Hour), End: now.Add(3 * time.Hour), Close: now.Add(4 * time.Hour)}
	previous := Fests
	defer func() { Fests = previous }()
	Fests = &festStore{loaded: true, dbBacked: true, defs: []FestDef{d}}
	f := &fest{}
	ctx := context.Background()
	for _, keys := range []*FestKeys{nil, {NoticeKey: "  "}, {StartKey: "only"}} {
		Fests.defs[0].Keys = keys
		if views := Fests.View(now); len(views) != 1 || views[0].State != festUnavailable {
			t.Fatal("incomplete event must remain visible for repair without triggering notices")
		}
		r, err := f.SelectFestSchedule(ctx, &toyohrpb.SelectFestScheduleRequest{Region: "eu"})
		if err != nil {
			t.Fatalf("SelectFestSchedule err: %v", err)
		}
		assertIdleFestSchedule(t, r.GetSchedule(), Tenant, now)
		if _, err := f.CreateFestEntry(ctx, &toyohrpb.CreateFestEntryRequest{Parent: Tenant + "/fests/F1"}); status.Code(err) != codes.FailedPrecondition {
			t.Fatal("cached entry not blocked", err)
		}
	}
	d.Keys = &FestKeys{NoticeKey: "n"}
	Fests.defs = append(Fests.defs, d)
	Fests.defs[1].ID = "ready"
	Fests.defs[1].End = now.Add(210 * time.Minute)
	if got := Fests.active(now, "eu"); got == nil || got.ID != "ready" {
		t.Fatal("unavailable event hid valid announcement")
	}
	if Fests.active(d.Start, "eu") != nil {
		t.Fatal("incomplete start keys served")
	}
	d.Keys.StartKey = "start"
	d.Keys.TeamAlphaKey = "a"
	d.Keys.TeamBravoKey = "b"
	if d.readyAt(d.Start) {
		t.Fatal("missing third team key")
	}
	d.Keys.TeamCharlieKey = "c"
	if !d.readyAt(d.Start) || d.readyAt(d.End) {
		t.Fatal("incorrect phase boundary")
	}
	d.Keys.ResultWinningTeamKey = "r"
	if !d.readyAt(d.End) {
		t.Fatal("completed pack not ready")
	}
}

func TestFestResultNameParsing(t *testing.T) {
	cases := map[string]string{
		Tenant + "/festResults/JUEA-00201":       "JUEA-00201",
		"tenants/current/festResults/OPAK-02101": "OPAK-02101",
		Tenant + "/fests/JUEA-00201/result":      "JUEA-00201",
		Tenant + "/festSchedules/JUEA-00201":     "",
		"":                                       "",
	}
	for in, want := range cases {
		if got := festOfResultName(in); got != want {
			t.Fatalf("festOfResultName(%q) = %q, want %q", in, got, want)
		}
	}
}

func assertIdleFestSchedule(t *testing.T, s *toyohrpb.FestSchedule, tenant string, now time.Time) {
	t.Helper()
	if s == nil {
		t.Fatal("expected idle FestSchedule, got nil")
	}
	if s.GetName() != tenant+"/festSchedules/"+idleFestID {
		t.Fatalf("idle schedule name = %q, want %q", s.GetName(), tenant+"/festSchedules/"+idleFestID)
	}
	if s.GetFest() != tenant+"/fests/"+idleFestID {
		t.Fatalf("idle schedule fest = %q, want %q", s.GetFest(), tenant+"/fests/"+idleFestID)
	}
	if s.GetFestGameData() != "" || s.GetFestGameDataRevision() != "" {
		t.Fatalf("idle schedule must not reference a BCAT pack, got %q/%q", s.GetFestGameData(), s.GetFestGameDataRevision())
	}
	tt := s.GetTimetable()
	if tt == nil {
		t.Fatal("idle schedule missing timetable")
	}
	open := tt.GetOpenTime().AsTime()
	start := tt.GetStartTime().AsTime()
	mid := tt.GetMidTime().AsTime()
	end := tt.GetEndTime().AsTime()
	closeAt := tt.GetCloseTime().AsTime()
	if !open.After(now) {
		t.Fatalf("idle open_time %v must be after now %v so client enters FestState::None without RPC/BCAT fetches", open, now)
	}
	if !(open.Before(start) && start.Before(mid) && mid.Before(end) && end.Before(closeAt)) {
		t.Fatalf("idle timetable not strictly ordered: open=%v start=%v mid=%v end=%v close=%v", open, start, mid, end, closeAt)
	}
	if len(s.GetFestRegions()) != 4 || len(s.GetFestPublishments()) != 4 {
		t.Fatalf("idle schedule regions/publishments = %v / %d, want 4", s.GetFestRegions(), len(s.GetFestPublishments()))
	}
}
