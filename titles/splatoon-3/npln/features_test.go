package npln

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	authpb "github.com/openpak/npln/proto/auth/v1"
	commonpb "github.com/openpak/npln/proto/common"
	friendspb "github.com/openpak/npln/proto/friends/v1"
	gcpb "github.com/openpak/npln/proto/globalcounter/v1"
	lbpb "github.com/openpak/npln/proto/leaderboard/v1"
	toyohrpb "github.com/openpak/npln/proto/toyohr/v1"
	ugcpb "github.com/openpak/npln/proto/ugcstore/v1"
)

func TestReplayLifecycleAndErasure(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NPLN_JWT_KEY", dir+"/jwt.pem")
	t.Setenv("NPLN_ROTATION", dir+"/rotation.json")

	ugc := newUGCStore(dir + "/ugc.json")
	rs := newReplayServer(ugc)
	me := bearerCtx(101, "u-alice")
	other := bearerCtx(102, "u-bob")

	docPath := "services/GameRecord/users/u-alice/VsReplays/rep-001"
	docName := "tenants/current/documents/" + docPath
	ugc.put(docPath, &commonpb.MapValue{Fields: map[string]*commonpb.Value{
		"battle_id": sv("b-1"),
		"stage":     iv(5),
	}})

	// Another user cannot register Alice's replay.
	if _, err := rs.RegisterDocument(other, &toyohrpb.ReplayRegisterDocumentRequest{Name: docName}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("other RegisterDocument err=%v, want PermissionDenied", err)
	}

	reg, err := rs.RegisterDocument(me, &toyohrpb.ReplayRegisterDocumentRequest{Name: docName})
	if err != nil {
		t.Fatalf("RegisterDocument: %v", err)
	}
	code := lastSeg(reg.GetCode().GetName())
	if len(code) != 16 || code[0] != 'R' {
		t.Fatalf("unexpected replay code: %q", code)
	}

	// Resolve with hyphenated formatting as entered on console.
	hyphenated := code[0:4] + "-" + code[4:8] + "-" + code[8:12] + "-" + code[12:16]
	resolved, err := rs.ResolveReplayCode(other, &toyohrpb.ResolveReplayCodeRequest{Name: "tenants/current/replayCodes/" + hyphenated})
	if err != nil {
		t.Fatalf("ResolveReplayCode: %v", err)
	}
	if got := resolved.GetDocument().GetFields().GetFields()["battle_id"].GetStringValue(); got != "b-1" {
		t.Fatalf("resolved battle_id=%q, want b-1", got)
	}

	// Reload from disk and verify code survives restart.
	rs2 := newReplayServer(ugc)
	if _, err := rs2.ResolveReplayCode(other, &toyohrpb.ResolveReplayCodeRequest{Name: code}); err != nil {
		t.Fatalf("reloaded ResolveReplayCode: %v", err)
	}

	// Unknown code returns NotFound.
	if _, err := rs2.ResolveReplayCode(other, &toyohrpb.ResolveReplayCodeRequest{Name: "R000000000000000"}); status.Code(err) != codes.NotFound {
		t.Fatalf("unknown code err=%v, want NotFound", err)
	}

	// Reservations are returned once and cleared.
	rs2.mu.Lock()
	rs2.data.Reservations["u-bob"] = []replayReservation{{Path: docPath, ReservedAt: time.Now().UTC()}}
	_ = rs2.saveLocked()
	rs2.mu.Unlock()
	ful, err := rs2.FulfillReservations(other, &toyohrpb.FulfillReservationsRequest{})
	if err != nil || len(ful.GetDocument()) != 1 {
		t.Fatalf("FulfillReservations: len=%d err=%v", len(ful.GetDocument()), err)
	}
	ful2, err := rs2.FulfillReservations(other, &toyohrpb.FulfillReservationsRequest{})
	if err != nil || len(ful2.GetDocument()) != 0 {
		t.Fatalf("second FulfillReservations should be empty: len=%d err=%v", len(ful2.GetDocument()), err)
	}

	// Erasure removes Alice's replay codes.
	n, err := rs2.eraseUsers(map[string]bool{"u-alice": true})
	if err != nil || n != 1 {
		t.Fatalf("eraseUsers: n=%d err=%v", n, err)
	}
	if _, err := rs2.ResolveReplayCode(other, &toyohrpb.ResolveReplayCodeRequest{Name: code}); status.Code(err) != codes.NotFound {
		t.Fatalf("erased code still resolved: %v", err)
	}
}

func TestLockerCanolaAndIkasu(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NPLN_JWT_KEY", dir+"/jwt.pem")
	t.Setenv("NPLN_ROTATION", dir+"/rotation.json")

	ugc := newUGCStore(dir + "/ugc.json")
	idx := newPlazaIndex(ugc)
	lk := &locker{idx: idx}
	ca := &canola{idx: idx}

	alice := bearerCtx(101, "u-alice")
	bob := bearerCtx(102, "u-bob")
	carol := bearerCtx(103, "u-carol")

	lockerPath := lockerCollection + "11111111-2222-3333-4444-555555555555"
	photoPath := lockerPhotoCollection + "11111111-2222-3333-4444-666666666666"
	picPath := pictureCollection + "11111111-2222-3333-4444-777777777777"
	deckPath := deckCollection + "11111111-2222-3333-4444-888888888888"

	ugc.put(lockerPath, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"owner": sv("u-alice"), "IkasuNum": iv(0)}})
	ugc.put(photoPath, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"owner": sv("u-alice")}})
	ugc.put(picPath, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"owner": sv("u-alice")}})
	ugc.put(deckPath, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"owner": sv("u-bob")}})

	if _, err := lk.RegisterDocument(alice, &toyohrpb.LockerRegisterDocumentRequest{Name: Tenant + ugcDocsPart + lockerPath}); err != nil {
		t.Fatalf("Locker RegisterDocument locker: %v", err)
	}
	if _, err := lk.RegisterDocument(alice, &toyohrpb.LockerRegisterDocumentRequest{Name: Tenant + ugcDocsPart + photoPath}); err != nil {
		t.Fatalf("Locker RegisterDocument photo: %v", err)
	}
	if _, err := ca.RegisterDocument(alice, &toyohrpb.CanolaRegisterDocumentRequest{Name: Tenant + ugcDocsPart + picPath, TweetId: "tw-1"}); err != nil {
		t.Fatalf("Canola RegisterDocument picture: %v", err)
	}
	if _, err := ca.RegisterDocument(bob, &toyohrpb.CanolaRegisterDocumentRequest{Name: Tenant + ugcDocsPart + deckPath}); err != nil {
		t.Fatalf("Canola RegisterDocument deck: %v", err)
	}

	// Locker SelectDocuments filters by kind.
	selL, err := lk.SelectDocuments(carol, &toyohrpb.SelectDocumentsRequest{
		Type:   "lockerPosts",
		Params: &commonpb.MapValue{Fields: map[string]*commonpb.Value{"limit": iv(10)}},
	})
	if err != nil || len(selL.GetDocuments()) != 1 || !strings.HasSuffix(selL.GetDocuments()[0].GetName(), lockerPath) {
		t.Fatalf("Locker SelectDocuments: docs=%v err=%v", selL.GetDocuments(), err)
	}

	// Canola SelectDocuments filters picturePosts vs deckPosts.
	selP, err := ca.SelectDocuments(carol, &toyohrpb.SelectDocumentsRequest{
		Type:   "picturePosts",
		Params: &commonpb.MapValue{Fields: map[string]*commonpb.Value{"limit": iv(10)}},
	})
	if err != nil || len(selP.GetDocuments()) != 1 || !strings.HasSuffix(selP.GetDocuments()[0].GetName(), picPath) {
		t.Fatalf("Canola SelectDocuments picturePosts: docs=%v err=%v", selP.GetDocuments(), err)
	}
	selD, err := ca.SelectDocuments(carol, &toyohrpb.SelectDocumentsRequest{
		Type:   "deckPosts",
		Params: &commonpb.MapValue{Fields: map[string]*commonpb.Value{"limit": iv(10)}},
	})
	if err != nil || len(selD.GetDocuments()) != 1 || !strings.HasSuffix(selD.GetDocuments()[0].GetName(), deckPath) {
		t.Fatalf("Canola SelectDocuments deckPosts: docs=%v err=%v", selD.GetDocuments(), err)
	}

	// IkasuDocument deduplicates per voter and mirrors IkasuNum onto the live UGC document.
	if _, err := lk.IkasuDocument(bob, &toyohrpb.IkasuDocumentRequest{Name: Tenant + ugcDocsPart + lockerPath}); err != nil {
		t.Fatalf("IkasuDocument 1: %v", err)
	}
	if _, err := lk.IkasuDocument(bob, &toyohrpb.IkasuDocumentRequest{Name: Tenant + ugcDocsPart + lockerPath}); err != nil {
		t.Fatalf("IkasuDocument dup: %v", err)
	}
	if _, err := lk.IkasuDocument(carol, &toyohrpb.IkasuDocumentRequest{Name: Tenant + ugcDocsPart + lockerPath}); err != nil {
		t.Fatalf("IkasuDocument 2: %v", err)
	}
	if got := ugc.docs[lockerPath].GetFields().GetFields()["IkasuNum"].GetIntegerValue(); got != 2 {
		t.Fatalf("IkasuNum=%d, want 2", got)
	}

	// Account erasure removes Alice's entries and keeps Bob's deck.
	removed, err := idx.eraseUsers(map[string]bool{"u-alice": true})
	if err != nil || removed != 3 {
		t.Fatalf("eraseUsers: removed=%d err=%v", removed, err)
	}
	selAfter, _ := ca.SelectDocuments(carol, &toyohrpb.SelectDocumentsRequest{Type: "deckPosts"})
	if len(selAfter.GetDocuments()) != 1 {
		t.Fatalf("Bob's deck should remain after erasing Alice: %v", selAfter.GetDocuments())
	}
}

