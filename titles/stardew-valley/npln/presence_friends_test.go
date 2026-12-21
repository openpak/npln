package npln

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	commonpb "github.com/openpak/npln/proto/common"
	friendspb "github.com/openpak/npln/proto/friends/v1"
	mmpb "github.com/openpak/npln/proto/matchmaking/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A host's published presence reaches a friend's subscription, through the real server.
func TestFriendSeesHostPresence(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	t.Setenv("NX_INTERNAL_KEY", "k")
	accounts := map[uint64]string{
		1: `{"pid":1,"baas_user_id":"1111111111111111","friends":[{"pid":2,"baas_user_id":"2222222222222222"}]}`,
		2: `{"pid":2,"baas_user_id":"2222222222222222","friends":[{"pid":1,"baas_user_id":"1111111111111111"}]}`,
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

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(nil, "", AppID)
	go srv.Serve(lis)
	defer srv.Stop()
	c, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	pc := friendspb.NewPresenceServiceClient(c)
	as := func(pid uint64, baas string) context.Context {
		tok := newToken(pid, Tenant+"/users/"+userID(baas), Tenant, AppID)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		t.Cleanup(cancel)
		return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+tok.GetAccessToken())
	}

	// the host goes online and publishes it is hosting
	host, err := pc.KeepAlive(as(1, "1111111111111111"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := host.Recv(); err != nil { // opening heartbeat
		t.Fatal(err)
	}
	attrs := map[string]*commonpb.Value{"status": {ValueType: &commonpb.Value_StringValue{StringValue: "host"}}}
	if err := host.Send(&friendspb.KeepAliveRequest{Request: &friendspb.KeepAliveRequest_UpdatePresence_{
		UpdatePresence: &friendspb.KeepAliveRequest_UpdatePresence{Presence: &friendspb.Presence{Attributes: attrs}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := host.Recv(); err != nil { // the answer means it was recorded
		t.Fatal(err)
	}

	// the friend subscribes and sees the host online, hosting
	sub, err := pc.SubscribePresences(as(2, "2222222222222222"), &friendspb.SubscribePresencesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for {
		r, err := sub.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if r.GetEnumerationDone() != nil {
			t.Fatal("enumeration done without the host's presence")
		}
		for _, p := range r.GetPresences().GetPresences() {
			if p.GetState() == friendspb.State_ONLINE && p.GetAttributes()["status"].GetStringValue() == "host" {
				return
			}
		}
	}
}

// Dinkum Friend List Discovery end-to-end: immediate presence push when a friend starts hosting
// (well under the 5s fallback poll), targeted subscription filtering, short-alias lookup +
// BatchGetGameSessions returning playerName/islandName, and stale alias invalidation on leave.
func TestDinkumFriendDiscoveryAndShortAliasLifecycle(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	t.Setenv("NX_INTERNAL_KEY", "k")
	prevDelay := createTrackDelay
	createTrackDelay = 0
	t.Cleanup(func() { createTrackDelay = prevDelay })

	accounts := map[uint64]string{
		10: `{"pid":10,"baas_user_id":"aaaa000000000001","friends":[{"pid":20,"baas_user_id":"bbbb000000000002"}]}`,
		20: `{"pid":20,"baas_user_id":"bbbb000000000002","friends":[{"pid":10,"baas_user_id":"aaaa000000000001"},{"pid":30,"baas_user_id":"cccc000000000003"}]}`,
		30: `{"pid":30,"baas_user_id":"cccc000000000003","friends":[{"pid":20,"baas_user_id":"bbbb000000000002"}]}`,
	}
	adapter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ PID uint64 }
		_ = json.NewDecoder(r.Body).Decode(&in)
		fmt.Fprint(w, accounts[in.PID])
	}))
	defer adapter.Close()
	oldURL := adapterURL
	adapterURL = adapter.URL
	defer func() { adapterURL = oldURL }()

	const dinkumTenant = "tenants/t-35b7d576-lp1"
	const dinkumApp = "0100a5a020d5e000"
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(nil, dinkumTenant, dinkumApp, Options{DefaultMaxParticipants: 4})
	go srv.Serve(lis)
	defer srv.Stop()

	c, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	pc := friendspb.NewPresenceServiceClient(c)
	mm := mmpb.NewGameSessionServiceClient(c)
	as := func(pid uint64, baas string) context.Context {
		tok := newToken(pid, dinkumTenant+"/users/"+userID(baas), dinkumTenant, dinkumApp)
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		t.Cleanup(cancel)
		return metadata.AppendToOutgoingContext(ctx,
			"authorization", "Bearer "+tok.GetAccessToken(),
			"npln-tenant-id", "t-35b7d576-lp1",
		)
	}

	hostUID := userID("aaaa000000000001")
	otherUID := userID("cccc000000000003")

	// Friend 20 opens a targeted SubscribePresences stream watching ONLY host 10 (not 30).
	sub, err := pc.SubscribePresences(as(20, "bbbb000000000002"), &friendspb.SubscribePresencesRequest{
		Presences: []string{dinkumTenant + "/users/" + hostUID + "/presence"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Drain until EnumerationDone.
	for {
		r, err := sub.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if r.GetEnumerationDone() != nil {
			break
		}
	}

	// Host 10 creates a Dinkum publicMatchmaking session with playerName & islandName.
	hostCtx := as(10, "aaaa000000000001")
	tk, err := mm.CreateGameSessionCreationTicket(hostCtx, &mmpb.CreateGameSessionCreationTicketRequest{
		GameSessionCreationTicket: &mmpb.GameSessionCreationTicket{
			MatchmakingConfig: dinkumTenant + "/matchmakingConfigs/publicMatchmaking",
			GameSession: &mmpb.GameSession{
				Properties: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
					"playerName": {ValueType: &commonpb.Value_StringValue{StringValue: "Steve"}},
					"islandName": {ValueType: &commonpb.Value_StringValue{StringValue: "Outback"}},
				}},
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateGameSessionCreationTicket: %v", err)
	}
	trStream, err := mm.TrackGameSessionCreationTicket(hostCtx, &mmpb.TrackGameSessionCreationTicketRequest{Name: tk.GetName()})
	if err != nil {
		t.Fatalf("TrackGameSessionCreationTicket: %v", err)
	}
	var gsName string
	for {
		u, err := trStream.Recv()
		if err != nil {
			t.Fatalf("track recv: %v", err)
		}
		if u.GetState() == mmpb.GameSessionCreationTicket_SUCCEEDED {
			gsName = u.GetGameSession().GetName()
			break
		}
	}
	aliasResp, err := mm.CreateGameSessionShortAlias(hostCtx, &mmpb.CreateGameSessionShortAliasRequest{
		GameSessionShortAlias: &mmpb.GameSessionShortAlias{GameSession: gsName},
	})
	if err != nil {
		t.Fatalf("CreateGameSessionShortAlias: %v", err)
	}
	code := lastSeg(aliasResp.GetName())

	// Unwatched friend 30 goes online first; targeted subscriber 20 must NOT receive 30.
	otherKA, err := pc.KeepAlive(as(30, "cccc000000000003"))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = otherKA.Recv()

	// Host 10 opens KeepAlive and publishes status="host", sessionId=<code>.
	hostKA, err := pc.KeepAlive(hostCtx)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = hostKA.Recv()
	tPush := time.Now()
	if err := hostKA.Send(&friendspb.KeepAliveRequest{Request: &friendspb.KeepAliveRequest_UpdatePresence_{
		UpdatePresence: &friendspb.KeepAliveRequest_UpdatePresence{
			Presence: &friendspb.Presence{Attributes: map[string]*commonpb.Value{
				"status":    {ValueType: &commonpb.Value_StringValue{StringValue: "host"}},
				"sessionId": {ValueType: &commonpb.Value_StringValue{StringValue: code}},
			}},
		},
	}}); err != nil {
		t.Fatal(err)
	}
	_, _ = hostKA.Recv()

	// Subscriber 20 must receive the hosting update immediately (< 1s, not waiting for the 5s poll)
	// and never see unwatched friend 30.
	var gotCode string
	for gotCode == "" {
		r, err := sub.Recv()
		if err != nil {
			t.Fatalf("sub recv: %v", err)
		}
		for _, p := range r.GetPresences().GetPresences() {
			if p.GetName() == dinkumTenant+"/users/"+otherUID+"/presence" {
				t.Fatalf("targeted SubscribePresences leaked unwatched friend %s", otherUID)
			}
			if p.GetAttributes()["status"].GetStringValue() == "host" {
				gotCode = p.GetAttributes()["sessionId"].GetStringValue()
			}
		}
	}
	if elapsed := time.Since(tPush); elapsed > time.Second {
		t.Fatalf("presence update took %v, want immediate push (<1s)", elapsed)
	}
	if gotCode != code {
		t.Fatalf("received sessionId=%q, want %q", gotCode, code)
	}

	// Friend 20 executes NSWLobby.LoadFriend steps: GetGameSessionShortAlias -> BatchGetGameSessions.
	friendCtx := as(20, "bbbb000000000002")
	resolved, err := mm.GetGameSessionShortAlias(friendCtx, &mmpb.GetGameSessionShortAliasRequest{
		Name: dinkumTenant + shortAliases + gotCode,
	})
	if err != nil {
		t.Fatalf("GetGameSessionShortAlias: %v", err)
	}
	batch, err := mm.BatchGetGameSessions(friendCtx, &mmpb.BatchGetGameSessionsRequest{
		Names: []string{resolved.GetGameSession()},
	})
	if err != nil || len(batch.GetGameSessions()) != 1 {
		t.Fatalf("BatchGetGameSessions: %v (%d sessions)", err, len(batch.GetGameSessions()))
	}
	gs := batch.GetGameSessions()[0]
	if gs.GetMaxParticipantCount() != 4 || gs.GetCurrentParticipantCount() != 1 || !gs.GetIsPublic() {
		t.Fatalf("unexpected game session counts/public: cur=%d max=%d pub=%v", gs.GetCurrentParticipantCount(), gs.GetMaxParticipantCount(), gs.GetIsPublic())
	}
	if gs.GetProperties().GetFields()["playerName"].GetStringValue() != "Steve" ||
		gs.GetProperties().GetFields()["islandName"].GetStringValue() != "Outback" {
		t.Fatalf("unexpected session properties: %v", gs.GetProperties())
	}

	// Host re-hosts under privateMatchmakingMax2Test -> old session & short alias are evicted,
	// new session is private with max 2 participants.
	tk2, err := mm.CreateGameSessionCreationTicket(hostCtx, &mmpb.CreateGameSessionCreationTicketRequest{
		GameSessionCreationTicket: &mmpb.GameSessionCreationTicket{
			MatchmakingConfig: dinkumTenant + "/matchmakingConfigs/privateMatchmakingMax2Test",
		},
	})
	if err != nil {
		t.Fatalf("second CreateGameSessionCreationTicket: %v", err)
	}
	tr2, err := mm.TrackGameSessionCreationTicket(hostCtx, &mmpb.TrackGameSessionCreationTicketRequest{Name: tk2.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	var gs2 *mmpb.GameSession
	for {
		u, err := tr2.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if u.GetState() == mmpb.GameSessionCreationTicket_SUCCEEDED {
			gs2 = u.GetGameSession()
			break
		}
	}
	if gs2.GetIsPublic() || gs2.GetMaxParticipantCount() != 2 {
		t.Fatalf("privateMatchmakingMax2Test got pub=%v max=%d, want false/2", gs2.GetIsPublic(), gs2.GetMaxParticipantCount())
	}
	if _, err := mm.GetGameSessionShortAlias(friendCtx, &mmpb.GetGameSessionShortAliasRequest{
		Name: dinkumTenant + shortAliases + code,
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("stale short alias after re-host returned %v, want NotFound", err)
	}
}
