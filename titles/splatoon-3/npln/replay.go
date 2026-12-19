package npln

// replay — nn.npln.toyohr.v1.Replay: Battle Replay sharing codes (RegisterDocument,
// ResolveReplayCode) and replay download reservations (FulfillReservations).
//
// Replay codes follow Splatoon 3's 16-character format starting with 'R', using an
// unambiguous uppercase alphanumeric alphabet. Stored persistently in Postgres npln.blobs
// (kind "replays", key "all") or replays.json next to NPLN_ROTATION.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/openpak/npln/internal/blob"
	toyohrpb "github.com/openpak/npln/proto/toyohr/v1"
	ugcpb "github.com/openpak/npln/proto/ugcstore/v1"
)

const replayAlphabet = "0123456789ABCDEFGHJKLMNPQRSTUVWXYZ"

type replayRec struct {
	Path      string    `json:"path"`
	Owner     string    `json:"owner"`
	CreatedAt time.Time `json:"created_at"`
}

type replayReservation struct {
	Path       string    `json:"path"`
	ReservedAt time.Time `json:"reserved_at"`
}

type replayStoreData struct {
	Codes        map[string]replayRec           `json:"codes"`
	Reservations map[string][]replayReservation `json:"reservations,omitempty"`
}

type replayServer struct {
	toyohrpb.UnimplementedReplayServer
	ugc    *ugcStore
	mu     sync.Mutex
	file   string
	data   replayStoreData
	loaded bool
}

func newReplayServer(ugc *ugcStore) *replayServer {
	rot := envOr("NPLN_ROTATION", "rotation.json")
	return &replayServer{
		ugc:  ugc,
		file: filepath.Join(filepath.Dir(rot), "replays.json"),
		data: replayStoreData{
			Codes:        map[string]replayRec{},
			Reservations: map[string][]replayReservation{},
		},
	}
}

func (r *replayServer) initLocked() {
	if r.loaded {
		return
	}
	r.loaded = true
	var b []byte
	var err error
	if db := blob.Default(); db != nil {
		var ok bool
		b, ok, err = db.Get("replays", "all")
		if err == nil && !ok {
			if b, err = os.ReadFile(r.file); err == nil {
				_, err = db.Import("replays", "all", b)
			}
		}
	} else {
		b, err = os.ReadFile(r.file)
	}
	if err == nil {
		_ = json.Unmarshal(b, &r.data)
	}
	if r.data.Codes == nil {
		r.data.Codes = map[string]replayRec{}
	}
	if r.data.Reservations == nil {
		r.data.Reservations = map[string][]replayReservation{}
	}
}

func (r *replayServer) saveLocked() error {
	b, err := json.MarshalIndent(r.data, "", " ")
	if err != nil {
		return err
	}
	if db := blob.Default(); db != nil {
		return db.Put("replays", "all", b)
	}
	return writeAtomicFile(r.file, b, ".replays-*.tmp", nil)
}

func replayCodeForPath(path string) string {
	sum := sha256.Sum256([]byte("splatoon3-replay:" + path))
	var out [16]byte
	out[0] = 'R'
	for i := 1; i < len(out); i++ {
		out[i] = replayAlphabet[int(sum[i])%len(replayAlphabet)]
	}
	return string(out[:])
}

func normalizeReplayCode(raw string) string {
	s := strings.ToUpper(strings.TrimSpace(lastSeg(raw)))
	return strings.ReplaceAll(s, "-", "")
}

