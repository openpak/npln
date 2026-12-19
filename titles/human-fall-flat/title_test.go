package humanfallflat

import (
	"context"
	"encoding/json"
	"fmt"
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

func piaProps(appJSON string) *commonpb.MapValue {
	// Pia wraps the UTF-8 AppData JSON after a binary header and may append trailing NUL bytes.
	blob := append([]byte{0x00, 0x01, 0x02, 0x00, 0x10, 0x00, 0x00, 0x00}, []byte(appJSON)...)
	blob = append(blob, 0x00)
	return &commonpb.MapValue{Fields: map[string]*commonpb.Value{
		"region":          {ValueType: &commonpb.Value_IntegerValue{IntegerValue: 1}},
		"_Pia_SystemData": {ValueType: &commonpb.Value_BytesValue{BytesValue: blob}},
	}}
}

func packLF(inGame bool, levelID, maxPlayers, curPlayers uint8) uint32 {
	var flags uint32 = 1 // joinInProgress
	if inGame {
		flags |= lobbyFlagInGame
	}
	return flags | (uint32(levelID) << 8) | (uint32(maxPlayers) << 16) | (uint32(curPlayers) << 24)
}

func TestParseAppData(t *testing.T) {
	// In-lobby payload (bit 3 clear): level 5, BuiltIn (0), escaped quote in host nickname.
	lfLobby := packLF(false, 5, 8, 2)
	jLobby := fmt.Sprintf(`{"v":"1.6.4","na":"Bob \"The\" Host","id":"0001","n":42,"lf":%d,"lt":0}`, lfLobby)
	ad, ok := parseAppData(piaProps(jLobby))
	if !ok {
		t.Fatal("parseAppData failed on valid lobby payload")
	}
	if ad.InGame || ad.LevelID != 5 || ad.LevelType != 0 {
		t.Fatalf("got %+v, want InGame=false LevelID=5 LevelType=0", ad)
	}

	// In-game payload (bit 3 set): Switch 2 extra level 14, EditorPick (1).
	lfGame := packLF(true, 14, 8, 4)
	jGame := fmt.Sprintf(`{"v":"1.6.4","na":"Alice","id":"0002","n":42,"lf":%d,"lt":1}`, lfGame)
	ad, ok = parseAppData(piaProps(jGame))
	if !ok {
		t.Fatal("parseAppData failed on valid in-game payload")
	}
	if !ad.InGame || ad.LevelID != 14 || ad.LevelType != 1 {
		t.Fatalf("got %+v, want InGame=true LevelID=14 LevelType=1", ad)
	}

	// Out-of-range levelType or levelID rejected.
	if _, ok := parseAppData(piaProps(fmt.Sprintf(`{"v":"1.6.4","n":42,"lf":%d,"lt":9}`, lfGame))); ok {
		t.Fatal("accepted invalid levelType 9")
	}
	if _, ok := parseAppData(piaProps(fmt.Sprintf(`{"v":"1.6.4","n":42,"lf":%d,"lt":0}`, packLF(true, 99, 8, 2)))); ok {
		t.Fatal("accepted out-of-range levelID 99")
	}
	// Garbage or missing required fields rejected.
	if _, ok := parseAppData(piaProps(`{"hello":"world"}`)); ok {
		t.Fatal("accepted unrelated JSON")
	}
	if _, ok := parseAppData(nil); ok {
		t.Fatal("accepted nil properties")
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

	rw := emit.New(emit.Config{URL: sink.URL, Key: "k", Source: "npln-human-fall-flat", Flush: 10 * time.Millisecond})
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
	t0 := time.Unix(10_000, 0)

	// 1. Solo host in lobby: emits nothing even after 4 minutes.
	lobbyProps := piaProps(fmt.Sprintf(`{"v":"1.6.4","na":"Host","id":"1","n":1,"lf":%d,"lt":0}`, packLF(false, 2, 8, 1)))
	tr.tick(t0, []npln.SessionRewardRoom{{ID: "r1", HostUID: "u1", Members: []string{"u1"}, Properties: lobbyProps}}, rw, store, min)
	tr.tick(t0.Add(4*time.Minute), []npln.SessionRewardRoom{{ID: "r1", HostUID: "u1", Members: []string{"u1"}, Properties: lobbyProps}}, rw, store, min)
	if got := drain(0); len(got) != 0 {
		t.Fatalf("solo host emitted events: %v", got)
	}

	// 2. Two players in lobby (not in-game) for 3 minutes: emits ONLY sessions_hosted for u1.
	t1 := t0.Add(5 * time.Minute)
	twoLobby := []npln.SessionRewardRoom{{ID: "r1", HostUID: "u1", Members: []string{"u1", "u2"}, Properties: lobbyProps}}
	tr.tick(t1, twoLobby, rw, store, min)
	tr.tick(t1.Add(2*time.Minute), twoLobby, rw, store, min)
	if got := drain(0); len(got) != 0 {
		t.Fatalf("emitted before 3m: %v", got)
	}
	tr.tick(t1.Add(3*time.Minute), twoLobby, rw, store, min)
	got := drain(1)
	if len(got) != 1 || got[0]["metric"] != MetricSessionsHosted {
		t.Fatalf("want 1 %s event, got %v", MetricSessionsHosted, got)
	}
	if id, _ := got[0]["identity"].(map[string]any); id["subject"] != "baas-u1" || id["namespace"] != "switch" {
		t.Fatalf("unexpected hosted identity: %v", got[0]["identity"])
	}

	// 3. Host starts level (0:5) with 4 players for 3 minutes: emits party_sessions (4) + levels_played "0:5" (4).
	t2 := t1.Add(10 * time.Minute)
	gameProps := piaProps(fmt.Sprintf(`{"v":"1.6.4","na":"Host","id":"1","n":1,"lf":%d,"lt":0}`, packLF(true, 5, 8, 4)))
	fourInGame := []npln.SessionRewardRoom{{ID: "r1", HostUID: "u1", Members: []string{"u1", "u2", "u3", "u4"}, Properties: gameProps}}
	tr.tick(t2, fourInGame, rw, store, min)
	// Drop to 3 players briefly at +2m -> resets party timer, keeps level timer for u1..u3.
	tr.tick(t2.Add(2*time.Minute), []npln.SessionRewardRoom{{ID: "r1", HostUID: "u1", Members: []string{"u1", "u2", "u3"}, Properties: gameProps}}, rw, store, min)
	tr.tick(t2.Add(3*time.Minute), fourInGame, rw, store, min)
	got = drain(3)
	levelCount, partyCount := 0, 0
	for _, e := range got {
		switch e["metric"] {
		case MetricLevelsPlayed:
			levelCount++
			if keys, _ := e["keys"].([]any); len(keys) != 1 || keys[0] != "0:5" {
				t.Fatalf("unexpected level key: %v", e["keys"])
			}
		case MetricPartySessions:
			partyCount++
		default:
			t.Fatalf("unexpected metric %v", e)
		}
	}
	if levelCount != 3 || partyCount != 0 {
		t.Fatalf("after 3m with party reset: levelCount=%d (want 3), partyCount=%d (want 0)", levelCount, partyCount)
	}

	// Hold all 4 players for another 3 minutes -> u4 gets level 0:5, all 4 get party_sessions.
	tr.tick(t2.Add(6*time.Minute), fourInGame, rw, store, min)
	got = drain(5)
	levelCount, partyCount = 0, 0
	for _, e := range got {
		switch e["metric"] {
		case MetricLevelsPlayed:
			levelCount++
		case MetricPartySessions:
			partyCount++
		default:
			t.Fatalf("unexpected metric %v", e)
		}
	}
	if levelCount != 1 || partyCount != 4 {
		t.Fatalf("at +6m: levelCount=%d (want 1 for u4), partyCount=%d (want 4)", levelCount, partyCount)
	}

	// 4. Full 8-player room on Switch 2 extra level (1:14) for 3 minutes -> 8 full_house + 8 levels_played "1:14".
	t3 := t2.Add(15 * time.Minute)
	eightProps := piaProps(fmt.Sprintf(`{"v":"1.6.4","na":"Host","id":"1","n":1,"lf":%d,"lt":1}`, packLF(true, 14, 8, 8)))
	members8 := []string{"u1", "u2", "u3", "u4", "u5", "u6", "u7", "u8"}
	eightInGame := []npln.SessionRewardRoom{{ID: "r2", HostUID: "u1", Members: members8, Properties: eightProps}}
	tr.tick(t3, eightInGame, rw, store, min)
	tr.tick(t3.Add(3*time.Minute), eightInGame, rw, store, min)
	// Expected: 1 hosted (r2) + 8 party (r2) + 8 full_house (r2) + 8 levels_played ("1:14") = 25 events.
	got = drain(25)
	byMetric := map[string]int{}
	for _, e := range got {
		byMetric[e["metric"].(string)]++
	}
	if byMetric[MetricSessionsHosted] != 1 || byMetric[MetricPartySessions] != 8 || byMetric[MetricFullHouse] != 8 || byMetric[MetricLevelsPlayed] != 8 {
		t.Fatalf("8-player room metrics = %v, want hosted=1 party=8 full=8 levels=8", byMetric)
	}

	// 5. Restart tracker over the same durable store -> zero duplicate emissions!
	tr2 := newRewardsTracker()
	tr2.baasOf = baas
	tr2.tick(t3.Add(10*time.Minute), eightInGame, rw, store, min)
	tr2.tick(t3.Add(14*time.Minute), eightInGame, rw, store, min)
	if dup := drain(0); len(dup) != 0 {
		t.Fatalf("restarted tracker emitted duplicates: %v", dup)
	}
}
