package npln

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	commonpb "github.com/openpak/npln/proto/common"
	mmpb "github.com/openpak/npln/proto/matchmaking/v1"
)

func bearerCtx(pid uint64, uid string) context.Context {
	tok := newToken(pid, Tenant+"/users/"+uid, Tenant, AppID)
	return metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "bearer "+tok.AccessToken))
}

// One check over the session trust boundary: the caller is named by the bearer and not by the
// uid header, only the host may sync a farm, and an expired token is no identity at all.
func TestSessionIdentityIsTheBearer(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	t.Setenv("NPLN_TURN_SECRET", "s")
	g := newSessionServer()

	// A uid header with no bearer is refused.
	spoof := metadata.NewIncomingContext(context.Background(), metadata.Pairs("uid", "u-victim"))
	if _, err := g.CreateGameSessionCreationTicket(spoof, &mmpb.CreateGameSessionCreationTicketRequest{}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("uid header alone created a farm: %v", err)
	}

	host := bearerCtx(1, "u-host")
	tk, err := g.CreateGameSessionCreationTicket(host, &mmpb.CreateGameSessionCreationTicketRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var gsName string
	for id := range g.sessions {
		gsName = Tenant + "/gameSessions/" + id
	}
	if mem := g.members[lastSeg(gsName)]; len(mem) != 1 || lastSeg(mem[0].GetUser()) != "u-host" {
		t.Fatalf("host not named by its bearer: %+v (ticket %s)", mem, tk.GetName())
	}

	// A joiner claiming the host's uid in metadata is still the joiner.
	joinTok := newToken(2, Tenant+"/users/u-joiner", Tenant, AppID)
	joiner := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "bearer "+joinTok.AccessToken, "uid", "u-host"))
	if _, err := g.JoinGameSession(joiner, &mmpb.JoinGameSessionRequest{Name: gsName}); err != nil {
		t.Fatal(err)
	}
	sync := &mmpb.SyncGameSessionRequest{GameSession: &mmpb.GameSession{Name: gsName, MaxParticipantCount: 1}}
	if _, err := g.SyncGameSession(joiner, sync); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("joiner synced the host's farm: %v", err)
	}
	if _, err := g.SyncGameSession(host, sync); err != nil {
		t.Fatalf("host sync refused: %v", err)
	}

	// Expiry is enforced on every use.
	expired := signJWT(map[string]any{"alg": "ES256"}, map[string]any{
		"exp": time.Now().Add(-time.Second).Unix(), "sub": "u-host", "npln": map[string]any{"ext_id": "1"},
	})
	if _, ok := verifyJWT(expired); ok {
		t.Fatal("expired token verified")
	}
}

// The room-code answer spells the session with the real tenant, never the client's
// "tenants/current" alias, and the code resolves back to it. Only the authenticated host
// (or a member of a matchmaker pool) may mint a short alias for an existing session.
func TestShortAliasNamesTheRealTenant(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	g := newSessionServer()
	host := bearerCtx(1, "u-host")
	guest := bearerCtx(2, "u-guest")
	outsider := bearerCtx(3, "u-outsider")

	if _, err := g.CreateGameSessionCreationTicket(host, &mmpb.CreateGameSessionCreationTicketRequest{}); err != nil {
		t.Fatal(err)
	}
	var gsid string
	for id := range g.sessions {
		gsid = id
	}
	if _, err := g.JoinGameSession(guest, &mmpb.JoinGameSessionRequest{Name: Tenant + "/gameSessions/" + gsid}); err != nil {
		t.Fatal(err)
	}

	req := &mmpb.CreateGameSessionShortAliasRequest{
		GameSessionShortAlias: &mmpb.GameSessionShortAlias{GameSession: "tenants/current/gameSessions/" + gsid},
	}
	if _, err := g.CreateGameSessionShortAlias(context.Background(), req); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unauthenticated short alias: got %v, want Unauthenticated", err)
	}
	if _, err := g.CreateGameSessionShortAlias(outsider, req); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("outsider short alias: got %v, want PermissionDenied", err)
	}
	if _, err := g.CreateGameSessionShortAlias(guest, req); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("non-host guest short alias: got %v, want PermissionDenied", err)
	}
	if _, err := g.CreateGameSessionShortAlias(host, &mmpb.CreateGameSessionShortAliasRequest{
		GameSessionShortAlias: &mmpb.GameSessionShortAlias{GameSession: "tenants/current/gameSessions/missing"},
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing session short alias: got %v, want NotFound", err)
	}

	a, err := g.CreateGameSessionShortAlias(host, req)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(a.GetName(), Tenant+"/GameSessionShortAliases/") {
		t.Fatalf("name = %q: the SDK parses the collection as GameSessionShortAliases", a.GetName())
	}
	if want := Tenant + "/gameSessions/" + gsid; a.GetGameSession() != want {
		t.Fatalf("game_session = %q, want %q", a.GetGameSession(), want)
	}
	code := lastSeg(a.GetName())
	if len(code) != 6 || strings.Trim(code, roomCodeLetters) != "" || strings.ContainsAny(code, "IOZ") {
		t.Fatalf("room code %q: Dinkum's screen takes 6 capitals", code)
	}
	b, err := g.GetGameSessionShortAlias(context.Background(), &mmpb.GetGameSessionShortAliasRequest{Name: "tenants/current/GameSessionShortAliases/" + strings.ToLower(code)})
	if err != nil || b.GetName() != a.GetName() || b.GetGameSession() != a.GetGameSession() {
		t.Fatalf("lookup: %v %v (want name=%q session=%q)", b, err, a.GetName(), a.GetGameSession())
	}

	// Members of a hostless Matchmaker pool may mint an alias for their pool; outsiders may not.
	oldPlaceDelay := placeDelay
	placeDelay = 0
	defer func() { placeDelay = oldPlaceDelay }()
	mm := newMatchmaker(g)
	pooled := track(t, mm, 2, "u-guest", "CourseMatch_20221202", map[string]string{"MatchingKey": "pool-alias"})
	poolReq := &mmpb.CreateGameSessionShortAliasRequest{
		GameSessionShortAlias: &mmpb.GameSessionShortAlias{GameSession: pooled.GetGameSession().GetName()},
	}
	if _, err := g.CreateGameSessionShortAlias(outsider, poolReq); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("outsider pool short alias: got %v, want PermissionDenied", err)
	}
	if _, err := g.CreateGameSessionShortAlias(guest, poolReq); err != nil {
		t.Fatalf("pool member short alias failed: %v", err)
	}
}