func TestGameRecordFullSuite(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NPLN_JWT_KEY", dir+"/jwt.pem")
	t.Setenv("NPLN_ROTATION", dir+"/rotation.json")

	ugc := newUGCStore(dir + "/ugc.json")
	gr := newGameRecord(ugc)
	ctx := bearerCtx(101, "u-alice")

	// InitialVs + Area + XPowerArea
	resp, err := gr.InitializeAttributes(ctx, &toyohrpb.InitializeAttributesRequest{
		InitialVs: &toyohrpb.InitializeAttributesRequest_InitialVs{InitialRate: 1450, SeasonId: 12},
	})
	if err != nil {
		t.Fatalf("InitializeAttributes InitialVs: %v", err)
	}
	if got := resp.GetAttributes().GetFields()["mmr_rate_tw"].GetDoubleValue(); got != 1450 {
		t.Fatalf("mmr_rate_tw=%v, want 1450", got)
	}
	resp, err = gr.InitializeAttributes(ctx, &toyohrpb.InitializeAttributesRequest{
		Area: &toyohrpb.InitializeAttributesRequest_Area{},
	})
	if err != nil || !resp.GetAttributes().GetFields()["mmr_initialized_ar"].GetBooleanValue() {
		t.Fatalf("InitializeAttributes Area: resp=%v err=%v", resp, err)
	}
	resp, err = gr.InitializeAttributes(ctx, &toyohrpb.InitializeAttributesRequest{
		XPowerArea: &toyohrpb.InitializeAttributesRequest_XPowerArea{},
	})
	if err != nil || !resp.GetAttributes().GetFields()["x_power_initialized_ar"].GetBooleanValue() {
		t.Fatalf("InitializeAttributes XPowerArea: resp=%v err=%v", resp, err)
	}
	// Earlier Turf War rate must still be preserved!
	if got := resp.GetAttributes().GetFields()["mmr_rate_tw"].GetDoubleValue(); got != 1450 {
		t.Fatalf("mmr_rate_tw clobbered to %v", got)
	}

	// BankaraChallenge
	ch, err := gr.CreateBankaraChallenge(ctx, &toyohrpb.CreateBankaraChallengeRequest{
		Parent: Tenant + "/users/current",
		BankaraChallenge: &toyohrpb.BankaraChallenge{
			Fields: &commonpb.MapValue{Fields: map[string]*commonpb.Value{"rule": iv(1)}},
		},
	})
	if err != nil || ch.GetDocument() == "" || ch.GetFields().GetFields()["rule"].GetIntegerValue() != 1 {
		t.Fatalf("CreateBankaraChallenge: %v %v", ch, err)
	}

	// FestPowerMeasurement
	fm, err := gr.CreateFestPowerMeasurement(ctx, &toyohrpb.CreateFestPowerMeasurementRequest{Parent: Tenant + "/users/current"})
	if err != nil || fm.GetFields().GetFields()["fest_power_rate"].GetDoubleValue() != 1500 {
		t.Fatalf("CreateFestPowerMeasurement: %v %v", fm, err)
	}

	// PrepareBankaraPowerMeasurement
	bm, err := gr.PrepareBankaraPowerMeasurement(ctx, &toyohrpb.PrepareBankaraPowerMeasurementRequest{Rule: 2})
	if err != nil || bm.GetMeasurement().GetFields().GetFields()["bankara_power_rate"].GetDoubleValue() != 1500 {
		t.Fatalf("PrepareBankaraPowerMeasurement: %v %v", bm, err)
	}

	// PrepareLeaguePowerMeasurement
	lm, err := gr.PrepareLeaguePowerMeasurement(ctx, &toyohrpb.PrepareLeaguePowerMeasurementRequest{
		LeagueSchedule: "part-1",
		Rule:           1,
	})
	if err != nil || lm.GetMeasurement().GetFields().GetFields()["league_power_rate"].GetDoubleValue() != 1500 {
		t.Fatalf("PrepareLeaguePowerMeasurement: %v %v", lm, err)
	}

	// PrepareWeaponPowerMeasurement
	wm, err := gr.PrepareWeaponPowerMeasurement(ctx, &toyohrpb.PrepareWeaponPowerMeasurementRequest{WeaponId: 40})
	if err != nil || wm.GetMeasurement().GetFields().GetFields()["weapon_id"].GetIntegerValue() != 40 {
		t.Fatalf("PrepareWeaponPowerMeasurement: %v %v", wm, err)
	}

	// ResetUdemae drops S+ rank to B- (3) and marks is_udemae_reset=true
	vsPath := "services/GameRecord/users/u-alice/VsUserAttribute/Data"
	ugc.docs[vsPath].Fields.Fields["udemae"] = iv(12)
	ru, err := gr.ResetUdemae(ctx, &toyohrpb.ResetUdemaeRequest{})
	if err != nil || !ru.GetAttributes().GetFields()["is_udemae_reset"].GetBooleanValue() || ru.GetAttributes().GetFields()["udemae"].GetIntegerValue() != 3 {
		t.Fatalf("ResetUdemae: %v %v", ru, err)
	}

	// PrepareTag / InitializeTag / GetTag / SelectTags
	pt, err := gr.PrepareTag(ctx, &toyohrpb.PrepareTagRequest{
		Tenant: "tenants/current",
		Users:  []string{Tenant + "/users/u-alice", Tenant + "/users/u-bob"},
	})
	if err != nil || pt.GetTag().GetName() == "" {
		t.Fatalf("PrepareTag: %v %v", pt, err)
	}
	if _, err := gr.InitializeTag(ctx, &toyohrpb.InitializeTagRequest{
		Tenant:         "tenants/current",
		Users:          []string{Tenant + "/users/u-alice", Tenant + "/users/u-bob"},
		LeagueSchedule: "chal-1",
		GameRule:       1,
	}); err != nil {
		t.Fatalf("InitializeTag: %v", err)
	}
	if _, err := gr.GetTag(ctx, &toyohrpb.GetTagRequest{Name: pt.GetTag().GetName()}); err != nil {
		t.Fatalf("GetTag: %v", err)
	}
	if _, err := gr.SelectTags(ctx, &toyohrpb.SelectTagsRequest{Tenant: "tenants/current", User: Tenant + "/users/u-alice"}); err != nil {
		t.Fatalf("SelectTags: %v", err)
	}
}

