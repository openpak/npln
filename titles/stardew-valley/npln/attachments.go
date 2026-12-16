package npln

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"net/http"
	"time"

	ugcpb "github.com/openpak/npln/proto/ugcstore/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const maxAttachment = 256 << 10

type pendingAttachment struct {
	owner   string
	expires time.Time
	body    []byte
}

func (u *ugcStore) IssueUploadUri(ctx context.Context, r *ugcpb.IssueUploadUriRequest) (*ugcpb.IssueUploadUriResponse, error) {
	user, err := callerUser(ctx)
	if err != nil {
		return nil, err
	}
	if u.relay == "" || r.GetResumable() {
		return nil, status.Error(codes.Unimplemented, "upload mode not enabled")
	}
	if r.GetTenant() != "tenants/current" && r.GetTenant() != Tenant {
		return nil, status.Error(codes.InvalidArgument, "invalid tenant")
	}
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return nil, status.Error(codes.Internal, "upload grant")
	}
	uri := u.relay + hex.EncodeToString(key[:])
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.pending == nil {
		u.pending = map[string]*pendingAttachment{}
	}
	owner := lastSeg(user)
	n := 0
	for _, p := range u.pending {
		if p.owner == owner {
			n++
		}
	}
	if n >= 8 || len(u.pending) >= 128 {
		return nil, status.Error(codes.ResourceExhausted, "pending uploads")
	}
	const lifetime = 5 * time.Minute
	u.pending[uri] = &pendingAttachment{owner: owner, expires: time.Now().Add(lifetime)}
	time.AfterFunc(lifetime, func() { u.mu.Lock(); delete(u.pending, uri); u.mu.Unlock() })
	return &ugcpb.IssueUploadUriResponse{Uri: uri}, nil
}

// A title process has one tenant. Match the fixed relay prefix as well as
// the random grant. No URI from a write operation is fetched over the network.
func MountUploads(mux *http.ServeMux, slug string) {
	path := "/_openpak/" + slug + "/"
	handler := func(w http.ResponseWriter, r *http.Request) {
		instances.Lock()
		var store *ugcStore
		for _, u := range instances.ugcs {
			if u.relay == "https://web-lp1.share.srv.nintendo.net"+path {
				store = u
			}
		}
		instances.Unlock()
		if store == nil {
			w.WriteHeader(503)
			return
		}
		store.receiveAttachment(w, r)
	}
	for _, method := range []string{"PUT", "POST"} {
		mux.HandleFunc(method+" "+path+"{token}", handler)
	}
}

func (u *ugcStore) receiveAttachment(w http.ResponseWriter, r *http.Request) {
	uri := u.relay + r.PathValue("token")
	u.mu.Lock()
	p := u.pending[uri]
	valid := p != nil && p.body == nil && time.Now().Before(p.expires)
	u.mu.Unlock()
	if !valid {
		w.WriteHeader(404)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxAttachment))
	if err != nil || len(body) == 0 {
		w.WriteHeader(400)
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.pending[uri] != p || p.body != nil || !time.Now().Before(p.expires) {
		w.WriteHeader(409)
		return
	}
	p.body = body
	w.WriteHeader(200)
}