// Peace Walker's config names carry the lobby size; a size the host asks for still wins, and
// names outside the Mmc_ family keep the default.
func TestCapacityFromConfigName(t *testing.T) {
	for cfg, want := range map[string]int32{
		"tenants/current/matchmakingConfigs/Mmc_CoOps2":  2,
		"tenants/current/matchmakingConfigs/Mmc_CoOps4":  4,
		"tenants/current/matchmakingConfigs/Mmc_CoOps":   0,
		"tenants/current/matchmakingConfigs/Mmc_Big99":   0,
		"tenants/current/matchmakingConfigs/Farm4Player": 0,
		"tenants/current/matchmakingConfigs/Match2":      0,
	} {
		if got := capacityFromConfig(cfg); got != want {
			t.Errorf("%s: %d, want %d", cfg, got, want)
		}
	}

	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	create := func(cfg string, max int32) *mmpb.GameSession {
		t.Helper()
		g := newSessionServer()
		if _, err := g.CreateGameSessionCreationTicket(bearerCtx(1, "u-host"), &mmpb.CreateGameSessionCreationTicketRequest{GameSessionCreationTicket: &mmpb.GameSessionCreationTicket{
			MatchmakingConfig: cfg, GameSession: &mmpb.GameSession{MaxParticipantCount: max}}}); err != nil {
			t.Fatal(err)
		}
		for _, s := range g.sessions {
			return s
		}
		t.Fatal("session not stored")
		return nil
	}
	if s := create("tenants/current/matchmakingConfigs/Mmc_CoOps2", 0); s.GetMaxParticipantCount() != 2 {
		t.Fatalf("Mmc_CoOps2 room holds %d", s.GetMaxParticipantCount())
	}
	if s := create("tenants/current/matchmakingConfigs/Mmc_CoOps2", 3); s.GetMaxParticipantCount() != 3 {
		t.Fatalf("the host's own size was overridden: %d", s.GetMaxParticipantCount())
	}
	if s := create("tenants/current/matchmakingConfigs/Farm4Player", 0); s.GetMaxParticipantCount() != 4 {
		t.Fatalf("Stardew's farm holds %d", s.GetMaxParticipantCount())
	}
}

// Config properties are stamped only for a title that asks for them; Stardew's joiners drop a
// farm that carries them.
func TestConfigPropertiesAreATitleOption(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	defer func() { titleOptions = Options{} }()
	for _, on := range []bool{false, true} {
		titleOptions = Options{ConfigProperties: on}
		g := newSessionServer()
		_, err := g.CreateGameSessionCreationTicket(bearerCtx(1, "u-host"), &mmpb.CreateGameSessionCreationTicketRequest{GameSessionCreationTicket: &mmpb.GameSessionCreationTicket{
			MatchmakingConfig: "tenants/current/matchmakingConfigs/Mmc_CoOps2",
			GameSession: &mmpb.GameSession{Properties: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
				"MatchMode": {ValueType: &commonpb.Value_StringValue{StringValue: "COOPS"}}}}}}})
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range g.sessions {
			f := s.GetProperties().GetFields()
			if f["MatchMode"].GetStringValue() != "COOPS" {
				t.Fatalf("host property lost: %v", f)
			}
			if _, has := f["_BaseConfigName"]; has != on || (on && f["_BaseConfigName"].GetStringValue() != "Mmc_CoOps2") {
				t.Fatalf("ConfigProperties=%v: properties %v", on, f)
			}
		}
	}
}

// A join answers with the joiner's own matched session only, carrying its token; the host's
// entry has none, and a client handed it cannot open gamesync.
func TestJoinAnswersOnlyTheJoiner(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	g := newSessionServer()
	if _, err := g.CreateGameSessionCreationTicket(bearerCtx(1, "u-host"), &mmpb.CreateGameSessionCreationTicketRequest{}); err != nil {
		t.Fatal(err)
	}
	var gsName string
	for _, s := range g.sessions {
		gsName = s.GetName()
	}
	resp, err := g.JoinGameSession(bearerCtx(2, "u-guest"), &mmpb.JoinGameSessionRequest{Name: gsName})
	if err != nil {
		t.Fatal(err)
	}
	m := resp.GetMatchedUserSessions()
	if len(m) != 1 || lastSeg(m[0].GetUserDefinition().GetUser()) != "u-guest" || m[0].GetMatchmakingIdToken() == "" {
		t.Fatalf("matched sessions = %v, want the guest's alone with a token", m)
	}
	if !strings.HasPrefix(m[0].GetUserSession(), gsName+"/userSessions/") {
		t.Fatalf("user session %q is not under %q", m[0].GetUserSession(), gsName)
	}
	if n := len(resp.GetGameSession().GetUserSessions()); n != 2 {
		t.Fatalf("the session itself lists %d members, want both", n)
	}
}

