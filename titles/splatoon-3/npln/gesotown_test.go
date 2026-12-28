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
	"google.golang.org/grpc"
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
	gesoTownQueues.resetForTest(filepath.Join(dir, "gesotown_queue.json"))
	t.Cleanup(func() { gesoTownQueues.resetForTest("") })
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
	lockerPath := lockerCollection + "11111111-2222-3333-4444-555555555555"
	store.docs[lockerPath] = &ugcpb.Document{Name: lockerPath, Fields: &commonpb.MapValue{Fields: map[string]*commonpb.Value{"UID": sv(uid)}}}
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

type gesoBulkGetStream struct {
	grpc.ServerStream
	ctx  context.Context
	msgs []*ugcpb.BulkGetDocumentsResponse
}

func (f *gesoBulkGetStream) Context() context.Context { return f.ctx }
func (f *gesoBulkGetStream) Send(m *ugcpb.BulkGetDocumentsResponse) error {
	f.msgs = append(f.msgs, m)
	return nil
}

func TestGesoTownAutoQueueFromRewardsAndPickupAdvancement(t *testing.T) {
	dir := t.TempDir()
	gesoTownQueues.resetForTest(filepath.Join(dir, "gesotown_queue.json"))
	t.Cleanup(func() { gesoTownQueues.resetForTest("") })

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

	prevTrust := trustUIDMetadata
	trustUIDMetadata = true
	t.Cleanup(func() { trustUIDMetadata = prevTrust })

	const pid uint64 = 1800099911
	const baas = "0011223344556677"
	uid := userID(baas)
	rememberUserIdentity(pid, uid, baas)

	var mu sync.Mutex
	etag := `"rev-1"`
	owned := []map[string]any{
		// Deliberately out of acquired_at order to verify chronological queue ordering.
		{"game_ref": "1:5010:104:1", "slot": "clothes", "item": "splatoon-3-clothes-forge-inkling-parka", "source": "shop", "acquired_at": "2026-12-20T10:02:00Z"},
		{"game_ref": "0:5000:13:1", "slot": "head", "item": "splatoon-3-head-studio-headphones", "source": "shop", "acquired_at": "2026-12-20T10:01:00Z"},
		{"game_ref": "2:6006:109:1", "slot": "shoes", "item": "splatoon-3-shoes-punk-whites", "source": "shop", "acquired_at": "2026-12-20T10:03:00Z"},
	}
	notModifiedHits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/v1/adapter/inventory":
			if r.Header.Get("X-Internal-Key") != "rw-secret" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			if r.URL.Query().Get("namespace") != "switch" || r.URL.Query().Get("subject") != baas || r.URL.Query().Get("game") != "splatoon-3" {
				http.Error(w, "bad query", http.StatusBadRequest)
				return
			}
			mu.Lock()
			curTag := etag
			curOwned := append([]map[string]any(nil), owned...)
			mu.Unlock()
			w.Header().Set("ETag", curTag)
			if r.Header.Get("If-None-Match") == curTag {
				mu.Lock()
				notModifiedHits++
				mu.Unlock()
				w.WriteHeader(http.StatusNotModified)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"game":  "splatoon-3",
				"owned": curOwned,
			})
		case "/v1/catalog":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"id": "splatoon-3-head-studio-headphones", "name": "Studio Headphones (Intensify Action)", "game": map[string]any{"game_id": "splatoon-3"}},
					{"id": "splatoon-3-clothes-forge-inkling-parka", "name": "Forge Inkling Parka (Ninja Squid)", "game": map[string]any{"game_id": "splatoon-3"}},
					{"id": "splatoon-3-shoes-punk-whites", "name": "Punk Whites (Stealth Jump)", "game": map[string]any{"game_id": "splatoon-3"}},
					{"id": "splatoon-3-head-pilot-goggles", "name": "Pilot Goggles (Swim Speed Up)", "game": map[string]any{"game_id": "splatoon-3"}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("REWARDS_URL", srv.URL)
	t.Setenv("REWARDS_EVENTS_KEY", "rw-secret")

	// 1. Console opens Murch/Spyke via BulkGetDocuments without ever visiting OpenSplat.
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("uid", uid))
	orderPath := gesoTownOrderPath(uid)
	fullName := Tenant + "/documents/" + orderPath

	stream := &gesoBulkGetStream{ctx: ctx}
	if err := store.BulkGetDocuments(&ugcpb.BulkGetDocumentsRequest{Names: []string{fullName}}, stream); err != nil {
		t.Fatalf("BulkGetDocuments: %v", err)
	}
	if len(stream.msgs) != 1 || stream.msgs[0].GetFound() == nil {
		t.Fatalf("expected auto-populated first order, got %+v", stream.msgs)
	}
	firstOrder := decodeGesoTownDoc(stream.msgs[0].GetFound())
	if firstOrder == nil || firstOrder.GearKind != 0 || firstOrder.GearID != 5000 || firstOrder.Label != "Studio Headphones (Intensify Action)" {
		t.Fatalf("unexpected first auto-queued order: %+v", firstOrder)
	}

	// OpenSplat GET sees item 1 ready + items 2 & 3 waiting in chronological order, and hits 304 ETag.
	st, err := GetGesoTownOrder(pid)
	if err != nil {
		t.Fatalf("GetGesoTownOrder: %v", err)
	}
	if st.Order == nil || st.Order.GearID != 5000 || len(st.Queue) != 2 || st.Queue[0].GearID != 5010 || st.Queue[1].GearID != 6006 {
		t.Fatalf("unexpected status after auto-sync: %+v", st)
	}
	mu.Lock()
	hits := notModifiedHits
	mu.Unlock()
	if hits == 0 {
		t.Fatalf("expected ETag 304 revalidation on second sync")
	}

	// 2. Player picks up item 1 at Murch/Spyke -> item 2 is immediately promoted into users/<uid>/orders/order.
	pickUp := func(wantNextGearID int32) {
		t.Helper()
		store.mu.Lock()
		doc := store.docs[orderPath]
		store.mu.Unlock()
		if doc == nil {
			t.Fatalf("expected active order doc before pickup")
		}
		_, err := store.CommitDocuments(ctx, &ugcpb.CommitDocumentsRequest{
			WriteOperations: []*ugcpb.WriteOperation{{
				OperationType: &ugcpb.WriteOperation_DeleteDocument{
					DeleteDocument: &ugcpb.DeleteDocumentRequest{
						Name: fullName,
						CurrentDocument: &ugcpb.Precondition{
							ConditionType: &ugcpb.Precondition_UpdateTime{UpdateTime: doc.GetUpdateTime()},
						},
					},
				},
			}},
		})
		if err != nil {
			t.Fatalf("CommitDocuments pickup: %v", err)
		}
		store.mu.Lock()
		nextDoc := store.docs[orderPath]
		store.mu.Unlock()
		if wantNextGearID == 0 {
			if nextDoc != nil {
				t.Fatalf("expected empty order after final pickup, got %+v", decodeGesoTownDoc(nextDoc))
			}
			return
		}
		gotNext := decodeGesoTownDoc(nextDoc)
		if gotNext == nil || gotNext.GearID != wantNextGearID {
			t.Fatalf("expected promoted gear_id=%d, got %+v", wantNextGearID, gotNext)
		}
	}

	pickUp(5010)
	pickUp(6006)
	pickUp(0)

	// 3. Re-reading after all 3 items are picked up must NOT re-queue them.
	st, err = GetGesoTownOrder(pid)
	if err != nil {
		t.Fatalf("GetGesoTownOrder after drain: %v", err)
	}
	if st.Order != nil || len(st.Queue) != 0 {
		t.Fatalf("expected drained queue not to re-enqueue delivered items, got %+v", st)
	}

	// 4. Player redeems a 4th item in Rewards (new ETag) -> only item 4 is auto-queued!
	mu.Lock()
	etag = `"rev-2"`
	owned = append(owned, map[string]any{
		"game_ref": "0:3002:4:1", "slot": "head", "item": "splatoon-3-head-pilot-goggles", "source": "shop", "acquired_at": "2026-12-20T10:05:00Z",
	})
	mu.Unlock()

	st, err = GetGesoTownOrder(pid)
	if err != nil {
		t.Fatalf("GetGesoTownOrder after 4th redemption: %v", err)
	}
	if st.Order == nil || st.Order.GearID != 3002 || len(st.Queue) != 0 {
		t.Fatalf("expected only new item 3002 ready, got %+v", st)
	}

	// 5. Account erasure clears queue & delivered tracking.
	if _, err := PutGesoTownOrder(pid, GesoTownOrder{GearKind: 0, GearID: 1002, MainSkill: 103, Price: 1, Source: "rewards", ItemID: "splatoon-3-head-takoroka-mesh"}); err != nil {
		t.Fatalf("PutGesoTownOrder extra: %v", err)
	}
	if n, err := eraseUsers(context.Background(), []string{uid}); err != nil || n == 0 {
		t.Fatalf("eraseUsers: n=%d err=%v", n, err)
	}
	gesoTownQueues.mu.Lock()
	_, stillCached := gesoTownQueues.users[uid]
	gesoTownQueues.mu.Unlock()
	if stillCached {
		t.Fatalf("expected gesoTownQueues entry removed by eraseUsers")
	}
}

