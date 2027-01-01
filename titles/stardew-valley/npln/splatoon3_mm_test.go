package npln

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonpb "github.com/openpak/npln/proto/common"
	mmpb "github.com/openpak/npln/proto/matchmaking/v1"
)

func TestSplatoon3MatchmakingCapacitiesAndParties(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	placeDelay = 0
	g := newSessionServer()
	m := newMatchmaker(g)

	// Verify exact capacities across all Splatoon 3 matchmaking configs.
	wantCap := map[string]int32{
		"regular_match_config":                   8,
		"bankara_match_challenge_oneshot_config": 8,
		"bankara_match_open_oneshot_config":      8,
		"x_match_lower_oneshot_config":           8,
		"x_match_upper_oneshot_config":           8,
		"fest_match_tricolor_oneshot_config":     8,
		"league_match_pair_oneshot_config":       8,
		"coop_regular_config":                    4,
		"coop_bigrun_config":                     4,
		"coop_team_contest_config":               4,
		"private_match_config":                   10,
		"join_room_2_no_referee_config":          2,
		"join_room_4_no_referee_config":          4,
		"join_room_8_no_referee_config":          8,
		"minigame_config":                        2,
	}
	for cfg, want := range wantCap {
		if got := capacityFromConfig(cfg); got != want {
			t.Fatalf("capacityFromConfig(%q) = %d, want %d", cfg, got, want)
		}
	}

	// An 8-player Regular Battle pool should accept 8 players into one session before splitting.
	first := track(t, m, 1, "u-p1", "regular_match_config", map[string]string{"game_mode": "Regular"})
	if first.GetGameSession().GetMaxParticipantCount() != 8 {
		t.Fatalf("regular max=%d, want 8", first.GetGameSession().GetMaxParticipantCount())
	}
	for i := 2; i <= 8; i++ {
		uid := "u-p" + string(rune('0'+i))
		tk := track(t, m, uint64(i), uid, "regular_match_config", map[string]string{"game_mode": "Regular"})
		if tk.GetGameSession().GetName() != first.GetGameSession().GetName() {
			t.Fatalf("player %d split into a new session early", i)
		}
	}
	ninth := track(t, m, 9, "u-p9", "regular_match_config", map[string]string{"game_mode": "Regular"})
	if ninth.GetGameSession().GetName() == first.GetGameSession().GetName() {
		t.Fatal("9th player joined an 8-player regular match")
	}

	// Different Splatfest regions or game rules must not pool together.
	regU := track(t, m, 20, "u-ru", "fest_match_regular_normal_config", map[string]string{"fest_region": "U"})
	regJ := track(t, m, 21, "u-rj", "fest_match_regular_normal_config", map[string]string{"fest_region": "J"})
	if regU.GetGameSession().GetName() == regJ.GetGameSession().GetName() {
		t.Fatal("different fest_region values pooled together")
	}

	// Multi-user party ticket: rejected if party members do not share a room.
	partyReq := &mmpb.CreateMatchmakingTicketRequest{MatchmakingTicket: &mmpb.MatchmakingTicket{
		MatchmakingConfig: "tenants/current/matchmakingConfigs/bankara_match_open_oneshot_config",
		UserDefinitions: []*mmpb.UserDefinition{
			{User: "tenants/current/users/u-host"},
			{User: "tenants/current/users/u-mate"},
		},
	}}
	if _, err := m.CreateMatchmakingTicket(bearerCtx(30, "u-host"), partyReq); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("party without shared room err=%v, want PermissionDenied", err)
	}

	// Once u-host and u-mate share an active room, the 2-user party ticket succeeds atomically.
	if _, err := g.CreateGameSessionCreationTicket(bearerCtx(30, "u-host"), &mmpb.CreateGameSessionCreationTicketRequest{
		GameSessionCreationTicket: &mmpb.GameSessionCreationTicket{
			MatchmakingConfig: "tenants/current/matchmakingConfigs/join_room_4_no_referee_config",
		},
	}); err != nil {
		t.Fatalf("CreateGameSessionCreationTicket: %v", err)
	}
	var room *mmpb.GameSession
	for _, s := range g.sessions {
		if s.GetMaxParticipantCount() == 4 {
			room = s
		}
	}
	if room == nil {
		t.Fatal("party room not created")
	}
	if _, err := g.JoinGameSession(bearerCtx(31, "u-mate"), &mmpb.JoinGameSessionRequest{Name: room.GetName()}); err != nil {
		t.Fatalf("JoinGameSession: %v", err)
	}
	partyTk, err := m.CreateMatchmakingTicket(bearerCtx(30, "u-host"), partyReq)
	if err != nil {
		t.Fatalf("party CreateMatchmakingTicket: %v", err)
	}
	st := newFakeStream[mmpb.MatchmakingTicket](bearerCtx(30, "u-host"))
	if err := m.TrackMatchmakingTicket(&mmpb.TrackMatchmakingTicketRequest{
		Name:                partyTk.GetName(),
		IncludeIdTokenUsers: []string{"tenants/current/users/u-host", "tenants/current/users/u-mate"},
	}, st); err != nil {
		t.Fatalf("party TrackMatchmakingTicket: %v", err)
	}
	got := st.got()
	final := got[len(got)-1]
	if final.GetState() != mmpb.MatchmakingTicket_SUCCEEDED || len(final.GetMatchedUserSessions()) != 2 {
		t.Fatalf("party final ticket: state=%v matched=%d", final.GetState(), len(final.GetMatchedUserSessions()))
	}
	for _, ms := range final.GetMatchedUserSessions() {
		if ms.GetMatchmakingIdToken() == "" {
			t.Fatalf("party member %s missing matchmaking_id_token", ms.GetUserDefinition().GetUser())
		}
	}
}

