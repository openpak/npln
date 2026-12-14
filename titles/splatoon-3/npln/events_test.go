package npln

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	emit "github.com/openpak/rewards-emit"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonpb "github.com/openpak/npln/proto/common"
	toyohrpb "github.com/openpak/npln/proto/toyohr/v1"
	"github.com/openpak/npln/titles/splatoon-3/rotation"
)

func TestEventsValidationAndSchedules(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NPLN_ROTATION", filepath.Join(dir, "rotation.json"))
	Events.Reset()
	defer Events.Reset()

	now := time.Now().UTC().Truncate(time.Hour)
	badCases := []struct {
		name string
		env  EventEnvelope
	}{
		{
			name: "big_run bad stage",
			env: EventEnvelope{Kind: EventKindBigRun, BigRun: &BigRunDef{
				ID: "br1", Stage: 1, Start: now, End: now.Add(2 * time.Hour),
			}},
		},
		{
			name: "big_run bad boss",
			env: EventEnvelope{Kind: EventKindBigRun, BigRun: &BigRunDef{
				ID: "br1", Stage: 100, Boss: "UnknownBoss", Start: now, End: now.Add(2 * time.Hour),
			}},
		},
		{
			name: "big_run bad borders",
			env: EventEnvelope{Kind: EventKindBigRun, BigRun: &BigRunDef{
				ID: "br1", Stage: 100, GoldBorder: 80, SilverBorder: 90, BronzeBorder: 85,
				Start: now, End: now.Add(2 * time.Hour),
			}},
		},
		{
			name: "eggstra bad wave code",
			env: EventEnvelope{Kind: EventKindEggstraWork, EggstraWork: &EggstraWorkDef{
				ID: "ew1", Stage: 1, SpecialAry: []int64{1, 2, 3, 4}, RandomAry: []int64{1, 2, 3, 4},
				WaveAry: []int64{0, 1, 2, 3, 19}, Start: now, End: now.Add(2 * time.Hour),
			}},
		},
		{
			name: "challenge 7 slots",
			env: EventEnvelope{Kind: EventKindChallenge, Challenge: &ChallengeDef{
				ID: "ch1", EventTypeID: "EventTypeA", Rule: 1, Stages: []int32{1, 2},
				Start: now, End: now.Add(24 * time.Hour),
				Slots: []ChallengeSlot{
					{now, now.Add(time.Hour)}, {now.Add(2 * time.Hour), now.Add(3 * time.Hour)},
					{now.Add(4 * time.Hour), now.Add(5 * time.Hour)}, {now.Add(6 * time.Hour), now.Add(7 * time.Hour)},
					{now.Add(8 * time.Hour), now.Add(9 * time.Hour)}, {now.Add(10 * time.Hour), now.Add(11 * time.Hour)},
					{now.Add(12 * time.Hour), now.Add(13 * time.Hour)},
				},
			}},
		},
		{
			name: "challenge empty event type",
			env: EventEnvelope{Kind: EventKindChallenge, Challenge: &ChallengeDef{
				ID: "ch1", EventTypeID: "", Rule: 1, Stages: []int32{1, 2},
				Start: now, End: now.Add(2 * time.Hour),
				Slots: []ChallengeSlot{{now, now.Add(2 * time.Hour)}},
			}},
		},
	}
	for _, tc := range badCases {
		if err := Events.ValidateEnvelope(tc.env); err == nil {
			t.Fatalf("%s: expected error", tc.name)
		}
	}

	br := EventEnvelope{Kind: EventKindBigRun, BigRun: &BigRunDef{
		ID: "BR-1", Title: "Wahoo Big Run", Stage: 100, Boss: "Triple",
		MainWeapons: []int64{-1, -1, -1, -1}, KumaWeapon: -1,
		RewardType: "Head", RewardGearID: 21010, Rewards: []int64{101, 102},
		GoldBorder: 140, SilverBorder: 115, BronzeBorder: 90, IsSpecial: true,
		Start: now.Add(-1 * time.Hour), End: now.Add(12 * time.Hour),
	}}
	if _, err := Events.Upsert(br); err != nil {
		t.Fatalf("upsert big run: %v", err)
	}

	// Overlapping Big Run is rejected.
	if err := Events.ValidateEnvelope(EventEnvelope{Kind: EventKindBigRun, BigRun: &BigRunDef{
		ID: "BR-2", Stage: 102, Start: now, End: now.Add(6 * time.Hour),
	}}); err == nil {
		t.Fatal("expected overlap error")
	}

	ew := EventEnvelope{Kind: EventKindEggstraWork, EggstraWork: &EggstraWorkDef{
		ID: "EW-1", Title: "Sockeye Eggstra", Stage: 2, Boss: "SakelienGiant",
		MainWeapons: []int64{10, 20, 30, 40}, KumaWeapon: -1,
		SpecialAry: []int64{1, 2, 3, 4}, RandomAry: []int64{101, 102, 103, 104},
		WaveAry: []int64{0, 1, 2, 3, 4},
		Start:   now.Add(2 * time.Hour), End: now.Add(26 * time.Hour),
	}}
	if _, err := Events.Upsert(ew); err != nil {
		t.Fatalf("upsert eggstra work: %v", err)
	}

	ch := EventEnvelope{Kind: EventKindChallenge, Challenge: &ChallengeDef{
		ID: "CH-1", Title: "Too Many Trizookas!", EventTypeID: "UltraShotFestival",
		Rule: 1, Stages: []int32{1, 2}, URL: "https://openpak.org",
		Start: now.Add(-1 * time.Hour), End: now.Add(5 * time.Hour),
		Slots: []ChallengeSlot{
			{now.Add(-1 * time.Hour), now.Add(1 * time.Hour)},
			{now.Add(3 * time.Hour), now.Add(5 * time.Hour)},
		},
	}}
	if _, err := Events.Upsert(ch); err != nil {
		t.Fatalf("upsert challenge: %v", err)
	}

	var cur atomic.Pointer[rotation.File]
	cur.Store(rotation.Generate(now, 72, rotation.DefaultStages, 1))
	srv := &scheduleServer{cur: &cur}
	ctx := context.Background()
	at := timestamppb.New(now)

	coopResp, err := srv.SelectCoopSchedules(ctx, &toyohrpb.SelectCoopSchedulesRequest{
		Target: "tenants/current/targets/default", CurrentTime: at,
	})
	if err != nil {
		t.Fatalf("SelectCoopSchedules: %v", err)
	}
	var list1 []*toyohrpb.CoopSchedule
	var seenBR, seenEW bool
	for _, sc := range coopResp.GetSchedules() {
		if sc.GetBigRun() != nil {
			seenBR = true
			list1 = append(list1, sc)
			borders := sc.GetBigRun().GetAttributes().GetFields()["BigRunParams"].GetMapValue().GetFields()["RewardBorders"].GetMapValue().GetFields()
			if borders["Gold"].GetIntegerValue() != 140 || borders["Silver"].GetIntegerValue() != 115 || borders["Bronze"].GetIntegerValue() != 90 {
				t.Fatalf("bad BigRun RewardBorders: %v", borders)
			}
			if !sc.GetBigRun().GetAttributes().GetFields()["BigRunParams"].GetMapValue().GetFields()["IsSpecial"].GetBooleanValue() {
				t.Fatal("expected IsSpecial=true")
			}
		} else if sc.GetNormal() != nil {
			list1 = append(list1, sc)
		} else if sc.GetTeamContest() != nil {
			seenEW = true
			cp := sc.GetTeamContest().GetAttributes().GetFields()["ContestParams"].GetMapValue().GetFields()
			if len(cp["WaveAry"].GetArrayValue().GetValues()) != 5 || len(cp["SpecialAry"].GetArrayValue().GetValues()) != 4 {
				t.Fatalf("bad ContestParams: %v", cp)
			}
		}
	}
	if !seenBR || !seenEW {
		t.Fatalf("missing event in SelectCoopSchedules: br=%v ew=%v", seenBR, seenEW)
	}
	if len(list1) > 10 {
		t.Fatalf("list1 too long: %d", len(list1))
	}
	for i := 1; i < len(list1); i++ {
		if list1[i].GetStartTime().AsTime().Before(list1[i-1].GetEndTime().AsTime()) {
			t.Fatalf("list1 overlaps at %d: %v vs %v", i, list1[i-1].GetEndTime().AsTime(), list1[i].GetStartTime().AsTime())
		}
	}

	leagueResp, err := srv.SelectLeagueSchedules(ctx, &toyohrpb.SelectLeagueSchedulesRequest{
		Target: "tenants/current/targets/default", CurrentTime: at,
	})
	if err != nil {
		t.Fatalf("SelectLeagueSchedules: %v", err)
	}
	if len(leagueResp.GetSchedules()) != 1 {
		t.Fatalf("want 1 league schedule, got %d", len(leagueResp.GetSchedules()))
	}
	ls := leagueResp.GetSchedules()[0]
	if ls.GetAttributes().GetFields()["EventTypeId"].GetStringValue() != "UltraShotFestival" || len(ls.GetSlots()) != 2 {
		t.Fatalf("unexpected league schedule: %+v", ls)
	}

	// Survives restart via file persistence.
	Events.Reset()
	v := Events.View(now)
	if len(v.BigRuns) != 1 || len(v.EggstraWorks) != 1 || len(v.Challenges) != 1 {
		t.Fatalf("reload view mismatch: %+v", v)
	}
}

