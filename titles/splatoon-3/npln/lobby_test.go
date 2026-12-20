package npln

import (
	"context"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonpb "github.com/openpak/npln/proto/common"
	errpb "github.com/openpak/npln/proto/errdetails"
	toyohrpb "github.com/openpak/npln/proto/toyohr/v1"
)

// One check over the boot-time toyohr calls, on a real server: GetViolation is NOT_FOUND with the
// Unary type header; a player with no save gets NOT_FOUND, uploads one, and reads
// it back named under the tenant and tagged; a partial write merges maps, replaces the rest and
// stores an empty array as null; and the NplnLogin a player sends itself comes back on its
// RecvMessage after the opening KeepAlive, carrying a later cursor and the resolved sender name.
func TestBootServices(t *testing.T) {
	t.Setenv("NPLN_UGC_FILE", t.TempDir()+"/ugc.pb")
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	saves.dir = t.TempDir()
	defer func() { saves.dir = "" }()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(nil, nil)
	go srv.Serve(lis)
	defer srv.Stop()
	cc, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Close()
	tok := newToken(7, Tenant+"/users/u-player", Tenant).GetAccessToken()
	ctx, cancel := context.WithTimeout(metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+tok), 10*time.Second)
	defer cancel()

	checkDrawingRPC(t, ctx, cc)

	// GetViolation: NOT_FOUND after the headers.
	st, err := cc.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true}, "/nn.npln.toyohr.v1.UserScreening/GetViolation")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SendMsg(&toyohrpb.GetViolationRequest{Name: "tenants/current/users/u-player/violation"}); err != nil {
		t.Fatal(err)
	}
	st.CloseSend()
	if h, _ := st.Header(); len(h.Get("npln-grpc-type")) != 1 || h.Get("npln-grpc-type")[0] != "Unary" {
		t.Fatalf("GetViolation headers: %v", h)
	}
	if err := st.RecvMsg(&toyohrpb.GetViolationResponse{}); status.Code(err) != codes.NotFound {
		t.Fatalf("GetViolation: want NOT_FOUND, got %v", err)
	}

	cs := toyohrpb.NewCloudSaveClient(cc)
	if _, err := cs.GetSaveRecord(ctx, &toyohrpb.GetSaveRecordRequest{Name: "tenants/current/saveRecords/current"}); status.Code(err) != codes.NotFound {
		t.Fatalf("no record: want NOT_FOUND, got %v", err)
	}
	local := &commonpb.MapValue{Fields: map[string]*commonpb.Value{
		"UserName": sv("Inkling"), "Money": iv(0),
		"Gear": {ValueType: &commonpb.Value_MapValue{MapValue: &commonpb.MapValue{Fields: map[string]*commonpb.Value{"a": iv(1), "b": iv(2)}}}},
	}}
	created, err := cs.CreateSaveRecord(ctx, &toyohrpb.CreateSaveRecordRequest{Parent: "tenants/current", SaveRecord: &toyohrpb.SaveRecord{SaveData: local}})
	if err != nil {
		t.Fatal(err)
	}
	if created.GetName() != Tenant+"/saveRecords/u-player" || len(created.GetSaveData().GetFields()["Identifier"].GetStringValue()) != 4 {
		t.Fatalf("created record: %v", created)
	}
	delta := &commonpb.MapValue{Fields: map[string]*commonpb.Value{
		"Money":  iv(500),
		"Gear":   {ValueType: &commonpb.Value_MapValue{MapValue: &commonpb.MapValue{Fields: map[string]*commonpb.Value{"b": iv(3)}}}},
		"Skills": {ValueType: &commonpb.Value_ArrayValue{ArrayValue: &commonpb.ArrayValue{}}},
	}}
	w, err := cs.WriteSaveRecord(ctx, &toyohrpb.WriteSaveRecordRequest{Name: "tenants/current/saveRecords/current",
		UpdateTime: created.GetUpdateTime(), SaveEventType: "tenants/current/saveEventTypes/Test", SaveRecord: &toyohrpb.SaveRecord{SaveData: delta}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := cs.GetSaveRecord(ctx, &toyohrpb.GetSaveRecordRequest{Name: "tenants/current/saveRecords/current"})
	if err != nil {
		t.Fatal(err)
	}
	f := got.GetSaveData().GetFields()
	gear := f["Gear"].GetMapValue().GetFields()
	if f["Money"].GetIntegerValue() != 500 || gear["a"].GetIntegerValue() != 1 || gear["b"].GetIntegerValue() != 3 ||
		f["Skills"].GetNullValue() != 0 || f["Skills"].GetValueType() == nil || !got.GetUpdateTime().AsTime().Equal(w.GetTimestamp().AsTime()) {
		t.Fatalf("merged record: %v", got)
	}

	lm := toyohrpb.NewLobbyMessagingClient(cc)
	rs, err := lm.RecvMessage(ctx, &toyohrpb.RecvMessageRequest{User: "tenants/current/users/u-player"})
	if err != nil {
		t.Fatal(err)
	}
	first, err := rs.Recv()
	if err != nil || first.GetKeepAlive() == nil {
		t.Fatalf("opening frame: %v %v", first, err)
	}
	if _, err := lm.SendMessage(ctx, &toyohrpb.SendMessageRequest{User: "tenants/current/users/u-player",
		ReceiverUsers: []string{"tenants/current/users/u-player"}, MessageBody: &toyohrpb.MessageBody{MessageType: "NplnLogin"}}); err != nil {
		t.Fatal(err)
	}
	m, err := rs.Recv()
	if err != nil || m.GetMessage().GetMessageBody().GetMessageType() != "NplnLogin" ||
		m.GetMessage().GetSenderUser() != Tenant+"/users/u-player" ||
		m.GetMessage().GetMessageResumeToken() <= first.GetKeepAlive().GetMessageResumeToken() {
		t.Fatalf("echo: %v %v", m, err)
	}
}

// The NOT_FOUND detail is an NError carrying a trace id and the generic not-found code.
func TestNotFoundDetail(t *testing.T) {
	st := status.Convert(notFound("Document", "services/x"))
	if st.Code() != codes.NotFound || len(st.Proto().GetDetails()) != 1 {
		t.Fatalf("status: %v", st)
	}
	var ne errpb.NError
	if err := proto.Unmarshal(st.Proto().GetDetails()[0].GetValue(), &ne); err != nil || len(ne.GetTraceId()) != 32 ||
		ne.GetDetailCodeType() == nil || len(ne.ProtoReflect().GetUnknown()) == 0 {
		t.Fatalf("detail: %v %v", &ne, err)
	}
}

func TestCloudSaveStarterUnlock(t *testing.T) {
	t.Setenv("NPLN_UGC_FILE", t.TempDir()+"/ugc.pb")
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	saves.dir = t.TempDir()
	defer func() { saves.dir = "" }()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(nil, nil)
	go srv.Serve(lis)
	defer srv.Stop()
	cc, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Close()
	cs := toyohrpb.NewCloudSaveClient(cc)

	ctxFor := func(uid string) context.Context {
		tok := newToken(9, Tenant+"/users/"+uid, Tenant).GetAccessToken()
		return metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+tok)
	}

	// Default policy: Private Battle flag unlocked automatically without altering PlayerRank.
	t.Run("default unlocks private battles only", func(t *testing.T) {
		ctx := ctxFor("u-fresh")
		created, err := cs.CreateSaveRecord(ctx, &toyohrpb.CreateSaveRecordRequest{
			Parent: "tenants/current",
			SaveRecord: &toyohrpb.SaveRecord{SaveData: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
				"PlayerRank":    iv(0),
				"PlayerRankExp": iv(0),
				"WeaponLicense": iv(0),
				"LobbyVersus": mapVal(map[string]*commonpb.Value{
					"IsWatchedFirstEnter":       bv(false),
					"IsWatchedAfterFirstBattle": bv(false),
				}),
			}}},
		})
		if err != nil {
			t.Fatalf("CreateSaveRecord: %v", err)
		}
		f := created.GetSaveData().GetFields()
		lv := f["LobbyVersus"].GetMapValue().GetFields()
		if !lv["IsWatchedAfterFirstBattle"].GetBooleanValue() {
			t.Fatalf("expected IsWatchedAfterFirstBattle=true on create")
		}
		if f["PlayerRank"].GetIntegerValue() != 0 || f["WeaponLicense"].GetIntegerValue() != 0 {
			t.Fatalf("default policy must not bump PlayerRank/WeaponLicense: rank=%d lic=%d",
				f["PlayerRank"].GetIntegerValue(), f["WeaponLicense"].GetIntegerValue())
		}
		// Stale WriteSaveRecord with IsWatchedAfterFirstBattle=false cannot re-lock Private Battles.
		if _, err := cs.WriteSaveRecord(ctx, &toyohrpb.WriteSaveRecordRequest{
			Name:          "tenants/current/saveRecords/current",
			UpdateTime:    created.GetUpdateTime(),
			SaveEventType: "tenants/current/saveEventTypes/Lobby",
			SaveRecord: &toyohrpb.SaveRecord{SaveData: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
				"LobbyVersus": mapVal(map[string]*commonpb.Value{
					"IsWatchedFirstEnter":       bv(true),
					"IsWatchedAfterFirstBattle": bv(false),
				}),
			}}},
		}); err != nil {
			t.Fatalf("WriteSaveRecord: %v", err)
		}
		got, err := cs.GetSaveRecord(ctx, &toyohrpb.GetSaveRecordRequest{Name: "tenants/current/saveRecords/current"})
		if err != nil {
			t.Fatalf("GetSaveRecord: %v", err)
		}
		lv = got.GetSaveData().GetFields()["LobbyVersus"].GetMapValue().GetFields()
		if !lv["IsWatchedAfterFirstBattle"].GetBooleanValue() || !lv["IsWatchedFirstEnter"].GetBooleanValue() {
			t.Fatalf("after write: LobbyVersus=%v", lv)
		}
	})

	// Existing pre-policy Level 1 record gets upgraded on GetSaveRecord and persists idempotently.
	t.Run("existing record upgraded on GetSaveRecord", func(t *testing.T) {
		origTime := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
		pre := &toyohrpb.SaveRecord{
			Name:       recordName("u-existing"),
			CreateTime: timestamppb.New(origTime),
			UpdateTime: timestamppb.New(origTime),
			SaveData: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
				"Identifier": sv("1234"),
				"PlayerRank": iv(0),
				"LobbyVersus": mapVal(map[string]*commonpb.Value{
					"IsWatchedAfterFirstBattle": bv(false),
				}),
			}},
		}
		if err := saves.store("u-existing", pre); err != nil {
			t.Fatal(err)
		}
		ctx := ctxFor("u-existing")
		got1, err := cs.GetSaveRecord(ctx, &toyohrpb.GetSaveRecordRequest{Name: "tenants/current/saveRecords/current"})
		if err != nil {
			t.Fatalf("GetSaveRecord #1: %v", err)
		}
		if !got1.GetSaveData().GetFields()["LobbyVersus"].GetMapValue().GetFields()["IsWatchedAfterFirstBattle"].GetBooleanValue() {
			t.Fatalf("expected existing save to be unlocked on GetSaveRecord")
		}
		if !got1.GetUpdateTime().AsTime().After(origTime) {
			t.Fatalf("expected UpdateTime to advance on upgrade: got %v <= %v", got1.GetUpdateTime().AsTime(), origTime)
		}
		got2, err := cs.GetSaveRecord(ctx, &toyohrpb.GetSaveRecordRequest{Name: "tenants/current/saveRecords/current"})
		if err != nil {
			t.Fatalf("GetSaveRecord #2: %v", err)
		}
		if !got2.GetUpdateTime().AsTime().Equal(got1.GetUpdateTime().AsTime()) {
			t.Fatalf("expected second GetSaveRecord to be idempotent: %v != %v", got2.GetUpdateTime().AsTime(), got1.GetUpdateTime().AsTime())
		}
	})

	// Disabled policy leaves fresh records untouched.
	t.Run("disabled policy leaves flags false", func(t *testing.T) {
		t.Setenv("NPLN_S3_UNLOCK_PRIVATE", "0")
		ctx := ctxFor("u-disabled")
		created, err := cs.CreateSaveRecord(ctx, &toyohrpb.CreateSaveRecordRequest{
			Parent: "tenants/current",
			SaveRecord: &toyohrpb.SaveRecord{SaveData: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
				"PlayerRank": iv(0),
				"LobbyVersus": mapVal(map[string]*commonpb.Value{
					"IsWatchedAfterFirstBattle": bv(false),
				}),
			}}},
		})
		if err != nil {
			t.Fatalf("CreateSaveRecord: %v", err)
		}
		if created.GetSaveData().GetFields()["LobbyVersus"].GetMapValue().GetFields()["IsWatchedAfterFirstBattle"].GetBooleanValue() {
			t.Fatalf("expected IsWatchedAfterFirstBattle=false when disabled")
		}
	})

	// Optional starter level: Level 10 bumps 0-indexed rank to 9, adds license delta, unlocks Anarchy, and never downgrades.
	t.Run("starter level 10 bumps low save and preserves high save", func(t *testing.T) {
		t.Setenv("NPLN_S3_STARTER_LEVEL", "10")
		low := &toyohrpb.SaveRecord{SaveData: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
			"PlayerRank":    iv(2), // Level 3
			"PlayerRankExp": iv(400),
			"WeaponLicense": iv(2),
			"LobbyVersus":   mapVal(map[string]*commonpb.Value{}),
		}}}
		if !applyStarterUnlock(low) {
			t.Fatal("expected low save to change")
		}
		f := low.GetSaveData().GetFields()
		lv := f["LobbyVersus"].GetMapValue().GetFields()
		if f["PlayerRank"].GetIntegerValue() != 9 || f["PlayerRankExp"].GetIntegerValue() != 0 || f["WeaponLicense"].GetIntegerValue() != 9 {
			t.Fatalf("low save after boost: rank=%d exp=%d lic=%d",
				f["PlayerRank"].GetIntegerValue(), f["PlayerRankExp"].GetIntegerValue(), f["WeaponLicense"].GetIntegerValue())
		}
		if !lv["IsWatchedAfterFirstBattle"].GetBooleanValue() || !lv["IsWatchedUnlockBankaraMatch"].GetBooleanValue() {
			t.Fatalf("expected private + bankara unlock flags: %v", lv)
		}

		high := &toyohrpb.SaveRecord{SaveData: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
			"PlayerRank":    iv(14), // Level 15
			"PlayerRankExp": iv(1234),
			"WeaponLicense": iv(5),
			"LobbyVersus": mapVal(map[string]*commonpb.Value{
				"IsWatchedAfterFirstBattle":   bv(true),
				"IsWatchedUnlockBankaraMatch": bv(true),
			}),
		}}}
		if applyStarterUnlock(high) {
			t.Fatal("expected high save to be untouched")
		}
		hf := high.GetSaveData().GetFields()
		if hf["PlayerRank"].GetIntegerValue() != 14 || hf["PlayerRankExp"].GetIntegerValue() != 1234 || hf["WeaponLicense"].GetIntegerValue() != 5 {
			t.Fatalf("high save mutated: rank=%d exp=%d lic=%d",
				hf["PlayerRank"].GetIntegerValue(), hf["PlayerRankExp"].GetIntegerValue(), hf["WeaponLicense"].GetIntegerValue())
		}
	})
}
