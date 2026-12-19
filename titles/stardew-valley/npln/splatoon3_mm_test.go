package npln

import (
	"testing"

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