func TestCoopScenarioAndLeagueTagRPCs(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NPLN_JWT_KEY", filepath.Join(dir, "k.pem"))
	t.Setenv("NPLN_ROTATION", filepath.Join(dir, "rotation.json"))

	ugc := newUGCStore(filepath.Join(dir, "ugc.pb"))
	docPath := "services/CoopScenario/users/u-me/Scenario/01"
	ugc.put(docPath, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"seed": iv(42)}})
	ctx := bearerCtx(1, "u-me")

	cs := newCoopScenarioServer(ugc)
	if _, err := cs.RegisterDocument(context.Background(), &toyohrpb.CoopScenarioRegisterDocumentRequest{Name: Tenant + "/documents/" + docPath}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("expected Unauthenticated, got %v", err)
	}
	reg, err := cs.RegisterDocument(ctx, &toyohrpb.CoopScenarioRegisterDocumentRequest{Name: Tenant + "/documents/" + docPath})
	if err != nil || reg.GetCode().GetName() == "" {
		t.Fatalf("RegisterDocument: %v %v", reg, err)
	}
	res, err := cs.ResolveCoopScenarioCode(ctx, &toyohrpb.ResolveCoopScenarioCodeRequest{Name: reg.GetCode().GetName()})
	if err != nil || res.GetDocument().GetFields().GetFields()["seed"].GetIntegerValue() != 42 {
		t.Fatalf("ResolveCoopScenarioCode: %v %v", res, err)
	}
	if _, err := cs.ResolveCoopScenarioCode(ctx, &toyohrpb.ResolveCoopScenarioCodeRequest{Name: Tenant + "/coopScenarioCodes/MISSING"}); status.Code(err) != codes.NotFound || len(status.Convert(err).Details()) == 0 {
		t.Fatalf("expected NotFound with NError details, got %v", err)
	}

	gr := newGameRecord(ugc)
	if _, err := gr.InitializeTag(ctx, &toyohrpb.InitializeTagRequest{
		Tenant: Tenant, Users: []string{Tenant + "/users/u-me"}, LeagueSchedule: Tenant + "/targets/default/leagueSchedules/CH-1", GameRule: 1,
	}); err != nil {
		t.Fatalf("InitializeTag: %v", err)
	}
	var tagID string
	for id := range gr.tags {
		tagID = id
	}
	if _, err := gr.GetTag(ctx, &toyohrpb.GetTagRequest{Name: Tenant + "/tags/" + tagID}); err != nil {
		t.Fatalf("GetTag: %v", err)
	}
	if _, err := gr.SelectTags(ctx, &toyohrpb.SelectTagsRequest{Tenant: Tenant, User: Tenant + "/users/u-me"}); err != nil {
		t.Fatalf("SelectTags: %v", err)
	}
	if n, err := gr.eraseUsers(map[string]bool{"u-me": true}); err != nil || n != 1 {
		t.Fatalf("eraseUsers tags: n=%d err=%v", n, err)
	}
	if _, err := gr.GetTag(ctx, &toyohrpb.GetTagRequest{Name: Tenant + "/tags/" + tagID}); status.Code(err) != codes.NotFound || len(status.Convert(err).Details()) == 0 {
		t.Fatalf("expected tag deleted with NError details, got %v", err)
	}
}