func TestSplatoon3V12DelegationPoolKeysAndMatchmakingIdToken(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	placeDelay = 0
	g := newSessionServer()
	m := newMatchmaker(g)

	// Cannot issue a delegation token for another user or with empty mandatary.
	if _, err := g.IssueUserDelegationToken(bearerCtx(101, "u-mate"), &mmpb.IssueUserDelegationTokenRequest{
		DelegatorUser: "tenants/current/users/u-host",
		MandataryUser: "tenants/current/users/u-mate",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("delegating another user err=%v, want PermissionDenied", err)
	}
	if _, err := g.IssueUserDelegationToken(bearerCtx(101, "u-mate"), &mmpb.IssueUserDelegationTokenRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("missing mandatary err=%v, want InvalidArgument", err)
	}

	// u-mate delegates matchmaking to u-host (X Battle Duo flow).
	delResp, err := g.IssueUserDelegationToken(bearerCtx(101, "u-mate"), &mmpb.IssueUserDelegationTokenRequest{
		DelegatorUser:     "tenants/current/users/current",
		MandataryUser:     "tenants/current/users/u-host",
		DelegationActions: []mmpb.DelegationAction{mmpb.DelegationAction_ANY_PARTICIPATION},
	})
	if err != nil {
		t.Fatalf("IssueUserDelegationToken: %v", err)
	}
	delTok := delResp.GetUserDelegationDetail().GetUserDelegationToken()
	if delTok == "" || delResp.GetUserDelegationDetail().GetTtl().AsDuration() <= 0 {
		t.Fatalf("invalid delegation detail: %+v", delResp.GetUserDelegationDetail())
	}

	// Stranger solo player joins the same X Battle Pacific pool first.
	xAttrs := func(hash, region int64) *commonpb.MapValue {
		return &commonpb.MapValue{Fields: map[string]*commonpb.Value{
			"match_hash":    gsInt(hash),
			"x_rank_region": gsInt(region),
		}}
	}
	soloTk, err := m.CreateMatchmakingTicket(bearerCtx(102, "u-solo"), &mmpb.CreateMatchmakingTicketRequest{
		MatchmakingTicket: &mmpb.MatchmakingTicket{
			MatchmakingConfig: "tenants/current/matchmakingConfigs/x_match_lower_oneshot_config",
			UserDefinitions:   []*mmpb.UserDefinition{{User: "tenants/current/users/u-solo", Attributes: xAttrs(1111, 1)}},
		},
	})
	if err != nil {
		t.Fatalf("solo CreateMatchmakingTicket: %v", err)
	}
	stSolo := newFakeStream[mmpb.MatchmakingTicket](bearerCtx(102, "u-solo"))
	if err := m.TrackMatchmakingTicket(&mmpb.TrackMatchmakingTicketRequest{
		Name:                soloTk.GetName(),
		IncludeIdTokenUsers: []string{"tenants/current/users/u-solo"},
	}, stSolo); err != nil {
		t.Fatalf("solo TrackMatchmakingTicket: %v", err)
	}
	soloFinal := stSolo.got()[len(stSolo.got())-1]

	// u-host submits 2-player X Battle Duo ticket authorized by u-mate's delegation token.
	duoTk, err := m.CreateMatchmakingTicket(bearerCtx(100, "u-host"), &mmpb.CreateMatchmakingTicketRequest{
		UserDelegationTokens: []string{delTok},
		MatchmakingTicket: &mmpb.MatchmakingTicket{
			MatchmakingConfig: "tenants/current/matchmakingConfigs/x_match_lower_oneshot_config",
			UserDefinitions: []*mmpb.UserDefinition{
				{User: "tenants/current/users/u-host", Attributes: xAttrs(1111, 1)},
				{User: "tenants/current/users/u-mate", Attributes: xAttrs(1111, 1)},
			},
		},
	})
	if err != nil {
		t.Fatalf("duo CreateMatchmakingTicket: %v", err)
	}
	stDuo := newFakeStream[mmpb.MatchmakingTicket](bearerCtx(100, "u-host"))
	if err := m.TrackMatchmakingTicket(&mmpb.TrackMatchmakingTicketRequest{
		Name:                 duoTk.GetName(),
		IncludeIdTokenUsers:  []string{"tenants/current/users/u-host", "tenants/current/users/u-mate", "tenants/current/users/u-solo"},
		UserDelegationTokens: []string{delTok},
	}, stDuo); err != nil {
		t.Fatalf("duo TrackMatchmakingTicket: %v", err)
	}
	duoFinal := stDuo.got()[len(stDuo.got())-1]
	if duoFinal.GetGameSession().GetName() != soloFinal.GetGameSession().GetName() {
		t.Fatalf("duo did not join matching X Battle Pacific pool")
	}
	tokByUID := map[string]string{}
	for _, ms := range duoFinal.GetMatchedUserSessions() {
		tokByUID[lastSeg(ms.GetUserDefinition().GetUser())] = ms.GetMatchmakingIdToken()
	}
	if tokByUID["u-host"] == "" || tokByUID["u-mate"] == "" {
		t.Fatalf("expected tokens for both duo members, got %+v", tokByUID)
	}
	if tokByUID["u-solo"] != "" {
		t.Fatalf("leaked matchmaking_id_token for unrelated pool member u-solo")
	}

	// IssueMatchmakingIdToken: self works, delegated teammate works, unauthorized stranger fails.
	selfID, err := g.IssueMatchmakingIdToken(bearerCtx(101, "u-mate"), &mmpb.IssueMatchmakingIdTokenRequest{
		GameSession: duoFinal.GetGameSession().GetName(),
		Users:       []string{"tenants/current/users/current"},
	})
	if err != nil || len(selfID.GetMatchedUserSessions()) != 1 || selfID.GetMatchedUserSessions()[0].GetMatchmakingIdToken() == "" {
		t.Fatalf("self IssueMatchmakingIdToken failed: resp=%+v err=%v", selfID, err)
	}
	delID, err := g.IssueMatchmakingIdToken(bearerCtx(100, "u-host"), &mmpb.IssueMatchmakingIdTokenRequest{
		GameSession:          duoFinal.GetGameSession().GetName(),
		Users:                []string{"tenants/current/users/u-host", "tenants/current/users/u-mate"},
		UserDelegationTokens: []string{delTok},
	})
	if err != nil || len(delID.GetMatchedUserSessions()) != 2 {
		t.Fatalf("delegated IssueMatchmakingIdToken failed: resp=%+v err=%v", delID, err)
	}
	if _, err := g.IssueMatchmakingIdToken(bearerCtx(100, "u-host"), &mmpb.IssueMatchmakingIdTokenRequest{
		GameSession: duoFinal.GetGameSession().GetName(),
		Users:       []string{"tenants/current/users/u-solo"},
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("unauthorized IssueMatchmakingIdToken err=%v, want PermissionDenied", err)
	}

	// Different x_rank_region (Atlantic=2 vs Pacific=1) or different match_hash must separate pools.
	atlTk, err := m.CreateMatchmakingTicket(bearerCtx(103, "u-atl"), &mmpb.CreateMatchmakingTicketRequest{
		MatchmakingTicket: &mmpb.MatchmakingTicket{
			MatchmakingConfig: "tenants/current/matchmakingConfigs/x_match_lower_oneshot_config",
			UserDefinitions:   []*mmpb.UserDefinition{{User: "tenants/current/users/u-atl", Attributes: xAttrs(1111, 2)}},
		},
	})
	if err != nil {
		t.Fatalf("atlantic CreateMatchmakingTicket: %v", err)
	}
	stAtl := newFakeStream[mmpb.MatchmakingTicket](bearerCtx(103, "u-atl"))
	if err := m.TrackMatchmakingTicket(&mmpb.TrackMatchmakingTicketRequest{Name: atlTk.GetName()}, stAtl); err != nil {
		t.Fatalf("atlantic TrackMatchmakingTicket: %v", err)
	}
	if stAtl.got()[len(stAtl.got())-1].GetGameSession().GetName() == soloFinal.GetGameSession().GetName() {
		t.Fatal("Atlantic and Pacific X Battle queues collided in one pool")
	}

	otherHashTk, err := m.CreateMatchmakingTicket(bearerCtx(104, "u-h2"), &mmpb.CreateMatchmakingTicketRequest{
		MatchmakingTicket: &mmpb.MatchmakingTicket{
			MatchmakingConfig: "tenants/current/matchmakingConfigs/x_match_lower_oneshot_config",
			UserDefinitions:   []*mmpb.UserDefinition{{User: "tenants/current/users/u-h2", Attributes: xAttrs(2222, 1)}},
		},
	})
	if err != nil {
		t.Fatalf("otherHash CreateMatchmakingTicket: %v", err)
	}
	stH2 := newFakeStream[mmpb.MatchmakingTicket](bearerCtx(104, "u-h2"))
	if err := m.TrackMatchmakingTicket(&mmpb.TrackMatchmakingTicketRequest{Name: otherHashTk.GetName()}, stH2); err != nil {
		t.Fatalf("otherHash TrackMatchmakingTicket: %v", err)
	}
	if stH2.got()[len(stH2.got())-1].GetGameSession().GetName() == soloFinal.GetGameSession().GetName() {
		t.Fatal("different match_hash values collided in one pool")
	}
}

func TestRefereeTricolorAndCoopTeams(t *testing.T) {
	titleOptions = Options{Referee: true}
	defer func() { titleOptions = Options{} }()

	// Tricolor Turf War: 2 attackers (team1), 4 defenders (team2), 2 attackers (team3).
	g := newGamesync(newSessionServer())
	for i := 1; i <= 8; i++ {
		id := "uss" + string(rune('0'+i))
		g.sess[id] = &gsSession{uid: "u-" + id, gsid: "tri", rank: i}
	}
	g.mu.Lock()
	g.publishVerdict("tri", "p/docs/@@RefereeRequest/1_tri", &commonpb.MapValue{Fields: map[string]*commonpb.Value{
		"game_mode": gsStr("FestTricolor"),
	}})
	g.mu.Unlock()
	teams := g.store["tri|p/docs/@@RefereeResult/1_tri"].GetFields()["teams"].GetMapValue().GetFields()
	if n1, n2, n3 := len(teams["team1"].GetArrayValue().GetValues()), len(teams["team2"].GetArrayValue().GetValues()), len(teams["team3"].GetArrayValue().GetValues()); n1 != 2 || n2 != 4 || n3 != 2 {
		t.Fatalf("tricolor split = %d/%d/%d, want 2/4/2", n1, n2, n3)
	}

	// Salmon Run Co-op: all 4 players on team1.
	g2 := newGamesync(newSessionServer())
	for i := 1; i <= 4; i++ {
		id := "css" + string(rune('0'+i))
		g2.sess[id] = &gsSession{uid: "u-" + id, gsid: "coop", rank: i}
	}
	g2.mu.Lock()
	g2.publishVerdict("coop", "p/docs/@@RefereeRequest/2_coop", &commonpb.MapValue{Fields: map[string]*commonpb.Value{
		"coop_mode": gsStr("BigRun"),
	}})
	g2.mu.Unlock()
	cteams := g2.store["coop|p/docs/@@RefereeResult/2_coop"].GetFields()["teams"].GetMapValue().GetFields()
	if n1 := len(cteams["team1"].GetArrayValue().GetValues()); n1 != 4 {
		t.Fatalf("coop team1 = %d, want 4", n1)
	}
	if n2, n3 := len(cteams["team2"].GetArrayValue().GetValues()), len(cteams["team3"].GetArrayValue().GetValues()); n2 != 0 || n3 != 0 {
		t.Fatalf("coop team2/team3 = %d/%d, want 0/0", n2, n3)
	}

	// v12.0.1 verdict fields read from @@RefereeResult pass through unchanged.
	g2.mu.Lock()
	g2.publishVerdict("coop", "p/docs/@@RefereeRequest/3_coop", &commonpb.MapValue{Fields: map[string]*commonpb.Value{
		"fest_match_type": gsStr("Regular"),
		"deemed_result":   gsInt(1),
		"job_type":        gsStr("Regular"),
		"job_type_string": gsStr("Regular"),
	}})
	g2.mu.Unlock()
	v3 := g2.store["coop|p/docs/@@RefereeResult/3_coop"].GetFields()
	for _, k := range []string{"fest_match_type", "deemed_result", "job_type", "job_type_string"} {
		if v3[k] == nil {
			t.Fatalf("expected referee verdict field %q to pass through", k)
		}
	}
}

func TestSplatoon3WaitForFullMatch(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	oldOpts, oldDelay, oldTimeout, oldMargin := titleOptions, placeDelay, matchQueueTimeout, matchDeadlineMargin
	defer func() {
		titleOptions, placeDelay, matchQueueTimeout, matchDeadlineMargin = oldOpts, oldDelay, oldTimeout, oldMargin
	}()
	if oldTimeout <= 0 || oldTimeout >= 210*time.Second {
		t.Fatalf("default matchQueueTimeout=%s must be positive and below Splatoon 3's ~210s client stream deadline", oldTimeout)
	}
	titleOptions = Options{ConfigProperties: true, Matchmaker: true, WaitForFullMatch: true}
	placeDelay = 0

	// 1. Solo Regular Battle stays SEARCHING and transitions to TIMED_OUT instead of placing 1/8.
	t.Run("SoloTimeout", func(t *testing.T) {
		matchQueueTimeout = 40 * time.Millisecond
		g := newSessionServer()
		m := newMatchmaker(g)
		ctx := bearerCtx(1, "u-solo-vs")
		tk, err := m.CreateMatchmakingTicket(ctx, mmTicketReq("regular_match_config", map[string]string{"game_mode": "Regular"}))
		if err != nil {
			t.Fatalf("CreateMatchmakingTicket: %v", err)
		}
		st := newFakeStream[mmpb.MatchmakingTicket](ctx)
		if err := m.TrackMatchmakingTicket(&mmpb.TrackMatchmakingTicketRequest{Name: tk.GetName()}, st); err != nil {
			t.Fatalf("TrackMatchmakingTicket: %v", err)
		}
		got := st.got()
		if len(got) != 2 || got[0].GetState() != mmpb.MatchmakingTicket_SEARCHING || got[1].GetState() != mmpb.MatchmakingTicket_TIMED_OUT {
			t.Fatalf("solo timeout states = %v, want [SEARCHING, TIMED_OUT]", got)
		}
		if len(g.sessions) != 0 {
			t.Fatalf("solo timeout leaked %d session(s)", len(g.sessions))
		}
	})

	// 1b. Incoming gRPC call deadline shorter than matchQueueTimeout still delivers TIMED_OUT
	// cleanly ahead of the client deadline instead of failing with DeadlineExceeded / RST_STREAM.
	t.Run("ClientDeadlineCapsTimeout", func(t *testing.T) {
		matchQueueTimeout = 5 * time.Second
		matchDeadlineMargin = 25 * time.Millisecond
		g := newSessionServer()
		m := newMatchmaker(g)
		ctx, cancel := context.WithTimeout(bearerCtx(2, "u-solo-deadline"), 70*time.Millisecond)
		defer cancel()
		tk, err := m.CreateMatchmakingTicket(ctx, mmTicketReq("regular_match_config", map[string]string{"game_mode": "Regular"}))
		if err != nil {
			t.Fatalf("CreateMatchmakingTicket: %v", err)
		}
		st := newFakeStream[mmpb.MatchmakingTicket](ctx)
		if err := m.TrackMatchmakingTicket(&mmpb.TrackMatchmakingTicketRequest{Name: tk.GetName()}, st); err != nil {
			t.Fatalf("TrackMatchmakingTicket returned error instead of clean TIMED_OUT: %v", err)
		}
		got := st.got()
		if len(got) != 2 || got[0].GetState() != mmpb.MatchmakingTicket_SEARCHING || got[1].GetState() != mmpb.MatchmakingTicket_TIMED_OUT {
			t.Fatalf("deadline-capped timeout states = %v, want [SEARCHING, TIMED_OUT]", got)
		}
	})

	// 2. Solo Salmon Run cancels cleanly via CancelMatchmakingTicket and stream disconnect.
	t.Run("SoloCancelAndDisconnect", func(t *testing.T) {
		matchQueueTimeout = 5 * time.Second
		g := newSessionServer()
		m := newMatchmaker(g)

		// Cancel via RPC.
		ctx1 := bearerCtx(10, "u-coop-1")
		tk1, err := m.CreateMatchmakingTicket(ctx1, mmTicketReq("coop_regular_config", map[string]string{"shift_id": "s1"}))
		if err != nil {
			t.Fatalf("CreateMatchmakingTicket: %v", err)
		}
		st1 := newFakeStream[mmpb.MatchmakingTicket](ctx1)
		errCh := make(chan error, 1)
		go func() {
			errCh <- m.TrackMatchmakingTicket(&mmpb.TrackMatchmakingTicketRequest{Name: tk1.GetName()}, st1)
		}()
		select {
		case <-st1.notify:
		case <-time.After(time.Second):
			t.Fatal("did not receive initial SEARCHING")
		}
		if _, err := m.CancelMatchmakingTicket(ctx1, &mmpb.CancelMatchmakingTicketRequest{Name: tk1.GetName()}); err != nil {
			t.Fatalf("CancelMatchmakingTicket: %v", err)
		}
		// Second cancel is idempotent.
		if _, err := m.CancelMatchmakingTicket(ctx1, &mmpb.CancelMatchmakingTicketRequest{Name: tk1.GetName()}); err != nil {
			t.Fatalf("second CancelMatchmakingTicket: %v", err)
		}
		if err := <-errCh; err != nil {
			t.Fatalf("TrackMatchmakingTicket after cancel: %v", err)
		}
		got := st1.got()
		if len(got) != 2 || got[0].GetState() != mmpb.MatchmakingTicket_SEARCHING || got[1].GetState() != mmpb.MatchmakingTicket_CANCELLED {
			t.Fatalf("cancel states = %v, want [SEARCHING, CANCELLED]", got)
		}

		// Cancel via stream disconnect.
		ctx2, cancel2 := context.WithCancel(bearerCtx(11, "u-coop-2"))
		tk2, err := m.CreateMatchmakingTicket(ctx2, mmTicketReq("coop_regular_config", map[string]string{"shift_id": "s1"}))
		if err != nil {
			t.Fatalf("CreateMatchmakingTicket 2: %v", err)
		}
		st2 := newFakeStream[mmpb.MatchmakingTicket](ctx2)
		errCh2 := make(chan error, 1)
		go func() {
			errCh2 <- m.TrackMatchmakingTicket(&mmpb.TrackMatchmakingTicketRequest{Name: tk2.GetName()}, st2)
		}()
		select {
		case <-st2.notify:
		case <-time.After(time.Second):
			t.Fatal("did not receive initial SEARCHING on stream 2")
		}
		cancel2()
		if err := <-errCh2; err != context.Canceled {
			t.Fatalf("disconnect err = %v, want context.Canceled", err)
		}
		m.mu.Lock()
		waitingCount := len(m.waiting)
		m.mu.Unlock()
		if waitingCount != 0 {
			t.Fatalf("waiting queues = %d after disconnect, want 0", waitingCount)
		}
	})

	// 3. 8 solo VS players wait in SEARCHING until the 8th arrives, then all 8 receive one 8/8 session.
	t.Run("Full8PlayerVersusMatch", func(t *testing.T) {
		matchQueueTimeout = 5 * time.Second
		g := newSessionServer()
		m := newMatchmaker(g)

		type result struct {
			uid   string
			final *mmpb.MatchmakingTicket
			err   error
		}
		results := make(chan result, 8)
		streams := make([]*fakeStream[mmpb.MatchmakingTicket], 8)
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			uid := fmt.Sprintf("u-vs-%d", i+1)
			ctx := bearerCtx(uint64(200+i), uid)
			tk, err := m.CreateMatchmakingTicket(ctx, mmTicketReq("regular_match_config", map[string]string{"game_mode": "Regular"}))
			if err != nil {
				t.Fatalf("create %s: %v", uid, err)
			}
			st := newFakeStream[mmpb.MatchmakingTicket](ctx)
			streams[i] = st
			wg.Add(1)
			go func(ctx context.Context, uid, name string, st *fakeStream[mmpb.MatchmakingTicket]) {
				defer wg.Done()
				err := m.TrackMatchmakingTicket(&mmpb.TrackMatchmakingTicketRequest{
					Name:                name,
					IncludeIdTokenUsers: []string{"tenants/current/users/current"},
				}, st)
				var final *mmpb.MatchmakingTicket
				if got := st.got(); len(got) > 0 {
					final = got[len(got)-1]
				}
				results <- result{uid: uid, final: final, err: err}
			}(ctx, uid, tk.GetName(), st)
			if i < 7 {
				select {
				case <-st.notify:
				case <-time.After(time.Second):
					t.Fatalf("player %d did not receive SEARCHING", i+1)
				}
				if len(g.sessions) != 0 {
					t.Fatalf("session opened early with %d players", i+1)
				}
			}
		}
		wg.Wait()
		close(results)

		var sessionName string
		for r := range results {
			if r.err != nil {
				t.Fatalf("%s track err: %v", r.uid, r.err)
			}
			if r.final.GetState() != mmpb.MatchmakingTicket_SUCCEEDED {
				t.Fatalf("%s final state = %v, want SUCCEEDED", r.uid, r.final.GetState())
			}
			gs := r.final.GetGameSession()
			if gs.GetCurrentParticipantCount() != 8 || gs.GetMaxParticipantCount() != 8 {
				t.Fatalf("%s session count = %d/%d, want 8/8", r.uid, gs.GetCurrentParticipantCount(), gs.GetMaxParticipantCount())
			}
			if sessionName == "" {
				sessionName = gs.GetName()
			} else if gs.GetName() != sessionName {
				t.Fatalf("%s got session %s, want %s", r.uid, gs.GetName(), sessionName)
			}
			tokenCount := 0
			for _, ms := range r.final.GetMatchedUserSessions() {
				mine := lastSeg(ms.GetUserDefinition().GetUser()) == r.uid
				hasTok := ms.GetMatchmakingIdToken() != ""
				if mine != hasTok {
					t.Fatalf("%s token scoping mismatch on %s: hasTok=%v", r.uid, ms.GetUserDefinition().GetUser(), hasTok)
				}
				if hasTok {
					tokenCount++
				}
			}
			if tokenCount != 1 {
				t.Fatalf("%s got %d tokens, want 1", r.uid, tokenCount)
			}
		}
	})

	// 4. Salmon Run party packing: 3 + 2 + 1 matches 3+1 first, then another 2 matches 2+2.
	t.Run("CoopPartyPacking", func(t *testing.T) {
		matchQueueTimeout = 5 * time.Second
		g := newSessionServer()
		m := newMatchmaker(g)

		delegate := func(hostPID uint64, hostUID string, mates ...struct {
			pid uint64
			uid string
		}) ([]string, []*mmpb.UserDefinition) {
			uds := []*mmpb.UserDefinition{{User: "tenants/current/users/" + hostUID}}
			var toks []string
			for _, mate := range mates {
				resp, err := g.IssueUserDelegationToken(bearerCtx(mate.pid, mate.uid), &mmpb.IssueUserDelegationTokenRequest{
					DelegatorUser:     "tenants/current/users/current",
					MandataryUser:     "tenants/current/users/" + hostUID,
					DelegationActions: []mmpb.DelegationAction{mmpb.DelegationAction_ANY_PARTICIPATION},
				})
				if err != nil {
					t.Fatalf("delegate %s -> %s: %v", mate.uid, hostUID, err)
				}
				toks = append(toks, resp.GetUserDelegationDetail().GetUserDelegationToken())
				uds = append(uds, &mmpb.UserDefinition{User: "tenants/current/users/" + mate.uid})
			}
			return toks, uds
		}

		// Queue party of 3, then party of 2 (cannot combine -> 5 > 4), then solo 1 (matches 3+1 = 4).
		tok3, uds3 := delegate(301, "u-t3a", struct {
			pid uint64
			uid string
		}{302, "u-t3b"}, struct {
			pid uint64
			uid string
		}{303, "u-t3c"})
		tk3, err := m.CreateMatchmakingTicket(bearerCtx(301, "u-t3a"), &mmpb.CreateMatchmakingTicketRequest{
			UserDelegationTokens: tok3,
			MatchmakingTicket: &mmpb.MatchmakingTicket{
				MatchmakingConfig: "tenants/current/matchmakingConfigs/coop_regular_config",
				UserDefinitions:   uds3,
			},
		})
		if err != nil {
			t.Fatalf("party 3 create: %v", err)
		}

		tok2a, uds2a := delegate(311, "u-t2a", struct {
			pid uint64
			uid string
		}{312, "u-t2b"})
		tk2a, err := m.CreateMatchmakingTicket(bearerCtx(311, "u-t2a"), &mmpb.CreateMatchmakingTicketRequest{
			UserDelegationTokens: tok2a,
			MatchmakingTicket: &mmpb.MatchmakingTicket{
				MatchmakingConfig: "tenants/current/matchmakingConfigs/coop_regular_config",
				UserDefinitions:   uds2a,
			},
		})
		if err != nil {
			t.Fatalf("party 2a create: %v", err)
		}
		if len(g.sessions) != 0 {
			t.Fatal("3+2 must not form a 4-player coop session")
		}

		tk1, err := m.CreateMatchmakingTicket(bearerCtx(321, "u-solo1"), mmTicketReq("coop_regular_config", nil))
		if err != nil {
			t.Fatalf("solo 1 create: %v", err)
		}

		// Both tk3 and tk1 should now be SUCCEEDED in the same 4/4 session.
		st3 := newFakeStream[mmpb.MatchmakingTicket](bearerCtx(301, "u-t3a"))
		if err := m.TrackMatchmakingTicket(&mmpb.TrackMatchmakingTicketRequest{Name: tk3.GetName()}, st3); err != nil {
			t.Fatalf("track tk3: %v", err)
		}
		st1 := newFakeStream[mmpb.MatchmakingTicket](bearerCtx(321, "u-solo1"))
		if err := m.TrackMatchmakingTicket(&mmpb.TrackMatchmakingTicketRequest{Name: tk1.GetName()}, st1); err != nil {
			t.Fatalf("track tk1: %v", err)
		}
		s3Final := st3.got()[len(st3.got())-1]
		s1Final := st1.got()[len(st1.got())-1]
		if s3Final.GetState() != mmpb.MatchmakingTicket_SUCCEEDED || s1Final.GetGameSession().GetName() != s3Final.GetGameSession().GetName() || s3Final.GetGameSession().GetCurrentParticipantCount() != 4 {
			t.Fatalf("3+1 match failed: s3=%v s1=%v", s3Final.GetState(), s1Final.GetGameSession().GetName())
		}

		// Second party of 2 pairs with waiting party 2a into a second 4/4 session.
		tok2b, uds2b := delegate(331, "u-t2c", struct {
			pid uint64
			uid string
		}{332, "u-t2d"})
		tk2b, err := m.CreateMatchmakingTicket(bearerCtx(331, "u-t2c"), &mmpb.CreateMatchmakingTicketRequest{
			UserDelegationTokens: tok2b,
			MatchmakingTicket: &mmpb.MatchmakingTicket{
				MatchmakingConfig: "tenants/current/matchmakingConfigs/coop_regular_config",
				UserDefinitions:   uds2b,
			},
		})
		if err != nil {
			t.Fatalf("party 2b create: %v", err)
		}
		st2a := newFakeStream[mmpb.MatchmakingTicket](bearerCtx(311, "u-t2a"))
		st2b := newFakeStream[mmpb.MatchmakingTicket](bearerCtx(331, "u-t2c"))
		if err := m.TrackMatchmakingTicket(&mmpb.TrackMatchmakingTicketRequest{Name: tk2a.GetName()}, st2a); err != nil {
			t.Fatalf("track tk2a: %v", err)
		}
		if err := m.TrackMatchmakingTicket(&mmpb.TrackMatchmakingTicketRequest{Name: tk2b.GetName()}, st2b); err != nil {
			t.Fatalf("track tk2b: %v", err)
		}
		s2aFinal := st2a.got()[len(st2a.got())-1]
		s2bFinal := st2b.got()[len(st2b.got())-1]
		if s2aFinal.GetState() != mmpb.MatchmakingTicket_SUCCEEDED || s2aFinal.GetGameSession().GetName() != s2bFinal.GetGameSession().GetName() || s2aFinal.GetGameSession().GetName() == s3Final.GetGameSession().GetName() {
			t.Fatalf("2+2 match failed: s2a=%s s2b=%s", s2aFinal.GetGameSession().GetName(), s2bFinal.GetGameSession().GetName())
		}
	})

	// 5. Version isolation, poolKey separation, and duplicate-owner replacement.
	t.Run("VersionPoolKeyAndDuplicateOwner", func(t *testing.T) {
		matchQueueTimeout = 5 * time.Second
		g := newSessionServer()
		m := newMatchmaker(g)

		rememberAppVersion("u-ver-a", "002c0000")
		rememberAppVersion("u-ver-b", "002b0000")
		defer ForgetAppVersion("u-ver-a")
		defer ForgetAppVersion("u-ver-b")

		// Two Tableturf (cap 2) players on different title versions must not match.
		if _, err := m.CreateMatchmakingTicket(bearerCtx(401, "u-ver-a"), mmTicketReq("minigame_config", nil)); err != nil {
			t.Fatalf("create ver-a: %v", err)
		}
		if _, err := m.CreateMatchmakingTicket(bearerCtx(402, "u-ver-b"), mmTicketReq("minigame_config", nil)); err != nil {
			t.Fatalf("create ver-b: %v", err)
		}
		if len(g.sessions) != 0 {
			t.Fatal("different title versions matched together")
		}

		// Duplicate ticket from u-ver-a replaces its earlier ticket rather than matching with itself.
		tkOld, err := m.CreateMatchmakingTicket(bearerCtx(401, "u-ver-a"), mmTicketReq("minigame_config", nil))
		if err != nil {
			t.Fatalf("re-create ver-a: %v", err)
		}
		if len(g.sessions) != 0 {
			t.Fatal("duplicate owner matched with self")
		}
		stOld := newFakeStream[mmpb.MatchmakingTicket](bearerCtx(401, "u-ver-a"))
		errCh := make(chan error, 1)
		go func() {
			errCh <- m.TrackMatchmakingTicket(&mmpb.TrackMatchmakingTicketRequest{Name: tkOld.GetName()}, stOld)
		}()
		select {
		case <-stOld.notify:
		case <-time.After(time.Second):
			t.Fatal("did not get SEARCHING on tkOld")
		}
		// Replacing tkOld cancels tkOld's waiting tracker.
		if _, err := m.CreateMatchmakingTicket(bearerCtx(401, "u-ver-a"), mmTicketReq("minigame_config", nil)); err != nil {
			t.Fatalf("replace ver-a: %v", err)
		}
		if err := <-errCh; err != nil {
			t.Fatalf("tkOld track err: %v", err)
		}
		if got := stOld.got(); got[len(got)-1].GetState() != mmpb.MatchmakingTicket_CANCELLED {
			t.Fatalf("replaced ticket state = %v, want CANCELLED", got[len(got)-1].GetState())
		}
	})

	// 6. Backfill ticket fills remaining seats in an active session.
	t.Run("BackfillSession", func(t *testing.T) {
		matchQueueTimeout = 5 * time.Second
		g := newSessionServer()
		m := newMatchmaker(g)

		// First form a 4/4 Salmon Run session, then 2 players leave -> 2/4 remaining.
		var sessionName string
		for i := 1; i <= 4; i++ {
			uid := fmt.Sprintf("u-bf-%d", i)
			tk, err := m.CreateMatchmakingTicket(bearerCtx(uint64(500+i), uid), mmTicketReq("coop_regular_config", map[string]string{"shift_id": "bf"}))
			if err != nil {
				t.Fatalf("seed %s: %v", uid, err)
			}
			if i == 4 {
				st := newFakeStream[mmpb.MatchmakingTicket](bearerCtx(504, uid))
				if err := m.TrackMatchmakingTicket(&mmpb.TrackMatchmakingTicketRequest{Name: tk.GetName()}, st); err != nil {
					t.Fatalf("track seed 4: %v", err)
				}
				sessionName = st.got()[len(st.got())-1].GetGameSession().GetName()
			}
		}
		gsid := lastSeg(sessionName)
		g.dropMember(gsid, "u-bf-3")
		g.dropMember(gsid, "u-bf-4")

		// Remaining member u-bf-1 opens a Backfill ticket for the 2 open seats.
		bfTk, err := m.CreateMatchmakingTicket(bearerCtx(501, "u-bf-1"), &mmpb.CreateMatchmakingTicketRequest{
			MatchmakingTicket: &mmpb.MatchmakingTicket{
				MatchmakingConfig: "tenants/current/matchmakingConfigs/coop_regular_config",
				Backfill:          &mmpb.Backfill{GameSession: sessionName},
			},
		})
		if err != nil {
			t.Fatalf("backfill create: %v", err)
		}
		stBF := newFakeStream[mmpb.MatchmakingTicket](bearerCtx(501, "u-bf-1"))
		bfDone := make(chan error, 1)
		go func() {
			bfDone <- m.TrackMatchmakingTicket(&mmpb.TrackMatchmakingTicketRequest{Name: bfTk.GetName()}, stBF)
		}()
		select {
		case <-stBF.notify:
		case <-time.After(time.Second):
			t.Fatal("backfill did not enter SEARCHING")
		}

		// One newcomer is not enough (3/4); second newcomer fills the session to 4/4.
		tkNew1, err := m.CreateMatchmakingTicket(bearerCtx(510, "u-new-1"), mmTicketReq("coop_regular_config", map[string]string{"shift_id": "bf"}))
		if err != nil {
			t.Fatalf("newcomer 1 create: %v", err)
		}
		select {
		case err := <-bfDone:
			t.Fatalf("backfill finished early with only 1 newcomer: err=%v", err)
		case <-time.After(20 * time.Millisecond):
		}
		tkNew2, err := m.CreateMatchmakingTicket(bearerCtx(511, "u-new-2"), mmTicketReq("coop_regular_config", map[string]string{"shift_id": "bf"}))
		if err != nil {
			t.Fatalf("newcomer 2 create: %v", err)
		}
		if err := <-bfDone; err != nil {
			t.Fatalf("backfill track err: %v", err)
		}
		bfFinal := stBF.got()[len(stBF.got())-1]
		if bfFinal.GetState() != mmpb.MatchmakingTicket_SUCCEEDED || bfFinal.GetGameSession().GetName() != sessionName || bfFinal.GetGameSession().GetCurrentParticipantCount() != 4 {
			t.Fatalf("backfill final = %v %s (%d)", bfFinal.GetState(), bfFinal.GetGameSession().GetName(), bfFinal.GetGameSession().GetCurrentParticipantCount())
		}

		for _, tc := range []struct {
			pid  uint64
			uid  string
			name string
		}{
			{510, "u-new-1", tkNew1.GetName()},
			{511, "u-new-2", tkNew2.GetName()},
		} {
			st := newFakeStream[mmpb.MatchmakingTicket](bearerCtx(tc.pid, tc.uid))
			if err := m.TrackMatchmakingTicket(&mmpb.TrackMatchmakingTicketRequest{
				Name:                tc.name,
				IncludeIdTokenUsers: []string{"tenants/current/users/current"},
			}, st); err != nil {
				t.Fatalf("track %s: %v", tc.uid, err)
			}
			fin := st.got()[len(st.got())-1]
			if fin.GetState() != mmpb.MatchmakingTicket_SUCCEEDED || fin.GetGameSession().GetName() != sessionName {
				t.Fatalf("newcomer %s final = %v %s, want SUCCEEDED %s", tc.uid, fin.GetState(), fin.GetGameSession().GetName(), sessionName)
			}
		}
	})
}

func TestSplatoon3CoopPartialWait(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	oldOpts, oldDelay, oldTimeout := titleOptions, placeDelay, matchQueueTimeout
	defer func() {
		titleOptions, placeDelay, matchQueueTimeout = oldOpts, oldDelay, oldTimeout
	}()
	placeDelay = 0
	matchQueueTimeout = 5 * time.Second

	// 1. Two Salmon Run players launch together into a shared 2/4 session after CoopPartialWait.
	t.Run("TwoPlayerPartialLaunch", func(t *testing.T) {
		titleOptions = Options{ConfigProperties: true, Matchmaker: true, WaitForFullMatch: true, CoopPartialWait: 60 * time.Millisecond}
		g := newSessionServer()
		m := newMatchmaker(g)

		ctx1 := bearerCtx(601, "u-coop-p1")
		ctx2 := bearerCtx(602, "u-coop-p2")
		tk1, err := m.CreateMatchmakingTicket(ctx1, mmTicketReq("coop_regular_config", map[string]string{"shift_id": "partial-2"}))
		if err != nil {
			t.Fatalf("create 1: %v", err)
		}
		tk2, err := m.CreateMatchmakingTicket(ctx2, mmTicketReq("coop_regular_config", map[string]string{"shift_id": "partial-2"}))
		if err != nil {
			t.Fatalf("create 2: %v", err)
		}
		st1 := newFakeStream[mmpb.MatchmakingTicket](ctx1)
		st2 := newFakeStream[mmpb.MatchmakingTicket](ctx2)
		var wg sync.WaitGroup
		wg.Add(2)
		errs := make(chan error, 2)
		go func() {
			defer wg.Done()
			errs <- m.TrackMatchmakingTicket(&mmpb.TrackMatchmakingTicketRequest{Name: tk1.GetName()}, st1)
		}()
		go func() {
			defer wg.Done()
			errs <- m.TrackMatchmakingTicket(&mmpb.TrackMatchmakingTicketRequest{Name: tk2.GetName()}, st2)
		}()
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("track err: %v", err)
			}
		}
		fin1 := st1.got()[len(st1.got())-1]
		fin2 := st2.got()[len(st2.got())-1]
		if fin1.GetState() != mmpb.MatchmakingTicket_SUCCEEDED || fin2.GetState() != mmpb.MatchmakingTicket_SUCCEEDED {
			t.Fatalf("states = (%v, %v), want SUCCEEDED", fin1.GetState(), fin2.GetState())
		}
		if fin1.GetGameSession().GetName() != fin2.GetGameSession().GetName() {
			t.Fatalf("players placed in different sessions: %s vs %s", fin1.GetGameSession().GetName(), fin2.GetGameSession().GetName())
		}
		if got := fin1.GetGameSession().GetCurrentParticipantCount(); got != 2 {
			t.Fatalf("participant count = %d, want 2", got)
		}
		if got := fin1.GetGameSession().GetMaxParticipantCount(); got != 4 {
			t.Fatalf("max participant count = %d, want 4", got)
		}
	})

	// 2. Full 4-player Salmon Run still launches immediately without waiting for CoopPartialWait.
	t.Run("FourPlayerImmediateLaunch", func(t *testing.T) {
		titleOptions = Options{ConfigProperties: true, Matchmaker: true, WaitForFullMatch: true, CoopPartialWait: 10 * time.Second}
		g := newSessionServer()
		m := newMatchmaker(g)

		start := time.Now()
		var tks []*mmpb.MatchmakingTicket
		for i := range 4 {
			ctx := bearerCtx(uint64(610+i), fmt.Sprintf("u-coop-full-%d", i))
			tk, err := m.CreateMatchmakingTicket(ctx, mmTicketReq("coop_bigrun_config", map[string]string{"shift_id": "full-4"}))
			if err != nil {
				t.Fatalf("create %d: %v", i, err)
			}
			tks = append(tks, tk)
		}
		st := newFakeStream[mmpb.MatchmakingTicket](bearerCtx(610, "u-coop-full-0"))
		if err := m.TrackMatchmakingTicket(&mmpb.TrackMatchmakingTicketRequest{Name: tks[0].GetName()}, st); err != nil {
			t.Fatalf("track: %v", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("4-player coop waited %s instead of launching immediately", elapsed)
		}
		fin := st.got()[len(st.got())-1]
		if fin.GetState() != mmpb.MatchmakingTicket_SUCCEEDED || fin.GetGameSession().GetCurrentParticipantCount() != 4 {
			t.Fatalf("final = %v (%d/4)", fin.GetState(), fin.GetGameSession().GetCurrentParticipantCount())
		}
	})

	// 3. Public Versus (regular_match_config) NEVER partial-fills even when CoopPartialWait is set.
	t.Run("PublicVersusNeverPartialFills", func(t *testing.T) {
		titleOptions = Options{ConfigProperties: true, Matchmaker: true, WaitForFullMatch: true, CoopPartialWait: 20 * time.Millisecond}
		matchQueueTimeout = 80 * time.Millisecond
		g := newSessionServer()
		m := newMatchmaker(g)

		ctx := bearerCtx(620, "u-vs-never-partial")
		tk, err := m.CreateMatchmakingTicket(ctx, mmTicketReq("regular_match_config", map[string]string{"game_mode": "Regular"}))
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		st := newFakeStream[mmpb.MatchmakingTicket](ctx)
		if err := m.TrackMatchmakingTicket(&mmpb.TrackMatchmakingTicketRequest{Name: tk.GetName()}, st); err != nil {
			t.Fatalf("track: %v", err)
		}
		fin := st.got()[len(st.got())-1]
		if fin.GetState() != mmpb.MatchmakingTicket_TIMED_OUT {
			t.Fatalf("public VS final = %v, want TIMED_OUT", fin.GetState())
		}
	})

	// 4. Version isolation is preserved during partial-fill launches.
	t.Run("VersionIsolationPreserved", func(t *testing.T) {
		titleOptions = Options{ConfigProperties: true, Matchmaker: true, WaitForFullMatch: true, CoopPartialWait: 40 * time.Millisecond}
		matchQueueTimeout = 5 * time.Second
		g := newSessionServer()
		m := newMatchmaker(g)

		appVersionByUID.Store("u-coop-v1", "002a0000")
		appVersionByUID.Store("u-coop-v2", "002c0000")
		defer func() {
			appVersionByUID.Delete("u-coop-v1")
			appVersionByUID.Delete("u-coop-v2")
		}()

		ctx1 := bearerCtx(630, "u-coop-v1")
		ctx2 := bearerCtx(631, "u-coop-v2")
		tk1, err := m.CreateMatchmakingTicket(ctx1, mmTicketReq("coop_regular_config", map[string]string{"shift_id": "ver"}))
		if err != nil {
			t.Fatalf("create 1: %v", err)
		}
		tk2, err := m.CreateMatchmakingTicket(ctx2, mmTicketReq("coop_regular_config", map[string]string{"shift_id": "ver"}))
		if err != nil {
			t.Fatalf("create 2: %v", err)
		}
		st1 := newFakeStream[mmpb.MatchmakingTicket](ctx1)
		st2 := newFakeStream[mmpb.MatchmakingTicket](ctx2)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = m.TrackMatchmakingTicket(&mmpb.TrackMatchmakingTicketRequest{Name: tk1.GetName()}, st1)
		}()
		go func() {
			defer wg.Done()
			_ = m.TrackMatchmakingTicket(&mmpb.TrackMatchmakingTicketRequest{Name: tk2.GetName()}, st2)
		}()
		wg.Wait()
		fin1 := st1.got()[len(st1.got())-1]
		fin2 := st2.got()[len(st2.got())-1]
		if fin1.GetState() != mmpb.MatchmakingTicket_SUCCEEDED || fin2.GetState() != mmpb.MatchmakingTicket_SUCCEEDED {
			t.Fatalf("states = (%v, %v), want SUCCEEDED", fin1.GetState(), fin2.GetState())
		}
		if fin1.GetGameSession().GetName() == fin2.GetGameSession().GetName() {
			t.Fatalf("incompatible versions merged into same partial coop session: %s", fin1.GetGameSession().GetName())
		}
	})
}