// FriendSearch looks only in friends' rooms: a stranger named in it is refused, a friend's
// room is found, and an unset property is "any".
func TestFriendSearch(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	t.Setenv("NX_INTERNAL_KEY", "k")
	accounts := map[uint64]string{
		1: `{"pid":1,"baas_user_id":"1111111111111111","friends":[{"pid":2,"baas_user_id":"2222222222222222"}]}`,
		2: `{"pid":2,"baas_user_id":"2222222222222222","friends":[{"pid":1,"baas_user_id":"1111111111111111"}]}`,
		3: `{"pid":3,"baas_user_id":"3333333333333333","friends":[]}`,
	}
	adapter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ PID uint64 }
		json.NewDecoder(r.Body).Decode(&in)
		fmt.Fprint(w, accounts[in.PID])
	}))
	defer adapter.Close()
	oldURL := adapterURL
	adapterURL = adapter.URL
	defer func() { adapterURL = oldURL }()

	host, friend, stranger := userID("1111111111111111"), userID("2222222222222222"), userID("3333333333333333")
	g := newSessionServer()
	str := func(s string) *commonpb.Value {
		return &commonpb.Value{ValueType: &commonpb.Value_StringValue{StringValue: s}}
	}
	if _, err := g.CreateGameSessionCreationTicket(bearerCtx(1, host), &mmpb.CreateGameSessionCreationTicketRequest{GameSessionCreationTicket: &mmpb.GameSessionCreationTicket{
		MatchmakingConfig: "tenants/current/matchmakingConfigs/Mmc_CoOps2",
		GameSession:       &mmpb.GameSession{Properties: &commonpb.MapValue{Fields: map[string]*commonpb.Value{"MatchingKey": str("k1")}}}}}); err != nil {
		t.Fatal(err)
	}
	search := func(ctx context.Context, user string, props map[string]*commonpb.Value) (*mmpb.QueryGameSessionsResponse, error) {
		return g.QueryGameSessions(ctx, &mmpb.QueryGameSessionsRequest{
			GameSessionSearchConfig: "tenants/current/gameSessionSearchConfigs/FriendSearch",
			Users:                   []string{"tenants/current/users/" + user},
			Properties:              &commonpb.MapValue{Fields: props},
		})
	}

	got, err := search(bearerCtx(2, friend), host, map[string]*commonpb.Value{"MatchingKey": str("k1"), "Mode": {}})
	if err != nil || len(got.GetGameSessions()) != 1 {
		t.Fatalf("friend's search: %v, %v", got, err)
	}
	if got, err := search(bearerCtx(2, friend), host, map[string]*commonpb.Value{"MatchingKey": str("other")}); err != nil || len(got.GetGameSessions()) != 0 {
		t.Fatalf("MatchingKey filter ignored: %v, %v", got, err)
	}
	if _, err := search(bearerCtx(3, stranger), host, nil); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("a stranger searched the host's rooms: %v", err)
	}
	if _, err := g.QueryGameSessions(bearerCtx(2, friend), &mmpb.QueryGameSessionsRequest{GameSessionSearchConfig: "tenants/current/gameSessionSearchConfigs/FriendSearch"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("FriendSearch without a user: %v", err)
	}
}

// Creation tickets belong to their creator: another user cannot track or cancel them, canceling
// a PENDING ticket tears down its pending room, and canceling after SUCCEEDED leaves the live
// session intact.
func TestCreationTicketOwnershipAndCancel(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	oldDelay := createTrackDelay
	createTrackDelay = 0
	defer func() { createTrackDelay = oldDelay }()

	g := newSessionServer()
	host := bearerCtx(1, "u-host")
	other := bearerCtx(2, "u-other")

	tk, err := g.CreateGameSessionCreationTicket(host, &mmpb.CreateGameSessionCreationTicketRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var gsid string
	for id := range g.sessions {
		gsid = id
	}

	// Unauthenticated and non-owner Track/Cancel are refused.
	if err := g.TrackGameSessionCreationTicket(&mmpb.TrackGameSessionCreationTicketRequest{Name: tk.GetName()}, newFakeStream[mmpb.GameSessionCreationTicket](context.Background())); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unauthenticated Track: got %v, want Unauthenticated", err)
	}
	if err := g.TrackGameSessionCreationTicket(&mmpb.TrackGameSessionCreationTicketRequest{Name: tk.GetName()}, newFakeStream[mmpb.GameSessionCreationTicket](other)); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("non-owner Track: got %v, want PermissionDenied", err)
	}
	if _, err := g.CancelGameSessionCreationTicket(context.Background(), &mmpb.CancelGameSessionCreationTicketRequest{Name: tk.GetName()}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unauthenticated Cancel: got %v, want Unauthenticated", err)
	}
	if _, err := g.CancelGameSessionCreationTicket(other, &mmpb.CancelGameSessionCreationTicketRequest{Name: tk.GetName()}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("non-owner Cancel: got %v, want PermissionDenied", err)
	}
	if g.sessions[gsid] == nil {
		t.Fatal("refused Cancel deleted live session")
	}

	// Owner tracks to SUCCEEDED; subsequent Cancel must fail and keep the live session intact.
	stream := newFakeStream[mmpb.GameSessionCreationTicket](host)
	if err := g.TrackGameSessionCreationTicket(&mmpb.TrackGameSessionCreationTicketRequest{Name: tk.GetName()}, stream); err != nil {
		t.Fatalf("owner Track failed: %v", err)
	}
	got := stream.got()
	if len(got) != 2 || got[0].GetState() != mmpb.GameSessionCreationTicket_PENDING || got[1].GetState() != mmpb.GameSessionCreationTicket_SUCCEEDED {
		t.Fatalf("track states = %v", got)
	}
	if _, err := g.CancelGameSessionCreationTicket(host, &mmpb.CancelGameSessionCreationTicketRequest{Name: tk.GetName()}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("cancel after SUCCEEDED: got %v, want FailedPrecondition", err)
	}
	if g.sessions[gsid] == nil || len(g.members[gsid]) != 1 {
		t.Fatal("cancel after SUCCEEDED deleted live session or members")
	}

	// Owner canceling a still-PENDING ticket removes both ticket and pending session.
	tk2, err := g.CreateGameSessionCreationTicket(other, &mmpb.CreateGameSessionCreationTicketRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var pendingID string
	for id := range g.sessions {
		if id != gsid {
			pendingID = id
		}
	}
	if _, err := g.CancelGameSessionCreationTicket(other, &mmpb.CancelGameSessionCreationTicketRequest{Name: tk2.GetName()}); err != nil {
		t.Fatalf("cancel pending ticket failed: %v", err)
	}
	if g.sessions[pendingID] != nil || len(g.members[pendingID]) != 0 {
		t.Fatal("canceled pending ticket left session behind")
	}
}