func TestEventsVerdictsAndRewards(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NPLN_ROTATION", filepath.Join(dir, "rotation.json"))
	Events.Reset()
	defer Events.Reset()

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

	now := time.Now().UTC()
	br := BigRunDef{ID: "BR-T1", Stage: 100, Start: now.Add(-time.Hour), End: now.Add(time.Hour)}
	ew := EggstraWorkDef{
		ID: "EW-T1", Stage: 1, SpecialAry: []int64{1, 2, 3, 4}, RandomAry: []int64{1, 2, 3, 4}, WaveAry: []int64{0, 1, 2, 3, 4},
		Start: now.Add(-time.Hour), End: now.Add(time.Hour),
	}
	ch := ChallengeDef{
		ID: "CH-T1", EventTypeID: "UltraShot", Rule: 1, Stages: []int32{1, 2},
		Start: now.Add(-time.Hour), End: now.Add(time.Hour),
		Slots: []ChallengeSlot{{now.Add(-time.Hour), now.Add(time.Hour)}},
	}
	_, _ = Events.Upsert(EventEnvelope{Kind: EventKindBigRun, BigRun: &br})
	_, _ = Events.Upsert(EventEnvelope{Kind: EventKindEggstraWork, EggstraWork: &ew})
	_, _ = Events.Upsert(EventEnvelope{Kind: EventKindChallenge, Challenge: &ch})

	resolve := func(uid string) string {
		if uid == "u-1" {
			return "0000111122223333"
		}
		return ""
	}

	// Big Run verdict (plus duplicate request_id ignored).
	brVerdict := &commonpb.MapValue{Fields: map[string]*commonpb.Value{
		"coop_mode":        sv("BigRun"),
		"shift_id":         sv(br.ShiftID()),
		"golden_ikura_num": iv(142),
		"users":            arrVal(sv("u-1"), sv("u-unlinked")),
	}}
	Events.RecordVerdict("req-br-1", brVerdict, rw, resolve)
	Events.RecordVerdict("req-br-1", brVerdict, rw, resolve)

	// Eggstra Work verdict.
	ewVerdict := &commonpb.MapValue{Fields: map[string]*commonpb.Value{
		"coop_mode":        sv("TeamContest"),
		"shift_id":         sv(ew.ShiftID()),
		"golden_ikura_num": iv(188),
		"users":            arrVal(sv("u-1")),
	}}
	Events.RecordVerdict("req-ew-1", ewVerdict, rw, resolve)

	// Challenge verdict.
	chVerdict := &commonpb.MapValue{Fields: map[string]*commonpb.Value{
		"league_part_id": sv("tenants/t-dce9377b-lp1/targets/default/leagueSchedules/CH-T1/slots/1"),
		"teams":          mapVal(map[string]*commonpb.Value{"team1": arrVal(sv("u-1")), "team2": arrVal(sv("u-unlinked"))}),
		"team_result":    mapVal(map[string]*commonpb.Value{"team1": iv(100), "team2": iv(50)}),
	}}
	Events.RecordVerdict("req-ch-1", chVerdict, rw, resolve)

	rw.Close(context.Background())
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 3 {
		t.Fatalf("want 3 rewards events, got %d: %+v", len(got), got)
	}
	metrics := map[string]bool{}
	for _, ev := range got {
		metrics[ev["metric"].(string)] = true
	}
	for _, want := range []string{"s3_big_run_shifts", "s3_eggstra_work_shifts", "s3_challenge_matches"} {
		if !metrics[want] {
			t.Fatalf("missing metric %q in %+v", want, got)
		}
	}

	parts, unlinked, ok := Events.Participants(EventKindBigRun, "BR-T1", resolve)
	if !ok || len(parts) != 1 || parts[0].BestScore != 142 || unlinked != 1 {
		t.Fatalf("big run participants: ok=%v parts=%+v unlinked=%d", ok, parts, unlinked)
	}
	if _, err := Events.eraseUsers(map[string]bool{"u-1": true}); err != nil {
		t.Fatalf("erase: %v", err)
	}
	partsAfter, _, _ := Events.Participants(EventKindBigRun, "BR-T1", resolve)
	if len(partsAfter) != 0 {
		t.Fatalf("expected u-1 erased from participants: %+v", partsAfter)
	}
}