func TestFestBreakingNews(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NPLN_JWT_KEY", dir+"/jwt.pem")
	t.Setenv("NPLN_ROTATION", dir+"/rotation.json")

	now := time.Now().UTC()
	Fests = &festStore{}
	defer func() { Fests = &festStore{} }()
	if _, err := Fests.Upsert(FestDef{
		ID:               "TEST-001",
		Regions:          []string{"us"},
		Teams:            []string{"alpha", "bravo", "charlie"},
		GameData:         "gd",
		GameDataRevision: "rev",
		Keys: &FestKeys{
			NoticeKey: "n", StartKey: "s",
			TeamAlphaKey: "a", TeamBravoKey: "b", TeamCharlieKey: "c",
			ResultWinningTeamKey: "r",
		},
		Open:  now.Add(-2 * time.Hour),
		Start: now.Add(-time.Hour),
		Mid:   now.Add(12 * time.Hour),
		End:   now.Add(24 * time.Hour),
		Close: now.Add(25 * time.Hour),
	}); err != nil {
		t.Fatalf("Upsert fest: %v", err)
	}

	// Record a 100x Splatfest battle verdict.
	Fests.RecordMatch("TEST-001", "req-100x", &commonpb.MapValue{Fields: map[string]*commonpb.Value{
		"event_type":  sv("100x"),
		"team_result": sv("team1"),
		"teams": {ValueType: &commonpb.Value_MapValue{MapValue: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
			"team1": {ValueType: &commonpb.Value_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: []*commonpb.Value{
				sv("u-alice"), sv("u-bob"),
			}}}},
		}}}},
	}}, nil, nil)

	fs := &fest{}
	res, err := fs.SelectFestBreakingNews(bearerCtx(101, "u-alice"), &toyohrpb.SelectFestBreakingNewsRequest{
		Parent: Tenant + "/fests/TEST-001",
	})
	if err != nil {
		t.Fatalf("SelectFestBreakingNews: %v", err)
	}
	if len(res.GetBreakingNews()) != 1 {
		t.Fatalf("breaking news count=%d, want 1", len(res.GetBreakingNews()))
	}
	bn := res.GetBreakingNews()[0]
	if bn.GetField_5() != "100x" || bn.GetField_4() != "alpha" || !strings.Contains(bn.GetName(), "/fests/TEST-001/breakingNews/req-100x") {
		t.Fatalf("unexpected breaking news: %v", bn)
	}
}

func TestScreeningAndUserService(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NPLN_JWT_KEY", dir+"/jwt.pem")

	ugc := newUGCStore(dir + "/ugc.json")
	us := &userScreening{ugc: ugc}
	ugcSc := &ugcScreeningServer{ugc: ugc}
	ctx := bearerCtx(101, "u-alice")

	// UserScreening CreateReport & SelectSnapshot
	rep, err := us.CreateReport(ctx, &toyohrpb.CreateReportRequest{
		Report: &toyohrpb.Report{ScreeningTargetType: "PLAYER", Category: "CHEATING", Reason: "test"},
	})
	if err != nil || !strings.Contains(rep.GetName(), "/reports/") {
		t.Fatalf("CreateReport: %v %v", rep, err)
	}
	if _, err := us.SelectSnapshot(ctx, &toyohrpb.SelectSnapshotRequest{User: Tenant + "/users/u-alice"}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing snapshot err=%v, want NotFound", err)
	}
	snapPath := "services/toyohr/interfaces/userscreening/users/u-alice/snap-1"
	ugc.put(snapPath, &commonpb.MapValue{Fields: map[string]*commonpb.Value{
		"string_value": sv("Alice"),
		"language":     sv("en-US"),
	}})
	snap, err := us.SelectSnapshot(ctx, &toyohrpb.SelectSnapshotRequest{User: Tenant + "/users/u-alice"})
	if err != nil || snap.GetStringValue() != "Alice" || snap.GetLanguage() != "en-US" {
		t.Fatalf("SelectSnapshot: %v %v", snap, err)
	}

	// ugcstore.v1.Screening
	urep, err := ugcSc.CreateReport(ctx, &ugcpb.CreateReportRequest{
		Report: &ugcpb.Report{ScreeningTarget: Tenant + ugcDocsPart + snapPath, Reason: "spam"},
	})
	if err != nil || !strings.Contains(urep.GetName(), "/reports/") {
		t.Fatalf("ugc Screening CreateReport: %v %v", urep, err)
	}
	grant, err := ugcSc.IssueUploadUri(ctx, &ugcpb.IssueUploadUriRequest{Tenant: "tenants/current"})
	if err != nil || !strings.HasPrefix(grant.GetUri(), uploadBase) {
		t.Fatalf("ugc Screening IssueUploadUri: %v %v", grant, err)
	}

	// auth.v1.UserService
	rememberUserIdentity(1800000101, "u-alice", "baas-alice-001")
	uSvc := &userServiceServer{}
	gotUser, err := uSvc.GetUser(ctx, &authpb.GetUserRequest{Name: Tenant + "/users/current"})
	if err != nil || lastSeg(gotUser.GetName()) != "u-alice" || gotUser.GetShortId() <= 0 {
		t.Fatalf("GetUser: %v %v", gotUser, err)
	}
	extResp, err := uSvc.QueryUserExternalIds(ctx, &authpb.QueryUserExternalIdsRequest{
		Tenant: "tenants/current",
		Condition: &authpb.QueryUserExternalIdsRequest_ExternalIdCondition_{
			ExternalIdCondition: &authpb.QueryUserExternalIdsRequest_ExternalIdCondition{
				Users: []string{Tenant + "/users/u-alice"},
			},
		},
	})
	if err != nil || len(extResp.GetUserExternalIds()) != 1 || extResp.GetUserExternalIds()[0].GetExternalId().GetId() != "baas-alice-001" {
		t.Fatalf("QueryUserExternalIds forward: %v %v", extResp, err)
	}
	revExt, err := uSvc.QueryUserExternalIds(ctx, &authpb.QueryUserExternalIdsRequest{
		Tenant: "tenants/current",
		Condition: &authpb.QueryUserExternalIdsRequest_UserCondition_{
			UserCondition: &authpb.QueryUserExternalIdsRequest_UserCondition{
				ExternalIds: []*authpb.ExternalId{{Type: authpb.ExternalIdType_NSA_ID, Id: "baas-alice-001"}},
			},
		},
	})
	if err != nil || len(revExt.GetUserExternalIds()) != 1 || lastSeg(revExt.GetUserExternalIds()[0].GetUser()) != "u-alice" {
		t.Fatalf("QueryUserExternalIds reverse: %v %v", revExt, err)
	}
	shortResp, err := uSvc.QueryUserShortIds(ctx, &authpb.QueryUserShortIdsRequest{
		Tenant: "tenants/current",
		Condition: &authpb.QueryUserShortIdsRequest_UserIds_{
			UserIds: &authpb.QueryUserShortIdsRequest_UserIds{Ids: []string{"u-alice"}},
		},
	})
	if err != nil || len(shortResp.GetUserShortIds()) != 1 {
		t.Fatalf("QueryUserShortIds forward: %v %v", shortResp, err)
	}
	sid := shortResp.GetUserShortIds()[0].GetShortId()
	revShort, err := uSvc.QueryUserShortIds(ctx, &authpb.QueryUserShortIdsRequest{
		Tenant: "tenants/current",
		Condition: &authpb.QueryUserShortIdsRequest_ShortIds_{
			ShortIds: &authpb.QueryUserShortIdsRequest_ShortIds{Ids: []int64{sid}},
		},
	})
	if err != nil || len(revShort.GetUserShortIds()) != 1 || revShort.GetUserShortIds()[0].GetUserId() != "u-alice" {
		t.Fatalf("QueryUserShortIds reverse: %v %v", revShort, err)
	}
}

type fakeRunQueryStream struct {
	grpc.ServerStream
	ctx context.Context
	out []*ugcpb.RunQueryResponse
}

func (f *fakeRunQueryStream) Context() context.Context { return f.ctx }
func (f *fakeRunQueryStream) Send(r *ugcpb.RunQueryResponse) error {
	f.out = append(f.out, r)
	return nil
}

type fakeBulkGetStream struct {
	grpc.ServerStream
	ctx context.Context
	out []*ugcpb.BulkGetDocumentsResponse
}

func (f *fakeBulkGetStream) Context() context.Context { return f.ctx }
func (f *fakeBulkGetStream) Send(r *ugcpb.BulkGetDocumentsResponse) error {
	f.out = append(f.out, r)
	return nil
}

