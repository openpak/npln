package npln

import (
	"bytes"
	"context"
	"log"
	"math"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	commonpb "github.com/openpak/npln/proto/common"
	toyohrpb "github.com/openpak/npln/proto/toyohr/v1"
	ugcpb "github.com/openpak/npln/proto/ugcstore/v1"
)

// The store a player's records live in: a write to one's own path lands and reads back, a masked
// update touches only its fields, an increment adds, and another player's path is refused.
func TestUgcCommit(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	u := newUGCStore(t.TempDir() + "/ugc.pb")
	me := bearerCtx(1, "u-me")
	name := "tenants/current/documents/services/Hammer/users/u-me/UserAttribute/Data"
	up := func(fields map[string]*commonpb.Value, mask ...string) error {
		op := &ugcpb.UpdateDocumentRequest{Document: &ugcpb.Document{Name: name, Fields: &commonpb.MapValue{Fields: fields}}}
		if len(mask) > 0 {
			op.UpdateMask = &fieldmaskpb.FieldMask{Paths: mask}
		}
		_, err := u.CommitDocuments(me, &ugcpb.CommitDocumentsRequest{WriteOperations: []*ugcpb.WriteOperation{{OperationType: &ugcpb.WriteOperation_UpdateDocument{UpdateDocument: op}}}})
		return err
	}
	if err := up(map[string]*commonpb.Value{"a": iv(1), "b": iv(2)}); err != nil {
		t.Fatal(err)
	}
	if err := up(map[string]*commonpb.Value{"a": iv(9), "b": iv(7)}, "b"); err != nil {
		t.Fatal(err)
	}
	inc := &ugcpb.WriteOperation{OperationType: &ugcpb.WriteOperation_TransformDocument{TransformDocument: &ugcpb.TransformDocumentRequest{
		Name: name, FieldTransforms: []*ugcpb.FieldTransform{{FieldPath: "a", TransformType: &ugcpb.FieldTransform_Increment{Increment: iv(5)}}}}}}
	if _, err := u.CommitDocuments(me, &ugcpb.CommitDocumentsRequest{WriteOperations: []*ugcpb.WriteOperation{inc}}); err != nil {
		t.Fatal(err)
	}
	f := u.docs["services/Hammer/users/u-me/UserAttribute/Data"].GetFields().GetFields()
	if f["a"].GetIntegerValue() != 6 || f["b"].GetIntegerValue() != 7 {
		t.Fatalf("fields: %v", f)
	}
	other := bearerCtx(2, "u-other")
	if err := func() error {
		_, err := u.CommitDocuments(other, &ugcpb.CommitDocumentsRequest{WriteOperations: []*ugcpb.WriteOperation{inc}})
		return err
	}(); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("other player's write: %v", err)
	}
	if again := newUGCStore(u.file); len(again.docs) != 1 {
		t.Fatalf("store not persisted: %d", len(again.docs))
	}
}

// bearerCtx is an incoming call carrying an access token we signed for uid.
func bearerCtx(pid uint64, uid string) context.Context {
	tok := newToken(pid, Tenant+"/users/"+uid, Tenant)
	return metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "bearer "+tok.GetAccessToken()))
}

// A new player's coop attributes are returned and land in the store the next read uses.
func TestInitializeAttributesCoop(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	u := newUGCStore(t.TempDir() + "/ugc.pb")
	g := &gameRecord{ugc: u}
	r, err := g.InitializeAttributes(bearerCtx(1, "u-me"), &toyohrpb.InitializeAttributesRequest{InitialCoop: &toyohrpb.InitializeAttributesRequest_InitialCoop{}})
	if err != nil || r.GetAttributes().GetFields()["total_grade_point"] == nil {
		t.Fatalf("%v %v", r, err)
	}
	if u.docs["services/GameRecord/users/u-me/CoopUserAttribute/Data"] == nil || r.GetDocument() != Tenant+"/documents/services/GameRecord/users/u-me/CoopUserAttribute/Data" {
		t.Fatalf("document: %q", r.GetDocument())
	}
}

func TestInitializeAttributesVSSeason(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	u := newUGCStore(t.TempDir() + "/ugc.pb")
	g := &gameRecord{ugc: u}
	ctx := bearerCtx(1, "u-me")
	for _, tc := range []struct {
		req  *toyohrpb.InitializeAttributesRequest
		want int64
	}{
		{&toyohrpb.InitializeAttributesRequest{InitialVs: &toyohrpb.InitializeAttributesRequest_InitialVs{SeasonId: 17}}, 17},
		{&toyohrpb.InitializeAttributesRequest{NewSeason: &toyohrpb.InitializeAttributesRequest_NewSeason{SeasonId: 18}}, 18},
		{&toyohrpb.InitializeAttributesRequest{}, scheduleSeasonID},
	} {
		r, err := g.InitializeAttributes(ctx, tc.req)
		if err != nil {
			t.Fatal(err)
		}
		doc := u.docs["services/GameRecord/users/u-me/VsUserAttribute/Data"]
		for _, attrs := range []*commonpb.MapValue{r.GetAttributes(), doc.GetFields()} {
			if got := attrs.GetFields()["season_id"].GetIntegerValue(); got != tc.want {
				t.Fatalf("season_id=%d want %d", got, tc.want)
			}
		}
	}
}

