package npln

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	commonpb "github.com/openpak/npln/proto/common"
	gspb "github.com/openpak/npln/proto/gamesync/v1"
	mmpb "github.com/openpak/npln/proto/matchmaking/v1"
)

func gsCtx(uid, gsid, uss string) context.Context {
	tok := mintSessionToken(uid, Tenant, Tenant+"/gameSessions/"+gsid, Tenant+"/gameSessions/"+gsid+"/userSessions/"+uss, "", "{}", "{}")
	return metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+tok))
}

func gsUpdateOp(name string, fields *commonpb.MapValue) *gspb.WriteOperation {
	return &gspb.WriteOperation{OperationType: &gspb.WriteOperation_UpdateDocument{UpdateDocument: &gspb.UpdateDocumentRequest{
		Document: &gspb.Document{Name: name, Fields: fields},
	}}}
}

func gsDeleteOp(name string) *gspb.WriteOperation {
	return &gspb.WriteOperation{OperationType: &gspb.WriteOperation_DeleteDocument{DeleteDocument: &gspb.DeleteDocumentRequest{
		Name: name,
	}}}
}

// The host's lobby-data flush is a gamesync write of prp._Pia_SystemData (+ ip); it must land in
// the farm's GameSession so QueryGameSessions returns the updated blob, while a non-host's write
// must never overwrite room properties or visibility.
func TestWriteMirrorsPrpIntoSession(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	mm := newSessionServer()
	mm.sessions["g1"] = &mmpb.GameSession{Name: "tenants/current/gameSessions/g1", Properties: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
		"_Pia_SystemData": {ValueType: &commonpb.Value_BytesValue{BytesValue: []byte("old")}},
	}}}
	hostUss := "11111111-2222-3333"
	guestUss := "44444444-5555-6666"
	mm.members["g1"] = []*mmpb.UserSession{
		{Name: "tenants/current/gameSessions/g1/userSessions/" + hostUss, User: Tenant + "/users/u-host"},
		{Name: "tenants/current/gameSessions/g1/userSessions/" + guestUss, User: Tenant + "/users/u-guest"},
	}
	g := newGamesync(mm)
	g.sess[hostUss] = &gsSession{uid: "u-host", uss: hostUss, gsid: "g1", rank: 1}
	g.sess[guestUss] = &gsSession{uid: "u-guest", uss: guestUss, gsid: "g1", rank: 2}

	// Non-host write carrying prp/ip must NOT mirror into GameSession.
	guestDoc := &commonpb.MapValue{Fields: map[string]*commonpb.Value{
		"prp": {ValueType: &commonpb.Value_MapValue{MapValue: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
			"_Pia_SystemData": {ValueType: &commonpb.Value_BytesValue{BytesValue: []byte("spoofed")}},
		}}}},
		"ip": {ValueType: &commonpb.Value_BooleanValue{BooleanValue: true}},
		"cp": {ValueType: &commonpb.Value_BooleanValue{BooleanValue: true}},
	}}
	if _, err := g.WriteDocuments(gsCtx("u-guest", "g1", guestUss), &gspb.WriteDocumentsRequest{
		WriteOperations: []*gspb.WriteOperation{gsUpdateOp("docs/__gs/m", guestDoc)},
	}); err != nil {
		t.Fatalf("guest write failed: %v", err)
	}
	s := mm.sessions["g1"]
	if got := string(s.GetProperties().GetFields()["_Pia_SystemData"].GetBytesValue()); got != "old" {
		t.Fatalf("non-host mirrored _Pia_SystemData: %q", got)
	}
	if s.GetIsPublic() {
		t.Fatal("non-host mirrored ip into IsPublic")
	}
	if s.GetCanParticipate() {
		t.Fatal("non-host mirrored cp into CanParticipate")
	}

	// Host write carrying prp/ip/cp mirrors into GameSession.
	hostDoc := &commonpb.MapValue{Fields: map[string]*commonpb.Value{
		"prp": {ValueType: &commonpb.Value_MapValue{MapValue: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
			"_Pia_SystemData": {ValueType: &commonpb.Value_BytesValue{BytesValue: []byte("new+appdata")}},
		}}}},
		"ip": {ValueType: &commonpb.Value_BooleanValue{BooleanValue: true}},
		"cp": {ValueType: &commonpb.Value_BooleanValue{BooleanValue: true}},
	}}
	if _, err := g.WriteDocuments(gsCtx("u-host", "g1", hostUss), &gspb.WriteDocumentsRequest{
		WriteOperations: []*gspb.WriteOperation{gsUpdateOp("docs/__pgn/All/__stu/"+hostUss, hostDoc)},
	}); err != nil {
		t.Fatalf("host write failed: %v", err)
	}
	if got := string(s.GetProperties().GetFields()["_Pia_SystemData"].GetBytesValue()); got != "new+appdata" {
		t.Fatalf("_Pia_SystemData not mirrored: %q", got)
	}
	if !s.GetIsPublic() {
		t.Fatal("ip not mirrored into IsPublic")
	}
	if !s.GetCanParticipate() {
		t.Fatal("cp not mirrored into CanParticipate")
	}

	// Non-boolean ip/cp values must not overwrite existing flags.
	badTypes := &commonpb.MapValue{Fields: map[string]*commonpb.Value{
		"ip": {ValueType: &commonpb.Value_StringValue{StringValue: "nope"}},
		"cp": {ValueType: &commonpb.Value_IntegerValue{IntegerValue: 0}},
	}}
	if _, err := g.WriteDocuments(gsCtx("u-host", "g1", hostUss), &gspb.WriteDocumentsRequest{
		WriteOperations: []*gspb.WriteOperation{gsUpdateOp("docs/__gs/m", badTypes)},
	}); err != nil {
		t.Fatalf("host non-bool write failed: %v", err)
	}
	if !s.GetIsPublic() || !s.GetCanParticipate() {
		t.Fatalf("non-boolean ip/cp overwrote flags: isPublic=%v canParticipate=%v", s.GetIsPublic(), s.GetCanParticipate())
	}
}