func TestUgcQueryDownloadAndShortAlias(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NPLN_JWT_KEY", dir+"/jwt.pem")

	ugc := newUGCStore(dir + "/ugc.json")
	ctx := bearerCtx(101, "u-alice")

	// Seed docs and attachment.
	p1 := "services/GameRecord/users/u-alice/VsResults/match-1"
	p2 := "services/GameRecord/users/u-alice/VsResults/match-2"
	ugc.put(p1, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"score": iv(100), "mode": sv("regular")}})
	ugc.put(p2, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"score": iv(250), "mode": sv("bankara")}})
	ugc.mu.Lock()
	ugc.docs[attachmentPrefix+p1] = attachmentDoc(attachmentPrefix+p1, []byte("replay-binary-data"))
	ugc.mu.Unlock()

	// RunQuery with filter + descending order + projection.
	stream := &fakeRunQueryStream{ctx: ctx}
	err := ugc.RunQuery(&ugcpb.RunQueryRequest{
		Parent: Tenant + "/documents/services/GameRecord/users/u-alice",
		QueryType: &ugcpb.RunQueryRequest_StructuredQuery{
			StructuredQuery: &ugcpb.StructuredQuery{
				From: []*ugcpb.StructuredQuery_CollectionSelector{{CollectionId: "VsResults"}},
				Where: &ugcpb.StructuredQuery_Filter{
					FilterType: &ugcpb.StructuredQuery_Filter_FieldFilter{
						FieldFilter: &ugcpb.StructuredQuery_FieldFilter{
							Field: &ugcpb.StructuredQuery_FieldReference{FieldPath: "score"},
							Op:    ugcpb.StructuredQuery_FieldFilter_GREATER_THAN_OR_EQUAL,
							Value: iv(100),
						},
					},
				},
				OrderBy: []*ugcpb.StructuredQuery_Order{{
					Field:     &ugcpb.StructuredQuery_FieldReference{FieldPath: "score"},
					Direction: ugcpb.StructuredQuery_Order_DESCENDING,
				}},
				Select: &ugcpb.StructuredQuery_Projection{
					Fields: []*ugcpb.StructuredQuery_FieldReference{{FieldPath: "mode"}},
				},
			},
		},
	}, stream)
	if err != nil || len(stream.out) != 2 {
		t.Fatalf("RunQuery: len=%d err=%v", len(stream.out), err)
	}
	if got := stream.out[0].GetDocument().GetFields().GetFields()["mode"].GetStringValue(); got != "bankara" {
		t.Fatalf("first ordered doc mode=%q, want bankara", got)
	}
	if _, hasScore := stream.out[0].GetDocument().GetFields().GetFields()["score"]; hasScore {
		t.Fatal("projection did not filter out score field")
	}

	// BulkGetDocuments ReadMask.
	bgStream := &fakeBulkGetStream{ctx: ctx}
	if err := ugc.BulkGetDocuments(&ugcpb.BulkGetDocumentsRequest{
		Names:    []string{Tenant + ugcDocsPart + p1},
		ReadMask: &fieldmaskpb.FieldMask{Paths: []string{"score"}},
	}, bgStream); err != nil || len(bgStream.out) != 1 {
		t.Fatalf("BulkGetDocuments mask: len=%d err=%v", len(bgStream.out), err)
	}
	gd := bgStream.out[0].GetFound()
	if gd == nil || gd.GetFields().GetFields()["score"].GetIntegerValue() != 100 || gd.GetFields().GetFields()["mode"] != nil {
		t.Fatalf("BulkGetDocuments masked doc: %v", gd)
	}

	// Document-level FieldMask paths ("fields", "*", "fields.*", "", "fields.<subpath>", metadata-only).
	for _, paths := range [][]string{{"fields"}, {"*"}, {"fields.*"}, {""}} {
		bgAll := &fakeBulkGetStream{ctx: ctx}
		if err := ugc.BulkGetDocuments(&ugcpb.BulkGetDocumentsRequest{
			Names:    []string{Tenant + ugcDocsPart + p1},
			ReadMask: &fieldmaskpb.FieldMask{Paths: paths},
		}, bgAll); err != nil || len(bgAll.out) != 1 {
			t.Fatalf("BulkGetDocuments mask %v: len=%d err=%v", paths, len(bgAll.out), err)
		}
		allDoc := bgAll.out[0].GetFound()
		if allDoc == nil || allDoc.GetFields().GetFields()["score"].GetIntegerValue() != 100 || allDoc.GetFields().GetFields()["mode"].GetStringValue() != "regular" {
			t.Fatalf("BulkGetDocuments mask %v stripped fields: %v", paths, allDoc)
		}
	}
	bgPref := &fakeBulkGetStream{ctx: ctx}
	if err := ugc.BulkGetDocuments(&ugcpb.BulkGetDocumentsRequest{
		Names:    []string{Tenant + ugcDocsPart + p1},
		ReadMask: &fieldmaskpb.FieldMask{Paths: []string{"fields.score"}},
	}, bgPref); err != nil || len(bgPref.out) != 1 {
		t.Fatalf("BulkGetDocuments fields.score: len=%d err=%v", len(bgPref.out), err)
	}
	if prefDoc := bgPref.out[0].GetFound(); prefDoc == nil || prefDoc.GetFields().GetFields()["score"].GetIntegerValue() != 100 || prefDoc.GetFields().GetFields()["mode"] != nil {
		t.Fatalf("BulkGetDocuments fields.score doc: %v", prefDoc)
	}
	bgMeta := &fakeBulkGetStream{ctx: ctx}
	if err := ugc.BulkGetDocuments(&ugcpb.BulkGetDocumentsRequest{
		Names:    []string{Tenant + ugcDocsPart + p1},
		ReadMask: &fieldmaskpb.FieldMask{Paths: []string{"name", "update_time"}},
	}, bgMeta); err != nil || len(bgMeta.out) != 1 {
		t.Fatalf("BulkGetDocuments metadata-only: len=%d err=%v", len(bgMeta.out), err)
	}
	if metaDoc := bgMeta.out[0].GetFound(); metaDoc == nil || len(metaDoc.GetFields().GetFields()) != 0 {
		t.Fatalf("BulkGetDocuments metadata-only should omit fields: %v", metaDoc)
	}

	// IssueAttachmentUri + HTTP ServeDrawing download round-trip.
	dl, err := ugc.IssueAttachmentUri(ctx, &ugcpb.IssueAttachmentUriRequest{
		Parent:     Tenant + ugcDocsPart + p1,
		Expiration: &ugcpb.IssueAttachmentUriRequest_Ttl{Ttl: durationpb.New(time.Minute)},
	})
	if err != nil || !strings.HasPrefix(dl.GetUri(), downloadBase) {
		t.Fatalf("IssueAttachmentUri: %v %v", dl, err)
	}
	tok := strings.TrimPrefix(dl.GetUri(), downloadBase)
	req := httptest.NewRequest(http.MethodGet, dl.GetUri(), nil)
	req.SetPathValue("token", tok)
	rec := httptest.NewRecorder()
	ugc.serveDrawing(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "replay-binary-data" {
		t.Fatalf("serveDrawing: code=%d body=%q", rec.Code, rec.Body.String())
	}

	// DocumentShortAlias create + get.
	alias, err := ugc.CreateDocumentShortAlias(ctx, &ugcpb.CreateDocumentShortAliasRequest{
		Parent: Tenant,
		DocumentShortAlias: &ugcpb.DocumentShortAlias{
			Document: Tenant + ugcDocsPart + p1,
		},
	})
	if err != nil || alias.GetName() == "" {
		t.Fatalf("CreateDocumentShortAlias: %v %v", alias, err)
	}
	gotAlias, err := ugc.GetDocumentShortAlias(ctx, &ugcpb.GetDocumentShortAliasRequest{Name: alias.GetName()})
	if err != nil || gotAlias.GetDocument() != Tenant+ugcDocsPart+p1 {
		t.Fatalf("GetDocumentShortAlias: %v %v", gotAlias, err)
	}
}

