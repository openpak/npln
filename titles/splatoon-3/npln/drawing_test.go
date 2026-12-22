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

func TestPicturePostAndSideOrderBatches(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/key")
	u := newUGCStore(t.TempDir() + "/store")
	me, other := bearerCtx(1, "u-me"), bearerCtx(2, "u-other")
	const root = "tenants/current/documents/"
	const post = pictureCollection + "01234567-89ab-4cde-8123-456789abcdef"
	const stats = "users/u-me/sideOrder/stats"
	update := func(p string) *ugcpb.WriteOperation {
		return &ugcpb.WriteOperation{OperationType: &ugcpb.WriteOperation_UpdateDocument{UpdateDocument: &ugcpb.UpdateDocumentRequest{Document: &ugcpb.Document{Name: root + p}}}}
	}
	unset := func(p string) *ugcpb.WriteOperation {
		return &ugcpb.WriteOperation{OperationType: &ugcpb.WriteOperation_UnsetAttachment{UnsetAttachment: &ugcpb.UnsetAttachmentRequest{Parent: root + p}}}
	}
	imp := func(p string) *ugcpb.WriteOperation {
		return &ugcpb.WriteOperation{OperationType: &ugcpb.WriteOperation_ImportAttachment{ImportAttachment: &ugcpb.ImportAttachmentRequest{Parent: p, Uri: "test-grant"}}}
	}
	del := &ugcpb.WriteOperation{OperationType: &ugcpb.WriteOperation_DeleteDocument{DeleteDocument: &ugcpb.DeleteDocumentRequest{Name: root + post}}}
	commit := func(ctx context.Context, want codes.Code, ops ...*ugcpb.WriteOperation) {
		t.Helper()
		r, err := u.CommitDocuments(ctx, &ugcpb.CommitDocumentsRequest{WriteOperations: ops})
		if status.Code(err) != want || (err == nil && len(r.WriteResults) != len(ops)) {
			t.Fatalf("got %v, want %v (%d results)", err, want, len(r.GetWriteResults()))
		}
	}
	grant := func(uid string) {
		u.uploads = map[string]*pendingUpload{"test-grant": {owner: uid, body: []byte("ink"), expires: time.Now().Add(time.Minute)}}
	}
	grant("u-me")
	commit(me, codes.PermissionDenied, imp(root+pictureCollection+"bad"))
	commit(me, codes.PermissionDenied, imp("tenants/other/documents/"+post))
	commit(other, codes.PermissionDenied, update(post), imp(root+post))
	wantExists := true
	missingUpdate := &ugcpb.WriteOperation{OperationType: &ugcpb.WriteOperation_UpdateDocument{UpdateDocument: &ugcpb.UpdateDocumentRequest{
		Document:        &ugcpb.Document{Name: root + "users/u-me/other"},
		CurrentDocument: &ugcpb.Precondition{ConditionType: &ugcpb.Precondition_Exists{Exists: wantExists}},
	}}}
	commit(me, codes.NotFound, update(post), imp(root+post), missingUpdate)
	if len(u.docs) != 0 || len(u.uploads) != 1 {
		t.Fatal("failed commit leaked owner or consumed grant")
	}
	commit(me, codes.PermissionDenied, unset(post))
	if len(u.docs) != 0 {
		t.Fatal("failed unset leaked picture owner")
	}
	commit(me, codes.OK, update("users/u-me/drawing"), update(post), imp(root+post))
	if len(u.uploads) != 0 || strings.Contains(docKind(post), "01234567") {
		t.Fatal("grant or log redaction")
	}
	u = newUGCStore(u.file)
	if pictureOwner(u.docs[pictureOwnerPrefix+post]) != "u-me" || u.docs[attachmentPrefix+post] == nil {
		t.Fatal("lost drawing ownership")
	}
	grant("u-other")
	commit(other, codes.PermissionDenied, imp(root+post))
	commit(other, codes.PermissionDenied, update(post))
	commit(other, codes.PermissionDenied, unset(post))
	commit(other, codes.PermissionDenied, del)
	commit(other, codes.PermissionDenied, &ugcpb.WriteOperation{OperationType: &ugcpb.WriteOperation_TransformDocument{TransformDocument: &ugcpb.TransformDocumentRequest{Name: root + post}}})
	// A drawing on a shared path counts toward the same quota as private attachments.
	for i := 0; i < 8; i++ {
		key := attachmentPrefix + "users/u-me/quota/" + string(rune('a'+i))
		u.docs[key] = attachmentDoc(key, make([]byte, ugcMaxDoc))
	}
	commit(me, codes.ResourceExhausted, update(stats))
	for key := range u.docs {
		if strings.Contains(key, "/quota/") {
			delete(u.docs, key)
		}
	}
	commit(other, codes.PermissionDenied, unset(stats))
	commit(me, codes.OK, update(stats), unset(stats), update(stats), unset("users/u-me/sideOrder/results"), update(stats), update(stats))
	commit(me, codes.OK, unset(stats+"Extra"))
	if u.docs[stats+"Extra"] != nil || u.docs[attachmentPrefix+stats+"Extra"] != nil {
		t.Fatal("standalone unset created phantom doc or attachment")
	}
	commit(me, codes.OK, unset(post))
	if u.docs[attachmentPrefix+post] != nil {
		t.Fatal("owner unset did not remove picture attachment")
	}
	u.eraseUsers(map[string]bool{"u-me": true})
	if len(newUGCStore(u.file).docs) != 0 {
		t.Fatal("erasure left picture data")
	}
	u.docs[post] = &ugcpb.Document{Name: post}
	commit(other, codes.PermissionDenied, imp(root+post))
	delete(u.docs, post)
	commit(other, codes.OK, update(post), imp(root+post))
	commit(other, codes.OK, del)
	if len(u.docs) != 0 {
		t.Fatal("delete left picture data")
	}
}
