package npln

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	emit "github.com/openpak/rewards-emit"
	"google.golang.org/grpc/metadata"

	commonpb "github.com/openpak/npln/proto/common"
	toyohrpb "github.com/openpak/npln/proto/toyohr/v1"
	ugcpb "github.com/openpak/npln/proto/ugcstore/v1"
)

type capturedEvent struct {
	ID     string `json:"id"`
	Metric string `json:"metric"`
	Delta  int    `json:"delta"`
}

func newTestRewardsSink(t *testing.T) (*emit.Client, func() []capturedEvent) {
	t.Helper()
	var mu sync.Mutex
	var got []capturedEvent
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Events []capturedEvent `json:"events"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err == nil {
			mu.Lock()
			got = append(got, body.Events...)
			mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srv.Close)

	cli := emit.New(emit.Config{
		URL:    srv.URL,
		Key:    "test-key",
		Source: "npln-splatoon-3-test",
	})
	t.Cleanup(func() { cli.Close(context.Background()) })

	return cli, func() []capturedEvent {
		// Wait briefly for async emitter flush.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			n := len(got)
			mu.Unlock()
			if n > 0 {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		time.Sleep(40 * time.Millisecond)
		mu.Lock()
		defer mu.Unlock()
		out := make([]capturedEvent, len(got))
		copy(out, got)
		return out
	}
}

func TestGesoTownOrderLifecycleAndPickupReward(t *testing.T) {
	dir := t.TempDir()
	store := newUGCStore(filepath.Join(dir, "ugcstore.pb"))
	ugcStores.Lock()
	prevStores := ugcStores.list
	ugcStores.list = []*ugcStore{store}
	ugcStores.Unlock()
	t.Cleanup(func() {
		ugcStores.Lock()
		ugcStores.list = prevStores
		ugcStores.Unlock()
	})

	const pid uint64 = 1800099901
	const baas = "abcdef0123456789"
	uid := userID(baas)
	rememberUserIdentity(pid, uid, baas)

	cli, events := newTestRewardsSink(t)
	prevRewards := s3Rewards
	s3Rewards = cli
	t.Cleanup(func() { s3Rewards = prevRewards })

	prevTrust := trustUIDMetadata
	trustUIDMetadata = true
	t.Cleanup(func() { trustUIDMetadata = prevTrust })

	// Initially empty.
	st, err := GetGesoTownOrder(pid)
	if err != nil {
		t.Fatalf("GetGesoTownOrder: %v", err)
	}
	if st.Order != nil {
		t.Fatalf("expected nil order initially, got %+v", st.Order)
	}

	// Reject price 0 (Splatoon 3 ignores Price <= 0) and invalid main skill.
	if _, err := PutGesoTownOrder(pid, GesoTownOrder{GearKind: 0, GearID: 5000, MainSkill: 13, Price: 0}); err == nil {
		t.Fatal("expected error for price=0")
	}
	if _, err := PutGesoTownOrder(pid, GesoTownOrder{GearKind: 0, GearID: 5000, MainSkill: 999, Price: 1}); err == nil {
		t.Fatal("expected error for invalid main_skill")
	}

	// Put valid Rewards order (Studio Headphones, Intensify Action, 1 cash).
	st, err = PutGesoTownOrder(pid, GesoTownOrder{
		GearKind:  0,
		GearID:    5000,
		MainSkill: 13,
		Price:     1,
		Source:    "rewards",
		Label:     "Studio Headphones (Intensify Action)",
	})
	if err != nil {
		t.Fatalf("PutGesoTownOrder: %v", err)
	}
	if st.Order == nil || st.Order.GearKind != 0 || st.Order.GearID != 5000 || st.Order.MainSkill != 13 || st.Order.Price != 1 {
		t.Fatalf("unexpected order: %+v", st.Order)
	}

	// Verify exact Splatoon 3 v11.3.0 UGC document shape in ugcStore.
	path := gesoTownOrderPath(uid)
	doc := store.docs[path]
	if doc == nil {
		t.Fatalf("expected UGC doc at %s", path)
	}
	head := doc.GetFields().GetFields()["HeadGear"].GetMapValue().GetFields()
	if head["GearId"].GetIntegerValue() != 5000 || head["MainSkill"].GetIntegerValue() != 13 {
		t.Fatalf("unexpected HeadGear submap: %+v", head)
	}
	if doc.GetFields().GetFields()["Price"].GetIntegerValue() != 1 {
		t.Fatalf("expected top-level Price=1, got %v", doc.GetFields().GetFields()["Price"])
	}

	// Console picks up order by calling CommitDocuments(DeleteDocument) with UpdateTime precondition.
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("uid", uid))
	_, err = store.CommitDocuments(ctx, &ugcpb.CommitDocumentsRequest{
		WriteOperations: []*ugcpb.WriteOperation{{
			OperationType: &ugcpb.WriteOperation_DeleteDocument{
				DeleteDocument: &ugcpb.DeleteDocumentRequest{
					Name: Tenant + "/documents/" + path,
					CurrentDocument: &ugcpb.Precondition{
						ConditionType: &ugcpb.Precondition_UpdateTime{UpdateTime: doc.GetUpdateTime()},
					},
				},
			},
		}},
	})
	if err != nil {
		t.Fatalf("CommitDocuments delete failed: %v", err)
	}

	got := events()
	foundPickup := false
	for _, ev := range got {
		if ev.Metric == "splatoon3_gesotown_pickups" {
			foundPickup = true
		}
	}
	if !foundPickup {
		t.Fatalf("expected splatoon3_gesotown_pickups event, got %+v", got)
	}
}

func TestSplatoon3VerdictAndFeatureRewards(t *testing.T) {
	dir := t.TempDir()
	store := newUGCStore(filepath.Join(dir, "ugcstore.pb"))
	cli, events := newTestRewardsSink(t)
	prevRewards := s3Rewards
	s3Rewards = cli
	t.Cleanup(func() { s3Rewards = prevRewards })

	prevTrust := trustUIDMetadata
	trustUIDMetadata = true
	t.Cleanup(func() { trustUIDMetadata = prevTrust })

	const baas = "1122334455667788"
	uid := userID(baas)
	rememberUserIdentity(1800099902, uid, baas)

	// 1. Regular battle verdict -> splatoon3_battles
	recordBattleVerdictRewards("req-battle-1", &commonpb.MapValue{
		Fields: map[string]*commonpb.Value{
			"users": {ValueType: &commonpb.Value_ArrayValue{ArrayValue: &commonpb.ArrayValue{
				Values: []*commonpb.Value{sv(uid)},
			}}},
		},
	}, cli, resolveBaasForUID)

	// 2. Coop verdict -> splatoon3_coop_shifts
	recordBattleVerdictRewards("req-coop-1", &commonpb.MapValue{
		Fields: map[string]*commonpb.Value{
			"coop_mode": sv("Regular"),
			"users": {ValueType: &commonpb.Value_ArrayValue{ArrayValue: &commonpb.ArrayValue{
				Values: []*commonpb.Value{sv(uid)},
			}}},
		},
	}, cli, resolveBaasForUID)

	// 3. Replay register -> splatoon3_replays_shared
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("uid", uid))
	replayPath := "services/toyohr/interfaces/replay/users/" + uid + "/replays/r1"
	store.docs[replayPath] = &ugcpb.Document{Name: replayPath, Fields: &commonpb.MapValue{Fields: map[string]*commonpb.Value{}}}
	rs := &replayServer{
		ugc:  store,
		file: filepath.Join(dir, "replays.json"),
		data: replayStoreData{Codes: map[string]replayRec{}, Reservations: map[string][]replayReservation{}},
	}
	if _, err := rs.RegisterDocument(ctx, &toyohrpb.ReplayRegisterDocumentRequest{
		Name: Tenant + "/documents/" + replayPath,
	}); err != nil {
		t.Fatalf("RegisterDocument replay: %v", err)
	}

	// 4. Plaza post register + ikasu vote -> splatoon3_plaza_posts + splatoon3_ikasu_given
	lockerPath := lockerCollection + "users/" + uid + "/main"
	store.docs[lockerPath] = &ugcpb.Document{Name: lockerPath, Fields: &commonpb.MapValue{Fields: map[string]*commonpb.Value{}}}
	pi := &plazaIndex{
		ugc:   store,
		file:  filepath.Join(dir, "plaza.json"),
		items: map[string]*plazaEntry{},
	}
	if err := pi.register(ctx, Tenant+"/documents/"+lockerPath, "locker", ""); err != nil {
		t.Fatalf("plaza register: %v", err)
	}
	if err := pi.ikasu(ctx, Tenant+"/documents/"+lockerPath); err != nil {
		t.Fatalf("plaza ikasu: %v", err)
	}

	got := events()
	seen := map[string]bool{}
	for _, ev := range got {
		seen[ev.Metric] = true
	}
	for _, want := range []string{
		"splatoon3_battles",
		"splatoon3_coop_shifts",
		"splatoon3_replays_shared",
		"splatoon3_plaza_posts",
		"splatoon3_ikasu_given",
	} {
		if !seen[want] {
			t.Errorf("missing expected reward metric %q in %+v", want, got)
		}
	}
}