// Room passwords are hidden from non-members in QueryGameSessions, GetGameSession, and
// BatchGetGameSessions, while remaining enforced on JoinGameSession and visible to members.
func TestSessionPasswordHiddenFromNonMembers(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	g := newSessionServer()
	host := bearerCtx(1, "u-host")
	guest := bearerCtx(2, "u-guest")

	if _, err := g.CreateGameSessionCreationTicket(host, &mmpb.CreateGameSessionCreationTicketRequest{
		GameSessionCreationTicket: &mmpb.GameSessionCreationTicket{
			GameSession: &mmpb.GameSession{Password: "secret42", IsPublic: true},
		},
	}); err != nil {
		t.Fatal(err)
	}
	var gsName string
	for _, s := range g.sessions {
		gsName = s.GetName()
	}

	// Non-member and unauthenticated callers never see Password.
	for _, ctx := range []context.Context{context.Background(), guest} {
		got, err := g.GetGameSession(ctx, &mmpb.GetGameSessionRequest{Name: gsName})
		if err != nil || got.GetPassword() != "" {
			t.Fatalf("GetGameSession leaked password: pw=%q err=%v", got.GetPassword(), err)
		}
		batch, err := g.BatchGetGameSessions(ctx, &mmpb.BatchGetGameSessionsRequest{Names: []string{gsName}})
		if err != nil || len(batch.GetGameSessions()) != 1 || batch.GetGameSessions()[0].GetPassword() != "" {
			t.Fatalf("BatchGetGameSessions leaked password: %v err=%v", batch, err)
		}
		q, err := g.QueryGameSessions(ctx, &mmpb.QueryGameSessionsRequest{})
		if err != nil || len(q.GetGameSessions()) != 1 || q.GetGameSessions()[0].GetPassword() != "" {
			t.Fatalf("QueryGameSessions leaked password: %v err=%v", q, err)
		}
	}

	// Stored password is still enforced on JoinGameSession.
	if _, err := g.JoinGameSession(guest, &mmpb.JoinGameSessionRequest{Name: gsName, Password: "wrong"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("wrong password join: got %v, want PermissionDenied", err)
	}
	joined, err := g.JoinGameSession(guest, &mmpb.JoinGameSessionRequest{Name: gsName, Password: "secret42"})
	if err != nil {
		t.Fatalf("right password join failed: %v", err)
	}
	if joined.GetGameSession().GetPassword() != "secret42" {
		t.Fatalf("joined member lost password: %q", joined.GetGameSession().GetPassword())
	}

	// Members (host and joined guest) still see Password.
	for _, ctx := range []context.Context{host, guest} {
		got, err := g.GetGameSession(ctx, &mmpb.GetGameSessionRequest{Name: gsName})
		if err != nil || got.GetPassword() != "secret42" {
			t.Fatalf("member GetGameSession: pw=%q err=%v", got.GetPassword(), err)
		}
	}
}

func TestShortAliasUpdatesAliasSuffixAndSyncPreservesConfigProps(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	defer func() { titleOptions = Options{} }()

	str := func(s string) *commonpb.Value {
		return &commonpb.Value{ValueType: &commonpb.Value_StringValue{StringValue: s}}
	}

	for _, cfgOn := range []bool{true, false} {
		titleOptions = Options{ConfigProperties: cfgOn}
		g := newSessionServer()
		host := bearerCtx(1, "u-host")
		tk, err := g.CreateGameSessionCreationTicket(host, &mmpb.CreateGameSessionCreationTicketRequest{
			GameSessionCreationTicket: &mmpb.GameSessionCreationTicket{
				MatchmakingConfig: "tenants/current/matchmakingConfigs/LoungeMatch",
				GameSession: &mmpb.GameSession{
					Properties: &commonpb.MapValue{Fields: map[string]*commonpb.Value{"_Pia_SystemData": str("v1")}},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		var gsName string
		for _, s := range g.sessions {
			gsName = s.GetName()
		}
		_ = tk
		before, err := g.GetGameSession(host, &mmpb.GetGameSessionRequest{Name: gsName})
		if err != nil {
			t.Fatal(err)
		}
		if cfgOn {
			if before.GetProperties().GetFields()["_BaseConfigName"].GetStringValue() != "LoungeMatch" {
				t.Fatalf("ConfigProperties=true missing _BaseConfigName: %v", before.GetProperties())
			}
			if v, ok := before.GetProperties().GetFields()["_AliasSuffix"]; !ok || v.GetStringValue() != "" {
				t.Fatalf("ConfigProperties=true missing empty _AliasSuffix: %v", before.GetProperties())
			}
		} else if _, has := before.GetProperties().GetFields()["_BaseConfigName"]; has {
			t.Fatalf("ConfigProperties=false unexpectedly set _BaseConfigName: %v", before.GetProperties())
		}

		alias, err := g.CreateGameSessionShortAlias(host, &mmpb.CreateGameSessionShortAliasRequest{
			GameSessionShortAlias: &mmpb.GameSessionShortAlias{GameSession: gsName},
		})
		if err != nil {
			t.Fatal(err)
		}
		code := lastSeg(alias.GetName())
		afterAlias, err := g.GetGameSession(host, &mmpb.GetGameSessionRequest{Name: gsName})
		if err != nil {
			t.Fatal(err)
		}
		if cfgOn {
			if got := afterAlias.GetProperties().GetFields()["_AliasSuffix"].GetStringValue(); got != code {
				t.Fatalf("ConfigProperties=true _AliasSuffix=%q, want %q", got, code)
			}
		} else if _, has := afterAlias.GetProperties().GetFields()["_AliasSuffix"]; has {
			t.Fatalf("ConfigProperties=false set _AliasSuffix: %v", afterAlias.GetProperties())
		}

		if _, err := g.SyncGameSession(host, &mmpb.SyncGameSessionRequest{
			GameSession: &mmpb.GameSession{
				Name:       gsName,
				Properties: &commonpb.MapValue{Fields: map[string]*commonpb.Value{"_Pia_SystemData": str("updated")}},
			},
		}); err != nil {
			t.Fatal(err)
		}
		afterSync, err := g.GetGameSession(host, &mmpb.GetGameSessionRequest{Name: gsName})
		if err != nil {
			t.Fatal(err)
		}
		fields := afterSync.GetProperties().GetFields()
		if fields["_Pia_SystemData"].GetStringValue() != "updated" {
			t.Fatalf("SyncGameSession did not update properties: %v", fields)
		}
		if cfgOn {
			if fields["_BaseConfigName"].GetStringValue() != "LoungeMatch" || fields["_AliasSuffix"].GetStringValue() != code {
				t.Fatalf("SyncGameSession lost config properties: %v", fields)
			}
		} else {
			if _, has := fields["_BaseConfigName"]; has {
				t.Fatalf("ConfigProperties=false SyncGameSession added _BaseConfigName: %v", fields)
			}
			if _, has := fields["_AliasSuffix"]; has {
				t.Fatalf("ConfigProperties=false SyncGameSession added _AliasSuffix: %v", fields)
			}
		}
	}
}

func TestQueryGameSessionsPropsMatchAndSkipLog(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	defer func() { titleOptions = Options{} }()
	titleOptions = Options{ConfigProperties: true}

	str := func(s string) *commonpb.Value {
		return &commonpb.Value{ValueType: &commonpb.Value_StringValue{StringValue: s}}
	}
	intVal := func(n int64) *commonpb.Value {
		return &commonpb.Value{ValueType: &commonpb.Value_IntegerValue{IntegerValue: n}}
	}
	arrVal := func(vals ...*commonpb.Value) *commonpb.Value {
		return &commonpb.Value{ValueType: &commonpb.Value_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: vals}}}
	}
	nullVal := func() *commonpb.Value {
		return &commonpb.Value{ValueType: &commonpb.Value_NullValue{NullValue: structpb.NullValue_NULL_VALUE}}
	}

	g := newSessionServer()
	host := bearerCtx(1, "secret-host-uid")
	searcher := bearerCtx(2, "secret-searcher-uid")
	if _, err := g.CreateGameSessionCreationTicket(host, &mmpb.CreateGameSessionCreationTicketRequest{
		GameSessionCreationTicket: &mmpb.GameSessionCreationTicket{
			MatchmakingConfig: "tenants/current/matchmakingConfigs/PublicRoom",
			GameSession: &mmpb.GameSession{
				Password: "TopSecretPassword",
				IsPublic: true,
				Properties: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
					"Mode":   str("PartyValue"),
					"Region": intVal(2),
					"Tags":   arrVal(str("alpha"), str("beta")),
				}},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// NullValue wildcard + ArrayValue scalar membership + exact ArrayValue equality all match.
	q, err := g.QueryGameSessions(searcher, &mmpb.QueryGameSessionsRequest{
		GameSessionSearchConfig: "tenants/current/gameSessionSearchConfigs/PublicSearch",
		Properties: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
			"_BaseConfigName": arrVal(str("OtherRoom"), str("PublicRoom")),
			"Mode":            nullVal(),
			"Region":          intVal(2),
			"Tags":            arrVal(str("alpha"), str("beta")),
		}},
	})
	if err != nil || len(q.GetGameSessions()) != 1 {
		t.Fatalf("expected array/null match, got len=%d err=%v", len(q.GetGameSessions()), err)
	}

	// Mismatching ArrayValue-vs-ArrayValue returns 0.
	q, err = g.QueryGameSessions(searcher, &mmpb.QueryGameSessionsRequest{
		GameSessionSearchConfig: "tenants/current/gameSessionSearchConfigs/PublicSearch",
		Properties:              &commonpb.MapValue{Fields: map[string]*commonpb.Value{"Tags": arrVal(str("alpha"))}},
	})
	if err != nil || len(q.GetGameSessions()) != 0 {
		t.Fatalf("expected array equality mismatch, got len=%d err=%v", len(q.GetGameSessions()), err)
	}

	// Mismatching ArrayValue membership + redacted zero-PII skip log.
	var buf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(origOut)

	q, err = g.QueryGameSessions(searcher, &mmpb.QueryGameSessionsRequest{
		GameSessionSearchConfig: "tenants/current/gameSessionSearchConfigs/PublicSearch",
		Properties:              &commonpb.MapValue{Fields: map[string]*commonpb.Value{"_BaseConfigName": str("WrongCfgValue")}},
	})
	if err != nil || len(q.GetGameSessions()) != 0 {
		t.Fatalf("expected mismatch, got len=%d err=%v", len(q.GetGameSessions()), err)
	}
	logged := buf.String()
	for _, want := range []string{"cfg=PublicSearch", "props=_BaseConfigName(str)", "active=1 -> 0 session(s)", "reason=props(key=_BaseConfigName have=str want=str)"} {
		if !strings.Contains(logged, want) {
			t.Fatalf("log missing %q:\n%s", want, logged)
		}
	}
	for _, secret := range []string{"WrongCfgValue", "PartyValue", "PublicRoom", "secret-host-uid", "secret-searcher-uid", "TopSecretPassword"} {
		if strings.Contains(logged, secret) {
			t.Fatalf("log leaked secret %q:\n%s", secret, logged)
		}
	}
}

func TestIndexedSessionPropertiesQuery(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	t.Setenv("NX_INTERNAL_KEY", "k")
	defer func() { titleOptions = Options{} }()

	accounts := map[uint64]string{
		1: `{"pid":1,"baas_user_id":"1111111111111111","friends":[{"pid":2,"baas_user_id":"2222222222222222"}]}`,
		2: `{"pid":2,"baas_user_id":"2222222222222222","friends":[{"pid":1,"baas_user_id":"1111111111111111"}]}`,
		3: `{"pid":3,"baas_user_id":"3333333333333333","friends":[]}`,
		4: `{"pid":4,"baas_user_id":"4444444444444444","friends":[]}`,
	}
	adapter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ PID uint64 }
		json.NewDecoder(r.Body).Decode(&in)
		fmt.Fprint(w, accounts[in.PID])
	}))
	defer adapter.Close()
	oldURL := adapterURL
	adapterURL = adapter.URL
	defer func() { adapterURL = oldURL }()

	intVal := func(n int64) *commonpb.Value {
		return &commonpb.Value{ValueType: &commonpb.Value_IntegerValue{IntegerValue: n}}
	}
	bytesVal := func(b []byte) *commonpb.Value {
		return &commonpb.Value{ValueType: &commonpb.Value_BytesValue{BytesValue: b}}
	}

	hostUID := userID("1111111111111111")
	friendUID := userID("2222222222222222")
	strangerUID := userID("3333333333333333")
	questHostUID := userID("4444444444444444")

	g := newSessionServer()
	if _, err := g.CreateGameSessionCreationTicket(bearerCtx(1, hostUID), &mmpb.CreateGameSessionCreationTicketRequest{
		GameSessionCreationTicket: &mmpb.GameSessionCreationTicket{
			MatchmakingConfig: "tenants/current/matchmakingConfigs/Lobby4Max_MR",
			GameSession: &mmpb.GameSession{
				Properties: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
					"0":        intVal(100),
					"1":        intVal(200),
					"CustProp": bytesVal([]byte{1, 2, 3}),
					"Gr":       intVal(1),
				}},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	var lobbyID string
	for id := range g.sessions {
		lobbyID = id
	}
	if _, err := g.CreateGameSessionCreationTicket(bearerCtx(4, questHostUID), &mmpb.CreateGameSessionCreationTicketRequest{
		GameSessionCreationTicket: &mmpb.GameSessionCreationTicket{
			MatchmakingConfig: "tenants/current/matchmakingConfigs/NormalQuest14_MR_V2",
			GameSession: &mmpb.GameSession{
				Properties: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
					"0":  intVal(50),
					"Gr": intVal(1),
				}},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	normalReq := &mmpb.QueryGameSessionsRequest{
		GameSessionSearchConfig: "tenants/current/gameSessionSearchConfigs/Lobby_MR_Normal_0321",
		Properties: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
			"Gr":                      intVal(1),
			"Guid00":                  intVal(0),
			"HuntingTargetType":       {},
			"LanguageType":            intVal(3),
			"RecruitHunterRankBottom": intVal(1),
			"RecruitHunterRankTop":    intVal(999),
		}},
	}

	// Default (option off): unmapped named keys still fail strictly.
	titleOptions = Options{}
	if q, err := g.QueryGameSessions(bearerCtx(2, friendUID), normalReq); err != nil || len(q.GetGameSessions()) != 0 {
		t.Fatalf("option off: got len=%d err=%v, want 0", len(q.GetGameSessions()), err)
	}

	// Option on: Lobby_MR_Normal_0321 returns only Lobby4Max_MR, not NormalQuest14_MR_V2.
	titleOptions = Options{IndexedSessionProperties: true}
	q, err := g.QueryGameSessions(bearerCtx(2, friendUID), normalReq)
	if err != nil || len(q.GetGameSessions()) != 1 || lastSeg(q.GetGameSessions()[0].GetName()) != lobbyID {
		t.Fatalf("normal search: got len=%d err=%v, want lobby %s", len(q.GetGameSessions()), err, lobbyID)
	}

	// Shared key mismatch (Gr) still rejects.
	wrongGr := proto.Clone(normalReq).(*mmpb.QueryGameSessionsRequest)
	wrongGr.Properties.Fields["Gr"] = intVal(2)
	if q, err := g.QueryGameSessions(bearerCtx(2, friendUID), wrongGr); err != nil || len(q.GetGameSessions()) != 0 {
		t.Fatalf("wrong Gr: got len=%d err=%v, want 0", len(q.GetGameSessions()), err)
	}

	// Quest search returns only NormalQuest14_MR_V2.
	q, err = g.QueryGameSessions(bearerCtx(2, friendUID), &mmpb.QueryGameSessionsRequest{
		GameSessionSearchConfig: "tenants/current/gameSessionSearchConfigs/Quest_MR_Normal",
		Properties:              &commonpb.MapValue{Fields: map[string]*commonpb.Value{"Gr": intVal(1), "QuestId": intVal(7)}},
	})
	if err != nil || len(q.GetGameSessions()) != 1 || lastSeg(q.GetGameSessions()[0].GetName()) == lobbyID {
		t.Fatalf("quest search: got len=%d err=%v, want quest session only", len(q.GetGameSessions()), err)
	}

	// Private lobby is hidden from open search, still visible to a friend, blocked from a stranger.
	g.sessions[lobbyID].IsPublic = false
	if q, err := g.QueryGameSessions(bearerCtx(2, friendUID), normalReq); err != nil || len(q.GetGameSessions()) != 0 {
		t.Fatalf("private lobby in open search: got len=%d err=%v, want 0", len(q.GetGameSessions()), err)
	}
	friendReq := &mmpb.QueryGameSessionsRequest{
		GameSessionSearchConfig: "tenants/current/gameSessionSearchConfigs/Lobby_MR_Other_0321",
		Users:                   []string{"tenants/current/users/" + hostUID},
		Properties: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
			"AssetAndReVersion":       intVal(1602),
			"Gr":                      intVal(1),
			"Guid00":                  {},
			"RecruitHunterRankBottom": intVal(1),
			"RecruitHunterRankTop":    intVal(999),
		}},
	}
	if q, err := g.QueryGameSessions(bearerCtx(2, friendUID), friendReq); err != nil || len(q.GetGameSessions()) != 1 {
		t.Fatalf("friend search on private lobby: got len=%d err=%v, want 1", len(q.GetGameSessions()), err)
	}
	if _, err := g.QueryGameSessions(bearerCtx(3, strangerUID), friendReq); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("stranger friend search: got %v, want PermissionDenied", err)
	}

	// Closed lobby (CanParticipate=false) is hidden from open search.
	g.sessions[lobbyID].IsPublic = true
	g.sessions[lobbyID].CanParticipate = false
	if q, err := g.QueryGameSessions(bearerCtx(2, friendUID), normalReq); err != nil || len(q.GetGameSessions()) != 0 {
		t.Fatalf("closed lobby in open search: got len=%d err=%v, want 0", len(q.GetGameSessions()), err)
	}

	// Config map entry is cleaned up when the host leaves.
	g.dropMember(lobbyID, Tenant+"/users/"+hostUID)
	if _, exists := g.configs[lobbyID]; exists {
		t.Fatalf("configs[%s] leaked after host left", lobbyID)
	}
}