// Gamesync writes and deletes require an authenticated active member token, and per-user
// station/presence documents (__pus/<uss>, __us/<uss>) are owned by that member or the room host.
func TestGamesyncWriteAuthAndOwnership(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	mm := newSessionServer()
	mm.sessions["g1"] = &mmpb.GameSession{Name: Tenant + "/gameSessions/g1"}
	hostUss := "11111111-aaaa-bbbb"
	guestUss := "22222222-cccc-dddd"
	droppedUss := "33333333-eeee-ffff"
	mm.members["g1"] = []*mmpb.UserSession{
		{Name: Tenant + "/gameSessions/g1/userSessions/" + hostUss, User: Tenant + "/users/u-host"},
		{Name: Tenant + "/gameSessions/g1/userSessions/" + guestUss, User: Tenant + "/users/u-guest"},
	}
	g := newGamesync(mm)
	g.sess[hostUss] = &gsSession{uid: "u-host", uss: hostUss, gsid: "g1", rank: 1}
	g.sess[guestUss] = &gsSession{uid: "u-guest", uss: guestUss, gsid: "g1", rank: 2}
	g.sess[droppedUss] = &gsSession{uid: "u-dropped", uss: droppedUss, gsid: "g1", rank: 3}

	hostPus := "docs/__pgn/All/__pus/" + hostUss
	hostUs := "docs/__us/" + hostUss
	guestPus := "docs/__pgn/All/__pus/" + guestUss
	hostCtx := gsCtx("u-host", "g1", hostUss)
	guestCtx := gsCtx("u-guest", "g1", guestUss)

	// Host seeds its station docs.
	if _, err := g.WriteDocuments(hostCtx, &gspb.WriteDocumentsRequest{
		WriteOperations: []*gspb.WriteOperation{
			gsUpdateOp(hostPus, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"v": gsStr("host")}}),
			gsUpdateOp(hostUs, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"v": gsStr("host")}}),
		},
	}); err != nil {
		t.Fatalf("host seed failed: %v", err)
	}

	// Unauthenticated writes and deletes are refused even when the path contains a member's uss.
	if _, err := g.WriteDocuments(context.Background(), &gspb.WriteDocumentsRequest{
		WriteOperations: []*gspb.WriteOperation{gsDeleteOp(hostPus)},
	}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unauthenticated WriteDocuments delete: got %v, want Unauthenticated", err)
	}
	if _, err := g.CommitTransaction(context.Background(), &gspb.CommitTransactionRequest{
		WriteOperations: []*gspb.WriteOperation{gsUpdateOp(hostPus, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"v": gsStr("pwn")}})},
	}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unauthenticated CommitTransaction: got %v, want Unauthenticated", err)
	}
	if _, err := g.LazyWriteDocuments(context.Background(), &gspb.LazyWriteDocumentsRequest{
		WriteOperations: []*gspb.LazyWriteOperation{{OperationType: &gspb.LazyWriteOperation_MergeDocument{
			MergeDocument: &gspb.MergeDocumentRequest{Document: &gspb.Document{Name: hostPus}},
		}}},
	}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unauthenticated LazyWriteDocuments: got %v, want Unauthenticated", err)
	}

	// A token whose session is not in g.sess or was dropped from matchmaking is refused.
	if _, err := g.WriteDocuments(gsCtx("u-outsider", "g1", "99999999-aaaa-bbbb"), &gspb.WriteDocumentsRequest{
		WriteOperations: []*gspb.WriteOperation{gsUpdateOp("docs/foo", &commonpb.MapValue{Fields: map[string]*commonpb.Value{"x": gsInt(1)}})},
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("outsider WriteDocuments: got %v, want PermissionDenied", err)
	}
	if _, err := g.WriteDocuments(gsCtx("u-dropped", "g1", droppedUss), &gspb.WriteDocumentsRequest{
		WriteOperations: []*gspb.WriteOperation{gsUpdateOp("docs/foo", &commonpb.MapValue{Fields: map[string]*commonpb.Value{"x": gsInt(1)}})},
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("dropped member WriteDocuments: got %v, want PermissionDenied", err)
	}

	// Non-host cannot update or delete host's __pus or __us, and batch refusal leaves no partial write.
	if _, err := g.WriteDocuments(guestCtx, &gspb.WriteDocumentsRequest{
		WriteOperations: []*gspb.WriteOperation{
			gsUpdateOp("docs/side-effect", &commonpb.MapValue{Fields: map[string]*commonpb.Value{"x": gsInt(1)}}),
			gsDeleteOp(hostPus),
		},
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("guest deleting host __pus: got %v, want PermissionDenied", err)
	}
	if _, err := g.CommitTransaction(guestCtx, &gspb.CommitTransactionRequest{
		WriteOperations: []*gspb.WriteOperation{gsUpdateOp(hostUs, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"v": gsStr("evil")}})},
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("guest updating host __us: got %v, want PermissionDenied", err)
	}
	if g.store["g1|"+hostPus].GetFields()["v"].GetStringValue() != "host" || g.store["g1|"+hostUs].GetFields()["v"].GetStringValue() != "host" {
		t.Fatal("host station doc was altered by refused requests")
	}
	if g.store["g1|docs/side-effect"] != nil {
		t.Fatal("refused batch applied earlier write operation")
	}

	// Non-host CAN update its own __pus and write signaling messages to host's __stu mailbox.
	if _, err := g.WriteDocuments(guestCtx, &gspb.WriteDocumentsRequest{
		WriteOperations: []*gspb.WriteOperation{
			gsUpdateOp(guestPus, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"v": gsStr("guest")}}),
			gsUpdateOp("docs/__pgn/All/__stu/"+hostUss, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"pl": gsStr("offer")}}),
		},
	}); err != nil {
		t.Fatalf("legitimate guest writes failed: %v", err)
	}

	// Host CAN clean up a guest's __pus doc.
	if _, err := g.WriteDocuments(hostCtx, &gspb.WriteDocumentsRequest{
		WriteOperations: []*gspb.WriteOperation{gsDeleteOp(guestPus)},
	}); err != nil {
		t.Fatalf("host deleting guest __pus failed: %v", err)
	}
	if g.store["g1|"+guestPus] != nil {
		t.Fatal("host could not delete guest __pus")
	}
}

