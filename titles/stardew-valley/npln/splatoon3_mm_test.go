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
		"regular_match_config":               8,
		"bankara_match_challenge_ar_config":  8,
		"bankara_match_open_oneshot_config":  8,
		"x_match_upper_oneshot_config":       8,
		"fest_match_tricolor_oneshot_config": 8,
		"league_match_pair_oneshot_config":   8,
		"coop_regular_config":                4,
		"coop_bigrun_config":                 4,
		"coop_team_contest_config":           4,
		"private_match_config":               10,
		"join_room_2_no_referee_config":      2,
		"join_room_4_no_referee_config":      4,
		"join_room_8_no_referee_config":      8,
		"minigame_config":                    2,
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
}