func (r *replayServer) RegisterDocument(ctx context.Context, req *toyohrpb.ReplayRegisterDocumentRequest) (*toyohrpb.ReplayRegisterDocumentResponse, error) {
	uid := callerUID(ctx)
	if uid == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	_, path, err := splitDoc(req.GetName())
	if err != nil {
		return nil, err
	}
	if !mayWrite(uid, path) {
		return nil, status.Error(codes.PermissionDenied, "not your replay document")
	}
	r.ugc.mu.Lock()
	doc := r.ugc.docs[path]
	r.ugc.mu.Unlock()
	if doc == nil {
		_ = grpc.SendHeader(ctx, metadata.Pairs("content-length", "0"))
		return nil, notFound("Document", req.GetName())
	}

	code := replayCodeForPath(path)
	now := time.Now().UTC()
	isNew := false
	r.mu.Lock()
	r.initLocked()
	rec, exists := r.data.Codes[code]
	if !exists || rec.Path != path {
		isNew = true
		rec = replayRec{Path: path, Owner: uid, CreatedAt: now}
		r.data.Codes[code] = rec
		if err := r.saveLocked(); err != nil {
			r.mu.Unlock()
			return nil, status.Error(codes.Internal, "replay code not persisted")
		}
	}
	r.mu.Unlock()
	if isNew {
		if baas := resolveBaasFromCtx(ctx); baas != "" {
			emitS3Reward(s3Rewards, "s3:replay:"+baas+":"+code, "splatoon3_replays_shared", baas)
		}
	}

	tenant := tenantFromCtx(ctx)
	log.Printf("[Replay] RegisterDocument %s -> %s", docKind(path), code)
	return &toyohrpb.ReplayRegisterDocumentResponse{
		Code: &toyohrpb.ReplayCode{
			Name:      tenant + "/replayCodes/" + code,
			Document:  tenant + ugcDocsPart + path,
			Timestamp: timestamppb.New(rec.CreatedAt),
		},
	}, nil
}

func (r *replayServer) ResolveReplayCode(ctx context.Context, req *toyohrpb.ResolveReplayCodeRequest) (*toyohrpb.ResolveReplayCodeResponse, error) {
	if callerUID(ctx) == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	code := normalizeReplayCode(req.GetName())
	if code == "" {
		return nil, status.Error(codes.InvalidArgument, "missing replay code")
	}
	r.mu.Lock()
	r.initLocked()
	rec, ok := r.data.Codes[code]
	r.mu.Unlock()
	if !ok || rec.Path == "" {
		_ = grpc.SendHeader(ctx, metadata.Pairs("content-length", "0"))
		return nil, notFound("ReplayCode", req.GetName())
	}
	r.ugc.mu.Lock()
	doc := r.ugc.docs[rec.Path]
	r.ugc.mu.Unlock()
	if doc == nil {
		_ = grpc.SendHeader(ctx, metadata.Pairs("content-length", "0"))
		return nil, notFound("Document", rec.Path)
	}
	out := named(doc, tenantFromCtx(ctx)+ugcDocsPart, rec.Path)
	log.Printf("[Replay] ResolveReplayCode %s -> found", code)
	return &toyohrpb.ResolveReplayCodeResponse{Document: out}, nil
}

func (r *replayServer) FulfillReservations(ctx context.Context, req *toyohrpb.FulfillReservationsRequest) (*toyohrpb.FulfillReservationsResponse, error) {
	uid := callerUID(ctx)
	if uid == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	var since time.Time
	if ts := req.GetLastFulfillTime(); ts != nil && ts.IsValid() {
		since = ts.AsTime()
	}

	r.mu.Lock()
	r.initLocked()
	pending := r.data.Reservations[uid]
	var paths []string
	if len(pending) > 0 {
		for _, item := range pending {
			if since.IsZero() || item.ReservedAt.After(since) {
				paths = append(paths, item.Path)
			}
		}
		delete(r.data.Reservations, uid)
		_ = r.saveLocked()
	}
	r.mu.Unlock()

	var docs []*ugcpb.Document
	if len(paths) > 0 {
		prefix := tenantFromCtx(ctx) + ugcDocsPart
		r.ugc.mu.Lock()
		for _, p := range paths {
			if d := r.ugc.docs[p]; d != nil {
				docs = append(docs, named(d, prefix, p))
			}
		}
		r.ugc.mu.Unlock()
	}
	return &toyohrpb.FulfillReservationsResponse{
		Document:  docs,
		Timestamp: timestamppb.New(time.Now().UTC()),
	}, nil
}

func (r *replayServer) eraseUsers(set map[string]bool) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.initLocked()
	removed := 0
	for code, rec := range r.data.Codes {
		if set[rec.Owner] || pathHasUser(rec.Path, set) {
			delete(r.data.Codes, code)
			removed++
		}
	}
	for uid := range set {
		if len(r.data.Reservations[uid]) > 0 {
			delete(r.data.Reservations, uid)
			removed++
		}
	}
	if removed == 0 {
		return 0, nil
	}
	if err := r.saveLocked(); err != nil {
		return 0, err
	}
	return removed, nil
}