func TestDefaultMaxParticipantsClosedAndPageSize(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", "test-key")
	prevOpts, prevDelay := titleOptions, createTrackDelay
	titleOptions = Options{DefaultMaxParticipants: 8}
	createTrackDelay = 0
	t.Cleanup(func() { titleOptions, createTrackDelay = prevOpts, prevDelay })

	g := newSessionServer()
	hostCtx := bearerCtx(100, "u-hff-host")
	intVal := func(n int64) *commonpb.Value {
		return &commonpb.Value{ValueType: &commonpb.Value_IntegerValue{IntegerValue: n}}
	}

	tk, err := g.CreateGameSessionCreationTicket(hostCtx, &mmpb.CreateGameSessionCreationTicketRequest{
		GameSessionCreationTicket: &mmpb.GameSessionCreationTicket{
			MatchmakingConfig: "tenants/current/matchmakingConfigs/MainMatchmakingConfig",
			UserDefinitions:   []*mmpb.UserDefinition{{User: "tenants/current/users/current"}},
			GameSession: &mmpb.GameSession{
				Properties: &commonpb.MapValue{Fields: map[string]*commonpb.Value{"region": intVal(1)}},
			},
		},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	gs := g.tickets[lastSeg(tk.GetName())].GetGameSession()
	if gs.GetMaxParticipantCount() != 8 {
		t.Fatalf("MaxParticipantCount=%d, want 8", gs.GetMaxParticipantCount())
	}

	// Players 2..8 join cleanly; player 9 is rejected with ResourceExhausted.
	for i := 2; i <= 8; i++ {
		uid := fmt.Sprintf("u-hff-p%d", i)
		if _, err := g.JoinGameSession(bearerCtx(uint64(100+i), uid), &mmpb.JoinGameSessionRequest{
			Name:            gs.GetName(),
			UserDefinitions: []*mmpb.UserDefinition{{User: "tenants/current/users/current"}},
		}); err != nil {
			t.Fatalf("join player %d failed: %v", i, err)
		}
	}
	if _, err := g.JoinGameSession(bearerCtx(109, "u-hff-p9"), &mmpb.JoinGameSessionRequest{
		Name:            gs.GetName(),
		UserDefinitions: []*mmpb.UserDefinition{{User: "tenants/current/users/current"}},
	}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("9th player join got %v, want ResourceExhausted", err)
	}

	// Drop player 8 so room has vacancy, then close participation (CloseSessionAsync).
	g.dropMember(lastSeg(gs.GetName()), Tenant+"/users/u-hff-p8")
	g.sessions[lastSeg(gs.GetName())].CanParticipate = false

	// Closed lobby is hidden from open QueryGameSessions and rejects new joiners.
	searchReq := &mmpb.QueryGameSessionsRequest{
		GameSessionSearchConfig: "tenants/current/gameSessionSearchConfigs/MainGameSessionSearchConfig",
		Properties:              &commonpb.MapValue{Fields: map[string]*commonpb.Value{"region": intVal(1)}},
	}
	if q, err := g.QueryGameSessions(bearerCtx(109, "u-hff-p9"), searchReq); err != nil || len(q.GetGameSessions()) != 0 {
		t.Fatalf("closed lobby returned in open query: len=%d err=%v", len(q.GetGameSessions()), err)
	}
	if _, err := g.JoinGameSession(bearerCtx(109, "u-hff-p9"), &mmpb.JoinGameSessionRequest{
		Name:            gs.GetName(),
		UserDefinitions: []*mmpb.UserDefinition{{User: "tenants/current/users/current"}},
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("join closed lobby got %v, want FailedPrecondition", err)
	}

	// Reopening makes the lobby discoverable and joinable again.
	g.sessions[lastSeg(gs.GetName())].CanParticipate = true
	if q, err := g.QueryGameSessions(bearerCtx(109, "u-hff-p9"), searchReq); err != nil || len(q.GetGameSessions()) != 1 {
		t.Fatalf("reopened lobby query: len=%d err=%v, want 1", len(q.GetGameSessions()), err)
	}

	// PageSize caps returned sessions (e.g. Pia browsedSessionPropertyListNum = 25).
	for i := 0; i < 3; i++ {
		_, err := g.CreateGameSessionCreationTicket(bearerCtx(uint64(200+i), fmt.Sprintf("u-extra-%d", i)), &mmpb.CreateGameSessionCreationTicketRequest{
			GameSessionCreationTicket: &mmpb.GameSessionCreationTicket{
				MatchmakingConfig: "tenants/current/matchmakingConfigs/MainMatchmakingConfig",
				UserDefinitions:   []*mmpb.UserDefinition{{User: "tenants/current/users/current"}},
				GameSession: &mmpb.GameSession{
					Properties: &commonpb.MapValue{Fields: map[string]*commonpb.Value{"region": intVal(1)}},
				},
			},
		})
		if err != nil {
			t.Fatalf("create extra %d: %v", i, err)
		}
	}
	searchReq.PageSize = 2
	if q, err := g.QueryGameSessions(bearerCtx(109, "u-hff-p9"), searchReq); err != nil || len(q.GetGameSessions()) != 2 {
		t.Fatalf("page_size=2 query returned %d sessions (err=%v), want 2", len(q.GetGameSessions()), err)
	}
}

func TestJamboreeSearchWordAndCapacities(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	prevOpts, prevDelay := titleOptions, createTrackDelay
	titleOptions = Options{ConfigProperties: true}
	createTrackDelay = 0
	t.Cleanup(func() { titleOptions, createTrackDelay = prevOpts, prevDelay })

	for cfg, want := range map[string]int32{
		"tenants/current/matchmakingConfigs/BqP1MatchmakingConfigs":      1,
		"tenants/current/matchmakingConfigs/BqP2MatchmakingConfigs":      2,
		"tenants/current/matchmakingConfigs/BqP4MatchmakingConfigs":      4,
		"tenants/current/matchmakingConfigs/BqP4NoEasePaticipantConfigs": 4,
		"tenants/current/matchmakingConfigs/BqP8MatchmakingConfigs":      8,
		"tenants/current/matchmakingConfigs/BqP20MatchmakingConfigs":     20,
	} {
		if got := capacityFromConfig(cfg); got != want {
			t.Errorf("capacityFromConfig(%q) = %d, want %d", cfg, got, want)
		}
	}

	intVal := func(n int64) *commonpb.Value {
		return &commonpb.Value{ValueType: &commonpb.Value_IntegerValue{IntegerValue: n}}
	}
	strVal := func(s string) *commonpb.Value {
		return &commonpb.Value{ValueType: &commonpb.Value_StringValue{StringValue: s}}
	}

	g := newSessionServer()
	host := bearerCtx(10, "u-jamb-host")
	joiner := bearerCtx(11, "u-jamb-joiner")

	// Normal Jamboree lobby omits searchWord (menu00::CreateSessionFiber::Update).
	tk, err := g.CreateGameSessionCreationTicket(host, &mmpb.CreateGameSessionCreationTicketRequest{
		GameSessionCreationTicket: &mmpb.GameSessionCreationTicket{
			MatchmakingConfig: "tenants/current/matchmakingConfigs/BqP8MatchmakingConfigs",
			UserDefinitions:   []*mmpb.UserDefinition{{User: "tenants/current/users/current"}},
			GameSession: &mmpb.GameSession{
				Properties: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
					"_Bex_PropIsHost":      strVal("1"),
					"_Bex_PropIsVoiceChat": intVal(0),
					"gameMode":             intVal(4),
				}},
			},
		},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	gs := g.tickets[lastSeg(tk.GetName())].GetGameSession()
	if gs.GetMaxParticipantCount() != 8 {
		t.Fatalf("BqP8MatchmakingConfigs MaxParticipantCount=%d, want 8", gs.GetMaxParticipantCount())
	}

	// Mint room code via CreateGameSessionShortAlias and resolve it.
	alias, err := g.CreateGameSessionShortAlias(host, &mmpb.CreateGameSessionShortAliasRequest{
		GameSessionShortAlias: &mmpb.GameSessionShortAlias{GameSession: gs.GetName()},
	})
	if err != nil {
		t.Fatalf("create short alias: %v", err)
	}
	resolved, err := g.GetGameSessionShortAlias(joiner, &mmpb.GetGameSessionShortAliasRequest{
		Name: "tenants/current/GameSessionShortAliases/" + lastSeg(alias.GetName()),
	})
	if err != nil || resolved.GetGameSession() != gs.GetName() {
		t.Fatalf("resolve alias: %v, %v", resolved, err)
	}

	// Both Friend lobby search (users=[host]) and Room-code search (users=[]) send
	// properties={gameMode: 4, searchWord: ""}. Missing searchWord on the session must match "".
	for _, users := range [][]string{{"tenants/current/users/u-jamb-host"}, nil} {
		q, err := g.QueryGameSessions(joiner, &mmpb.QueryGameSessionsRequest{
			GameSessionSearchConfig: "tenants/current/gameSessionSearchConfigs/BqGameSessionSearchConfigs",
			Users:                   users,
			Properties: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
				"gameMode":   intVal(4),
				"searchWord": strVal(""),
			}},
		})
		if err != nil || len(q.GetGameSessions()) != 1 || q.GetGameSessions()[0].GetName() != gs.GetName() {
			t.Fatalf("QueryGameSessions(users=%v) got len=%d err=%v, want 1", users, len(q.GetGameSessions()), err)
		}
	}

	// Wrong gameMode still rejects.
	if q, err := g.QueryGameSessions(joiner, &mmpb.QueryGameSessionsRequest{
		GameSessionSearchConfig: "tenants/current/gameSessionSearchConfigs/BqGameSessionSearchConfigs",
		Properties: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
			"gameMode":   intVal(9),
			"searchWord": strVal(""),
		}},
	}); err != nil || len(q.GetGameSessions()) != 0 {
		t.Fatalf("wrong gameMode matched: len=%d err=%v", len(q.GetGameSessions()), err)
	}

	// Non-empty searchWord query must NOT match a session without searchWord.
	if q, err := g.QueryGameSessions(joiner, &mmpb.QueryGameSessionsRequest{
		GameSessionSearchConfig: "tenants/current/gameSessionSearchConfigs/BqGameSessionSearchConfigs",
		Properties: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
			"gameMode":   intVal(4),
			"searchWord": strVal("SECRET"),
		}},
	}); err != nil || len(q.GetGameSessions()) != 0 {
		t.Fatalf("non-empty searchWord matched absent key: len=%d err=%v", len(q.GetGameSessions()), err)
	}

	// A session that explicitly sets a non-empty searchWord (e.g. RecreateSessionFiber) must
	// NOT match an empty searchWord="" query, and MUST match the exact secret word.
	g.sessions[lastSeg(gs.GetName())].Properties.Fields["searchWord"] = strVal("SECRET")
	if q, err := g.QueryGameSessions(joiner, &mmpb.QueryGameSessionsRequest{
		GameSessionSearchConfig: "tenants/current/gameSessionSearchConfigs/BqGameSessionSearchConfigs",
		Properties: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
			"gameMode":   intVal(4),
			"searchWord": strVal(""),
		}},
	}); err != nil || len(q.GetGameSessions()) != 0 {
		t.Fatalf("empty searchWord matched private searchWord session: len=%d err=%v", len(q.GetGameSessions()), err)
	}
	if q, err := g.QueryGameSessions(joiner, &mmpb.QueryGameSessionsRequest{
		GameSessionSearchConfig: "tenants/current/gameSessionSearchConfigs/BqGameSessionSearchConfigs",
		Properties: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
			"gameMode":   intVal(4),
			"searchWord": strVal("SECRET"),
		}},
	}); err != nil || len(q.GetGameSessions()) != 1 {
		t.Fatalf("exact searchWord did not match: len=%d err=%v", len(q.GetGameSessions()), err)
	}
}
