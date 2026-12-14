package npln

import (
	"context"
	"math"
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