// Splatoon 3 referee documents can only be filed by active room members under their own User
// slot, never by unauthenticated callers, outsiders, or members forging another player's report,
// and direct writes to @@RefereeResult are refused.
func TestGamesyncRefereeAuth(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	verdicts := make(chan string, 4)
	old := titleOptions
	defer func() { titleOptions = old }()
	titleOptions = Options{
		Referee: true,
		OnRefereeVerdict: func(gsid, requestID string, _ *commonpb.MapValue) {
			verdicts <- gsid + ":" + requestID
		},
	}

	mm := newSessionServer()
	mm.sessions["room1"] = &mmpb.GameSession{Name: Tenant + "/gameSessions/room1"}
	mm.sessions["room2"] = &mmpb.GameSession{Name: Tenant + "/gameSessions/room2"}
	uss1, uss2, outsiderUss := "11111111-1111-1111", "22222222-2222-2222", "99999999-9999-9999"
	mm.members["room1"] = []*mmpb.UserSession{
		{Name: Tenant + "/gameSessions/room1/userSessions/" + uss1, User: Tenant + "/users/u-1"},
		{Name: Tenant + "/gameSessions/room1/userSessions/" + uss2, User: Tenant + "/users/u-2"},
	}
	mm.members["room2"] = []*mmpb.UserSession{
		{Name: Tenant + "/gameSessions/room2/userSessions/" + outsiderUss, User: Tenant + "/users/u-out"},
	}
	g := newGamesync(mm)
	g.sess[uss1] = &gsSession{uid: "u-1", uss: uss1, gsid: "room1", rank: 1}
	g.sess[uss2] = &gsSession{uid: "u-2", uss: uss2, gsid: "room1", rank: 2}
	g.sess[outsiderUss] = &gsSession{uid: "u-out", uss: outsiderUss, gsid: "room2", rank: 1}

	ctx1 := gsCtx("u-1", "room1", uss1)
	ctx2 := gsCtx("u-2", "room1", uss2)
	outsiderCtx := gsCtx("u-out", "room2", outsiderUss)

	// Start match legitimately as room1 member.
	if _, err := g.WriteDocuments(ctx1, &gspb.WriteDocumentsRequest{
		WriteOperations: []*gspb.WriteOperation{
			gsUpdateOp("p/docs/@@RefereeRequest/100_room1", &commonpb.MapValue{Fields: map[string]*commonpb.Value{"stage": gsInt(5)}}),
		},
	}); err != nil {
		t.Fatalf("RefereeRequest failed: %v", err)
	}
	if _, err := g.WriteDocuments(ctx1, &gspb.WriteDocumentsRequest{
		WriteOperations: []*gspb.WriteOperation{
			gsUpdateOp("p/docs/@@Profile/100_room1/User/"+uss1, &commonpb.MapValue{}),
		},
	}); err != nil {
		t.Fatalf("Profile failed: %v", err)
	}

	// Unauthenticated RefereeReport referencing uss1 in the path must be refused.
	if _, err := g.WriteDocuments(context.Background(), &gspb.WriteDocumentsRequest{
		WriteOperations: []*gspb.WriteOperation{
			gsUpdateOp("p/docs/@@RefereeReport/100_room1/User/"+uss1, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"team_result": gsStr("forged")}}),
		},
	}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unauthenticated RefereeReport: got %v, want Unauthenticated", err)
	}

	// Outsider in room2 writing a report naming room1/uss1 is refused (different User slot) and never touches room1.
	if _, err := g.WriteDocuments(outsiderCtx, &gspb.WriteDocumentsRequest{
		WriteOperations: []*gspb.WriteOperation{
			gsUpdateOp("p/docs/@@RefereeReport/100_room1/User/"+uss1, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"team_result": gsStr("forged")}}),
		},
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("outsider forging room1 report: got %v, want PermissionDenied", err)
	}
	// Even if outsider writes under its own User slot, it only lands in room2, never finalizing room1.
	if g.store["room1|p/docs/@@RefereeResult/100_room1"].GetFields()["status"].GetIntegerValue() != 0 {
		t.Fatal("room1 verdict altered by outsider")
	}

	// Member 2 cannot spoof member 1's RefereeReport or write @@RefereeResult directly.
	if _, err := g.WriteDocuments(ctx2, &gspb.WriteDocumentsRequest{
		WriteOperations: []*gspb.WriteOperation{
			gsUpdateOp("p/docs/@@RefereeReport/100_room1/User/"+uss1, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"team_result": gsStr("spoof")}}),
		},
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("member 2 spoofing member 1 report: got %v, want PermissionDenied", err)
	}
	if _, err := g.WriteDocuments(ctx1, &gspb.WriteDocumentsRequest{
		WriteOperations: []*gspb.WriteOperation{
			gsUpdateOp("p/docs/@@RefereeResult/100_room1", &commonpb.MapValue{Fields: map[string]*commonpb.Value{"status": gsInt(1)}}),
		},
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("direct write to @@RefereeResult: got %v, want PermissionDenied", err)
	}

	// Member 1 legitimately finalizes the match with its own report; member 2's subsequent report
	// succeeds without overwriting the finalized verdict or re-firing OnRefereeVerdict.
	if _, err := g.WriteDocuments(ctx1, &gspb.WriteDocumentsRequest{
		WriteOperations: []*gspb.WriteOperation{
			gsUpdateOp("p/docs/@@RefereeReport/100_room1/User/"+uss1, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"team_result": gsStr("win")}}),
		},
	}); err != nil {
		t.Fatalf("member 1 RefereeReport failed: %v", err)
	}
	if _, err := g.WriteDocuments(ctx2, &gspb.WriteDocumentsRequest{
		WriteOperations: []*gspb.WriteOperation{
			gsUpdateOp("p/docs/@@RefereeReport/100_room1/User/"+uss2, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"team_result": gsStr("late-override")}}),
		},
	}); err != nil {
		t.Fatalf("member 2 RefereeReport failed: %v", err)
	}
	if got := g.store["room1|p/docs/@@RefereeResult/100_room1"].GetFields()["team_result"].GetStringValue(); got != "win" {
		t.Fatalf("finalized verdict overwritten: got %q, want win", got)
	}
	select {
	case got := <-verdicts:
		if got != "room1:100_room1" {
			t.Fatalf("unexpected verdict callback: %s", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OnRefereeVerdict not invoked")
	}
	select {
	case extra := <-verdicts:
		t.Fatalf("unexpected duplicate callback: %s", extra)
	case <-time.After(50 * time.Millisecond):
	}
}

// A player holding two concurrent Gamesync sessions in different rooms (e.g. Splatoon 3's
// join_room_4_no_referee_config party session plus a Matchmaker pool session) must keep both
// active: IssueToken for room 2 must not evict room 1 or trigger PermissionDenied on room 1's
// writes, while re-entering the same room still replaces the prior user session entry.
func TestGamesyncConcurrentSessionsPerPlayer(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	mm := newSessionServer()
	mm.sessions["room1"] = &mmpb.GameSession{Name: Tenant + "/gameSessions/room1", State: mmpb.GameSession_ACTIVE}
	mm.sessions["room2"] = &mmpb.GameSession{Name: Tenant + "/gameSessions/room2", State: mmpb.GameSession_ACTIVE}
	mm.pools["room2"] = "regular\x00\x00"
	uss1 := "11111111-aaaa-1111"
	uss2 := "22222222-bbbb-2222"
	uss1Rejoin := "33333333-cccc-3333"
	mm.members["room1"] = []*mmpb.UserSession{
		{Name: Tenant + "/gameSessions/room1/userSessions/" + uss1, User: Tenant + "/users/u-p1"},
	}
	mm.members["room2"] = []*mmpb.UserSession{
		{Name: Tenant + "/gameSessions/room2/userSessions/" + uss2, User: Tenant + "/users/u-p1"},
	}

	g := newGamesync(mm)
	tok1 := mintSessionToken("u-p1", Tenant, Tenant+"/gameSessions/room1", Tenant+"/gameSessions/room1/userSessions/"+uss1, "", "{}", "{}")
	tok2 := mintSessionToken("u-p1", Tenant, Tenant+"/gameSessions/room2", Tenant+"/gameSessions/room2/userSessions/"+uss2, "", "{}", "{}")

	res1, err := g.IssueToken(context.Background(), &gspb.IssueTokenRequest{
		UserSession:        Tenant + "/gameSessions/room1/userSessions/" + uss1,
		MatchmakingIdToken: tok1,
	})
	if err != nil {
		t.Fatalf("IssueToken room1: %v", err)
	}
	res2, err := g.IssueToken(context.Background(), &gspb.IssueTokenRequest{
		UserSession:        Tenant + "/gameSessions/room2/userSessions/" + uss2,
		MatchmakingIdToken: tok2,
	})
	if err != nil {
		t.Fatalf("IssueToken room2: %v", err)
	}

	ctx1 := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+res1.GetToken().GetAccessToken()))
	ctx2 := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+res2.GetToken().GetAccessToken()))

	// Both sessions remain active and authorized for writes.
	if _, err := g.WriteDocuments(ctx1, &gspb.WriteDocumentsRequest{
		WriteOperations: []*gspb.WriteOperation{gsUpdateOp("docs/__pgn/All/__pus/"+uss1, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"d": gsStr("party")}})},
	}); err != nil {
		t.Fatalf("room1 write rejected after room2 IssueToken: %v", err)
	}
	if _, err := g.WriteDocuments(ctx2, &gspb.WriteDocumentsRequest{
		WriteOperations: []*gspb.WriteOperation{gsUpdateOp("docs/__pgn/All/__pus/"+uss2, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"d": gsStr("match")}})},
	}); err != nil {
		t.Fatalf("room2 write failed: %v", err)
	}

	// Re-entering the same room replaces the prior entry in that room without disturbing room2.
	mm.members["room1"] = []*mmpb.UserSession{
		{Name: Tenant + "/gameSessions/room1/userSessions/" + uss1Rejoin, User: Tenant + "/users/u-p1"},
	}
	tok1Rejoin := mintSessionToken("u-p1", Tenant, Tenant+"/gameSessions/room1", Tenant+"/gameSessions/room1/userSessions/"+uss1Rejoin, "", "{}", "{}")
	if _, err := g.IssueToken(context.Background(), &gspb.IssueTokenRequest{
		UserSession:        Tenant + "/gameSessions/room1/userSessions/" + uss1Rejoin,
		MatchmakingIdToken: tok1Rejoin,
	}); err != nil {
		t.Fatalf("IssueToken room1 rejoin: %v", err)
	}
	if g.lookup(uss1) != nil {
		t.Fatal("stale entry in same room was not evicted on rejoin")
	}
	if g.lookup(uss2) == nil {
		t.Fatal("unrelated room2 session was evicted on room1 rejoin")
	}
	if _, err := g.WriteDocuments(ctx1, &gspb.WriteDocumentsRequest{
		WriteOperations: []*gspb.WriteOperation{gsUpdateOp("docs/__pgn/All/__pus/"+uss1, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"d": gsStr("stale")}})},
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("stale room1 session write: got %v, want PermissionDenied", err)
	}
	if _, err := g.WriteDocuments(ctx2, &gspb.WriteDocumentsRequest{
		WriteOperations: []*gspb.WriteOperation{gsUpdateOp("docs/__pgn/All/__pus/"+uss2, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"d": gsStr("still-alive")}})},
	}); err != nil {
		t.Fatalf("room2 write failed after room1 rejoin: %v", err)
	}
}

