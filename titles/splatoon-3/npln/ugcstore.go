package npln

// ugcstore — nn.npln.ugcstore.v1.Ugcstore for Splatoon 3: the per-player documents the game keeps
// on the server (services/GameRecord/users/<id>/…, services/Hammer/users/<id>/…, locker and plaza
// posts), Firestore shaped. Facts this follows (docs/provenance.md):
//
//   - A missing document is NOT_FOUND with Nintendo's NError detail, after a headers frame. An OK
//     answer without a message becomes a default document with an empty name, which the game's
//     name parser ("tenants/{t}/documents/{path}") aborts on; a named empty document reads as a
//     document that exists, which the game refuses differently.
//   - Queries with nothing to return answer one response carrying only read_time.
//
// Trust: a path segment after "users/" must be the caller's own user id to write it, so nobody
// writes another player's records. Every document is readable (plaza lockers are public).
// Storage: one file of length-prefixed protobuf documents (NPLN_UGC_FILE, default ugcstore.pb next
// to the rotation), rewritten atomically after each commit. Nothing in a document is logged.

import (
	"context"
	"encoding/binary"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/openpak/npln/internal/blob"
	commonpb "github.com/openpak/npln/proto/common"
	ugcpb "github.com/openpak/npln/proto/ugcstore/v1"
	"github.com/openpak/npln/redact"
)

const (
	ugcMaxDoc            = 256 << 10 // bytes of one encoded document or attachment
	ugcMaxLockerDoc      = 512 << 10 // bytes of one encoded locker document
	ugcMaxLockersPerUser = 64        // max live lockerPosts documents per player
	ugcMaxOps            = 100       // write operations per commit
	ugcMaxDocs           = 200000    // documents in the whole store
	ugcMaxPath           = 1024      // bytes of a document path
	ugcDocsPart          = "/documents/"
)

type ugcStore struct {
	ugcpb.UnimplementedUgcstoreServer
	file string
	db   *blob.Store // Postgres when NPLN_DATABASE_URL is set, else the file

	mu        sync.Mutex
	uploads   map[string]*pendingUpload
	downloads map[string]*pendingDownload
	docs      map[string]*ugcpb.Document // path relative to …/documents/ -> document (Name holds that path)
}

func ugcFile() string {
	if f := os.Getenv("NPLN_UGC_FILE"); f != "" {
		return f
	}
	return filepath.Join(filepath.Dir(envOr("NPLN_ROTATION", "rotation.json")), "ugcstore.pb")
}

func newUGCStore(file string) *ugcStore {
	u := &ugcStore{file: file, db: blob.Default(), docs: map[string]*ugcpb.Document{}}
	var b []byte
	var err error
	if u.db != nil {
		var ok bool
		if b, ok, err = u.db.Get("ugc", "all"); err == nil && !ok {
			// first start on Postgres: import the old file (kept in place)
			if b, err = os.ReadFile(file); err == nil {
				_, err = u.db.Import("ugc", "all", b)
				log.Printf("[Ugc] imported %s into Postgres (%d bytes)", file, len(b))
			}
		}
	} else {
		b, err = os.ReadFile(file)
	}
	if err != nil && !os.IsNotExist(err) {
		log.Printf("[Ugc] load: %s", redact.Err(err))
	}
	for len(b) > 0 {
		n, k := binary.Uvarint(b)
		if k <= 0 || uint64(len(b)-k) < n {
			log.Printf("[Ugc] load: truncated store, kept %d documents", len(u.docs))
			break
		}
		var d ugcpb.Document
		if proto.Unmarshal(b[k:k+int(n)], &d) == nil && d.GetName() != "" {
			u.docs[d.GetName()] = &d
		}
		b = b[k+int(n):]
	}
	return u
}

// save rewrites the store. Caller holds the lock.
func (u *ugcStore) save() {
	if err := u.persist(); err != nil {
		log.Printf("[Ugc] save: %s", redact.Err(err))
	}
}

func (u *ugcStore) persist() error {
	var out []byte
	for _, d := range u.docs {
		b, err := proto.Marshal(d)
		if err != nil {
			return err
		}
		out = binary.AppendUvarint(out, uint64(len(b)))
		out = append(out, b...)
	}
	if u.db != nil {
		return u.db.Put("ugc", "all", out)
	}
	if err := os.MkdirAll(filepath.Dir(u.file), 0700); err != nil {
		return err
	}
	tmp := u.file + ".tmp"
	if err := os.WriteFile(tmp, out, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, u.file)
}

