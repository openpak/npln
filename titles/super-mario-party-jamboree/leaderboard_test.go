package jamboree

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	commonpb "github.com/openpak/npln/proto/common"
	"github.com/openpak/npln/titles/plateup/lbpb"
)

type uidCtxKey struct{}

func ctxForUID(uid string) context.Context {
	return context.WithValue(context.Background(), uidCtxKey{}, uid)
}

func newTestLB(t *testing.T, path string) *LeaderboardServer {
	t.Helper()
	s := NewLeaderboardServer()
	s.file = path
	s.disableDB = true
	s.callerFn = func(ctx context.Context) string {
		if v, ok := ctx.Value(uidCtxKey{}).(string); ok {
			return v
		}
		return ""
	}
	s.tenantFn = func(context.Context) string { return DefaultTenant }
	now := time.Date(2027, 1, 2, 7, 30, 0, 0, time.UTC)
	s.nowFn = func() time.Time {
		now = now.Add(time.Second)
		return now
	}
	return s
}

func TestJamboreeLeaderboardLifecycle(t *testing.T) {
	file := filepath.Join(t.TempDir(), "jamboree_lb.json")
	lb := newTestLB(t, file)

	// Unauthenticated is rejected.
	if _, err := lb.UpdateHolder(context.Background(), &lbpb.UpdateHolderRequest{
		Holder: &lbpb.Holder{Name: "tenants/current/holders/current", DisplayName: "Mario"},
	}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unauthenticated UpdateHolder: got %v, want Unauthenticated", err)
	}

	// UpdateHolder with Jamboree's update_mask ["display_name", "fields"] succeeds.
	h, err := lb.UpdateHolder(ctxForUID("u-alice"), &lbpb.UpdateHolderRequest{
		Holder: &lbpb.Holder{
			Name:        "tenants/current/holders/current",
			DisplayName: "Alice",
			Fields: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
				"name1": {ValueType: &commonpb.Value_StringValue{StringValue: "Alice"}},
			}},
		},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name", "fields"}},
	})
	if err != nil {
		t.Fatalf("UpdateHolder: %v", err)
	}
	if h.GetName() != DefaultTenant+"/holders/u-alice" || h.GetDisplayName() != "Alice" || h.GetShortId() <= 0 {
		t.Fatalf("unexpected holder: %+v", h)
	}
	if got := h.GetFields().GetFields()["name1"].GetStringValue(); got != "Alice" {
		t.Fatalf("holder fields lost: %+v", h.GetFields())
	}

	// Cross-user holder update is refused.
	if _, err := lb.UpdateHolder(ctxForUID("u-bob"), &lbpb.UpdateHolderRequest{
		Holder: &lbpb.Holder{Name: DefaultTenant + "/holders/u-alice", DisplayName: "Spoof"},
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("cross-user UpdateHolder: got %v, want PermissionDenied", err)
	}

	// RegisterScore ranks descending (higher score = rank 1) and allows score=0.
	chart := "tenants/current/categories/mg0101/seasons/202701"
	sBob, err := lb.RegisterScore(ctxForUID("u-bob"), &lbpb.RegisterScoreRequest{
		Score: &lbpb.Score{Name: chart + "/scoreHolders/current", Score: 120},
	})
	if err != nil || sBob.GetRank().GetRank() != 1 {
		t.Fatalf("RegisterScore bob: %+v err=%v", sBob, err)
	}
	sAlice, err := lb.RegisterScore(ctxForUID("u-alice"), &lbpb.RegisterScoreRequest{
		Score: &lbpb.Score{Name: chart + "/scoreHolders/current", Score: 250},
	})
	if err != nil || sAlice.GetRank().GetRank() != 1 {
		t.Fatalf("RegisterScore alice: %+v err=%v", sAlice, err)
	}
	if _, err := lb.RegisterScore(ctxForUID("u-charlie"), &lbpb.RegisterScoreRequest{
		Score: &lbpb.Score{Name: chart + "/scoreHolders/current", Score: 0},
	}); err != nil {
		t.Fatalf("RegisterScore score=0 failed: %v", err)
	}

	// BrowseLeaderboard returns descending order: Alice (250), Bob (120), Charlie (0).
	resp, err := lb.BrowseLeaderboard(ctxForUID("u-alice"), &lbpb.BrowseLeaderboardRequest{
		Name:      chart,
		Condition: &lbpb.BrowseLeaderboardRequest_Range{Range: &lbpb.RangeCondition{Offset: 0, Limit: 10}},
	})
	if err != nil {
		t.Fatalf("BrowseLeaderboard: %v", err)
	}
	scores := resp.GetLeaderboard().GetScores()
	if len(scores) != 3 || scores[0].GetScore() != 250 || scores[1].GetScore() != 120 || scores[2].GetScore() != 0 {
		t.Fatalf("unexpected browse order: %+v", scores)
	}
	if resp.GetLeaderboard().GetOrder() != orderDescending {
		t.Fatalf("order=%d, want %d", resp.GetLeaderboard().GetOrder(), orderDescending)
	}

	// Reload from disk verifies persistence, and EraseUsers removes the user.
	lb2 := newTestLB(t, file)
	n, err := lb2.EraseUsers(map[string]bool{"u-alice": true})
	if err != nil || n != 2 {
		t.Fatalf("EraseUsers: n=%d err=%v, want 2", n, err)
	}
	after, err := lb2.BrowseLeaderboard(ctxForUID("u-bob"), &lbpb.BrowseLeaderboardRequest{Name: chart})
	if err != nil || len(after.GetLeaderboard().GetScores()) != 2 {
		t.Fatalf("after erase: len=%d err=%v", len(after.GetLeaderboard().GetScores()), err)
	}
}