// Partial client writes to __pus/<uss> or __us/<uss> must preserve server-owned UserSession
// metadata (uid, att, tn, pgn, st, ltc) and assigned station IDs instead of wiping them.
func TestGamesyncPartialStationWritePreservesUserSessionFields(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	mm := newSessionServer()
	uss := "44444444-dddd-4444"
	mm.sessions["pool1"] = &mmpb.GameSession{Name: Tenant + "/gameSessions/pool1", State: mmpb.GameSession_ACTIVE}
	mm.members["pool1"] = []*mmpb.UserSession{{
		Name: Tenant + "/gameSessions/pool1/userSessions/" + uss,
		User: Tenant + "/users/u-p1",
		Team: "alpha",
		Attributes: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
			"PlayerName": gsStr("Inkling"),
		}},
	}}

	g := newGamesync(mm)
	idTok := mintSessionToken("u-p1", Tenant, Tenant+"/gameSessions/pool1", Tenant+"/gameSessions/pool1/userSessions/"+uss, "alpha", `{"PlayerName":{"type":"string","value":"Inkling"}}`, "{}")
	issued, err := g.IssueToken(context.Background(), &gspb.IssueTokenRequest{
		UserSession:        Tenant + "/gameSessions/pool1/userSessions/" + uss,
		MatchmakingIdToken: idTok,
	})
	if err != nil {
		t.Fatalf("IssueToken: %v", err)
	}
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+issued.GetToken().GetAccessToken()))
	pusName := "docs/__pgn/All/__pus/" + uss

	// Client writes only Pia station fields plus placeholder upcsid=0 and empty att/uid.
	if _, err := g.WriteDocuments(ctx, &gspb.WriteDocumentsRequest{
		WriteOperations: []*gspb.WriteOperation{
			gsUpdateOp(pusName, &commonpb.MapValue{Fields: map[string]*commonpb.Value{
				"d":      gsStr("station-blob"),
				"upcsid": gsInt(0),
				"uid":    gsStr(""),
				"att":    gsMap(nil),
			}}),
		},
	}); err != nil {
		t.Fatalf("WriteDocuments: %v", err)
	}

	got, err := g.GetDocument(ctx, &gspb.GetDocumentRequest{Name: pusName})
	if err != nil {
		t.Fatalf("GetDocument: %v", err)
	}
	f := got.GetFields().GetFields()
	if f["uid"].GetStringValue() != "u-p1" {
		t.Fatalf("uid wiped: got %q, want u-p1", f["uid"].GetStringValue())
	}
	if f["tn"].GetStringValue() != "alpha" {
		t.Fatalf("team lost: got %q, want alpha", f["tn"].GetStringValue())
	}
	if f["pgn"].GetStringValue() != "All" || f["st"].GetIntegerValue() != 2 {
		t.Fatalf("pgn/st lost: pgn=%q st=%d", f["pgn"].GetStringValue(), f["st"].GetIntegerValue())
	}
	if gotName := f["att"].GetMapValue().GetFields()["PlayerName"].GetStringValue(); gotName != "Inkling" {
		t.Fatalf("att.PlayerName wiped: got %q, want Inkling", gotName)
	}
	if f["upcsid"].GetIntegerValue() != 1 || f["d"].GetStringValue() != "station-blob" {
		t.Fatalf("station fields mismatch: upcsid=%d d=%q", f["upcsid"].GetIntegerValue(), f["d"].GetStringValue())
	}
}