// splitDoc splits "tenants/<t>/documents/<path>" into its resolved prefix (never "tenants/current/") and path.
func splitDoc(name string) (prefix, path string, err error) {
	i := strings.Index(name, ugcDocsPart)
	if !strings.HasPrefix(name, "tenants/") || i < 0 {
		return "", "", status.Error(codes.InvalidArgument, "not a document name")
	}
	path = name[i+len(ugcDocsPart):]
	if path == "" || strings.ContainsRune(path, 0) || len(path) > ugcMaxPath || strings.Contains(path, "//") {
		return "", "", status.Error(codes.InvalidArgument, "bad document path")
	}
	return resolveTenant(name[:i]) + ugcDocsPart, path, nil
}

// mayWrite: a path naming a user ("…/users/<id>/…") belongs to that user.
func mayWrite(uid, path string) bool {
	seg := strings.Split(path, "/")
	for i := 0; i+1 < len(seg); i++ {
		if seg[i] == "users" && strings.HasPrefix(seg[i+1], "u-") && seg[i+1] != uid {
			return false
		}
	}
	return true
}

func named(d *ugcpb.Document, prefix, path string) *ugcpb.Document {
	c := proto.Clone(d).(*ugcpb.Document)
	c.Name = prefix + path
	return c
}

// docKind is a document path for the log, with user ids and UUIDs replaced.
func docKind(path string) string {
	for _, col := range []string{pictureCollection, deckCollection, lockerCollection, lockerPhotoCollection} {
		if strings.HasPrefix(path, col) {
			return col + "<post>"
		}
	}
	seg := strings.Split(path, "/")
	out := []string{}
	for i, s := range seg {
		if i > 0 && seg[i-1] == "users" {
			s = "<user>"
		}
		out = append(out, s)
	}
	k := strings.Join(out, "/")
	if len(k) > 120 {
		k = k[:120]
	}
	return k
}

func isInternalUGCPath(path string) bool {
	return strings.HasPrefix(path, "\x00")
}

func isLockerPost(path string) bool {
	if !strings.HasPrefix(path, lockerCollection) {
		return false
	}
	return pictureID.MatchString(strings.TrimPrefix(path, lockerCollection))
}

func isPlazaCollectionPath(path string) bool {
	for _, col := range []string{pictureCollection, deckCollection, lockerCollection, lockerPhotoCollection} {
		if strings.HasPrefix(path, col) {
			return true
		}
	}
	return false
}

func maxDocSizeForPath(path string) int {
	if isLockerPost(path) {
		return ugcMaxLockerDoc
	}
	return ugcMaxDoc
}

func stampLockerFields(d *ugcpb.Document, uid string, now *timestamppb.Timestamp) {
	if d.Fields == nil {
		d.Fields = &commonpb.MapValue{Fields: map[string]*commonpb.Value{}}
	}
	if d.Fields.Fields == nil {
		d.Fields.Fields = map[string]*commonpb.Value{}
	}
	d.Fields.Fields["UID"] = sv(uid)
	d.Fields.Fields["__report_npln_user_id"] = sv(uid)
	if d.Fields.Fields["CreateTime"] == nil && now != nil {
		d.Fields.Fields["CreateTime"] = &commonpb.Value{ValueType: &commonpb.Value_TimestampValue{TimestampValue: now}}
	}
}

func (u *ugcStore) docOwnerLocked(path string) string {
	if d := u.docs[pictureOwnerPrefix+path]; d != nil {
		return pictureOwner(d)
	}
	if d := u.docs[path]; d != nil {
		if uid := d.GetFields().GetFields()["UID"].GetStringValue(); uid != "" {
			return uid
		}
	}
	seg := strings.Split(path, "/")
	for i := 0; i+1 < len(seg); i++ {
		if seg[i] == "users" && strings.HasPrefix(seg[i+1], "u-") {
			return seg[i+1]
		}
	}
	return ""
}

