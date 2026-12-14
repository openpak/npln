package npln

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	ugcpb "github.com/openpak/npln/proto/ugcstore/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestDrawingUpload(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/key")
	u := newUGCStore(t.TempDir() + "/store")
	me, other := bearerCtx(1, "u-me"), bearerCtx(2, "u-other")
	req := &ugcpb.IssueUploadUriRequest{Tenant: "tenants/current"}
	if _, err := u.IssueUploadUri(context.Background(), req); status.Code(err) != codes.Unauthenticated {
		t.Fatal(err)
	}
	grant, err := u.IssueUploadUri(me, req)
	if err != nil || !strings.HasPrefix(grant.GetUri(), uploadBase) {
		t.Fatal(err)
	}
	uri := grant.Uri
	put := func(body string, want int) {
		t.Helper()
		r := httptest.NewRequest("PUT", uri, strings.NewReader(body))
		r.SetPathValue("token", strings.TrimPrefix(uri, uploadBase))
		w := httptest.NewRecorder()
		u.receiveDrawing(w, r)
		if w.Code != want {
			t.Fatalf("upload status %d, want %d", w.Code, want)
		}
	}
	path := "services/Canola/users/u-me/Posts/1"
	parent := "tenants/current/documents/" + path
	imp := func(name, url string) *ugcpb.WriteOperation {
		return &ugcpb.WriteOperation{OperationType: &ugcpb.WriteOperation_ImportAttachment{ImportAttachment: &ugcpb.ImportAttachmentRequest{Parent: name, Uri: url}}}
	}
	commit := func(ctx context.Context, want codes.Code, ops ...*ugcpb.WriteOperation) {
		t.Helper()
		_, err := u.CommitDocuments(ctx, &ugcpb.CommitDocumentsRequest{WriteOperations: ops})
		if status.Code(err) != want {
			t.Fatalf("commit %v, want %v", err, want)
		}
	}
	op := imp(parent, uri)
	commit(me, codes.FailedPrecondition, op)
	put("", 400)
	put(strings.Repeat("x", ugcMaxDoc+1), 413)
	put("drawing", 200)
	put("drawing", 200)
	put("changed", 409)
	commit(other, codes.PermissionDenied, imp(strings.Replace(parent, "u-me", "u-other", 1), uri))
	commit(me, codes.PermissionDenied, imp(parent, "https://invalid.example/upload"))
	commit(me, codes.PermissionDenied, op, imp(strings.Replace(parent, "u-me", "u-other", 1), uri))
	if len(u.docs) != 0 {
		t.Fatal("partial commit")
	}
	file := u.file
	u.file = t.TempDir()
	commit(me, codes.Unavailable, op)
	if len(u.docs) != 0 {
		t.Fatal("published despite failed save")
	}
	u.file = file
	update := &ugcpb.WriteOperation{OperationType: &ugcpb.WriteOperation_UpdateDocument{UpdateDocument: &ugcpb.UpdateDocumentRequest{Document: &ugcpb.Document{Name: parent}}}}
	commit(me, codes.OK, update, op)
	put("drawing", 404)
	commit(me, codes.PermissionDenied, op)
	reloaded := newUGCStore(file)
	key := attachmentPrefix + path
	if got := reloaded.docs[key].GetFields().GetFields()["body"].GetBytesValue(); string(got) != "drawing" {
		t.Fatal("missing drawing")
	}
	if _, _, err := splitDoc(Tenant + ugcDocsPart + key); err == nil {
		t.Fatal("attachment exposed as public document")
	}
	reloaded.eraseUsers(map[string]bool{"u-me": true})
	if len(newUGCStore(file).docs) != 0 {
		t.Fatal("erasure left drawing")
	}
	grant, err = u.IssueUploadUri(me, req)
	if err != nil {
		t.Fatal(err)
	}
	uri = grant.Uri
	u.uploads[uri].expires = time.Now().Add(-time.Minute)
	put("expired", 404)
}

// Exercise the actual service registration and the hand-off from HTTP back to gRPC.
func checkDrawingRPC(t *testing.T, ctx context.Context, cc *grpc.ClientConn) {
	t.Helper()
	client := ugcpb.NewUgcstoreClient(cc)
	grant, err := client.IssueUploadUri(ctx, &ugcpb.IssueUploadUriRequest{Tenant: "tenants/current"})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /_openpak/s3/{token}", ReceiveDrawing)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("PUT", grant.Uri, strings.NewReader("ink")))
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	parent := "tenants/current/documents/services/Canola/users/u-player/Posts/1"
	op := &ugcpb.WriteOperation{OperationType: &ugcpb.WriteOperation_ImportAttachment{ImportAttachment: &ugcpb.ImportAttachmentRequest{Parent: parent, Uri: grant.Uri}}}
	resp, err := client.CommitDocuments(ctx, &ugcpb.CommitDocumentsRequest{Tenant: "tenants/current", WriteOperations: []*ugcpb.WriteOperation{op}})
	if err != nil || len(resp.GetWriteResults()) != 1 {
		t.Fatal(err)
	}
}