// Partial client writes to docs/__gs/m (such as Monster Hunter Rise writing {cp,ebf,ip} right
// after lobby creation) must preserve server-synthesized room settings (prp, pw, bfmax, bfmin)
// on both subsequent reads (fields) and live watcher deliveries (deliver), and partial Room
// Options edits must deep-merge prp and mirror pw/ip/cp into GameSession.
func TestGamesyncPartialRoomDocPreservesSettingsAndPrp(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	mm := newSessionServer()
	hostUss := "55555555-aaaa-5555"
	mm.sessions["lobby1"] = &mmpb.GameSession{
		Name:                Tenant + "/gameSessions/lobby1",
		State:               mmpb.GameSession_ACTIVE,
		Host:                "198.51.100.10",
		Port:                22280,
		MaxParticipantCount: 4,
		IsPublic:            true,
		CanParticipate:      true,
		Properties: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
			"0":        gsInt(100),
			"1":        gsInt(200),
			"CustProp": {ValueType: &commonpb.Value_BytesValue{BytesValue: []byte{1, 2, 3}}},
			"Gr":       gsInt(1),
		}},
	}
	mm.members["lobby1"] = []*mmpb.UserSession{{
		Name: Tenant + "/gameSessions/lobby1/userSessions/" + hostUss,
		User: Tenant + "/users/u-host",
	}}

	g := newGamesync(mm)
	g.sess[hostUss] = &gsSession{uid: "u-host", uss: hostUss, gsid: "lobby1", rank: 1}
	ctx := gsCtx("u-host", "lobby1", hostUss)

	// Install a watcher subscribed to docs/__gs/m to verify deliver() also emits complete room docs.
	tgt := &target{tid: "1", docs: []string{"docs/__gs/m"}}
	w := &watcher{
		gsid:     "lobby1",
		targets:  map[string]*target{"1": tgt},
		events:   make(chan watchEvent, 8),
		overflow: make(chan struct{}, 1),
		wake:     make(chan struct{}, 1),
	}
	g.mu.Lock()
	g.watchers[w] = struct{}{}
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		delete(g.watchers, w)
		g.mu.Unlock()
	}()

	// 1. MHR writes only {cp, ebf, ip} to docs/__gs/m before subscribing.
	if _, err := g.WriteDocuments(ctx, &gspb.WriteDocumentsRequest{
		WriteOperations: []*gspb.WriteOperation{
			gsUpdateOp("docs/__gs/m", &commonpb.MapValue{Fields: map[string]*commonpb.Value{
				"cp":  gsBool(true),
				"ebf": gsBool(false),
				"ip":  gsBool(true),
			}}),
		},
	}); err != nil {
		t.Fatalf("WriteDocuments partial flags: %v", err)
	}

	checkRoomDoc := func(label string, f map[string]*commonpb.Value, want0, want1 int64, wantPw string, wantIP bool) {
		t.Helper()
		for _, k := range []string{"bfmax", "bfmin", "cp", "ebf", "ip", "pw", "prp"} {
			if _, ok := f[k]; !ok {
				t.Fatalf("%s: missing key %q in docs/__gs/m (have %v)", label, k, f)
			}
		}
		if f["ip"].GetBooleanValue() != wantIP || f["pw"].GetStringValue() != wantPw {
			t.Fatalf("%s: ip=%v pw=%q, want ip=%v pw=%q", label, f["ip"].GetBooleanValue(), f["pw"].GetStringValue(), wantIP, wantPw)
		}
		prp := f["prp"].GetMapValue().GetFields()
		if prp["0"].GetIntegerValue() != want0 || prp["1"].GetIntegerValue() != want1 || prp["Gr"].GetIntegerValue() != 1 {
			t.Fatalf("%s: prp integers mismatch: 0=%d 1=%d Gr=%d", label, prp["0"].GetIntegerValue(), prp["1"].GetIntegerValue(), prp["Gr"].GetIntegerValue())
		}
		if cpBytes := prp["CustProp"].GetBytesValue(); len(cpBytes) != 3 || cpBytes[0] != 1 || cpBytes[2] != 3 {
			t.Fatalf("%s: prp.CustProp corrupted: %v", label, cpBytes)
		}
	}

	ev := <-w.events
	checkRoomDoc("deliver after {cp,ebf,ip}", ev.fields.GetFields(), 100, 200, "", true)

	got, err := g.GetDocument(ctx, &gspb.GetDocumentRequest{Name: "docs/__gs/m"})
	if err != nil {
		t.Fatalf("GetDocument docs/__gs/m: %v", err)
	}
	checkRoomDoc("GetDocument after {cp,ebf,ip}", got.GetFields().GetFields(), 100, 200, "", true)

	// 2. Host edits Room Options: partial prp update + passcode + private flag.
	if _, err := g.WriteDocuments(ctx, &gspb.WriteDocumentsRequest{
		WriteOperations: []*gspb.WriteOperation{
			gsUpdateOp("docs/__gs/m", &commonpb.MapValue{Fields: map[string]*commonpb.Value{
				"ip": gsBool(false),
				"pw": gsStr("1234"),
				"prp": gsMap(map[string]*commonpb.Value{
					"1": gsInt(999),
				}),
			}}),
		},
	}); err != nil {
		t.Fatalf("WriteDocuments room options edit: %v", err)
	}

	ev = <-w.events
	checkRoomDoc("deliver after edit", ev.fields.GetFields(), 100, 999, "1234", false)
	got, err = g.GetDocument(ctx, &gspb.GetDocumentRequest{Name: "docs/__gs/m"})
	if err != nil {
		t.Fatalf("GetDocument after edit: %v", err)
	}
	checkRoomDoc("GetDocument after edit", got.GetFields().GetFields(), 100, 999, "1234", false)

	ck, err := g.GetDocument(ctx, &gspb.GetDocumentRequest{Name: "docs/__gs/ck"})
	if err != nil || ck.GetFields().GetFields()["k"].GetStringValue() != "1234" {
		t.Fatalf("docs/__gs/ck after pw edit: got %v err=%v, want k=1234", ck, err)
	}
	if mm.sessions["lobby1"].GetPassword() != "1234" || mm.sessions["lobby1"].GetIsPublic() {
		t.Fatalf("GameSession not mirrored: pw=%q ip=%v", mm.sessions["lobby1"].GetPassword(), mm.sessions["lobby1"].GetIsPublic())
	}

	// 3. Second partial prp edit + clearing passcode preserves prior prp edit and clears pw.
	if _, err := g.WriteDocuments(ctx, &gspb.WriteDocumentsRequest{
		WriteOperations: []*gspb.WriteOperation{
			gsUpdateOp("docs/__gs/m", &commonpb.MapValue{Fields: map[string]*commonpb.Value{
				"ip": gsBool(true),
				"pw": gsStr(""),
				"prp": gsMap(map[string]*commonpb.Value{
					"0": gsInt(555),
				}),
			}}),
		},
	}); err != nil {
		t.Fatalf("WriteDocuments second edit: %v", err)
	}

	ev = <-w.events
	checkRoomDoc("deliver after second edit", ev.fields.GetFields(), 555, 999, "", true)
	got, err = g.GetDocument(ctx, &gspb.GetDocumentRequest{Name: "docs/__gs/m"})
	if err != nil {
		t.Fatalf("GetDocument after second edit: %v", err)
	}
	checkRoomDoc("GetDocument after second edit", got.GetFields().GetFields(), 555, 999, "", true)
	if mm.sessions["lobby1"].GetPassword() != "" || !mm.sessions["lobby1"].GetIsPublic() {
		t.Fatalf("GameSession after clearing pw: pw=%q ip=%v", mm.sessions["lobby1"].GetPassword(), mm.sessions["lobby1"].GetIsPublic())
	}

	// 4. Matchmaking-side property update (e.g. SyncGameSession) surfaces in docs/__gs/m.
	mm.mu.Lock()
	mm.sessions["lobby1"].Properties = mergeFields(mm.sessions["lobby1"].Properties, &commonpb.MapValue{Fields: map[string]*commonpb.Value{
		"1": gsInt(777),
	}})
	mm.mu.Unlock()
	got, err = g.GetDocument(ctx, &gspb.GetDocumentRequest{Name: "docs/__gs/m"})
	if err != nil {
		t.Fatalf("GetDocument after matchmaking update: %v", err)
	}
	checkRoomDoc("GetDocument after matchmaking update", got.GetFields().GetFields(), 555, 777, "", true)

	// 5. Partial write to docs/__gs/f preserves server-synthesized address block fields.
	if _, err := g.WriteDocuments(ctx, &gspb.WriteDocumentsRequest{
		WriteOperations: []*gspb.WriteOperation{
			gsUpdateOp("docs/__gs/f", &commonpb.MapValue{Fields: map[string]*commonpb.Value{
				"custom": gsStr("keep"),
			}}),
		},
	}); err != nil {
		t.Fatalf("WriteDocuments docs/__gs/f: %v", err)
	}
	fdoc, err := g.GetDocument(ctx, &gspb.GetDocumentRequest{Name: "docs/__gs/f"})
	if err != nil {
		t.Fatalf("GetDocument docs/__gs/f: %v", err)
	}
	ff := fdoc.GetFields().GetFields()
	if ff["gsid"].GetStringValue() != "lobby1" || ff["addr"].GetStringValue() != "198.51.100.10" || ff["p"].GetIntegerValue() != 22280 || ff["custom"].GetStringValue() != "keep" {
		t.Fatalf("docs/__gs/f lost synthesized fields: %v", ff)
	}
}

