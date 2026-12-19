package plateup

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	emit "github.com/openpak/rewards-emit"

	commonpb "github.com/openpak/npln/proto/common"
	"github.com/openpak/npln/titles/plateup/lbpb"
)

type ctxUIDKey struct{}

func withUID(uid string) context.Context {
	return context.WithValue(context.Background(), ctxUIDKey{}, uid)
}

func newTestLB(t *testing.T) (*LeaderboardServer, *time.Time) {
	t.Helper()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	lb := NewLeaderboardServer()
	lb.file = filepath.Join(t.TempDir(), "plateup_leaderboards.json")
	lb.disableDB = true
	lb.callerFn = func(ctx context.Context) string {
		if v, ok := ctx.Value(ctxUIDKey{}).(string); ok {
			return v
		}
		return ""
	}
	lb.tenantFn = func(context.Context) string { return DefaultTenant }
	lb.baasFn = func(uid string) string { return "baas-" + uid }
	lb.nowFn = func() time.Time { return now }
	return lb, &now
}

func TestUpdateHolderAndPermissions(t *testing.T) {
	lb, _ := newTestLB(t)

	// Unauthenticated rejected.
	if _, err := lb.UpdateHolder(context.Background(), &lbpb.UpdateHolderRequest{
		Holder: &lbpb.Holder{Name: "tenants/current/holders/default", DisplayName: "Chef"},
	}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unauthenticated code=%v, want Unauthenticated", status.Code(err))
	}

	// Updating another user's holder is denied.
	if _, err := lb.UpdateHolder(withUID("u-alice"), &lbpb.UpdateHolderRequest{
		Holder: &lbpb.Holder{Name: DefaultTenant + "/holders/u-bob", DisplayName: "Bob"},
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("cross-user code=%v, want PermissionDenied", status.Code(err))
	}

	// Default holder resolves to caller UID and updates display_name + fields.
	got, err := lb.UpdateHolder(withUID("u-alice"), &lbpb.UpdateHolderRequest{
		Holder: &lbpb.Holder{
			Name:        "tenants/current/holders/default",
			DisplayName: "  Chef Alice  ",
			Fields: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
				"platform": {ValueType: &commonpb.Value_StringValue{StringValue: "switch"}},
			}},
		},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name", "fields"}},
	})
	if err != nil {
		t.Fatalf("UpdateHolder: %v", err)
	}
	if got.GetName() != DefaultTenant+"/holders/u-alice" {
		t.Fatalf("holder name=%q", got.GetName())
	}
	if got.GetDisplayName() != "Chef Alice" {
		t.Fatalf("display_name=%q, want Chef Alice", got.GetDisplayName())
	}
	if got.GetFields().GetFields()["platform"].GetStringValue() != "switch" {
		t.Fatalf("fields not preserved: %v", got.GetFields())
	}

	// Partial update with update_mask=["display_name"] keeps existing fields.
	got2, err := lb.UpdateHolder(withUID("u-alice"), &lbpb.UpdateHolderRequest{
		Holder:     &lbpb.Holder{Name: "tenants/current/holders/default", DisplayName: "Head Chef Alice"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}},
	})
	if err != nil {
		t.Fatalf("UpdateHolder partial: %v", err)
	}
	if got2.GetDisplayName() != "Head Chef Alice" {
		t.Fatalf("display_name=%q", got2.GetDisplayName())
	}
	if got2.GetFields().GetFields()["platform"].GetStringValue() != "switch" {
		t.Fatalf("fields wiped on partial update")
	}
}