func TestLeaderboardAndGlobalCounter(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NPLN_JWT_KEY", dir+"/jwt.pem")
	t.Setenv("NPLN_ROTATION", dir+"/rotation.json")

	lb := newLeaderboardServer()
	gc := newGlobalCounterServer()
	ctx := bearerCtx(101, "u-alice")

	// Feed a Big Run verdict into both Leaderboard and GlobalCounter.
	verdict := &commonpb.MapValue{Fields: map[string]*commonpb.Value{
		"coop_mode":        sv("BigRun"),
		"shift_id":         sv("bigrun-01"),
		"golden_ikura_num": iv(145),
		"teams": {ValueType: &commonpb.Value_MapValue{MapValue: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
			"team1": {ValueType: &commonpb.Value_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: []*commonpb.Value{
				sv("u-alice"), sv("u-bob"),
			}}}},
		}}}},
	}}
	lb.RecordVerdict(verdict)
	lb.RecordScore("categories/BigRun/seasons/bigrun-01", "u-carol", "Carol", 180)
	gc.RecordVerdict(verdict)

	// BrowseLeaderboard Top + tied ranks.
	br, err := lb.BrowseLeaderboard(ctx, &lbpb.BrowseLeaderboardRequest{
		Name: Tenant + "/categories/BigRun/seasons/bigrun-01",
		Top:  &lbpb.BrowseCondition{Limit: 10},
	})
	if err != nil || len(br.GetRankScores()) != 3 {
		t.Fatalf("BrowseLeaderboard: %v %v", br, err)
	}
	if br.GetRankScores()[0].GetScore() != 180 || br.GetRankScores()[0].GetTiedRank() != 1 {
		t.Fatalf("rank 1 wrong: %v", br.GetRankScores()[0])
	}
	// Alice and Bob both scored 145 -> tied rank 2.
	if br.GetRankScores()[1].GetTiedRank() != 2 || br.GetRankScores()[2].GetTiedRank() != 2 {
		t.Fatalf("tied ranks wrong: %d %d", br.GetRankScores()[1].GetTiedRank(), br.GetRankScores()[2].GetTiedRank())
	}

	// RetrieveQuantileScores.
	qs, err := lb.RetrieveQuantileScores(ctx, &lbpb.RetrieveQuantileScoresRequest{
		Name:      Tenant + "/categories/BigRun/seasons/bigrun-01",
		Quantiles: []*lbpb.QuantileScore{{Quantile: 0.05}, {Quantile: 0.5}},
	})
	if err != nil || len(qs.GetQuantileScores()) != 2 || qs.GetQuantileScores()[0].GetScore() != 180 {
		t.Fatalf("RetrieveQuantileScores: %v %v", qs, err)
	}

	// GlobalCounter GetSeason.
	season, err := gc.GetSeason(ctx, &gcpb.GetSeasonRequest{
		Name: Tenant + "/counters/BigRun/seasons/bigrun-01",
	})
	if err != nil || season.GetCount() != 145 || season.GetHolderCount() != 2 {
		t.Fatalf("GetSeason: %v %v", season, err)
	}

	// Erasure removes user entries from both.
	if n, err := lb.eraseUsers(map[string]bool{"u-alice": true}); err != nil || n != 1 {
		t.Fatalf("lb erase: %d %v", n, err)
	}
	if n, err := gc.eraseUsers(map[string]bool{"u-alice": true}); err != nil || n != 1 {
		t.Fatalf("gc erase: %d %v", n, err)
	}
}

type fakePresenceSubStream struct {
	grpc.ServerStream
	ctx context.Context
	ch  chan *friendspb.SubscribePresencesResponse
}

func (f *fakePresenceSubStream) Context() context.Context { return f.ctx }
func (f *fakePresenceSubStream) Send(r *friendspb.SubscribePresencesResponse) error {
	f.ch <- r
	return nil
}

func TestPresenceInstantNotification(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NPLN_JWT_KEY", dir+"/jwt.pem")
	t.Setenv("NX_INTERNAL_KEY", "k")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"pid":101,"baas_user_id":"alice","nickname":"Alice","friends":[{"pid":102,"baas_user_id":"bob","nickname":"Bob"}]}`))
	}))
	defer srv.Close()
	old := adapterURL
	adapterURL = srv.URL
	defer func() { adapterURL = old }()

	bobUID := userID("bob")
	goOffline(bobUID)
	defer goOffline(bobUID)

	ctx, cancel := context.WithCancel(bearerCtx(101, userID("alice")))
	defer cancel()
	ctx = metadata.NewIncomingContext(ctx, metadata.Pairs("authorization", "bearer "+newToken(101, Tenant+"/users/"+userID("alice"), Tenant).GetAccessToken()))

	stream := &fakePresenceSubStream{ctx: ctx, ch: make(chan *friendspb.SubscribePresencesResponse, 8)}
	ps := &presenceServer{}
	done := make(chan error, 1)
	go func() {
		done <- ps.SubscribePresences(&friendspb.SubscribePresencesRequest{}, stream)
	}()

	// Initial snapshot arrives immediately.
	select {
	case <-stream.ch:
	case <-time.After(2 * time.Second):
		t.Fatal("initial SubscribePresences snapshot timed out")
	}

	// Publishing Bob's presence should wake the watcher in <1s (not 30s).
	goOnline(bobUID)
	publish(bobUID, map[string]*commonpb.Value{"mode": sv("regular")})

	select {
	case msg := <-stream.ch:
		found := false
		for _, p := range msg.GetPresences().GetPresences() {
			if strings.Contains(p.GetName(), "/users/"+bobUID+"/presence") && p.GetState() == friendspb.State_ONLINE {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected Bob ONLINE in push update, got %v", msg.GetPresences())
		}
	case <-time.After(1 * time.Second):
		t.Fatal("presence update did not push immediately")
	}

	cancel()
	<-done
	_ = timestamppb.Now()
}

type fakeFriendsSubStream struct {
	grpc.ServerStream
	ctx context.Context
	ch  chan *friendspb.SubscribeFriendUsersResponse
}

func (f *fakeFriendsSubStream) Context() context.Context { return f.ctx }
func (f *fakeFriendsSubStream) Send(r *friendspb.SubscribeFriendUsersResponse) error {
	f.ch <- r
	return nil
}

func TestBlockingUsersAndPlazaFilter(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NPLN_JWT_KEY", dir+"/jwt.pem")
	t.Setenv("NPLN_ROTATION", dir+"/rotation.json")
	t.Setenv("NX_INTERNAL_KEY", "k")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"pid":201,"baas_user_id":"alice","nickname":"Alice","friends":[{"pid":202,"baas_user_id":"bob","nickname":"Bob"}],"blocks":["troll-baas"]}`))
	}))
	defer srv.Close()
	old := adapterURL
	adapterURL = srv.URL
	defer func() { adapterURL = old }()

	aliceUID := userID("alice")
	bobUID := userID("bob")
	trollUID := userID("troll-baas")

	ctx, cancel := context.WithCancel(bearerCtx(201, aliceUID))
	defer cancel()

	// ListBlockingUsers returns the blocked player from nx-baas.
	fs := &friendsServer{}
	lb, err := fs.ListBlockingUsers(ctx, &friendspb.ListBlockingUsersRequest{})
	if err != nil || len(lb.GetBlockingUsers()) != 1 || lb.GetBlockingUsers()[0].GetNsaId() != "troll-baas" || lastSeg(lb.GetBlockingUsers()[0].GetBlockingUser()) != trollUID {
		t.Fatalf("ListBlockingUsers: %v %v", lb, err)
	}

	// SubscribeFriendUsers streams both FriendAccounts and BlockingAccounts.
	stream := &fakeFriendsSubStream{ctx: ctx, ch: make(chan *friendspb.SubscribeFriendUsersResponse, 4)}
	done := make(chan error, 1)
	go func() {
		done <- fs.SubscribeFriendUsers(&friendspb.SubscribeFriendUsersRequest{}, stream)
	}()
	select {
	case msg := <-stream.ch:
		if len(msg.GetFriendAccounts()) != 1 || len(msg.GetBlockingAccounts()) != 1 || msg.GetBlockingAccounts()[0].GetNsaId() != "troll-baas" {
			t.Fatalf("SubscribeFriendUsers: friends=%v blocked=%v", msg.GetFriendAccounts(), msg.GetBlockingAccounts())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SubscribeFriendUsers timed out")
	}
	cancel()
	<-done

	// Blocked users' plaza drawings are filtered out from SelectDocuments.
	ugc := newUGCStore(dir + "/ugc.json")
	idx := newPlazaIndex(ugc)
	ca := &canola{idx: idx}
	bobPic := pictureCollection + "11111111-2222-3333-4444-aaaaaaaaaaaa"
	trollPic := pictureCollection + "11111111-2222-3333-4444-bbbbbbbbbbbb"
	ugc.put(bobPic, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"owner": sv(bobUID)}})
	ugc.put(trollPic, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"owner": sv(trollUID)}})
	_, _ = ca.RegisterDocument(bearerCtx(202, bobUID), &toyohrpb.CanolaRegisterDocumentRequest{Name: Tenant + ugcDocsPart + bobPic})
	_, _ = ca.RegisterDocument(bearerCtx(203, trollUID), &toyohrpb.CanolaRegisterDocumentRequest{Name: Tenant + ugcDocsPart + trollPic})

	sel, err := ca.SelectDocuments(bearerCtx(201, aliceUID), &toyohrpb.SelectDocumentsRequest{Type: "picturePosts"})
	if err != nil || len(sel.GetDocuments()) != 1 || !strings.HasSuffix(sel.GetDocuments()[0].GetName(), bobPic) {
		t.Fatalf("blocked post not filtered: docs=%v err=%v", sel.GetDocuments(), err)
	}
}

