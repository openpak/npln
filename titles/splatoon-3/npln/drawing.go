package npln

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	commonpb "github.com/openpak/npln/proto/common"
	ugcpb "github.com/openpak/npln/proto/ugcstore/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// The applet has already posted to OpenVerse. This is the game's separate
// attachment upload and download relay. Never fetch a client-supplied import URI from the network.
const (
	uploadBase         = "https://web-lp1.share.srv.nintendo.net/_openpak/s3/"
	downloadBase       = "https://web-lp1.share.srv.nintendo.net/_openpak/s3/dl/"
	pictureOwnerPrefix = "\x00picture-owner/"
	pictureCollection  = "services/toyohr/interfaces/canola/picturePosts/"
	attachmentPrefix   = "\x00attachment/"
	aliasPrefix        = "\x00alias/"
)

var pictureID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// sharedCreatorPost reports whether path is one of Splatoon 3's UUID-keyed plaza collections
// (Canola picturePosts/deckPosts, Locker lockerPosts/photoPosts) bound to their first writer.
func picturePost(path string) bool {
	for _, col := range []string{pictureCollection, deckCollection, lockerCollection, lockerPhotoCollection} {
		if strings.HasPrefix(path, col) {
			id := strings.TrimPrefix(path, col)
			return pictureID.MatchString(id)
		}
	}
	return false
}

func pictureOwner(d *ugcpb.Document) string {
	return d.GetFields().GetFields()["owner"].GetStringValue()
}

type pendingUpload struct {
	owner   string
	expires time.Time
	body    []byte
}

type pendingDownload struct {
	path    string
	expires time.Time
}

func (u *ugcStore) IssueUploadUri(ctx context.Context, r *ugcpb.IssueUploadUriRequest) (*ugcpb.IssueUploadUriResponse, error) {
	uid := callerUID(ctx)
	if uid == "" {
		return nil, status.Error(codes.Unauthenticated, "missing user")
	}
	if resolveTenant(r.GetTenant()) != Tenant {
		return nil, status.Error(codes.InvalidArgument, "wrong tenant")
	}
	if r.GetResumable() {
		return nil, status.Error(codes.Unimplemented, "resumable upload")
	}
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return nil, status.Error(codes.Internal, "upload key")
	}
	uri := uploadBase + hex.EncodeToString(key[:])
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.uploads == nil {
		u.uploads = make(map[string]*pendingUpload)
	}
	now := time.Now()
	count := 0
	for k, p := range u.uploads {
		if !now.Before(p.expires) {
			delete(u.uploads, k)
		} else if p.owner == uid {
			count++
		}
	}
	if count >= 8 || len(u.uploads) >= 128 {
		return nil, status.Error(codes.ResourceExhausted, "pending uploads")
	}
	const lifetime = 5 * time.Minute
	u.uploads[uri] = &pendingUpload{owner: uid, expires: now.Add(lifetime)}
	// Discard abandoned uploads even when no further URL is requested.
	time.AfterFunc(lifetime, func() {
		u.mu.Lock()
		delete(u.uploads, uri)
		u.mu.Unlock()
	})
	return &ugcpb.IssueUploadUriResponse{Uri: uri}, nil
}

// IssueAttachmentUri mints a short-lived opaque download URL for an existing attachment so
// consoles can fetch plaza drawings, locker photos, and battle replay payloads via nx-share.
func (u *ugcStore) IssueAttachmentUri(ctx context.Context, r *ugcpb.IssueAttachmentUriRequest) (*ugcpb.IssueAttachmentUriResponse, error) {
	if callerUID(ctx) == "" {
		return nil, status.Error(codes.Unauthenticated, "missing user")
	}
	_, path, err := splitDoc(r.GetParent())
	if err != nil {
		return nil, err
	}
	u.mu.Lock()
	att := u.docs[attachmentPrefix+path]
	if att == nil {
		u.mu.Unlock()
		_ = grpc.SendHeader(ctx, metadata.Pairs("content-length", "0"))
		return nil, notFound("Attachment", path)
	}
	uri, err := u.mintDownloadLocked(path, r)
	u.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return &ugcpb.IssueAttachmentUriResponse{Uri: uri}, nil
}

func (u *ugcStore) BulkIssueAttachmentUri(stream grpc.BidiStreamingServer[ugcpb.IssueAttachmentUriRequest, ugcpb.IssueAttachmentUriResponse]) error {
	ctx := stream.Context()
	if callerUID(ctx) == "" {
		return status.Error(codes.Unauthenticated, "missing user")
	}
	for {
		req, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		_, path, perr := splitDoc(req.GetParent())
		if perr != nil {
			return perr
		}
		u.mu.Lock()
		att := u.docs[attachmentPrefix+path]
		var uri string
		if att != nil {
			uri, err = u.mintDownloadLocked(path, req)
		}
		u.mu.Unlock()
		if err != nil {
			return err
		}
		if err := stream.Send(&ugcpb.IssueAttachmentUriResponse{Uri: uri}); err != nil {
			return err
		}
	}
}