func TestRegisterScoreAndBrowseAscending(t *testing.T) {
	lb, now := newTestLB(t)
	chart := "tenants/current/categories/speedrun_00000000/seasons/202651"
	scoreName := chart + "/scoreHolders/default"

	// Set display names.
	for _, p := range []struct{ uid, name string }{
		{"u-alice", "Alice"},
		{"u-bob", "Bob"},
		{"u-carol", "Carol"},
		{"u-dave", "Dave"},
	} {
		if _, err := lb.UpdateHolder(withUID(p.uid), &lbpb.UpdateHolderRequest{
			Holder: &lbpb.Holder{Name: "tenants/current/holders/default", DisplayName: p.name},
		}); err != nil {
			t.Fatalf("UpdateHolder(%s): %v", p.uid, err)
		}
	}

	// Invalid score <= 0 rejected.
	if _, err := lb.RegisterScore(withUID("u-alice"), &lbpb.RegisterScoreRequest{
		Score: &lbpb.Score{Name: scoreName, Holder: "tenants/current/holders/default", Score: 0},
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("zero score code=%v, want InvalidArgument", status.Code(err))
	}

	// Register initial times (ms): lower is faster (better).
	// Alice: 900_000 (15m), Bob: 720_000 (12m), Carol: 720_000 (tie with Bob), Dave: 1_050_000 (17.5m).
	submissions := []struct {
		uid string
		ms  int64
	}{
		{"u-alice", 900000},
		{"u-bob", 720000},
		{"u-carol", 720000},
		{"u-dave", 1050000},
	}
	for _, s := range submissions {
		*now = now.Add(time.Second)
		if _, err := lb.RegisterScore(withUID(s.uid), &lbpb.RegisterScoreRequest{
			Score: &lbpb.Score{Name: scoreName, Holder: "tenants/current/holders/default", Score: s.ms},
		}); err != nil {
			t.Fatalf("RegisterScore(%s): %v", s.uid, err)
		}
	}

	// Slower submission from Bob (800_000 > 720_000) is ignored when AllowOverwrite=false.
	*now = now.Add(time.Second)
	slower, err := lb.RegisterScore(withUID("u-bob"), &lbpb.RegisterScoreRequest{
		Score: &lbpb.Score{Name: scoreName, Holder: "tenants/current/holders/default", Score: 800000},
	})
	if err != nil {
		t.Fatalf("RegisterScore slower: %v", err)
	}
	if slower.GetScore() != 720000 || slower.GetRank().GetRank() != 1 {
		t.Fatalf("slower score overwrote best: score=%d rank=%d", slower.GetScore(), slower.GetRank().GetRank())
	}

	// Faster submission from Alice (650_000 < 900_000) takes rank 1!
	*now = now.Add(time.Second)
	faster, err := lb.RegisterScore(withUID("u-alice"), &lbpb.RegisterScoreRequest{
		Score: &lbpb.Score{Name: scoreName, Holder: "tenants/current/holders/default", Score: 650000},
	})
	if err != nil {
		t.Fatalf("RegisterScore faster: %v", err)
	}
	if faster.GetScore() != 650000 || faster.GetRank().GetRank() != 1 || faster.GetRank().GetTiedRank() != 1 {
		t.Fatalf("alice expected rank 1/1 score 650000, got %d/%d score %d",
			faster.GetRank().GetRank(), faster.GetRank().GetTiedRank(), faster.GetScore())
	}

	// Range browse page 1 (offset=0, limit=2): Alice (1/1), Bob (2/2).
	p1, err := lb.BrowseLeaderboard(withUID("u-alice"), &lbpb.BrowseLeaderboardRequest{
		Name: chart,
		Condition: &lbpb.BrowseLeaderboardRequest_Range{
			Range: &lbpb.RangeCondition{Offset: 0, Limit: 2},
		},
	})
	if err != nil {
		t.Fatalf("BrowseLeaderboard range p1: %v", err)
	}
	lb1 := p1.GetLeaderboard()
	if lb1.GetTotalScoreCount() != 4 || lb1.GetOrder() != orderAscending || !lb1.GetHasNextPage() || lb1.GetHasPreviousPage() {
		t.Fatalf("p1 meta mismatch: total=%d order=%d next=%v prev=%v",
			lb1.GetTotalScoreCount(), lb1.GetOrder(), lb1.GetHasNextPage(), lb1.GetHasPreviousPage())
	}
	if len(lb1.GetScores()) != 2 || lb1.GetScores()[0].GetScore() != 650000 || lb1.GetScores()[1].GetScore() != 720000 {
		t.Fatalf("p1 scores unexpected: %+v", lb1.GetScores())
	}
	if lb1.GetScores()[0].GetHolderData().GetDisplayName() != "Alice" {
		t.Fatalf("p1[0] display_name=%q", lb1.GetScores()[0].GetHolderData().GetDisplayName())
	}

	// Range browse page 2 (offset=2, limit=300): Carol (rank 3, tied_rank 2), Dave (rank 4, tied_rank 4).
	p2, err := lb.BrowseLeaderboard(withUID("u-alice"), &lbpb.BrowseLeaderboardRequest{
		Name: chart,
		Condition: &lbpb.BrowseLeaderboardRequest_Range{
			Range: &lbpb.RangeCondition{Offset: 2, Limit: 300},
		},
	})
	if err != nil {
		t.Fatalf("BrowseLeaderboard range p2: %v", err)
	}
	lb2 := p2.GetLeaderboard()
	if lb2.GetHasNextPage() || !lb2.GetHasPreviousPage() || len(lb2.GetScores()) != 2 {
		t.Fatalf("p2 mismatch: next=%v prev=%v len=%d", lb2.GetHasNextPage(), lb2.GetHasPreviousPage(), len(lb2.GetScores()))
	}
	if lb2.GetScores()[0].GetRank().GetRank() != 3 || lb2.GetScores()[0].GetRank().GetTiedRank() != 2 {
		t.Fatalf("carol rank=%d tied=%d, want 3/2", lb2.GetScores()[0].GetRank().GetRank(), lb2.GetScores()[0].GetRank().GetTiedRank())
	}
	if lb2.GetScores()[1].GetRank().GetRank() != 4 || lb2.GetScores()[1].GetRank().GetTiedRank() != 4 {
		t.Fatalf("dave rank=%d tied=%d, want 4/4", lb2.GetScores()[1].GetRank().GetRank(), lb2.GetScores()[1].GetRank().GetTiedRank())
	}

	// Users browse (GetUserLeaderboardRequest): lookup Carol by holder path and Alice via default.
	ur, err := lb.BrowseLeaderboard(withUID("u-alice"), &lbpb.BrowseLeaderboardRequest{
		Name: chart,
		Condition: &lbpb.BrowseLeaderboardRequest_Users{
			Users: &lbpb.UserCondition{
				Holders: []string{
					"tenants/current/holders/u-carol",
					"tenants/current/holders/default",
				},
				OrderBy: "holder",
			},
		},
	})
	if err != nil {
		t.Fatalf("BrowseLeaderboard users: %v", err)
	}
	if len(ur.GetLeaderboard().GetScores()) != 2 || ur.GetLeaderboard().GetTotalScoreCount() != 4 {
		t.Fatalf("users browse got %d scores, total=%d", len(ur.GetLeaderboard().GetScores()), ur.GetLeaderboard().GetTotalScoreCount())
	}
	if ur.GetLeaderboard().GetScores()[0].GetHolderData().GetDisplayName() != "Alice" ||
		ur.GetLeaderboard().GetScores()[1].GetHolderData().GetDisplayName() != "Carol" {
		t.Fatalf("users browse entries: %+v", ur.GetLeaderboard().GetScores())
	}

	// Around browse centered on Carol.
	ar, err := lb.BrowseLeaderboard(withUID("u-carol"), &lbpb.BrowseLeaderboardRequest{
		Name: chart,
		Condition: &lbpb.BrowseLeaderboardRequest_Around{
			Around: &lbpb.AroundCondition{Holder: "tenants/current/holders/default", Limit: 2},
		},
	})
	if err != nil {
		t.Fatalf("BrowseLeaderboard around: %v", err)
	}
	if len(ar.GetLeaderboard().GetScores()) != 2 {
		t.Fatalf("around browse len=%d, want 2", len(ar.GetLeaderboard().GetScores()))
	}
}

func TestRegisterScoreEmitsRewardsOnlyOnNewBest(t *testing.T) {
	var mu sync.Mutex
	var events []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var batch struct {
			Events []map[string]any `json:"events"`
		}
		if json.Unmarshal(b, &batch) == nil && len(batch.Events) > 0 {
			mu.Lock()
			events = append(events, batch.Events...)
			mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"accepted":1}`))
	}))
	defer srv.Close()

	lb, _ := newTestLB(t)
	lb.rewards = emit.New(emit.Config{
		URL:    srv.URL,
		Key:    "test-key",
		Source: "npln-plateup",
		Flush:  10 * time.Millisecond,
	})
	defer lb.rewards.Close(context.Background())
	scoreName := "tenants/current/categories/speedrun_00000000/seasons/202651/scoreHolders/default"

	// 1. First entry -> emits leaderboard_new_best.plateup.
	if _, err := lb.RegisterScore(withUID("u-alice"), &lbpb.RegisterScoreRequest{
		Score: &lbpb.Score{Name: scoreName, Score: 900000},
	}); err != nil {
		t.Fatalf("first score: %v", err)
	}
	// 2. Slower entry -> NO event.
	if _, err := lb.RegisterScore(withUID("u-alice"), &lbpb.RegisterScoreRequest{
		Score: &lbpb.Score{Name: scoreName, Score: 950000},
	}); err != nil {
		t.Fatalf("slower score: %v", err)
	}
	// 3. Equal entry -> NO event.
	if _, err := lb.RegisterScore(withUID("u-alice"), &lbpb.RegisterScoreRequest{
		Score: &lbpb.Score{Name: scoreName, Score: 900000},
	}); err != nil {
		t.Fatalf("equal score: %v", err)
	}
	// 4. Faster entry -> emits second event!
	if _, err := lb.RegisterScore(withUID("u-alice"), &lbpb.RegisterScoreRequest{
		Score: &lbpb.Score{Name: scoreName, Score: 810000},
	}); err != nil {
		t.Fatalf("faster score: %v", err)
	}

	// Wait briefly for async rewards delivery.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(events)
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 2 {
		t.Fatalf("got %d rewards events, want 2: %+v", len(events), events)
	}
	for i, ev := range events {
		if ev["metric"] != RewardsLeaderboardMetric {
			t.Fatalf("event[%d] metric=%v, want %s", i, ev["metric"], RewardsLeaderboardMetric)
		}
	}
}

func TestPersistenceErasureAndHTTPView(t *testing.T) {
	lb, _ := newTestLB(t)
	file := lb.file
	chart := "tenants/current/categories/speedrun_00000000/seasons/202651"

	_, _ = lb.UpdateHolder(withUID("u-alice"), &lbpb.UpdateHolderRequest{
		Holder: &lbpb.Holder{Name: "tenants/current/holders/default", DisplayName: "Alice"},
	})
	_, _ = lb.RegisterScore(withUID("u-alice"), &lbpb.RegisterScoreRequest{
		Score: &lbpb.Score{Name: chart + "/scoreHolders/default", Score: 610000},
	})
	_, _ = lb.RegisterScore(withUID("u-bob"), &lbpb.RegisterScoreRequest{
		Score: &lbpb.Score{Name: chart + "/scoreHolders/default", Score: 700000},
	})

	// Reload into a fresh instance from the persisted JSON file.
	reloaded := NewLeaderboardServer()
	reloaded.file = file
	reloaded.disableDB = true
	reloaded.callerFn = lb.callerFn
	reloaded.tenantFn = lb.tenantFn

	view := reloaded.View(10)
	if len(view) != 1 || view[0].TotalCount != 2 || view[0].Order != "asc" {
		t.Fatalf("reloaded view=%+v", view)
	}
	if view[0].Top[0].DisplayName != "Alice" || view[0].Top[0].ScoreMs != 610000 {
		t.Fatalf("top[0]=%+v", view[0].Top[0])
	}

	// Erase Alice -> removes holder + score (2 records); Bob remains.
	removed, err := reloaded.EraseUsers(map[string]bool{"u-alice": true})
	if err != nil {
		t.Fatalf("EraseUsers: %v", err)
	}
	if removed != 2 {
		t.Fatalf("removed=%d, want 2", removed)
	}
	view2 := reloaded.View(10)
	if len(view2) != 1 || view2[0].TotalCount != 1 || view2[0].Top[0].ScoreMs != 700000 {
		t.Fatalf("view after erase=%+v", view2)
	}

	// HTTP /api/v1/leaderboards.json serves valid JSON.
	orig := Leaderboards
	Leaderboards = reloaded
	defer func() { Leaderboards = orig }()

	rec := httptest.NewRecorder()
	serveLeaderboards(rec, httptest.NewRequest(http.MethodGet, "/api/v1/leaderboards.json?limit=5", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("http status=%d", rec.Code)
	}
	var payload struct {
		Title        string                 `json:"title"`
		Leaderboards []LeaderboardChartView `json:"leaderboards"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode http json: %v", err)
	}
	if payload.Title != "plateup" || len(payload.Leaderboards) != 1 || payload.Leaderboards[0].Top[0].ScoreMs != 700000 {
		t.Fatalf("unexpected http payload: %+v", payload)
	}
}