func TestMirrorPropsNestedRS(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	mm := newSessionServer()
	mm.sessions["g-rs"] = &mmpb.GameSession{
		Name:                "tenants/current/gameSessions/g-rs",
		MaxParticipantCount: 8,
		IsPublic:            true,
		CanParticipate:      true,
		Properties: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
			"region": {ValueType: &commonpb.Value_IntegerValue{IntegerValue: 1}},
		}},
	}
	hostUss := "aaaaaaaa-1111-2222"
	mm.members["g-rs"] = []*mmpb.UserSession{{Name: "tenants/current/gameSessions/g-rs/userSessions/" + hostUss, User: "tenants/current/users/u-host"}}

	gs := newGamesync(mm)
	gs.sess[hostUss] = &gsSession{uid: "u-host", gsid: "g-rs", uss: hostUss, rank: 1}
	ctx := gsCtx("u-host", "g-rs", hostUss)

	// Host updates docs/__stg/All with nested rs.{prp, cp, ip}.
	stgDoc := &commonpb.MapValue{Fields: map[string]*commonpb.Value{
		"rs": gsMap(map[string]*commonpb.Value{
			"cp": gsBool(false),
			"ip": gsBool(false),
			"prp": gsMap(map[string]*commonpb.Value{
				"_Pia_SystemData": {ValueType: &commonpb.Value_BytesValue{BytesValue: []byte(`{"v":"1.6.4"}`)}},
			}),
		}),
	}}
	if _, err := gs.WriteDocuments(ctx, &gspb.WriteDocumentsRequest{
		WriteOperations: []*gspb.WriteOperation{gsUpdateOp("docs/__stg/All", stgDoc)},
	}); err != nil {
		t.Fatalf("WriteDocuments docs/__stg/All: %v", err)
	}
	s := mm.sessions["g-rs"]
	if s.GetCanParticipate() || s.GetIsPublic() {
		t.Fatalf("nested rs flags not mirrored: cp=%v ip=%v", s.GetCanParticipate(), s.GetIsPublic())
	}
	if got := string(s.GetProperties().GetFields()["_Pia_SystemData"].GetBytesValue()); got != `{"v":"1.6.4"}` {
		t.Fatalf("nested rs _Pia_SystemData = %q", got)
	}
}