func TestLockerSetAttachmentAndSelfExclusion(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NPLN_JWT_KEY", dir+"/jwt.pem")
	t.Setenv("NPLN_ROTATION", dir+"/rotation.json")

	ugc := newUGCStore(dir + "/ugc.pb")
	idx := newPlazaIndex(ugc)
	lk := &locker{idx: idx}

	alice := bearerCtx(301, "u-alice")
	bob := bearerCtx(302, "u-bob")

	lockerDoc := Tenant + ugcDocsPart + lockerCollection + "aaaaaaaa-bbbb-cccc-dddd-111111111111"
	photoDoc := Tenant + ugcDocsPart + lockerPhotoCollection + "aaaaaaaa-bbbb-cccc-dddd-222222222222"

	// Inline SetAttachment on a UUID-keyed locker post succeeds for its creator.
	if _, err := ugc.CommitDocuments(alice, &ugcpb.CommitDocumentsRequest{
		WriteOperations: []*ugcpb.WriteOperation{
			{OperationType: &ugcpb.WriteOperation_UpdateDocument{UpdateDocument: &ugcpb.UpdateDocumentRequest{
				Document: &ugcpb.Document{
					Name:   lockerDoc,
					Fields: &commonpb.MapValue{Fields: map[string]*commonpb.Value{"IkasuNum": iv(0)}},
				},
			}}},
			{OperationType: &ugcpb.WriteOperation_SetAttachment{SetAttachment: &ugcpb.SetAttachmentRequest{
				Parent: lockerDoc,
				Body:   []byte("locker-layout-bytes"),
			}}},
			{OperationType: &ugcpb.WriteOperation_UpdateDocument{UpdateDocument: &ugcpb.UpdateDocumentRequest{
				Document: &ugcpb.Document{
					Name:   photoDoc,
					Fields: &commonpb.MapValue{Fields: map[string]*commonpb.Value{"kind": sv("photo")}},
				},
			}}},
			{OperationType: &ugcpb.WriteOperation_SetAttachment{SetAttachment: &ugcpb.SetAttachmentRequest{
				Parent: photoDoc,
				Body:   []byte("locker-photo-bytes"),
			}}},
		},
	}); err != nil {
		t.Fatalf("creator SetAttachment on lockerPosts/photoPosts failed: %v", err)
	}

	// A different player cannot overwrite the attachment of Alice's locker post.
	if _, err := ugc.CommitDocuments(bob, &ugcpb.CommitDocumentsRequest{
		WriteOperations: []*ugcpb.WriteOperation{
			{OperationType: &ugcpb.WriteOperation_SetAttachment{SetAttachment: &ugcpb.SetAttachmentRequest{
				Parent: lockerDoc,
				Body:   []byte("hijack"),
			}}},
		},
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("non-owner SetAttachment err=%v, want PermissionDenied", err)
	}

	if _, err := lk.RegisterDocument(alice, &toyohrpb.LockerRegisterDocumentRequest{Name: lockerDoc}); err != nil {
		t.Fatalf("RegisterDocument locker: %v", err)
	}
	if _, err := lk.RegisterDocument(alice, &toyohrpb.LockerRegisterDocumentRequest{Name: photoDoc}); err != nil {
		t.Fatalf("RegisterDocument photo: %v", err)
	}

	// In Normal3, Alice gets her own locker in slot 0 (and empty slots 1..31); Bob gets empty slot 0 and Alice in slot 16.
	aliceSel, err := lk.SelectDocuments(alice, &toyohrpb.SelectDocumentsRequest{Type: "Normal3"})
	if err != nil || len(aliceSel.GetDocuments()) != 32 {
		t.Fatalf("Normal3 alice len=%d err=%v, want 32", len(aliceSel.GetDocuments()), err)
	}
	if aliceSel.GetDocuments()[0].GetName() != lockerDoc {
		t.Fatalf("Normal3 alice slot 0=%q, want %q", aliceSel.GetDocuments()[0].GetName(), lockerDoc)
	}
	for i := 1; i < 32; i++ {
		if aliceSel.GetDocuments()[i].GetName() != "" {
			t.Fatalf("Normal3 alice slot %d=%q, want empty", i, aliceSel.GetDocuments()[i].GetName())
		}
	}
	bobSel, err := lk.SelectDocuments(bob, &toyohrpb.SelectDocumentsRequest{Type: "Normal3"})
	if err != nil || len(bobSel.GetDocuments()) != 32 {
		t.Fatalf("Normal3 bob len=%d err=%v, want 32", len(bobSel.GetDocuments()), err)
	}
	if bobSel.GetDocuments()[0].GetName() != "" || bobSel.GetDocuments()[16].GetName() != lockerDoc {
		t.Fatalf("Normal3 bob slot0=%q slot16=%q, want empty and %q", bobSel.GetDocuments()[0].GetName(), bobSel.GetDocuments()[16].GetName(), lockerDoc)
	}
	alicePhotoSel, err := lk.SelectDocuments(alice, &toyohrpb.SelectDocumentsRequest{Type: "photoPosts"})
	if err != nil || len(alicePhotoSel.GetDocuments()) != 0 {
		t.Fatalf("caller received own locker photo: docs=%v err=%v", alicePhotoSel.GetDocuments(), err)
	}
	bobPhotoSel, err := lk.SelectDocuments(bob, &toyohrpb.SelectDocumentsRequest{Type: "photoPosts"})
	if err != nil || len(bobPhotoSel.GetDocuments()) != 1 || bobPhotoSel.GetDocuments()[0].GetName() != photoDoc {
		t.Fatalf("other player did not receive Alice's locker photo: docs=%v err=%v", bobPhotoSel.GetDocuments(), err)
	}
}

func TestSplatoon3LockersProtocolSpec(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NPLN_JWT_KEY", dir+"/jwt.pem")
	t.Setenv("NPLN_ROTATION", dir+"/rotation.json")

	ugc := newUGCStore(dir + "/ugc.pb")
	idx := newPlazaIndex(ugc)
	lk := &locker{idx: idx}

	mkUID := func(i int) string { return fmt.Sprintf("u-player%03d", i) }
	mkUUID := func(a, b int) string { return fmt.Sprintf("%08x-1111-4222-8333-%012x", a, b) }
	arrVal := func(ss ...string) *commonpb.Value {
		vals := make([]*commonpb.Value, len(ss))
		for i, s := range ss {
			vals[i] = sv(s)
		}
		return &commonpb.Value{ValueType: &commonpb.Value_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: vals}}}
	}
	commitLocker := func(ctx context.Context, tenantPrefix, uuid, tag string) (*ugcpb.CommitDocumentsResponse, error) {
		docName := tenantPrefix + ugcDocsPart + lockerCollection + uuid
		return ugc.CommitDocuments(ctx, &ugcpb.CommitDocumentsRequest{
			WriteOperations: []*ugcpb.WriteOperation{
				{OperationType: &ugcpb.WriteOperation_UpdateDocument{UpdateDocument: &ugcpb.UpdateDocumentRequest{
					Document: &ugcpb.Document{
						Name: docName,
						Fields: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
							"UID": sv("u-spoofed"),
							"Locker": {ValueType: &commonpb.Value_MapValue{MapValue: &commonpb.MapValue{
								Fields: map[string]*commonpb.Value{
									"AppVersion": sv("11.3.0"),
									"FestRegion": sv("US"),
									"Tag":        sv(tag),
								},
							}}},
						}},
					},
				}}},
				{OperationType: &ugcpb.WriteOperation_TransformDocument{TransformDocument: &ugcpb.TransformDocumentRequest{
					Name: docName,
					FieldTransforms: []*ugcpb.FieldTransform{{
						FieldPath:     "CreateTime",
						TransformType: &ugcpb.FieldTransform_SetServerValue{SetServerValue: ugcpb.ServerValueType_REQUEST_TIME},
					}},
				}}},
			},
		})
	}

	aliceUID := mkUID(0)
	alice := bearerCtx(1000, aliceUID)
	bobUID := mkUID(1)
	bob := bearerCtx(1001, bobUID)

	// 1. Malformed locker path rejected with InvalidArgument.
	if _, err := ugc.CommitDocuments(alice, &ugcpb.CommitDocumentsRequest{
		WriteOperations: []*ugcpb.WriteOperation{{OperationType: &ugcpb.WriteOperation_UpdateDocument{UpdateDocument: &ugcpb.UpdateDocumentRequest{
			Document: &ugcpb.Document{Name: "tenants/current/documents/" + lockerCollection + "not-a-uuid"},
		}}}},
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("malformed locker path err=%v, want InvalidArgument", err)
	}

	// 2. Commit draft via tenants/current: stamps UID, __report_npln_user_id, CreateTime, stays unpublished.
	aliceUUID1 := mkUUID(0, 1)
	resp, err := commitLocker(alice, "tenants/current", aliceUUID1, "draft1")
	if err != nil || len(resp.GetWriteResults()) != 2 || resp.GetCommitTime() == nil {
		t.Fatalf("CommitDocuments locker: resp=%v err=%v", resp, err)
	}
	if len(resp.GetWriteResults()[1].GetTransformResults()) != 1 || resp.GetWriteResults()[1].GetTransformResults()[0].GetTimestampValue() == nil {
		t.Fatalf("TransformDocument CreateTime result missing: %v", resp.GetWriteResults()[1])
	}
	stored := ugc.docs[lockerCollection+aliceUUID1]
	if stored == nil {
		t.Fatal("locker draft missing from store")
	}
	sf := stored.GetFields().GetFields()
	if sf["UID"].GetStringValue() != aliceUID || sf["__report_npln_user_id"].GetStringValue() != aliceUID || sf["CreateTime"].GetTimestampValue() == nil {
		t.Fatalf("stamped fields wrong: UID=%q report=%q createTime=%v", sf["UID"].GetStringValue(), sf["__report_npln_user_id"].GetStringValue(), sf["CreateTime"])
	}

	// Non-owner cannot overwrite or register Alice's locker.
	if _, err := commitLocker(bob, "tenants/current", aliceUUID1, "hijack"); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("non-owner overwrite err=%v, want PermissionDenied", err)
	}
	if _, err := lk.RegisterDocument(bob, &toyohrpb.LockerRegisterDocumentRequest{Name: "tenants/current/documents/" + lockerCollection + aliceUUID1}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("non-owner RegisterDocument err=%v, want PermissionDenied", err)
	}
	if _, err := lk.RegisterDocument(alice, &toyohrpb.LockerRegisterDocumentRequest{Name: "tenants/current/documents/" + lockerCollection + mkUUID(99, 99)}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing RegisterDocument err=%v, want NotFound", err)
	}

	// Unpublished draft must NOT appear in SelectDocuments.
	preSel, err := lk.SelectDocuments(bob, &toyohrpb.SelectDocumentsRequest{Tenant: "tenants/current", Type: "Normal3"})
	if err != nil || len(preSel.GetDocuments()) != 32 {
		t.Fatalf("pre-publish Normal3 len=%d err=%v", len(preSel.GetDocuments()), err)
	}
	for i, d := range preSel.GetDocuments() {
		if d.GetName() != "" {
			t.Fatalf("unpublished draft leaked at slot %d: %q", i, d.GetName())
		}
	}

	// GetDocument and BulkGetDocuments resolve tenants/current to concrete tenant name.
	bulkStream := &fakeBulkGetStream{ctx: alice}
	if err := ugc.BulkGetDocuments(&ugcpb.BulkGetDocumentsRequest{Names: []string{"tenants/current/documents/" + lockerCollection + aliceUUID1}}, bulkStream); err != nil {
		t.Fatalf("BulkGetDocuments: %v", err)
	}
	wantConcrete := Tenant + ugcDocsPart + lockerCollection + aliceUUID1
	if len(bulkStream.out) != 1 || bulkStream.out[0].GetFound().GetName() != wantConcrete {
		t.Fatalf("BulkGetDocuments name=%q, want %q", bulkStream.out[0].GetFound().GetName(), wantConcrete)
	}
	getStream := &fakeGetDocStream{ctx: alice, req: &ugcpb.GetDocumentRequest{Name: "tenants/current/documents/" + lockerCollection + aliceUUID1}}
	if err := ugc.getDocument(nil, getStream); err != nil {
		t.Fatalf("getDocument: %v", err)
	}
	if getStream.got == nil || getStream.got.GetName() != wantConcrete {
		t.Fatalf("getDocument name=%q, want %q", getStream.got.GetName(), wantConcrete)
	}

	// 3. Publish Alice's v1, then publish Alice's v2 (newer) and commit an unpublished v3 draft.
	oldUpdate := stored.GetUpdateTime().AsTime()
	time.Sleep(2 * time.Millisecond)
	if _, err := lk.RegisterDocument(alice, &toyohrpb.LockerRegisterDocumentRequest{Name: "tenants/current/documents/" + lockerCollection + aliceUUID1}); err != nil {
		t.Fatalf("RegisterDocument alice v1: %v", err)
	}
	if !ugc.docs[lockerCollection+aliceUUID1].GetUpdateTime().AsTime().After(oldUpdate) {
		t.Fatal("RegisterDocument did not refresh document update_time")
	}

	time.Sleep(2 * time.Millisecond)
	aliceUUID2 := mkUUID(0, 2)
	if _, err := commitLocker(alice, "tenants/current", aliceUUID2, "v2-published"); err != nil {
		t.Fatalf("commit alice v2: %v", err)
	}
	if _, err := lk.RegisterDocument(alice, &toyohrpb.LockerRegisterDocumentRequest{Name: "tenants/current/documents/" + lockerCollection + aliceUUID2}); err != nil {
		t.Fatalf("register alice v2: %v", err)
	}
	aliceUUID3 := mkUUID(0, 3)
	if _, err := commitLocker(alice, "tenants/current", aliceUUID3, "v3-unpublished"); err != nil {
		t.Fatalf("commit alice v3 draft: %v", err)
	}

	// 4. Publish 40 other players' lockers so all Normal3 groups (0, 2, 1, 3) and default (31) are exercised.
	otherDocName := map[string]string{}
	for i := 1; i <= 40; i++ {
		uid := mkUID(i)
		ctx := bearerCtx(uint64(1000+i), uid)
		uuid := mkUUID(i, 1)
		if _, err := commitLocker(ctx, "tenants/current", uuid, fmt.Sprintf("p%d", i)); err != nil {
			t.Fatalf("commit p%d: %v", i, err)
		}
		if _, err := lk.RegisterDocument(ctx, &toyohrpb.LockerRegisterDocumentRequest{Name: "tenants/current/documents/" + lockerCollection + uuid}); err != nil {
			t.Fatalf("register p%d: %v", i, err)
		}
		// Give deterministic strictly increasing timestamps so ordering is exact without sleeping 40 times.
		ts := time.Date(2026, 12, 28, 12, 0, i, 0, time.UTC)
		idx.mu.Lock()
		idx.items[lockerCollection+uuid].UpdatedAt = ts
		idx.mu.Unlock()
		ugc.mu.Lock()
		ugc.docs[lockerCollection+uuid].UpdateTime = timestamppb.New(ts)
		ugc.mu.Unlock()
		otherDocName[uid] = Tenant + ugcDocsPart + lockerCollection + uuid
	}

	// Normal3 with npln-tenant-id=current and overlapping UIDs across params["UIDs"], params["UIDsInOrder"], and caller.
	aliceCurrentMD := metadata.NewIncomingContext(alice, metadata.Join(
		func() metadata.MD { md, _ := metadata.FromIncomingContext(alice); return md }(),
		metadata.Pairs("npln-tenant-id", "current"),
	))
	normal3, err := lk.SelectDocuments(aliceCurrentMD, &toyohrpb.SelectDocumentsRequest{
		Tenant: "tenants/current",
		Type:   "Normal3",
		Params: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
			// Include caller (must stay in slot 0 only), missing UID, and 3 valid UIDs -> slots 1..3 populated, slot 4 empty.
			"UIDs": arrVal(aliceUID, mkUID(2), "u-nonexistent", mkUID(5), mkUID(7)),
			// Include duplicate from Group 0 (mkUID(2)) and 5 fresh UIDs -> slots 5..9 populated, slots 10..15 empty.
			"UIDsInOrder": arrVal(mkUID(2), aliceUID, mkUID(10), mkUID(11), mkUID(12), mkUID(13), mkUID(14)),
		}},
	})
	if err != nil {
		t.Fatalf("Normal3: %v", err)
	}
	docs := normal3.GetDocuments()
	if len(docs) != 32 {
		t.Fatalf("Normal3 len=%d, want 32", len(docs))
	}
	// Slot 0: Alice's newest PUBLISHED locker (v2, NOT v1 and NOT unpublished v3).
	wantAliceV2 := Tenant + ugcDocsPart + lockerCollection + aliceUUID2
	if docs[0].GetName() != wantAliceV2 {
		t.Fatalf("slot 0 = %q, want %q", docs[0].GetName(), wantAliceV2)
	}
	// Group 0 (slots 1..4): p2, p5, p7, empty.
	if docs[1].GetName() != otherDocName[mkUID(2)] || docs[2].GetName() != otherDocName[mkUID(5)] || docs[3].GetName() != otherDocName[mkUID(7)] || docs[4].GetName() != "" {
		t.Fatalf("Group 0 mismatch: %q, %q, %q, %q", docs[1].GetName(), docs[2].GetName(), docs[3].GetName(), docs[4].GetName())
	}
	// Group 2 (slots 5..15): p10..p14 in slots 5..9, empty in 10..15.
	for j, pid := range []int{10, 11, 12, 13, 14} {
		if docs[5+j].GetName() != otherDocName[mkUID(pid)] {
			t.Fatalf("slot %d = %q, want %q", 5+j, docs[5+j].GetName(), otherDocName[mkUID(pid)])
		}
	}
	for slot := 10; slot <= 15; slot++ {
		if docs[slot].GetName() != "" {
			t.Fatalf("slot %d = %q, want empty", slot, docs[slot].GetName())
		}
	}
	// Groups 1 & 3 (slots 16..31): 16 remaining newest players (p40 down to p25).
	for j := 0; j < 16; j++ {
		want := otherDocName[mkUID(40-j)]
		if docs[16+j].GetName() != want {
			t.Fatalf("slot %d = %q, want %q", 16+j, docs[16+j].GetName(), want)
		}
	}
	// Verify zero duplicate owners and concrete tenant prefix on every non-empty slot.
	seenOwners := map[string]int{}
	for i, d := range docs {
		if d.GetName() == "" {
			continue
		}
		if !strings.HasPrefix(d.GetName(), Tenant+ugcDocsPart) {
			t.Fatalf("slot %d non-concrete tenant name: %q", i, d.GetName())
		}
		owner := d.GetFields().GetFields()["UID"].GetStringValue()
		if prev, dup := seenOwners[owner]; dup {
			t.Fatalf("duplicate owner %q at slots %d and %d", owner, prev, i)
		}
		seenOwners[owner] = i
	}

	// 5. Legacy UIDsInOrder returns matching published lockers in order, omitting missing.
	inOrder, err := lk.SelectDocuments(alice, &toyohrpb.SelectDocumentsRequest{
		Tenant: "tenants/current",
		Type:   "UIDsInOrder",
		Params: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
			"UIDs": arrVal(mkUID(15), "u-missing", mkUID(3), mkUID(15), mkUID(20)),
		}},
	})
	if err != nil || len(inOrder.GetDocuments()) != 3 {
		t.Fatalf("UIDsInOrder len=%d err=%v, want 3", len(inOrder.GetDocuments()), err)
	}
	if inOrder.GetDocuments()[0].GetName() != otherDocName[mkUID(15)] ||
		inOrder.GetDocuments()[1].GetName() != otherDocName[mkUID(3)] ||
		inOrder.GetDocuments()[2].GetName() != otherDocName[mkUID(20)] {
		t.Fatalf("UIDsInOrder order mismatch: %v", inOrder.GetDocuments())
	}

	// 6. Default type returns up to 31 newest published lockers (excluding caller).
	defResp, err := lk.SelectDocuments(alice, &toyohrpb.SelectDocumentsRequest{Tenant: "tenants/current"})
	if err != nil || len(defResp.GetDocuments()) != 31 {
		t.Fatalf("default SelectDocuments len=%d err=%v, want 31", len(defResp.GetDocuments()), err)
	}
	if defResp.GetDocuments()[0].GetName() != otherDocName[mkUID(40)] {
		t.Fatalf("default newest = %q, want %q", defResp.GetDocuments()[0].GetName(), otherDocName[mkUID(40)])
	}

	// 7. Size limit: 300 KiB locker succeeds (<= 512 KiB), >512 KiB rejected with InvalidArgument.
	bigOK := mkUUID(50, 1)
	if _, err := ugc.CommitDocuments(bob, &ugcpb.CommitDocumentsRequest{
		WriteOperations: []*ugcpb.WriteOperation{{OperationType: &ugcpb.WriteOperation_UpdateDocument{UpdateDocument: &ugcpb.UpdateDocumentRequest{
			Document: &ugcpb.Document{
				Name:   "tenants/current/documents/" + lockerCollection + bigOK,
				Fields: &commonpb.MapValue{Fields: map[string]*commonpb.Value{"blob": sv(strings.Repeat("a", 300<<10))}},
			},
		}}}},
	}); err != nil {
		t.Fatalf("300 KiB locker doc rejected: %v", err)
	}
	bigFail := mkUUID(50, 2)
	if _, err := ugc.CommitDocuments(bob, &ugcpb.CommitDocumentsRequest{
		WriteOperations: []*ugcpb.WriteOperation{{OperationType: &ugcpb.WriteOperation_UpdateDocument{UpdateDocument: &ugcpb.UpdateDocumentRequest{
			Document: &ugcpb.Document{
				Name:   "tenants/current/documents/" + lockerCollection + bigFail,
				Fields: &commonpb.MapValue{Fields: map[string]*commonpb.Value{"blob": sv(strings.Repeat("a", ugcMaxLockerDoc+1))}},
			},
		}}}},
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf(">512 KiB locker doc err=%v, want InvalidArgument", err)
	}

	// 8. Per-user locker quota caps unpublished commits at ugcMaxLockersPerUser.
	spammer := bearerCtx(9001, "u-spammer")
	for i := 0; i < ugcMaxLockersPerUser; i++ {
		if _, err := commitLocker(spammer, "tenants/current", mkUUID(9001, i), "draft"); err != nil {
			t.Fatalf("spammer locker %d failed prematurely: %v", i, err)
		}
	}
	if _, err := commitLocker(spammer, "tenants/current", mkUUID(9001, ugcMaxLockersPerUser), "overflow"); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("over-quota locker err=%v, want ResourceExhausted", err)
	}

	// 9. Repeatedly publishing lockers prunes oldest superseded entries so normal players never hit the quota.
	editor := bearerCtx(9002, "u-editor")
	var lastEditorUUID string
	for i := 0; i < lockerKeepPerUser+6; i++ {
		lastEditorUUID = mkUUID(9002, i)
		if _, err := commitLocker(editor, "tenants/current", lastEditorUUID, fmt.Sprintf("edit-%d", i)); err != nil {
			t.Fatalf("editor commit %d: %v", i, err)
		}
		if _, err := lk.RegisterDocument(editor, &toyohrpb.LockerRegisterDocumentRequest{Name: "tenants/current/documents/" + lockerCollection + lastEditorUUID}); err != nil {
			t.Fatalf("editor register %d: %v", i, err)
		}
	}
	edSel, err := lk.SelectDocuments(editor, &toyohrpb.SelectDocumentsRequest{Type: "Normal3"})
	if err != nil || edSel.GetDocuments()[0].GetName() != Tenant+ugcDocsPart+lockerCollection+lastEditorUUID {
		t.Fatalf("editor latest locker slot 0 = %q, want %q (err=%v)", edSel.GetDocuments()[0].GetName(), Tenant+ugcDocsPart+lockerCollection+lastEditorUUID, err)
	}
}

type fakeGetDocStream struct {
	grpc.ServerStream
	ctx context.Context
	req *ugcpb.GetDocumentRequest
	got *ugcpb.Document
}

func (f *fakeGetDocStream) Context() context.Context { return f.ctx }
func (f *fakeGetDocStream) RecvMsg(m any) error {
	dst := m.(*ugcpb.GetDocumentRequest)
	dst.Name = f.req.GetName()
	dst.ReadMask = f.req.GetReadMask()
	return nil
}
func (f *fakeGetDocStream) SendMsg(m any) error {
	f.got = m.(*ugcpb.Document)
	return nil
}
func (f *fakeGetDocStream) SendHeader(metadata.MD) error { return nil }