func TestGRPCWireServiceRouting(t *testing.T) {
	lb, _ := newTestLB(t)
	lb.callerFn = func(context.Context) string { return "u-chef1" }

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := grpc.NewServer()
	lbpb.RegisterWireService(srv, lb)
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	ctx := context.Background()
	var holder lbpb.Holder
	if err := conn.Invoke(ctx, "/nn.npln.leaderboard.v1.LeaderboardService/UpdateHolder",
		&lbpb.UpdateHolderRequest{
			Holder: &lbpb.Holder{Name: "tenants/current/holders/default", DisplayName: "Chef One"},
		}, &holder); err != nil {
		t.Fatalf("wire UpdateHolder: %v", err)
	}
	if holder.GetDisplayName() != "Chef One" {
		t.Fatalf("wire holder display_name=%q", holder.GetDisplayName())
	}

	var score lbpb.Score
	if err := conn.Invoke(ctx, "/nn.npln.leaderboard.v1.LeaderboardService/RegisterScore",
		&lbpb.RegisterScoreRequest{
			Score: &lbpb.Score{
				Name:   "tenants/current/categories/speedrun_00000000/seasons/202651/scoreHolders/default",
				Holder: "tenants/current/holders/default",
				Score:  543210,
			},
		}, &score); err != nil {
		t.Fatalf("wire RegisterScore: %v", err)
	}
	if score.GetScore() != 543210 || score.GetRank().GetRank() != 1 {
		t.Fatalf("wire score=%d rank=%d", score.GetScore(), score.GetRank().GetRank())
	}

	var browse lbpb.BrowseLeaderboardResponse
	if err := conn.Invoke(ctx, "/nn.npln.leaderboard.v1.LeaderboardService/BrowseLeaderboard",
		&lbpb.BrowseLeaderboardRequest{
			Name: "tenants/current/categories/speedrun_00000000/seasons/202651",
			Condition: &lbpb.BrowseLeaderboardRequest_Range{
				Range: &lbpb.RangeCondition{Offset: 0, Limit: 300},
			},
		}, &browse); err != nil {
		t.Fatalf("wire BrowseLeaderboard: %v", err)
	}
	if browse.GetLeaderboard().GetTotalScoreCount() != 1 || browse.GetLeaderboard().GetScores()[0].GetScore() != 543210 {
		t.Fatalf("wire browse=%+v", browse.GetLeaderboard())
	}
}
