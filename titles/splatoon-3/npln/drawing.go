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
	"strings"
	"time"

	commonpb "github.com/openpak/npln/proto/common"
	ugcpb "github.com/openpak/npln/proto/ugcstore/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The applet has already posted to OpenVerse. This is the game's separate
// attachment. Never fetch a client-supplied import URI from the network.
const uploadBase = "https://web-lp1.share.srv.nintendo.net/_openpak/s3/"
const pictureOwnerPrefix = "\x00picture-owner/"
const pictureCollection = "services/toyohr/interfaces/canola/picturePosts/"

var pictureID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func picturePost(path string) bool {
	return strings.HasPrefix(path, pictureCollection) && pictureID.MatchString(strings.TrimPrefix(path, pictureCollection))
}

func pictureOwner(d *ugcpb.Document) string {
	return d.GetFields().GetFields()["owner"].GetStringValue()
}

const attachmentPrefix = "\x00attachment/"

type pendingUpload struct {
	owner   string
	expires time.Time
	body    []byte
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