func TestInitializeTurfWar(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	u := newUGCStore(t.TempDir() + "/ugc.pb")
	g := &gameRecord{ugc: u}
	ctx := bearerCtx(1, "u-me")
	const path = "services/GameRecord/users/u-me/VsUserAttribute/Data"
	u.put(path, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"udemae_point": iv(347), "mmr_initialized_tw": bv(false)}})
	req := &toyohrpb.InitializeAttributesRequest{InitialVs: &toyohrpb.InitializeAttributesRequest_InitialVs{SeasonId: 17, InitialRate: 1234.5}}
	r, err := g.InitializeAttributes(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	doc := u.docs[path]
	req.InitialVs.InitialRate = 0
	if _, err = g.InitializeAttributes(ctx, req); err != nil || doc != u.docs[path] {
		t.Fatalf("retry rewrote record or failed: %v", err)
	}
	for _, a := range []*commonpb.MapValue{r.Attributes, newUGCStore(u.file).docs[path].Fields} {
		f := a.GetFields()
		if !f["mmr_initialized_tw"].GetBooleanValue() || f["mmr_rate_tw"].GetDoubleValue() != 1234.5 || f["mmr_rd_tw"].GetDoubleValue() != 350 || f["mmr_vol_tw"].GetDoubleValue() != 0.06 || f["udemae_point"].GetIntegerValue() != 347 || f["mmr_initialized_ar"] != nil {
			t.Fatalf("fields: %v", f)
		}
	}
	for _, bad := range []float64{math.NaN(), math.Inf(1), math.MaxFloat64} {
		req.InitialVs.InitialRate = bad
		if _, err = g.InitializeAttributes(ctx, req); status.Code(err) != codes.InvalidArgument || doc != u.docs[path] {
			t.Fatalf("invalid rate: %v", err)
		}
	}
}

