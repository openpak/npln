package npln

import (
	"context"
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