func (u *ugcStore) mintDownloadLocked(path string, r *ugcpb.IssueAttachmentUriRequest) (string, error) {
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return "", status.Error(codes.Internal, "download key")
	}
	token := hex.EncodeToString(key[:])
	now := time.Now()
	lifetime := 5 * time.Minute
	if ttl := r.GetTtl(); ttl != nil && ttl.IsValid() {
		if d := ttl.AsDuration(); d > 0 && d < lifetime {
			lifetime = d
		}
	} else if exp := r.GetExpireTime(); exp != nil && exp.IsValid() {
		if d := time.Until(exp.AsTime()); d > 0 && d < lifetime {
			lifetime = d
		}
	}
	if u.downloads == nil {
		u.downloads = make(map[string]*pendingDownload)
	}
	for k, p := range u.downloads {
		if !now.Before(p.expires) {
			delete(u.downloads, k)
		}
	}
	if len(u.downloads) >= 1024 {
		return "", status.Error(codes.ResourceExhausted, "pending downloads")
	}
	u.downloads[token] = &pendingDownload{path: path, expires: now.Add(lifetime)}
	time.AfterFunc(lifetime, func() {
		u.mu.Lock()
		delete(u.downloads, token)
		u.mu.Unlock()
	})
	return downloadBase + token, nil
}

// The title process registers one store before starting the health listener.
func ReceiveDrawing(w http.ResponseWriter, r *http.Request) {
	ugcStores.Lock()
	n := len(ugcStores.list)
	if n == 0 {
		ugcStores.Unlock()
		w.WriteHeader(503)
		return
	}
	u := ugcStores.list[n-1]
	ugcStores.Unlock()
	u.receiveDrawing(w, r)
}

// ServeDrawing serves a previously granted attachment download token via nx-share.
func ServeDrawing(w http.ResponseWriter, r *http.Request) {
	ugcStores.Lock()
	n := len(ugcStores.list)
	if n == 0 {
		ugcStores.Unlock()
		w.WriteHeader(503)
		return
	}
	u := ugcStores.list[n-1]
	ugcStores.Unlock()
	u.serveDrawing(w, r)
}

func (u *ugcStore) serveDrawing(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	u.mu.Lock()
	p := u.downloads[token]
	var body []byte
	if p != nil && time.Now().Before(p.expires) {
		if d := u.docs[attachmentPrefix+p.path]; d != nil {
			body = d.GetFields().GetFields()["body"].GetBytesValue()
		}
	}
	u.mu.Unlock()
	if len(body) == 0 {
		w.WriteHeader(404)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.Header().Set("ETag", fmt.Sprintf("\"%x\"", sha256.Sum256(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (u *ugcStore) receiveDrawing(w http.ResponseWriter, r *http.Request) {
	uri := uploadBase + r.PathValue("token")
	u.mu.Lock()
	p := u.uploads[uri]
	u.mu.Unlock()
	if p == nil || !time.Now().Before(p.expires) {
		w.WriteHeader(404)
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, ugcMaxDoc))
	if err != nil {
		w.WriteHeader(413)
		return
	}
	if len(data) == 0 {
		w.WriteHeader(400)
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.uploads[uri] != p || !time.Now().Before(p.expires) {
		w.WriteHeader(404)
		return
	}
	if p.body != nil && !bytes.Equal(p.body, data) {
		w.WriteHeader(409)
		return
	}
	p.body = data
	log.Printf("[Ugc] drawing %s accepted (%d bytes)", r.Method, len(data))
	w.Header().Set("ETag", fmt.Sprintf("\"%x\"", sha256.Sum256(data)))
	w.WriteHeader(http.StatusOK)
}

// Keep the bytes in the same atomic snapshot as the parent. The reserved
// prefix cannot be addressed via splitDoc. Erasure still sees users/<uid>.
func attachmentPath(uid, name string, authorizePicture func(string, string) bool) (string, error) {
	prefix, path, err := splitDoc(name)
	if err != nil {
		return "", err
	}
	if authorizePicture != nil && picturePost(path) {
		if authorizePicture(prefix, path) {
			return attachmentPrefix + path, nil
		}
	} else if resolveTenant(strings.TrimSuffix(prefix, ugcDocsPart)) == Tenant && mayWrite(uid, path) && pathHasUser(path, map[string]bool{uid: true}) {
		return attachmentPrefix + path, nil
	}

	return "", status.Error(codes.PermissionDenied, "not your attachment")
}

func attachmentDoc(path string, b []byte) *ugcpb.Document {
	return &ugcpb.Document{Name: path, Fields: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
		"body": {ValueType: &commonpb.Value_BytesValue{BytesValue: b}},
	}}}
}