func TestGesoTownManualQueueManagement(t *testing.T) {
	dir := t.TempDir()
	gesoTownQueues.resetForTest(filepath.Join(dir, "gesotown_queue.json"))
	t.Cleanup(func() { gesoTownQueues.resetForTest("") })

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
	t.Setenv("REWARDS_URL", "")
	t.Setenv("REWARDS_EVENTS_URL", "")

	const pid uint64 = 1800099922
	const baas = "8899aabbccddeeff"
	uid := userID(baas)
	rememberUserIdentity(pid, uid, baas)

	// Put 3 items: first becomes active, 2nd & 3rd queue; duplicate 2nd is ignored.
	st, err := PutGesoTownOrder(pid, GesoTownOrder{GearKind: 0, GearID: 5000, MainSkill: 13, Price: 1, Source: "rewards", ItemID: "i1", Label: "Item 1"})
	if err != nil || st.Order == nil || st.Order.GearID != 5000 || len(st.Queue) != 0 {
		t.Fatalf("put 1: st=%+v err=%v", st, err)
	}
	st, err = PutGesoTownOrder(pid, GesoTownOrder{GearKind: 1, GearID: 5010, MainSkill: 104, Price: 1, Source: "rewards", ItemID: "i2", Label: "Item 2"})
	if err != nil || st.Order.GearID != 5000 || len(st.Queue) != 1 || st.Queue[0].GearID != 5010 {
		t.Fatalf("put 2: st=%+v err=%v", st, err)
	}
	st, err = PutGesoTownOrder(pid, GesoTownOrder{GearKind: 1, GearID: 5010, MainSkill: 104, Price: 1, Source: "rewards", ItemID: "i2", Label: "Item 2"})
	if err != nil || len(st.Queue) != 1 {
		t.Fatalf("duplicate put 2 should not append: st=%+v err=%v", st, err)
	}
	st, err = PutGesoTownOrder(pid, GesoTownOrder{GearKind: 2, GearID: 6006, MainSkill: 109, Price: 1, Source: "rewards", ItemID: "i3", Label: "Item 3"})
	if err != nil || len(st.Queue) != 2 {
		t.Fatalf("put 3: st=%+v err=%v", st, err)
	}

	// Remove index 0 (Item 2) -> queue has [Item 3], active stays Item 1.
	st, err = DeleteGesoTownQueueItem(pid, 0)
	if err != nil || st.Order.GearID != 5000 || len(st.Queue) != 1 || st.Queue[0].GearID != 6006 {
		t.Fatalf("delete queue idx 0: st=%+v err=%v", st, err)
	}
	if _, err := DeleteGesoTownQueueItem(pid, 5); err == nil {
		t.Fatal("expected error for out-of-range queue index")
	}

	// Cancel active order -> Item 3 automatically promotes to active!
	st, err = DeleteGesoTownOrder(pid)
	if err != nil || st.Order == nil || st.Order.GearID != 6006 || len(st.Queue) != 0 {
		t.Fatalf("cancel active should promote Item 3: st=%+v err=%v", st, err)
	}

	// Queue another item, then clear queue only (active stays), then clear all.
	if _, err := PutGesoTownOrder(pid, GesoTownOrder{GearKind: 0, GearID: 1002, MainSkill: 103, Price: 1, Source: "rewards", ItemID: "i4"}); err != nil {
		t.Fatalf("put 4: %v", err)
	}
	st, err = ClearGesoTownOrders(pid, false)
	if err != nil || st.Order == nil || st.Order.GearID != 6006 || len(st.Queue) != 0 {
		t.Fatalf("clear queue only: st=%+v err=%v", st, err)
	}
	st, err = ClearGesoTownOrders(pid, true)
	if err != nil || st.Order != nil || len(st.Queue) != 0 {
		t.Fatalf("clear all: st=%+v err=%v", st, err)
	}
}
