package dinkum

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	emit "github.com/openpak/rewards-emit"

	"github.com/openpak/npln/internal/counted"
	commonpb "github.com/openpak/npln/proto/common"
	"github.com/openpak/npln/titles/stardew-valley/npln"
)

func dinkumProps(playerName, islandName string) *commonpb.MapValue {
	return &commonpb.MapValue{Fields: map[string]*commonpb.Value{
		"playerName": {ValueType: &commonpb.Value_StringValue{StringValue: playerName}},
		"islandName": {ValueType: &commonpb.Value_StringValue{StringValue: islandName}},
	}}
}

func TestTitleMetadata(t *testing.T) {
	if Title.Name != "dinkum" {
		t.Fatalf("Title.Name = %q, want dinkum", Title.Name)
	}
	if Title.Listen != ":21122" || Title.HealthListen != ":21123" {
		t.Fatalf("Title ports = (%q, %q), want (:21122, :21123)", Title.Listen, Title.HealthListen)
	}
}

func TestRewardsTracker(t *testing.T) {
	var mu sync.Mutex
	var events []map[string]any
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var in struct{ Events []map[string]any }
		_ = json.Unmarshal(b, &in)
		mu.Lock()
		events = append(events, in.Events...)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer sink.Close()

	rw := emit.New(emit.Config{URL: sink.URL, Key: "k", Source: "npln-dinkum", Flush: 10 * time.Millisecond})
	defer rw.Close(context.Background())

	store, err := counted.Open(context.Background(), "", t.TempDir())
	if err != nil {
		t.Fatalf("counted.Open: %v", err)
	}

	baas := func(uid string) string { return "baas-" + uid }
	tr := newRewardsTracker()
	tr.baasOf = baas

	drain := func(wantAtLeast int) []map[string]any {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			n := len(events)
			mu.Unlock()
			if n >= wantAtLeast {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		time.Sleep(40 * time.Millisecond)
		mu.Lock()
		defer mu.Unlock()
		out := append([]map[string]any(nil), events...)
		events = nil
		return out
	}

	min := 3 * time.Minute
	t0 := time.Unix(20_000, 0)

	// 1. Solo host: emits nothing even after 4 minutes.
	solo := []npln.SessionRewardRoom{{ID: "s1", HostUID: "u1", Members: []string{"u1"}, Properties: dinkumProps("Alice", "Bushland")}}
	tr.tick(t0, solo, rw, store, min)
	tr.tick(t0.Add(4*time.Minute), solo, rw, store, min)
	if got := drain(0); len(got) != 0 {
		t.Fatalf("solo host emitted events: %v", got)
	}

	// 2. Two players (u1 hosting, u2 visiting) for 3 minutes:
	//    u1 gets dinkum_islands_hosted (key s1), u2 gets dinkum_islands_visited (key baas-u1).
	t1 := t0.Add(5 * time.Minute)
	two := []npln.SessionRewardRoom{{ID: "s1", HostUID: "u1", Members: []string{"u1", "u2"}, Properties: dinkumProps("Alice", "Bushland")}}
	tr.tick(t1, two, rw, store, min)
	tr.tick(t1.Add(2*time.Minute), two, rw, store, min)
	if got := drain(0); len(got) != 0 {
		t.Fatalf("emitted before 3m: %v", got)
	}
	tr.tick(t1.Add(3*time.Minute), two, rw, store, min)
	got := drain(2)
	if len(got) != 2 {
		t.Fatalf("want 2 events (hosted + visited), got %d: %v", len(got), got)
	}
	byMetric := map[string]map[string]any{}
	for _, e := range got {
		byMetric[e["metric"].(string)] = e
	}
	if e := byMetric[MetricIslandsHosted]; e == nil || e["identity"].(map[string]any)["subject"] != "baas-u1" {
		t.Fatalf("unexpected hosted event: %v", e)
	}
	if e := byMetric[MetricIslandsVisited]; e == nil || e["identity"].(map[string]any)["subject"] != "baas-u2" || e["keys"].([]any)[0] != "baas-u1" {
		t.Fatalf("unexpected visited event: %v", e)
	}

	// 3. u2 visits u1 again in a new session s2 with 4 players total (u1, u2, u3, u4):
	//    u1 gets hosted (s2), all 4 get full_island_party (s2), u3 & u4 get visited (baas-u1),
	//    and u2 does NOT get a duplicate visited for baas-u1.
	t2 := t1.Add(10 * time.Minute)
	four := []npln.SessionRewardRoom{{ID: "s2", HostUID: "u1", Members: []string{"u1", "u2", "u3", "u4"}, Properties: dinkumProps("Alice", "RenamedIsland")}}
	tr.tick(t2, four, rw, store, min)
	tr.tick(t2.Add(3*time.Minute), four, rw, store, min)
	// Expected: 1 hosted + 4 full_island_party + 2 visited (u3, u4) = 7 events.
	got = drain(7)
	counts := map[string]int{}
	for _, e := range got {
		counts[e["metric"].(string)]++
	}
	if counts[MetricIslandsHosted] != 1 || counts[MetricFullIslandParty] != 4 || counts[MetricIslandsVisited] != 2 {
		t.Fatalf("4-player room metrics = %v, want hosted=1 full=4 visited=2", counts)
	}

	// 4. u2 visits a second distinct host (u3 in session s3) -> u3 gets hosted, u2 gets visited (baas-u3).
	t3 := t2.Add(10 * time.Minute)
	secondHost := []npln.SessionRewardRoom{{ID: "s3", HostUID: "u3", Members: []string{"u3", "u2"}, Properties: dinkumProps("Charlie", "KangarooCove")}}
	tr.tick(t3, secondHost, rw, store, min)
	tr.tick(t3.Add(3*time.Minute), secondHost, rw, store, min)
	got = drain(2)
	if len(got) != 2 {
		t.Fatalf("want 2 events for second host visit, got %v", got)
	}

	// 5. Restart tracker over same durable store -> zero duplicates.
	tr2 := newRewardsTracker()
	tr2.baasOf = baas
	tr2.tick(t3.Add(10*time.Minute), four, rw, store, min)
	tr2.tick(t3.Add(14*time.Minute), four, rw, store, min)
	if dup := drain(0); len(dup) != 0 {
		t.Fatalf("restarted tracker emitted duplicates: %v", dup)
	}
}
