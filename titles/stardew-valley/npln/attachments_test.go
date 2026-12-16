package npln

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	commonpb "github.com/openpak/npln/proto/common"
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

func TestUnsetMissingAttachmentIdempotent(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/k.pem")
	file := t.TempDir() + "/ugc.json"
	u := newUGCStore(file)
	u.relay = "https://web-lp1.share.srv.nintendo.net/_openpak/jamboree/"
	a, b := userID("1111111111111111"), userID("2222222222222222")
	me, other := bearerCtx(1, a), bearerCtx(2, b)

	upd := func(name string) *ugcpb.WriteOperation {
		return &ugcpb.WriteOperation{OperationType: &ugcpb.WriteOperation_UpdateDocument{
			UpdateDocument: &ugcpb.UpdateDocumentRequest{Document: &ugcpb.Document{
				Name:   name,
				Fields: &commonpb.MapValue{Fields: map[string]*commonpb.Value{"v": gsInt(1)}},
			}},
		}}
	}
	unset := func(parent string) *ugcpb.WriteOperation {
		return &ugcpb.WriteOperation{OperationType: &ugcpb.WriteOperation_UnsetAttachment{
			UnsetAttachment: &ugcpb.UnsetAttachmentRequest{Parent: parent, Force: false},
		}}
	}

	// 1) Initial profile batch: UpdateDocument + UnsetAttachment(force=false) on a new doc.
	p1Rel := "users/" + a + "/profile/data"
	p1 := "tenants/current/documents/" + p1Rel
	if _, err := u.CommitDocuments(me, &ugcpb.CommitDocumentsRequest{
		WriteOperations: []*ugcpb.WriteOperation{upd(p1), unset(p1)},
	}); err != nil {
		t.Fatalf("update + unset initial profile: %v", err)
	}
	reloaded := newUGCStore(file)
	if e := reloaded.docs[p1Rel]; e == nil || e.attachment != nil {
		t.Fatalf("expected persisted document without attachment, got %+v", e)
	}

	// 2) Reversed order: UnsetAttachment(force=false) + UpdateDocument on a new path.
	p2Rel := "users/" + a + "/profile/reversed"
	p2 := "tenants/current/documents/" + p2Rel
	if _, err := u.CommitDocuments(me, &ugcpb.CommitDocumentsRequest{
		WriteOperations: []*ugcpb.WriteOperation{unset(p2), upd(p2)},
	}); err != nil {
		t.Fatalf("unset + update initial profile: %v", err)
	}
	if e := newUGCStore(file).docs[p2Rel]; e == nil || e.attachment != nil {
		t.Fatalf("expected reversed batch document without attachment, got %+v", e)
	}

	// 3) Repeating UnsetAttachment(force=false) on an existing doc with no attachment succeeds.
	if _, err := u.CommitDocuments(me, &ugcpb.CommitDocumentsRequest{
		WriteOperations: []*ugcpb.WriteOperation{unset(p1)},
	}); err != nil {
		t.Fatalf("repeat unset on attachmentless doc: %v", err)
	}

	// 4) Standalone UnsetAttachment(force=false) on nonexistent doc creates no phantom doc.
	missingRel := "users/" + a + "/profile/missing"
	missing := "tenants/current/documents/" + missingRel
	if _, err := u.CommitDocuments(me, &ugcpb.CommitDocumentsRequest{
		WriteOperations: []*ugcpb.WriteOperation{unset(missing)},
	}); err != nil {
		t.Fatalf("standalone unset on missing doc: %v", err)
	}
	if _, err := u.GetDocument(me, &ugcpb.GetDocumentRequest{Name: missing}); status.Code(err) != codes.NotFound {
		t.Fatalf("expected NotFound for standalone unset target, got %v", err)
	}

	// 5) Ownership still applies to both existing and nonexistent user-owned slots, with zero-PII logs.
	var logs bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(prev)

	if _, err := u.CommitDocuments(other, &ugcpb.CommitDocumentsRequest{
		WriteOperations: []*ugcpb.WriteOperation{unset(p1)},
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("other unsetting existing doc: got %v, want PermissionDenied", err)
	}
	if _, err := u.CommitDocuments(other, &ugcpb.CommitDocumentsRequest{
		WriteOperations: []*ugcpb.WriteOperation{unset(missing)},
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("other unsetting missing user slot: got %v, want PermissionDenied", err)
	}

	out := logs.String()
	const wantLog = "[UGC] CommitDocuments reject op=1/1 kind=unset-attachment reason=not-owner"
	if !strings.Contains(out, wantLog) {
		t.Fatalf("missing expected rejection log %q in:\n%s", wantLog, out)
	}
	for _, secret := range []string{a, b, p1Rel, missingRel} {
		if strings.Contains(out, secret) {
			t.Fatalf("rejection log leaked %q:\n%s", secret, out)
		}
	}
}
