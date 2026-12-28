package npln

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	commonpb "github.com/openpak/npln/proto/common"
	gspb "github.com/openpak/npln/proto/gamesync/v1"
)

// A start request gets a status-0 verdict under @@RefereeResult/<first segment> carrying the
// request's match context; the end report (a sub-document) gets status 1 on the same document,
// keeping the start's context and adding the report's results. Unknown fields are not echoed.
func TestRefereeVerdict(t *testing.T) {
	type verdictEvt struct {
		gsid  string
		reqID string
		st    int64
	}
	ch := make(chan verdictEvt, 4)
	titleOptions = Options{
		Referee: true,
		OnRefereeVerdict: func(gsid, requestID string, verdict *commonpb.MapValue) {
			ch <- verdictEvt{gsid: gsid, reqID: requestID, st: verdict.GetFields()["status"].GetIntegerValue()}
		},
	}
	defer func() { titleOptions = Options{} }()
	g := newGamesync(newSessionServer())
	g.sess["uss1"] = &gsSession{uid: "u-a", gsid: "room", rank: 1}
	g.sess["uss2"] = &gsSession{uid: "u-b", gsid: "room", rank: 2}
	f := func(kv map[string]*commonpb.Value) *commonpb.MapValue { return &commonpb.MapValue{Fields: kv} }

	g.mu.Lock()
	g.publishVerdict("room", "p/docs/@@RefereeRequest/123_room", f(map[string]*commonpb.Value{"stage": gsInt(5), "battle_id": gsStr("x")}))
	g.mu.Unlock()
	v := g.store["room|p/docs/@@RefereeResult/123_room"].GetFields()
	if v["status"].GetIntegerValue() != -1 || v["stage"].GetIntegerValue() != 5 || v["request_id"].GetStringValue() != "123_room" || v["battle_id"] != nil {
		t.Fatalf("start verdict: %v", v)
	}
	if n := len(v["teams"].GetMapValue().GetFields()["team1"].GetArrayValue().GetValues()); n != 1 {
		t.Fatalf("teams: %v", v["teams"])
	}

	g.mu.Lock()
	g.publishVerdict("room", "p/docs/@@Profile/123_room/User/uss1", f(nil))
	g.mu.Unlock()
	if v = g.store["room|p/docs/@@RefereeResult/123_room"].GetFields(); v["status"].GetIntegerValue() != 0 {
		t.Fatalf("kickoff: %v", v["status"])
	}
	g.mu.Lock()
	g.publishVerdict("room", "p/docs/@@RefereeReport/123_room/User/uss1", f(map[string]*commonpb.Value{"team_result": gsStr("r")}))
	g.mu.Unlock()
	if v = g.store["room|p/docs/@@RefereeResult/123_room"].GetFields(); v["status"].GetIntegerValue() != 0 {
		t.Fatalf("after 1/2 reports status=%d, want 0 (waiting for remaining player)", v["status"].GetIntegerValue())
	}
	g.mu.Lock()
	g.publishVerdict("room", "p/docs/@@RefereeReport/123_room/User/uss2", f(map[string]*commonpb.Value{"team_result": gsStr("other")}))
	g.mu.Unlock()
	v = g.store["room|p/docs/@@RefereeResult/123_room"].GetFields()
	if v["status"].GetIntegerValue() != 1 || v["stage"].GetIntegerValue() != 5 || v["team_result"].GetStringValue() != "r" {
		t.Fatalf("end verdict: %v", v)
	}
	if g.store["room|p/docs/@@RefereeResult/123_room/User/uss1"] != nil {
		t.Fatal("verdict published one level too deep")
	}
	// A re-push reads the verdict back for the watching stream's room, although its last segment
	// looks like a session id.
	if f := g.fields("p/docs/@@RefereeResult/1791000000_0e3c1b2a-aaaa-bbbb-cccc-0123456789ab", "uss1"); f.GetFields()["request_id"] != nil {
		t.Fatalf("unexpected: %v", f)
	}
	g.mu.Lock()
	g.publishVerdict("room", "p/docs/@@RefereeRequest/1791000000_0e3c1b2a-aaaa-bbbb-cccc-0123456789ab", f(nil))
	g.mu.Unlock()
	if f := g.fields("p/docs/@@RefereeResult/1791000000_0e3c1b2a-aaaa-bbbb-cccc-0123456789ab", "uss1"); f.GetFields()["request_id"] == nil {
		t.Fatalf("re-push lost the verdict: %v", f)
	}
	select {
	case got := <-ch:
		if got.gsid != "room" || got.reqID != "123_room" || got.st != 1 {
			t.Fatalf("unexpected callback verdict: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OnRefereeVerdict not invoked for status 1")
	}
	select {
	case extra := <-ch:
		t.Fatalf("unexpected extra callback verdict: %+v", extra)
	default:
	}
}

// The latency server is the STUN server unless NPLN_LATENCY_HOST names another: never loopback
// when the STUN host is configured.
func TestLatencyServerIsStun(t *testing.T) {
	t.Setenv("NPLN_STUN_HOST", "203.0.113.7")
	t.Setenv("NPLN_LATENCY_HOST", "")
	r, err := newSessionServer().ListLatencyMeasurementServers(context.Background(), nil)
	if err != nil || len(r.GetLatencyMeasurementServers()) != 1 {
		t.Fatal(r, err)
	}
	if s := r.GetLatencyMeasurementServers()[0]; s.GetHost() != "203.0.113.7" || s.GetPort() != 3478 {
		t.Fatalf("latency server %s:%d", s.GetHost(), s.GetPort())
	}
}

// End-to-end tests for Private Battle / Versus post-match Referee report aggregation:
//   - Quorum waits until all active match players report (ignoring spectators), then delivers
//     status=1 to every watcher in the room including spectators.
//   - If a player stalls past refereeReportGrace, status=1 still publishes on the grace timer;
//     when that straggler later submits its report, status=1 is force re-delivered to its stream
//     without overwriting the verdict or re-firing OnRefereeVerdict.
//   - If the remaining unreported player disconnects, the pending report finalizes immediately.
func TestRefereeReportQuorumGraceAndStraggler(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	oldOpts, oldGrace := titleOptions, refereeReportGrace
	defer func() { titleOptions, refereeReportGrace = oldOpts, oldGrace }()

	openWatcher := func(t *testing.T, g *gamesyncServer, uid, gsid, uss string) (*circleStream, context.CancelFunc, chan error) {
		t.Helper()
		ctx, cancel := context.WithCancel(gsCtx(uid, gsid, uss))
		s := &circleStream{newFakeStream[gspb.KeepUserSessionResponse](ctx), make(chan *gspb.KeepUserSessionRequest, 8)}
		done := make(chan error, 1)
		go func() { done <- g.KeepUserSession(s) }()
		s.in <- &gspb.KeepUserSessionRequest{RequestType: &gspb.KeepUserSessionRequest_UpdateTarget{
			UpdateTarget: &gspb.UpdateTargetRequest{Target: &gspb.Target{
				Name:       "ref",
				TargetType: &gspb.Target_Collection{Collection: &gspb.CollectionTarget{Collection: "docs/@@RefereeResult"}},
			}},
		}}
		// Wait for TargetChange_UPDATED + TargetChange_LISTED.
		waitFor(t, s.fakeStream, 2)
		return s, cancel, done
	}
	countStatus := func(s *circleStream, want int64) int {
		n := 0
		for _, m := range s.got() {
			if dc := m.GetDocumentChange(); dc != nil && dc.GetDocument().GetFields().GetFields()["status"].GetIntegerValue() == want {
				n++
			}
		}
		return n
	}
	waitStatus := func(t *testing.T, s *circleStream, want int64, minCount int) {
		t.Helper()
		deadline := time.After(2 * time.Second)
		for countStatus(s, want) < minCount {
			select {
			case <-s.notify:
			case <-deadline:
				t.Fatalf("timed out waiting for %d status=%d deliveries (got %d)", minCount, want, countStatus(s, want))
			}
		}
	}

	// 1. Two players + one spectator: quorum waits for both players (not the spectator),
	//    then delivers status=1 to all three watchers.
	t.Run("QuorumWithSpectator", func(t *testing.T) {
		refereeReportGrace = 5 * time.Second
		var cbCount atomic.Int32
		titleOptions = Options{
			Referee: true,
			OnRefereeVerdict: func(_, _ string, _ *commonpb.MapValue) {
				cbCount.Add(1)
			},
		}
		g := newGamesync(newSessionServer())
		const u1, u2, spec = "11111111-0000-0000-0000-000000000001", "22222222-0000-0000-0000-000000000002", "33333333-0000-0000-0000-000000000003"
		g.sess[u1] = &gsSession{uid: "u-1", uss: u1, gsid: "pb1", rank: 1}
		g.sess[u2] = &gsSession{uid: "u-2", uss: u2, gsid: "pb1", rank: 2}
		g.sess[spec] = &gsSession{uid: "u-spec", uss: spec, gsid: "pb1", rank: 3}

		s1, c1, d1 := openWatcher(t, g, "u-1", "pb1", u1)
		defer func() { c1(); <-d1 }()
		s2, c2, d2 := openWatcher(t, g, "u-2", "pb1", u2)
		defer func() { c2(); <-d2 }()
		sSpec, cSpec, dSpec := openWatcher(t, g, "u-spec", "pb1", spec)
		defer func() { cSpec(); <-dSpec }()

		// Match starts with only u1 and u2 in `users` (spec is spectating).
		usersVal := &commonpb.Value{ValueType: &commonpb.Value_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: []*commonpb.Value{gsStr(u1), gsStr(u2)}}}}
		if _, err := g.WriteDocuments(gsCtx("u-1", "pb1", u1), &gspb.WriteDocumentsRequest{
			WriteOperations: []*gspb.WriteOperation{
				gsUpdateOp("docs/@@RefereeRequest/1_pb1", &commonpb.MapValue{Fields: map[string]*commonpb.Value{"users": usersVal}}),
			},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := g.WriteDocuments(gsCtx("u-1", "pb1", u1), &gspb.WriteDocumentsRequest{
			WriteOperations: []*gspb.WriteOperation{gsUpdateOp("docs/@@Profile/1_pb1/User/"+u1, &commonpb.MapValue{})},
		}); err != nil {
			t.Fatal(err)
		}
		waitStatus(t, s1, 0, 1)
		waitStatus(t, s2, 0, 1)

		// First player submits report (even twice): must NOT prematurely push status=1 to player 2.
		for range 2 {
			if _, err := g.WriteDocuments(gsCtx("u-1", "pb1", u1), &gspb.WriteDocumentsRequest{
				WriteOperations: []*gspb.WriteOperation{
					gsUpdateOp("docs/@@RefereeReport/1_pb1/User/"+u1, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"team_result": gsStr("t1")}}),
				},
			}); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(30 * time.Millisecond)
		if countStatus(s2, 1) != 0 || countStatus(s1, 1) != 0 {
			t.Fatalf("status=1 delivered prematurely before player 2 reported: s1=%d s2=%d", countStatus(s1, 1), countStatus(s2, 1))
		}

		// Second player submits report: status=1 publishes immediately to all 3 watchers (not waiting for spectator).
		if _, err := g.WriteDocuments(gsCtx("u-2", "pb1", u2), &gspb.WriteDocumentsRequest{
			WriteOperations: []*gspb.WriteOperation{
				gsUpdateOp("docs/@@RefereeReport/1_pb1/User/"+u2, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"team_result": gsStr("t2")}}),
			},
		}); err != nil {
			t.Fatal(err)
		}
		waitStatus(t, s1, 1, 1)
		waitStatus(t, s2, 1, 1)
		waitStatus(t, sSpec, 1, 1)
		if got := g.store["pb1|docs/@@RefereeResult/1_pb1"].GetFields()["team_result"].GetStringValue(); got != "t1" {
			t.Fatalf("team_result=%q, want first reporter's t1", got)
		}
		time.Sleep(20 * time.Millisecond)
		if got := cbCount.Load(); got != 1 {
			t.Fatalf("OnRefereeVerdict count=%d, want 1", got)
		}
	})

	// 2. Grace timer finalizes status=1 when player 2 lags; when player 2 finally submits its report,
	//    player 2 gets a forced re-delivery of status=1 while player 1 is not spammed and callback stays 1.
	t.Run("GraceTimeoutAndStragglerRedelivery", func(t *testing.T) {
		refereeReportGrace = 40 * time.Millisecond
		var cbCount atomic.Int32
		titleOptions = Options{
			Referee: true,
			OnRefereeVerdict: func(_, _ string, _ *commonpb.MapValue) {
				cbCount.Add(1)
			},
		}
		g := newGamesync(newSessionServer())
		const u1, u2 = "44444444-0000-0000-0000-000000000001", "55555555-0000-0000-0000-000000000002"
		g.sess[u1] = &gsSession{uid: "u-1", uss: u1, gsid: "pb2", rank: 1}
		g.sess[u2] = &gsSession{uid: "u-2", uss: u2, gsid: "pb2", rank: 2}

		s1, c1, d1 := openWatcher(t, g, "u-1", "pb2", u1)
		defer func() { c1(); <-d1 }()
		s2, c2, d2 := openWatcher(t, g, "u-2", "pb2", u2)
		defer func() { c2(); <-d2 }()

		if _, err := g.WriteDocuments(gsCtx("u-1", "pb2", u1), &gspb.WriteDocumentsRequest{
			WriteOperations: []*gspb.WriteOperation{
				gsUpdateOp("docs/@@RefereeRequest/2_pb2", &commonpb.MapValue{}),
			},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := g.WriteDocuments(gsCtx("u-1", "pb2", u1), &gspb.WriteDocumentsRequest{
			WriteOperations: []*gspb.WriteOperation{gsUpdateOp("docs/@@Profile/2_pb2/User/"+u1, &commonpb.MapValue{})},
		}); err != nil {
			t.Fatal(err)
		}
		waitStatus(t, s1, 0, 1)
		waitStatus(t, s2, 0, 1)

		// Only player 1 reports; grace timer fires and delivers status=1 to both.
		if _, err := g.WriteDocuments(gsCtx("u-1", "pb2", u1), &gspb.WriteDocumentsRequest{
			WriteOperations: []*gspb.WriteOperation{
				gsUpdateOp("docs/@@RefereeReport/2_pb2/User/"+u1, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"team_result": gsStr("first")}}),
			},
		}); err != nil {
			t.Fatal(err)
		}
		waitStatus(t, s1, 1, 1)
		waitStatus(t, s2, 1, 1)

		// Straggler player 2 reports after grace timeout: must receive a second (forced) status=1
		// push even though document bytes are unchanged; player 1 must remain at 1 delivery.
		if _, err := g.WriteDocuments(gsCtx("u-2", "pb2", u2), &gspb.WriteDocumentsRequest{
			WriteOperations: []*gspb.WriteOperation{
				gsUpdateOp("docs/@@RefereeReport/2_pb2/User/"+u2, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"team_result": gsStr("late")}}),
			},
		}); err != nil {
			t.Fatal(err)
		}
		waitStatus(t, s2, 1, 2)
		time.Sleep(30 * time.Millisecond)
		if got := countStatus(s1, 1); got != 1 {
			t.Fatalf("player 1 got %d status=1 pushes, want 1", got)
		}
		if got := g.store["pb2|docs/@@RefereeResult/2_pb2"].GetFields()["team_result"].GetStringValue(); got != "first" {
			t.Fatalf("late straggler overwrote team_result: got %q, want first", got)
		}
		if got := cbCount.Load(); got != 1 {
			t.Fatalf("OnRefereeVerdict count=%d, want 1", got)
		}
	})

	// 3. If the remaining unreported player disconnects, pending report finalizes immediately.
	t.Run("DisconnectFinalizesPending", func(t *testing.T) {
		refereeReportGrace = 10 * time.Second
		titleOptions = Options{Referee: true}
		g := newGamesync(newSessionServer())
		const u1, u2 = "66666666-0000-0000-0000-000000000001", "77777777-0000-0000-0000-000000000002"
		g.sess[u1] = &gsSession{uid: "u-1", uss: u1, gsid: "pb3", rank: 1}
		g.sess[u2] = &gsSession{uid: "u-2", uss: u2, gsid: "pb3", rank: 2}

		s1, c1, d1 := openWatcher(t, g, "u-1", "pb3", u1)
		defer func() { c1(); <-d1 }()
		_, c2, d2 := openWatcher(t, g, "u-2", "pb3", u2)

		if _, err := g.WriteDocuments(gsCtx("u-1", "pb3", u1), &gspb.WriteDocumentsRequest{
			WriteOperations: []*gspb.WriteOperation{gsUpdateOp("docs/@@RefereeRequest/3_pb3", &commonpb.MapValue{})},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := g.WriteDocuments(gsCtx("u-1", "pb3", u1), &gspb.WriteDocumentsRequest{
			WriteOperations: []*gspb.WriteOperation{gsUpdateOp("docs/@@Profile/3_pb3/User/"+u1, &commonpb.MapValue{})},
		}); err != nil {
			t.Fatal(err)
		}
		waitStatus(t, s1, 0, 1)

		if _, err := g.WriteDocuments(gsCtx("u-1", "pb3", u1), &gspb.WriteDocumentsRequest{
			WriteOperations: []*gspb.WriteOperation{
				gsUpdateOp("docs/@@RefereeReport/3_pb3/User/"+u1, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"team_result": gsStr("dc")}}),
			},
		}); err != nil {
			t.Fatal(err)
		}
		// Player 2 disconnects before reporting -> player 1 gets status=1 immediately without waiting 10 s.
		c2()
		<-d2
		waitStatus(t, s1, 1, 1)
	})
}
