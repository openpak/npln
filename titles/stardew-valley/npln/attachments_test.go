package npln

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	ugcpb "github.com/openpak/npln/proto/ugcstore/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestAttachmentCommit(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	file := t.TempDir() + "/ugc.json"
	u := newUGCStore(file)
	u.relay = "https://web-lp1.share.srv.nintendo.net/_openpak/wonder/"
	trackedUGC(u)
	mux := http.NewServeMux()
	MountUploads(mux, "wonder")
	a, b := userID("1111111111111111"), userID("2222222222222222")
	me, other := bearerCtx(1, a), bearerCtx(2, b)
	grant := &ugcpb.IssueUploadUriRequest{Tenant: "tenants/current"}
	if _, err := u.IssueUploadUri(context.Background(), grant); status.Code(err) != codes.Unauthenticated {
		t.Fatal(err)
	}
	g, err := u.IssueUploadUri(me, grant)
	if err != nil {
		t.Fatal(err)
	}
	put := func(body string) int {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("PUT", g.Uri, strings.NewReader(body)))
		return w.Code
	}
	if put(strings.Repeat("x", maxAttachment+1)) == 200 || put("hello") != 200 || put("again") == 200 {
		t.Fatal("incorrect grant lifecycle")
	}
	path := "worlds/1"
	parent := "tenants/current/documents/" + path
	op := &ugcpb.WriteOperation{OperationType: &ugcpb.WriteOperation_ImportAttachment{ImportAttachment: &ugcpb.ImportAttachmentRequest{Parent: parent, Uri: g.Uri}}}
	commit := func(ctx context.Context, ops ...*ugcpb.WriteOperation) error {
		_, err := u.CommitDocuments(ctx, &ugcpb.CommitDocumentsRequest{WriteOperations: ops})
		return err
	}
	if commit(other, op) == nil || commit(me, op, op) == nil || len(u.docs) != 0 {
		t.Fatal("invalid import was applied")
	}
	if err := commit(me, op); err != nil {
		t.Fatal(err)
	}
	if commit(me, op) == nil {
		t.Fatal("grant reused")
	}
	reloaded := newUGCStore(file)
	if e := reloaded.docs[path]; e == nil || string(e.attachment) != "hello" {
		t.Fatal("missing persisted data")
	}
	unset := &ugcpb.WriteOperation{OperationType: &ugcpb.WriteOperation_UnsetAttachment{UnsetAttachment: &ugcpb.UnsetAttachmentRequest{Parent: parent}}}
	if commit(other, unset) == nil || commit(me, unset) != nil || u.docs[path].attachment != nil {
		t.Fatal("unset ownership")
	}
	set := &ugcpb.WriteOperation{OperationType: &ugcpb.WriteOperation_SetAttachment{SetAttachment: &ugcpb.SetAttachmentRequest{Parent: parent, Body: []byte("inline")}}}
	if commit(me, set) != nil || string(u.docs[path].attachment) != "inline" {
		t.Fatal("inline attachment")
	}
	if _, err := u.IssueUploadUri(me, grant); err != nil {
		t.Fatal(err)
	}
	u.eraseUsers(map[string]bool{a: true})
	if len(u.pending) != 0 || len(newUGCStore(file).docs) != 0 {
		t.Fatal("erasure left data behind")
	}
}
