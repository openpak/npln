package npln

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	emit "github.com/openpak/rewards-emit"

	commonpb "github.com/openpak/npln/proto/common"
	stardew "github.com/openpak/npln/titles/stardew-valley/npln"
)

func TestFestTallyResultsKeysAndRewards(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NPLN_ROTATION", filepath.Join(dir, "rotation.json"))

	var mu sync.Mutex
	var got []map[string]any
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var in struct{ Events []map[string]any }
		_ = json.Unmarshal(b, &in)
		mu.Lock()
		got = append(got, in.Events...)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer sink.Close()
	rw := emit.New(emit.Config{URL: sink.URL, Key: "k", Source: "t", Flush: 10 * time.Millisecond})

	s := &festStore{}
	now := time.Now().UTC()
	def := FestDef{
		ID:               "JUEA-00201",
		Regions:          []string{"us"},
		GameData:         "juea-ability",
		GameDataRevision: "rev1",
		Teams:            []string{"alpha", "bravo", "charlie"},
		Keys: &FestKeys{
			NoticeKey:            "notice-k",
			StartKey:             "start-k",
			ResultWinningTeamKey: "win-k",
			TeamAlphaKey:         "alpha-k",
			TeamBravoKey:         "bravo-k",
			TeamCharlieKey:       "charlie-k",
		},
		Open:  now.Add(-4 * time.Hour),
		Start: now.Add(-3 * time.Hour),
		Mid:   now.Add(-2 * time.Hour),
		End:   now.Add(-1 * time.Hour),
		Close: now.Add(2 * time.Hour),
	}
	if _, err := s.Upsert(def); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	if _, err := s.enterWithBaas("JUEA-00201", "u-111", "0000111122223333", "alpha", "us"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.enterWithBaas("JUEA-00201", "u-222", "4444555566667777", "bravo", "us"); err != nil {
		t.Fatal(err)
	}
	// Unlinked entry (empty baas).
	if _, err := s.enter("JUEA-00201", "u-unlinked", "bravo", "us"); err != nil {
		t.Fatal(err)
	}

	strVal := func(v string) *commonpb.Value {
		return &commonpb.Value{ValueType: &commonpb.Value_StringValue{StringValue: v}}
	}
	arrVal := func(items ...string) *commonpb.Value {
		vals := make([]*commonpb.Value, 0, len(items))
		for _, it := range items {
			vals = append(vals, strVal(it))
		}
		return &commonpb.Value{ValueType: &commonpb.Value_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: vals}}}
	}
	intVal := func(n int64) *commonpb.Value {
		return &commonpb.Value{ValueType: &commonpb.Value_IntegerValue{IntegerValue: n}}
	}

	verdict := &commonpb.MapValue{Fields: map[string]*commonpb.Value{
		"fest_id": strVal("JUEA-00201"),
		"teams": {ValueType: &commonpb.Value_MapValue{MapValue: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
			"team1": arrVal("u-111"),
			"team2": arrVal("u-222", "u-unlinked"),
		}}}},
		"team_result": {ValueType: &commonpb.Value_MapValue{MapValue: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
			"team1": intVal(650),
			"team2": intVal(420),
		}}}},
	}}
	s.RecordMatch("JUEA-00201", "100_room", verdict, rw, stardew.BaasOf)
	s.RecordMatch("JUEA-00201", "100_room", verdict, rw, stardew.BaasOf) // duplicate request_id ignored

	rw.Close(context.Background())

	views := s.View(now)
	if len(views) != 1 || views[0].Matches != 1 || views[0].TeamWins["alpha"] != 1 || views[0].Leader != "alpha" || !views[0].HasKeys {
		t.Fatalf("unexpected view: %+v", views)
	}

	// Reload from disk and check participants + results + phase-gated keys.
	s2 := &festStore{}
	parts, unlinked, ok := s2.Participants("JUEA-00201", nil)
	if !ok || unlinked != 1 || len(parts) != 2 {
		t.Fatalf("participants=%+v unlinked=%d ok=%v", parts, unlinked, ok)
	}
	if _, has := s2.BuildFestResult("tenants/t/fests/JUEA-00201/result", "JUEA-00201", def.Start); has {
		t.Fatal("expected no FestResult before mid")
	}
	midRes, hasMid := s2.BuildFestResult("tenants/t/fests/JUEA-00201/result", "JUEA-00201", def.Mid)
	if !hasMid || !midRes.GetHonsaiMidterm().GetIsValid() || midRes.GetOverall() != nil {
		t.Fatalf("mid result: %v %v", hasMid, midRes)
	}
	finalRes, hasFinal := s2.BuildFestResult("tenants/t/fests/JUEA-00201/result", "JUEA-00201", def.End)
	if !hasFinal || !finalRes.GetHonsaiFinal().GetIsValid() || !finalRes.GetOverall().GetIsValid() {
		t.Fatalf("final result: %v %v", hasFinal, finalRes)
	}

	if _, kOk := s2.BuildDecryptionKey("tenants/t/fests/JUEA-00201/decryptionKey", "JUEA-00201", def.Open.Add(-time.Minute)); kOk {
		t.Fatal("expected no decryption key before open")
	}
	openK, kOk := s2.BuildDecryptionKey("tenants/t/fests/JUEA-00201/decryptionKey", "JUEA-00201", def.Open)
	if !kOk || openK.GetNoticeKey() != "notice-k" || openK.GetStartKey() != "" || openK.GetResultWinningTeamKey() != "" {
		t.Fatalf("open key phase mismatch: %+v", openK)
	}
	startK, _ := s2.BuildDecryptionKey("tenants/t/fests/JUEA-00201/decryptionKey", "JUEA-00201", def.Start)
	if startK.GetStartKey() != "start-k" || startK.GetTeamAlphaKey() != "alpha-k" || startK.GetResultWinningTeamKey() != "" {
		t.Fatalf("start key phase mismatch: %+v", startK)
	}
	endK, _ := s2.BuildDecryptionKey("tenants/t/fests/JUEA-00201/decryptionKey", "JUEA-00201", def.End)
	if endK.GetResultWinningTeamKey() != "win-k" || endK.GetWinningTeam() != "alpha" {
		t.Fatalf("end key phase mismatch: %+v", endK)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 4 {
		t.Fatalf("expected 4 events (2 linked players * 2 metrics), got %d: %v", len(got), got)
	}
	for _, ev := range got {
		if ev["metric"] == "splatfests_joined" {
			ks, _ := ev["keys"].([]any)
			if len(ks) != 1 || ks[0] != "s3:JUEA-00201" {
				t.Fatalf("unexpected join keys %v", ks)
			}
		}
	}
}