// getDocument is raw (rawunary.go): a stored document is one message, a missing one NOT_FOUND.
func (u *ugcStore) getDocument(_ any, ss grpc.ServerStream) error {
	var req ugcpb.GetDocumentRequest
	if err := ss.RecvMsg(&req); err != nil {
		return err
	}
	caller := callerUID(ss.Context())
	if caller == "" {
		return status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	prefix, path, err := splitDoc(req.GetName())
	if err != nil {
		return err
	}
	if orderUID, ok := isGesoTownOrderPath(path); ok && orderUID == caller {
		ensureGesoTownOrder(ss.Context(), orderUID, resolveBaasFromCtx(ss.Context()), u)
	}
	u.mu.Lock()
	d := u.docs[path]
	u.mu.Unlock()
	if d == nil {
		log.Printf("[Ugc] GetDocument %s -> NOT_FOUND", docKind(path))
		if err := sendEmptyHeaders(ss); err != nil {
			return err
		}
		return notFound("Document", path)
	}
	out := applyReadMask(named(d, prefix, path), req.GetReadMask())
	log.Printf("[Ugc] GetDocument %s mask=%q -> found (fields=%d)", docKind(path), req.GetReadMask().GetPaths(), len(out.GetFields().GetFields()))
	return ss.SendMsg(out)
}

func (u *ugcStore) BulkGetDocuments(req *ugcpb.BulkGetDocumentsRequest, stream grpc.ServerStreamingServer[ugcpb.BulkGetDocumentsResponse]) error {
	caller := callerUID(stream.Context())
	if caller == "" {
		return status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	now := timestamppb.Now()
	for _, n := range req.GetNames() {
		prefix, path, err := splitDoc(n)
		if err != nil {
			return err
		}
		if orderUID, ok := isGesoTownOrderPath(path); ok && orderUID == caller {
			ensureGesoTownOrder(stream.Context(), orderUID, resolveBaasFromCtx(stream.Context()), u)
		}
		u.mu.Lock()
		d := u.docs[path]
		u.mu.Unlock()
		r := &ugcpb.BulkGetDocumentsResponse{ReadTime: now}
		if d != nil {
			r.Result = &ugcpb.BulkGetDocumentsResponse_Found{Found: applyReadMask(named(d, prefix, path), req.GetReadMask())}
		} else {
			r.Result = &ugcpb.BulkGetDocumentsResponse_Missing{Missing: n}
		}
		if err := stream.Send(r); err != nil {
			return err
		}
	}
	return nil
}

// RunQuery evaluates a Firestore-shaped StructuredQuery over all non-internal stored documents.
// When zero documents match, it sends one response carrying only read_time (observed wire shape).
func (u *ugcStore) RunQuery(req *ugcpb.RunQueryRequest, stream grpc.ServerStreamingServer[ugcpb.RunQueryResponse]) error {
	if callerUID(stream.Context()) == "" {
		return status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	rawParent := strings.TrimRight(req.GetParent(), "/")
	prefix := Tenant + ugcDocsPart
	parent := ""
	if i := strings.Index(rawParent, "/documents"); i >= 0 {
		prefix = resolveTenant(rawParent[:i]) + ugcDocsPart
		parent = strings.TrimPrefix(rawParent[i+len("/documents"):], "/")
	}
	q := req.GetStructuredQuery()
	var docs []*ugcpb.Document
	var skipped int32
	if q != nil {
		u.mu.Lock()
		all := make([]queryDoc, 0, len(u.docs))
		for p, d := range u.docs {
			if isInternalUGCPath(p) {
				continue
			}
			all = append(all, queryDoc{path: p, fields: d.GetFields(), doc: named(d, prefix, p)})
		}
		u.mu.Unlock()
		docs, skipped = evalStructuredQuery(q, parent, all, ugcMaxQueryResults)
	}
	var colls []string
	for _, f := range q.GetFrom() {
		colls = append(colls, f.GetCollectionId())
	}
	log.Printf("[Ugc] RunQuery %s %v -> %d", docKind(parent), colls, len(docs))
	now := timestamppb.Now()
	if len(docs) == 0 {
		return stream.Send(&ugcpb.RunQueryResponse{ReadTime: now, SkippedResults: skipped})
	}
	for i, d := range docs {
		r := &ugcpb.RunQueryResponse{Document: d, ReadTime: now}
		if i == 0 {
			r.SkippedResults = skipped
		}
		if err := stream.Send(r); err != nil {
			return err
		}
	}
	return nil
}

func (u *ugcStore) CreateDocumentShortAlias(ctx context.Context, req *ugcpb.CreateDocumentShortAliasRequest) (*ugcpb.DocumentShortAlias, error) {
	uid := callerUID(ctx)
	if uid == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	prefix, path, err := splitDoc(req.GetDocumentShortAlias().GetDocument())
	if err != nil {
		return nil, err
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.docs[path] == nil {
		return nil, notFound("Document", path)
	}
	owner := u.docOwnerLocked(path)
	if !mayWrite(uid, path) || (owner != "" && owner != uid) {
		return nil, status.Error(codes.PermissionDenied, "only the document owner may create an alias")
	}
	code := scenarioCodeForPath("alias:" + path)
	key := aliasPrefix + code
	parent := strings.TrimRight(req.GetParent(), "/")
	if parent == "" {
		parent = strings.TrimSuffix(prefix, ugcDocsPart)
	}
	aliasName := parent + "/documentShortAliases/" + code
	scope := req.GetDocumentShortAlias().GetScope()
	u.docs[key] = &ugcpb.Document{
		Name: key,
		Fields: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
			"name":  sv(aliasName),
			"doc":   sv(path),
			"scope": sv(scope),
			"owner": sv(uid),
		}},
	}
	u.save()
	return &ugcpb.DocumentShortAlias{Name: aliasName, Document: prefix + path, Scope: scope}, nil
}

func (u *ugcStore) resolveShortAlias(ctx context.Context, name string) (*ugcpb.DocumentShortAlias, bool) {
	code := strings.ToUpper(strings.TrimSpace(lastSeg(name)))
	if code == "" {
		return nil, false
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	d := u.docs[aliasPrefix+code]
	if d == nil {
		return nil, false
	}
	f := d.GetFields().GetFields()
	path := f["doc"].GetStringValue()
	if path == "" || u.docs[path] == nil {
		return nil, false
	}
	prefix := tenantFromCtx(ctx) + ugcDocsPart
	return &ugcpb.DocumentShortAlias{
		Name:     f["name"].GetStringValue(),
		Document: prefix + path,
		Scope:    f["scope"].GetStringValue(),
	}, true
}

func (u *ugcStore) GetDocumentShortAlias(ctx context.Context, req *ugcpb.GetDocumentShortAliasRequest) (*ugcpb.DocumentShortAlias, error) {
	if callerUID(ctx) == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	if a, ok := u.resolveShortAlias(ctx, req.GetName()); ok {
		return a, nil
	}
	return nil, notFound("DocumentShortAlias", req.GetName())
}

func (u *ugcStore) BulkGetDocumentShortAliases(ctx context.Context, req *ugcpb.BulkGetDocumentShortAliasesRequest) (*ugcpb.BulkGetDocumentShortAliasesResponse, error) {
	if callerUID(ctx) == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	if len(req.GetRequests()) > ugcMaxQueryResults {
		return nil, status.Errorf(codes.InvalidArgument, "at most %d aliases", ugcMaxQueryResults)
	}
	out := &ugcpb.BulkGetDocumentShortAliasesResponse{}
	for _, r := range req.GetRequests() {
		res := &ugcpb.BulkGetDocumentShortAliasesResult{Result: &ugcpb.BulkGetDocumentShortAliasesResult_Missing{Missing: r.GetName()}}
		if a, ok := u.resolveShortAlias(ctx, r.GetName()); ok {
			res.Result = &ugcpb.BulkGetDocumentShortAliasesResult_Found{Found: a}
		}
		out.Results = append(out.Results, res)
	}
	return out, nil
}

func (u *ugcStore) CommitDocuments(ctx context.Context, req *ugcpb.CommitDocumentsRequest) (*ugcpb.CommitDocumentsResponse, error) {
	uid := callerUID(ctx)
	if uid == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	if len(req.GetWriteOperations()) > ugcMaxOps {
		logCommitReject(0, len(req.GetWriteOperations()), "batch", "", "too-many-ops")
		return nil, status.Error(codes.InvalidArgument, "too many write operations")
	}
	resp, orderDeleted, err := u.commitDocumentsLocked(ctx, uid, req)
	if err != nil {
		return nil, err
	}
	if orderDeleted {
		promoteGesoTownQueue(uid, u)
	}
	return resp, nil
}

func (u *ugcStore) commitDocumentsLocked(ctx context.Context, uid string, req *ugcpb.CommitDocumentsRequest) (*ugcpb.CommitDocumentsResponse, bool, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	// Apply to a copy first: a commit is all or nothing.
	work := map[string]*ugcpb.Document{}
	get := func(p string) *ugcpb.Document {
		if d, ok := work[p]; ok {
			return d
		}
		return u.docs[p]
	}
	// Picture/plaza posts have a UUID instead of users/<uid>. Keep their creator in
	// a private record in the same transaction. Never claim legacy data.
	authorize := func(prefix, path string) bool {
		if !picturePost(path) {
			if isPlazaCollectionPath(path) {
				return false
			}
			return mayWrite(uid, path)
		}
		if resolveTenant(strings.TrimSuffix(prefix, ugcDocsPart)) != Tenant {
			return false
		}
		key := pictureOwnerPrefix + path
		if d := get(key); d != nil {
			return pictureOwner(d) == uid
		}
		if get(path) != nil || get(attachmentPrefix+path) != nil {
			return false
		}
		work[key] = &ugcpb.Document{Name: key, Fields: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
			"owner": {ValueType: &commonpb.Value_StringValue{StringValue: uid}},
		}}}
		return true
	}
	now := timestamppb.New(time.Now().UTC())
	resp := &ugcpb.CommitDocumentsResponse{CommitTime: now}
	var kinds []string
	consumed := map[string]bool{}
	ops := req.GetWriteOperations()
	totalOps := len(ops)
	for i, op := range ops {
		res := &ugcpb.WriteResult{UpdateTime: now}
		switch o := op.GetOperationType().(type) {
		case *ugcpb.WriteOperation_UpdateDocument:
			prefix, path, err := splitDoc(o.UpdateDocument.GetDocument().GetName())
			if err != nil {
				logCommitReject(i, totalOps, "update", "", "bad-path")
				return nil, false, err
			}
			if strings.HasPrefix(path, lockerCollection) && !isLockerPost(path) {
				logCommitReject(i, totalOps, "update", path, "bad-locker-path")
				return nil, false, status.Error(codes.InvalidArgument, "invalid locker document path")
			}
			if !authorize(prefix, path) {
				logCommitReject(i, totalOps, "update", path, "not-owner")
				return nil, false, status.Error(codes.PermissionDenied, "not your document")
			}
			cur := get(path)
			if reason, err := precondition(o.UpdateDocument.GetCurrentDocument(), cur); err != nil {
				logCommitReject(i, totalOps, "update", path, reason)
				return nil, false, err
			}
			nd := &ugcpb.Document{Name: path, CreateTime: now, Fields: &commonpb.MapValue{Fields: map[string]*commonpb.Value{}}}
			if cur != nil {
				nd = proto.Clone(cur).(*ugcpb.Document)
			}
			src := o.UpdateDocument.GetDocument().GetFields().GetFields()
			replaceAll := false
			var maskPaths []string
			for _, raw := range o.UpdateDocument.GetUpdateMask().GetPaths() {
				p := strings.TrimSpace(raw)
				if p == "" || p == "*" || p == "fields" || p == "fields.*" {
					replaceAll = true
					break
				}
				if strings.HasPrefix(p, "fields.") {
					p = strings.TrimPrefix(p, "fields.")
					if p == "" || p == "*" {
						replaceAll = true
						break
					}
				}
				if p == "name" || p == "create_time" || p == "update_time" {
					continue
				}
				maskPaths = append(maskPaths, p)
			}
			if !replaceAll && len(maskPaths) > 0 {
				for _, p := range maskPaths {
					setPath(nd.Fields, p, lookupPath(src, p))
				}
			} else {
				nd.Fields = &commonpb.MapValue{Fields: map[string]*commonpb.Value{}}
				for k, v := range src {
					nd.Fields.Fields[k] = v
				}
			}
			if isLockerPost(path) {
				stampLockerFields(nd, uid, now)
			}
			nd.UpdateTime = now
			if proto.Size(nd) > maxDocSizeForPath(path) {
				logCommitReject(i, totalOps, "update", path, "too-large")
				return nil, false, status.Error(codes.InvalidArgument, "document too large")
			}
			work[path] = nd
			kinds = append(kinds, "update "+docKind(path))
		case *ugcpb.WriteOperation_DeleteDocument:
			prefix, path, err := splitDoc(o.DeleteDocument.GetName())
			if err != nil {
				logCommitReject(i, totalOps, "delete", "", "bad-path")
				return nil, false, err
			}
			if strings.HasPrefix(path, lockerCollection) && !isLockerPost(path) {
				logCommitReject(i, totalOps, "delete", path, "bad-locker-path")
				return nil, false, status.Error(codes.InvalidArgument, "invalid locker document path")
			}
			if !authorize(prefix, path) {
				logCommitReject(i, totalOps, "delete", path, "not-owner")
				return nil, false, status.Error(codes.PermissionDenied, "not your document")
			}
			if reason, err := precondition(o.DeleteDocument.GetCurrentDocument(), get(path)); err != nil {
				logCommitReject(i, totalOps, "delete", path, reason)
				return nil, false, err
			}
			work[path] = nil
			work[attachmentPrefix+path] = nil
			if picturePost(path) {
				work[pictureOwnerPrefix+path] = nil
			}
			kinds = append(kinds, "delete "+docKind(path))
		case *ugcpb.WriteOperation_TransformDocument:
			prefix, path, err := splitDoc(o.TransformDocument.GetName())
			if err != nil {
				logCommitReject(i, totalOps, "transform", "", "bad-path")
				return nil, false, err
			}
			if strings.HasPrefix(path, lockerCollection) && !isLockerPost(path) {
				logCommitReject(i, totalOps, "transform", path, "bad-locker-path")
				return nil, false, status.Error(codes.InvalidArgument, "invalid locker document path")
			}
			if !authorize(prefix, path) {
				logCommitReject(i, totalOps, "transform", path, "not-owner")
				return nil, false, status.Error(codes.PermissionDenied, "not your document")
			}
			cur := get(path)
			nd := &ugcpb.Document{Name: path, CreateTime: now, Fields: &commonpb.MapValue{Fields: map[string]*commonpb.Value{}}}
			if cur != nil {
				nd = proto.Clone(cur).(*ugcpb.Document)
			}
			for _, t := range o.TransformDocument.GetFieldTransforms() {
				res.TransformResults = append(res.TransformResults, transform(nd.Fields, t, now))
			}
			if isLockerPost(path) {
				stampLockerFields(nd, uid, now)
			}
			nd.UpdateTime = now
			if proto.Size(nd) > maxDocSizeForPath(path) {
				logCommitReject(i, totalOps, "transform", path, "too-large")
				return nil, false, status.Error(codes.InvalidArgument, "document too large")
			}
			work[path] = nd
			kinds = append(kinds, "transform "+docKind(path))
		case *ugcpb.WriteOperation_ImportAttachment:
			path, err := attachmentPath(uid, o.ImportAttachment.GetParent(), authorize)
			if err != nil {
				logCommitReject(i, totalOps, "import-attachment", o.ImportAttachment.GetParent(), "bad-parent")
				return nil, false, err
			}
			uri := o.ImportAttachment.GetUri()
			p := u.uploads[uri]
			if p == nil || p.owner != uid || !time.Now().Before(p.expires) || consumed[uri] {
				logCommitReject(i, totalOps, "import-attachment", path, "invalid-upload")
				return nil, false, status.Error(codes.PermissionDenied, "invalid upload")
			}
			if p.body == nil {
				logCommitReject(i, totalOps, "import-attachment", path, "upload-incomplete")
				return nil, false, status.Error(codes.FailedPrecondition, "upload incomplete")
			}
			work[path] = attachmentDoc(path, p.body)
			consumed[uri] = true
			kinds = append(kinds, "import attachment")
		case *ugcpb.WriteOperation_SetAttachment:
			r := o.SetAttachment
			path, err := attachmentPath(uid, r.GetParent(), authorize)
			if err != nil {
				logCommitReject(i, totalOps, "set-attachment", r.GetParent(), "bad-parent")
				return nil, false, err
			}
			if r.GetPrecondition() != nil && r.GetExists() != (get(path) != nil) {
				logCommitReject(i, totalOps, "set-attachment", path, "attachment-precondition")
				return nil, false, status.Error(codes.FailedPrecondition, "attachment existence")
			}
			if len(r.GetBody()) == 0 || len(r.GetBody()) > ugcMaxDoc {
				logCommitReject(i, totalOps, "set-attachment", path, "attachment-size")
				return nil, false, status.Error(codes.InvalidArgument, "attachment size")
			}
			work[path] = attachmentDoc(path, r.GetBody())
			kinds = append(kinds, "set attachment")
		case *ugcpb.WriteOperation_UnsetAttachment:
			path, err := attachmentPath(uid, o.UnsetAttachment.GetParent(), func(prefix, p string) bool {
				return resolveTenant(strings.TrimSuffix(prefix, ugcDocsPart)) == Tenant && pictureOwner(get(pictureOwnerPrefix+p)) == uid
			})
			if err != nil {
				reason := "bad-parent"
				if status.Code(err) == codes.PermissionDenied {
					reason = "not-owner"
				}
				logCommitReject(i, totalOps, "unset-attachment", o.UnsetAttachment.GetParent(), reason)
				return nil, false, err
			}
			// Clearing an absent attachment is idempotent (Splatoon 3 sends UnsetAttachment
			// with force=false when registering Freshest Fits under users/<uid>/myCoordinates/*
			// and saving Side Order stats/results on slots that have no attachment).
			work[path] = nil
			kinds = append(kinds, "unset attachment")
		default:
			logCommitReject(i, totalOps, "unknown", "", "unimplemented")
			return nil, false, status.Error(codes.Unimplemented, "unknown write")
		}
		resp.WriteResults = append(resp.WriteResults, res)
	}
	// Publish and consume upload capabilities only after a durable commit.
	next := make(map[string]*ugcpb.Document, len(u.docs))
	for path, d := range u.docs {
		next[path] = d
	}
	for path, d := range work {
		if d == nil {
			delete(next, path)
		} else {
			next[path] = d
		}
	}
	if len(next) > ugcMaxDocs {
		return nil, false, status.Error(codes.ResourceExhausted, "store full")
	}
	touchedLocker := false
	for path, d := range work {
		if d != nil && isLockerPost(path) {
			touchedLocker = true
			break
		}
	}
	if touchedLocker {
		myLockers := 0
		for path := range next {
			if !isLockerPost(path) {
				continue
			}
			if pictureOwner(next[pictureOwnerPrefix+path]) == uid || next[path].GetFields().GetFields()["UID"].GetStringValue() == uid {
				myLockers++
			}
		}
		if myLockers > ugcMaxLockersPerUser {
			logCommitReject(0, totalOps, "quota", lockerCollection+"<post>", "locker-quota")
			return nil, false, status.Error(codes.ResourceExhausted, "locker document quota exceeded")
		}
	}
	var total, mine int
	for path, d := range next {
		if !strings.HasPrefix(path, attachmentPrefix) {
			continue
		}
		size := len(d.GetFields().GetFields()["body"].GetBytesValue())
		total += size
		if pathHasUser(path, map[string]bool{uid: true}) || pictureOwner(next[pictureOwnerPrefix+strings.TrimPrefix(path, attachmentPrefix)]) == uid {
			mine += size
		}
	}
	if total > 64<<20 || mine > 2<<20 {
		return nil, false, status.Error(codes.ResourceExhausted, "attachment quota")
	}
	old := u.docs
	u.docs = next
	if err := u.persist(); err != nil {
		u.docs = old
		log.Printf("[Ugc] save: %s", redact.Err(err))
		return nil, false, status.Error(codes.Unavailable, "document storage unavailable")
	}
	for uri := range consumed {
		delete(u.uploads, uri)
	}
	orderPath := gesoTownOrderPath(uid)
	orderDeleted := false
	if prev := old[orderPath]; prev != nil && next[orderPath] == nil {
		orderDeleted = true
		ver := "picked"
		if ut := prev.GetUpdateTime(); ut != nil && ut.IsValid() {
			ver = ut.AsTime().UTC().Format(time.RFC3339Nano)
		} else if ct := prev.GetCreateTime(); ct != nil && ct.IsValid() {
			ver = ct.AsTime().UTC().Format(time.RFC3339Nano)
		}
		if baas := resolveBaasFromCtx(ctx); baas != "" {
			emitS3Reward(s3Rewards, "s3:gesotown:"+baas+":"+ver, "splatoon3_gesotown_pickups", baas)
		}
	}
	log.Printf("[Ugc] CommitDocuments %s", strings.Join(kinds, ", "))
	return resp, orderDeleted, nil
}

func logCommitReject(idx, total int, opKind, rawPath, reason string) {
	p := strings.TrimPrefix(rawPath, attachmentPrefix)
	if i := strings.Index(p, ugcDocsPart); i >= 0 {
		p = p[i+len(ugcDocsPart):]
	}
	log.Printf("[Ugc] CommitDocuments reject op=%d/%d kind=%s path=%s reason=%s", idx+1, total, opKind, docKind(p), reason)
	log.Printf("[ANOMALY] code=splat3_ugc_commit_rejected sev=warn audience=dev")
}

func precondition(p *ugcpb.Precondition, cur *ugcpb.Document) (string, error) {
	switch c := p.GetConditionType().(type) {
	case *ugcpb.Precondition_Exists:
		if c.Exists != (cur != nil) {
			if c.Exists {
				return "exists=true", notFound("Document", "precondition")
			}
			return "exists=false", status.Error(codes.AlreadyExists, "document already exists")
		}
	case *ugcpb.Precondition_UpdateTime:
		if cur == nil || !cur.GetUpdateTime().AsTime().Equal(c.UpdateTime.AsTime()) {
			return "update_time", status.Error(codes.FailedPrecondition, "document changed")
		}
	}
	return "", nil
}

func lookupPath(m map[string]*commonpb.Value, p string) *commonpb.Value {
	parts := strings.Split(p, ".")
	for i, k := range parts {
		v, ok := m[k]
		if !ok {
			return nil
		}
		if i == len(parts)-1 {
			return v
		}
		m = v.GetMapValue().GetFields()
	}
	return nil
}

// setPath sets (or, for nil, removes) a dotted field path, creating maps on the way.
func setPath(m *commonpb.MapValue, p string, v *commonpb.Value) {
	parts := strings.Split(p, ".")
	for _, k := range parts[:len(parts)-1] {
		if m.Fields == nil {
			m.Fields = map[string]*commonpb.Value{}
		}
		next := m.Fields[k].GetMapValue()
		if next == nil {
			if v == nil {
				return
			}
			next = &commonpb.MapValue{Fields: map[string]*commonpb.Value{}}
			m.Fields[k] = &commonpb.Value{ValueType: &commonpb.Value_MapValue{MapValue: next}}
		}
		m = next
	}
	last := parts[len(parts)-1]
	if v == nil {
		delete(m.Fields, last)
		return
	}
	if m.Fields == nil {
		m.Fields = map[string]*commonpb.Value{}
	}
	m.Fields[last] = v
}

func num(v *commonpb.Value) (float64, bool, bool) { // value, isInt, ok
	switch x := v.GetValueType().(type) {
	case *commonpb.Value_IntegerValue:
		return float64(x.IntegerValue), true, true
	case *commonpb.Value_DoubleValue:
		return x.DoubleValue, false, true
	case *commonpb.Value_FloatValue:
		return float64(x.FloatValue), false, true
	}
	return 0, false, false
}

// transform applies one field transform and returns the field's new value.
func transform(m *commonpb.MapValue, t *ugcpb.FieldTransform, now *timestamppb.Timestamp) *commonpb.Value {
	cur := lookupPath(m.GetFields(), t.GetFieldPath())
	var out *commonpb.Value
	switch x := t.GetTransformType().(type) {
	case *ugcpb.FieldTransform_SetServerValue:
		out = &commonpb.Value{ValueType: &commonpb.Value_TimestampValue{TimestampValue: now}}
	case *ugcpb.FieldTransform_Increment, *ugcpb.FieldTransform_BufferedIncrement:
		by := t.GetIncrement()
		if by == nil {
			by = t.GetBufferedIncrement()
		}
		a, ai, _ := num(cur)
		b, bi, _ := num(by)
		if ai && bi || cur == nil && bi {
			out = iv(int64(a) + int64(b))
		} else {
			out = &commonpb.Value{ValueType: &commonpb.Value_DoubleValue{DoubleValue: a + b}}
		}
	case *ugcpb.FieldTransform_Maximum:
		out = x.Maximum
		if a, _, ok := num(cur); ok {
			if b, _, _ := num(x.Maximum); a >= b {
				out = cur
			}
		}
	case *ugcpb.FieldTransform_Minimum:
		out = x.Minimum
		if a, _, ok := num(cur); ok {
			if b, _, _ := num(x.Minimum); a <= b {
				out = cur
			}
		}
	}
	if out != nil {
		setPath(m, t.GetFieldPath(), out)
	}
	return out
}