// Synthetic 6-operation CommitDocuments fixtures for prds#366: verify both NotFound paths
// (existence precondition and UnsetAttachment with force=false) emit Nintendo NError details,
// roll back all staged operations atomically, and log redacted diagnostics without leaking uid.
func TestUgcCommitSixOpNotFoundDiagnostics(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	u := newUGCStore(t.TempDir() + "/ugc.pb")
	me := bearerCtx(1, "u-secretplayer")
	doc := func(rel string) string { return "tenants/current/documents/" + rel }
	upd := func(rel string, exists *bool) *ugcpb.WriteOperation {
		r := &ugcpb.UpdateDocumentRequest{Document: &ugcpb.Document{Name: doc(rel), Fields: &commonpb.MapValue{Fields: map[string]*commonpb.Value{"v": iv(1)}}}}
		if exists != nil {
			r.CurrentDocument = &ugcpb.Precondition{ConditionType: &ugcpb.Precondition_Exists{Exists: *exists}}
		}
		return &ugcpb.WriteOperation{OperationType: &ugcpb.WriteOperation_UpdateDocument{UpdateDocument: r}}
	}
	captureLogs := func(fn func()) string {
		var buf bytes.Buffer
		prev := log.Writer()
		log.SetOutput(&buf)
		defer log.SetOutput(prev)
		fn()
		return buf.String()
	}
	hasNErrorDetail := func(err error) bool {
		st, ok := status.FromError(err)
		if !ok {
			return false
		}
		for _, d := range st.Proto().GetDetails() {
			if d.GetTypeUrl() == "type.googleapis.com/nn.npln.errdetails.NError" {
				return true
			}
		}
		return false
	}

	// 1) 6-op batch failing on op 5/6 UpdateDocument Exists=true precondition.
	wantExists := true
	precondOps := []*ugcpb.WriteOperation{
		upd("services/GameRecord/users/u-secretplayer/VsUserAttribute/Data", nil),
		upd("services/GameRecord/users/u-secretplayer/CoopUserAttribute/Data", nil),
		upd("services/Hammer/users/u-secretplayer/UserAttribute/Data", nil),
		upd("services/Canola/users/u-secretplayer/Locker/1", nil),
		upd("services/GameRecord/users/u-secretplayer/PointCardTotal/Data", &wantExists),
		upd("services/Canola/users/u-secretplayer/Posts/1", nil),
	}
	var err error
	logs := captureLogs(func() {
		_, err = u.CommitDocuments(me, &ugcpb.CommitDocumentsRequest{WriteOperations: precondOps})
	})
	if status.Code(err) != codes.NotFound || !hasNErrorDetail(err) {
		t.Fatalf("precondition NotFound: err=%v hasNError=%v", err, hasNErrorDetail(err))
	}
	if len(u.docs) != 0 {
		t.Fatalf("expected atomic rollback, got %d docs", len(u.docs))
	}
	if !strings.Contains(logs, "op=5/6 kind=update path=services/GameRecord/users/<user>/PointCardTotal/Data reason=exists=true") {
		t.Fatalf("unexpected precondition reject log: %q", logs)
	}
	if strings.Contains(logs, "u-secretplayer") {
		t.Fatalf("raw uid leaked in log: %q", logs)
	}

	// 2) 6-op batch failing on op 6/6 UnsetAttachment (force=false) on missing attachment.
	unsetOps := []*ugcpb.WriteOperation{
		upd("services/GameRecord/users/u-secretplayer/VsUserAttribute/Data", nil),
		upd("services/GameRecord/users/u-secretplayer/CoopUserAttribute/Data", nil),
		upd("services/Hammer/users/u-secretplayer/UserAttribute/Data", nil),
		upd("services/Canola/users/u-secretplayer/Locker/1", nil),
		upd("services/Canola/users/u-secretplayer/Posts/1", nil),
		{OperationType: &ugcpb.WriteOperation_UnsetAttachment{UnsetAttachment: &ugcpb.UnsetAttachmentRequest{
			Parent: doc("services/Canola/users/u-secretplayer/Posts/1"),
			Force:  false,
		}}},
	}
	logs = captureLogs(func() {
		_, err = u.CommitDocuments(me, &ugcpb.CommitDocumentsRequest{WriteOperations: unsetOps})
	})
	if status.Code(err) != codes.NotFound || !hasNErrorDetail(err) {
		t.Fatalf("unset-attachment NotFound: err=%v hasNError=%v", err, hasNErrorDetail(err))
	}
	if len(u.docs) != 0 {
		t.Fatalf("expected atomic rollback on unset-attachment miss, got %d docs", len(u.docs))
	}
	if !strings.Contains(logs, "op=6/6 kind=unset-attachment path=services/Canola/users/<user>/Posts/1 reason=missing-attachment") {
		t.Fatalf("unexpected unset-attachment reject log: %q", logs)
	}
	if !strings.Contains(logs, "[ANOMALY] code=splat3_ugc_commit_rejected sev=warn audience=dev") {
		t.Fatalf("missing structured anomaly line in log: %q", logs)
	}
	if strings.Contains(logs, "u-secretplayer") {
		t.Fatalf("raw uid leaked in log: %q", logs)
	}

	// 3) Same 6-op batch with force=true succeeds and persists atomically.
	unsetOps[5].GetUnsetAttachment().Force = true
	if _, err = u.CommitDocuments(me, &ugcpb.CommitDocumentsRequest{WriteOperations: unsetOps}); err != nil {
		t.Fatalf("force=true 6-op commit failed: %v", err)
	}
	if got := len(newUGCStore(u.file).docs); got != 5 {
		t.Fatalf("reloaded docs = %d, want 5", got)
	}

	// 4) 6-op batch with SetAttachment + UpdateDocument + TransformDocument persists attachment + docs.
	setOps := []*ugcpb.WriteOperation{
		upd("services/Canola/users/u-secretplayer/Posts/1", &wantExists),
		{OperationType: &ugcpb.WriteOperation_SetAttachment{SetAttachment: &ugcpb.SetAttachmentRequest{
			Parent: doc("services/Canola/users/u-secretplayer/Posts/1"),
			Body:   []byte("ink-bytes"),
		}}},
		upd("services/Canola/users/u-secretplayer/Locker/1", &wantExists),
		upd("services/Hammer/users/u-secretplayer/UserAttribute/Data", &wantExists),
		upd("services/GameRecord/users/u-secretplayer/VsUserAttribute/Data", &wantExists),
		{OperationType: &ugcpb.WriteOperation_TransformDocument{TransformDocument: &ugcpb.TransformDocumentRequest{
			Name:            doc("services/GameRecord/users/u-secretplayer/CoopUserAttribute/Data"),
			FieldTransforms: []*ugcpb.FieldTransform{{FieldPath: "v", TransformType: &ugcpb.FieldTransform_Increment{Increment: iv(2)}}},
		}}},
	}
	if _, err = u.CommitDocuments(me, &ugcpb.CommitDocumentsRequest{WriteOperations: setOps}); err != nil {
		t.Fatalf("6-op SetAttachment+Transform commit failed: %v", err)
	}
	reloaded := newUGCStore(u.file)
	if got := string(reloaded.docs[attachmentPrefix+"services/Canola/users/u-secretplayer/Posts/1"].GetFields().GetFields()["body"].GetBytesValue()); got != "ink-bytes" {
		t.Fatalf("reloaded attachment = %q, want ink-bytes", got)
	}
	if got := reloaded.docs["services/GameRecord/users/u-secretplayer/CoopUserAttribute/Data"].GetFields().GetFields()["v"].GetIntegerValue(); got != 3 {
		t.Fatalf("reloaded transformed v = %d, want 3", got)
	}
}
