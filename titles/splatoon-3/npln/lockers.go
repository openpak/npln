package npln

// lockers — nn.npln.toyohr.v1.Locker and Canola, the persistent indexes of player documents the
// plaza shows (lockers, locker photos, plaza drawing posts, and Tableturf deck posts) plus
// IkasuDocument ("Fresh!" / "Yeah!" votes).
//
// Index entries live in Postgres npln.blobs (kind "plaza_index", key "all") or plazaindex.json
// next to NPLN_ROTATION, referencing live documents in ugcStore.

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/openpak/npln/internal/blob"
	commonpb "github.com/openpak/npln/proto/common"
	toyohrpb "github.com/openpak/npln/proto/toyohr/v1"
	ugcpb "github.com/openpak/npln/proto/ugcstore/v1"
)

const (
	plazaMaxSelect         = 32
	lockerNormal3Slots     = 32
	lockerDefaultMaxSelect = 31
	lockerMaxParamUIDs     = 100
	lockerKeepPerUser      = 16
	plazaMaxIndex          = 5000

	lockerCollection      = "services/toyohr/interfaces/locker/lockerPosts/"
	lockerPhotoCollection = "services/toyohr/interfaces/locker/photoPosts/"
	deckCollection        = "services/toyohr/interfaces/canola/deckPosts/"
)

type plazaEntry struct {
	Kind       string          `json:"kind"` // locker | locker_photo | picture | deck
	Path       string          `json:"path"`
	Owner      string          `json:"owner"`
	TweetID    string          `json:"tweet_id,omitempty"`
	IkasuCount int64           `json:"ikasu_count"`
	Voters     map[string]bool `json:"voters,omitempty"`
	UpdatedAt  time.Time       `json:"updated_at"`
}

type plazaIndex struct {
	ugc    *ugcStore
	mu     sync.Mutex
	file   string
	loaded bool
	items  map[string]*plazaEntry // relative UGC path -> entry
}

func newPlazaIndex(ugc *ugcStore) *plazaIndex {
	rot := envOr("NPLN_ROTATION", "rotation.json")
	return &plazaIndex{
		ugc:   ugc,
		file:  filepath.Join(filepath.Dir(rot), "plazaindex.json"),
		items: map[string]*plazaEntry{},
	}
}

func (p *plazaIndex) initLocked() {
	if p.loaded {
		return
	}
	p.loaded = true
	var b []byte
	var err error
	if db := blob.Default(); db != nil {
		var ok bool
		b, ok, err = db.Get("plaza_index", "all")
		if err == nil && !ok {
			if b, err = os.ReadFile(p.file); err == nil {
				_, err = db.Import("plaza_index", "all", b)
			}
		}
	} else {
		b, err = os.ReadFile(p.file)
	}
	if err == nil {
		_ = json.Unmarshal(b, &p.items)
	}
	if p.items == nil {
		p.items = map[string]*plazaEntry{}
	}
}

func (p *plazaIndex) saveLocked() error {
	b, err := json.MarshalIndent(p.items, "", " ")
	if err != nil {
		return err
	}
	if db := blob.Default(); db != nil {
		return db.Put("plaza_index", "all", b)
	}
	return writeAtomicFile(p.file, b, ".plazaindex-*.tmp", nil)
}

func plazaKindForPath(path string) string {
	switch {
	case strings.HasPrefix(path, lockerPhotoCollection):
		return "locker_photo"
	case strings.HasPrefix(path, lockerCollection):
		return "locker"
	case strings.HasPrefix(path, deckCollection):
		return "deck"
	case strings.HasPrefix(path, pictureCollection):
		return "picture"
	default:
		return ""
	}
}

func (p *plazaIndex) register(ctx context.Context, rawName, defaultKind, tweetID string) error {
	uid := callerUID(ctx)
	if uid == "" {
		return status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	_, path, err := splitDoc(rawName)
	if err != nil {
		return err
	}
	if strings.HasPrefix(path, lockerCollection) && !isLockerPost(path) {
		return status.Error(codes.InvalidArgument, "invalid locker document path")
	}

	now := time.Now().UTC()
	nowPB := timestamppb.New(now)

	p.ugc.mu.Lock()
	doc := p.ugc.docs[path]
	owner := p.ugc.docOwnerLocked(path)
	if doc == nil {
		p.ugc.mu.Unlock()
		_ = grpc.SendHeader(ctx, metadata.Pairs("content-length", "0"))
		return notFound("Document", rawName)
	}
	if !mayWrite(uid, path) || (owner != "" && owner != uid) {
		p.ugc.mu.Unlock()
		return status.Error(codes.PermissionDenied, "not your document")
	}
	if isLockerPost(path) {
		stampLockerFields(doc, uid, nowPB)
	}
	doc.UpdateTime = nowPB
	p.ugc.save()
	p.ugc.mu.Unlock()

	kind := plazaKindForPath(path)
	if kind == "" {
		kind = defaultKind
	}

	var prunedPaths []string
	p.mu.Lock()
	p.initLocked()
	e := p.items[path]
	if e == nil {
		e = &plazaEntry{Kind: kind, Path: path, Owner: uid}
		p.items[path] = e
	}
	e.Kind = kind
	e.Owner = uid
	if tweetID != "" {
		e.TweetID = tweetID
	}
	e.UpdatedAt = now
	if kind == "locker" {
		prunedPaths = p.pruneUserLockersLocked(uid, lockerKeepPerUser)
	}
	if len(p.items) > plazaMaxIndex {
		p.pruneLocked(plazaMaxIndex)
	}
	err = p.saveLocked()
	p.mu.Unlock()
	if err != nil {
		return status.Error(codes.Internal, "plaza index not saved")
	}
	if len(prunedPaths) > 0 {
		p.ugc.mu.Lock()
		changed := false
		for _, oldPath := range prunedPaths {
			if _, ok := p.ugc.docs[oldPath]; ok {
				delete(p.ugc.docs, oldPath)
				delete(p.ugc.docs, pictureOwnerPrefix+oldPath)
				delete(p.ugc.docs, attachmentPrefix+oldPath)
				changed = true
			}
		}
		if changed {
			p.ugc.save()
		}
		p.ugc.mu.Unlock()
	}
	if baas := resolveBaasFromCtx(ctx); baas != "" {
		emitS3Reward(s3Rewards, "s3:plaza:"+baas+":"+path, "splatoon3_plaza_posts", baas)
	}
	return nil
}

// pruneUserLockersLocked removes a player's oldest published lockers beyond keep, returning their paths.
func (p *plazaIndex) pruneUserLockersLocked(uid string, keep int) []string {
	var mine []*plazaEntry
	for _, e := range p.items {
		if e.Kind == "locker" && e.Owner == uid {
			mine = append(mine, e)
		}
	}
	if len(mine) <= keep {
		return nil
	}
	sort.Slice(mine, func(i, j int) bool {
		if !mine[i].UpdatedAt.Equal(mine[j].UpdatedAt) {
			return mine[i].UpdatedAt.Before(mine[j].UpdatedAt)
		}
		return mine[i].Path < mine[j].Path
	})
	excess := len(mine) - keep
	pruned := make([]string, 0, excess)
	for i := 0; i < excess; i++ {
		delete(p.items, mine[i].Path)
		pruned = append(pruned, mine[i].Path)
	}
	return pruned
}

func (p *plazaIndex) pruneLocked(max int) {
	if len(p.items) <= max {
		return
	}
	all := make([]*plazaEntry, 0, len(p.items))
	for _, e := range p.items {
		all = append(all, e)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].UpdatedAt.Before(all[j].UpdatedAt) })
	for i := 0; i < len(all)-max; i++ {
		delete(p.items, all[i].Path)
	}
}

func (p *plazaIndex) ikasu(ctx context.Context, rawName string) error {
	uid := callerUID(ctx)
	if uid == "" {
		return status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	_, path, err := splitDoc(rawName)
	if err != nil {
		return err
	}
	p.ugc.mu.Lock()
	doc := p.ugc.docs[path]
	owner := p.ugc.docOwnerLocked(path)
	p.ugc.mu.Unlock()
	if doc == nil {
		_ = grpc.SendHeader(ctx, metadata.Pairs("content-length", "0"))
		return notFound("Document", rawName)
	}

	p.mu.Lock()
	p.initLocked()
	e := p.items[path]
	if e == nil {
		kind := plazaKindForPath(path)
		if kind == "" {
			kind = "picture"
		}
		e = &plazaEntry{Kind: kind, Path: path, Owner: owner, UpdatedAt: time.Now().UTC()}
		p.items[path] = e
	}
	if e.Voters == nil {
		e.Voters = map[string]bool{}
	}
	if !e.Voters[uid] {
		e.Voters[uid] = true
		e.IkasuCount++
		if err := p.saveLocked(); err != nil {
			p.mu.Unlock()
			return status.Error(codes.Internal, "ikasu not saved")
		}
		count := e.IkasuCount
		p.mu.Unlock()
		// Mirror the live Fresh count onto the UGC document's IkasuNum field.
		p.ugc.mu.Lock()
		if cur := p.ugc.docs[path]; cur != nil {
			if cur.Fields == nil {
				cur.Fields = &commonpb.MapValue{Fields: map[string]*commonpb.Value{}}
			}
			if cur.Fields.Fields == nil {
				cur.Fields.Fields = map[string]*commonpb.Value{}
			}
			cur.Fields.Fields["IkasuNum"] = iv(count)
			p.ugc.save()
		}
		p.ugc.mu.Unlock()
		if baas := resolveBaasFromCtx(ctx); baas != "" {
			emitS3Reward(s3Rewards, "s3:ikasu:"+baas+":"+path, "splatoon3_ikasu_given", baas)
		}
		return nil
	}
	p.mu.Unlock()
	return nil
}

func selectTenant(ctx context.Context, reqTenant string) string {
	if t := strings.TrimSpace(reqTenant); t != "" && t != "tenants/current" && t != "current" {
		return resolveTenant(t)
	}
	return tenantFromCtx(ctx)
}

func extractParamUIDs(params *commonpb.MapValue, key string) []string {
	if params == nil {
		return nil
	}
	v := params.GetFields()[key]
	if v == nil {
		return nil
	}
	vals := v.GetArrayValue().GetValues()
	if len(vals) > lockerMaxParamUIDs {
		vals = vals[:lockerMaxParamUIDs]
	}
	out := make([]string, 0, len(vals))
	for _, elem := range vals {
		s := strings.TrimSpace(elem.GetStringValue())
		if s == "" {
			continue
		}
		if strings.Contains(s, "/") {
			s = lastSeg(s)
		}
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

type lockerCandidate struct {
	path      string
	owner     string
	doc       *ugcpb.Document
	updatedAt time.Time
	ikasu     int64
}

func lockerNewer(a, b *lockerCandidate) bool {
	if !a.updatedAt.Equal(b.updatedAt) {
		return a.updatedAt.After(b.updatedAt)
	}
	if a.ikasu != b.ikasu {
		return a.ikasu > b.ikasu
	}
	return a.path < b.path
}

// selectLockers implements nn.npln.toyohr.v1.Locker/SelectDocuments for lockerPosts:
//   - "Normal3": fixed 32-slot positional array (slot 0 = self, 1..4 = params["UIDs"],
//     5..15 = params["UIDsInOrder"], 16..23 & 24..31 = remaining newest), empty Document{}
//     for unfilled slots, deduplicated per owner UID (newest published locker wins).
//   - "UIDsInOrder": published lockers matching params["UIDs"] in requested order, omitting missing.
//   - default / other types: up to 31 newest published lockers from other players, deduplicated per UID.
func (p *plazaIndex) selectLockers(ctx context.Context, req *toyohrpb.SelectDocumentsRequest) (*toyohrpb.SelectDocumentsResponse, error) {
	uid := callerUID(ctx)
	if uid == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	blockedSet := map[string]bool{}
	if me, ok := callerAccount(ctx); ok {
		for _, b := range me.Blocks {
			if b != "" {
				blockedSet[userID(b)] = true
			}
		}
	}

	type indexSnap struct {
		path      string
		owner     string
		updatedAt time.Time
		ikasu     int64
	}
	p.mu.Lock()
	p.initLocked()
	snaps := make([]indexSnap, 0, len(p.items))
	for _, e := range p.items {
		if e.Kind != "locker" {
			continue
		}
		if e.Owner != uid && blockedSet[e.Owner] {
			continue
		}
		snaps = append(snaps, indexSnap{
			path:      e.Path,
			owner:     e.Owner,
			updatedAt: e.UpdatedAt,
			ikasu:     e.IkasuCount,
		})
	}
	p.mu.Unlock()

	prefix := selectTenant(ctx, req.GetTenant()) + ugcDocsPart
	latestByOwner := map[string]*lockerCandidate{}

	p.ugc.mu.Lock()
	for _, s := range snaps {
		d := p.ugc.docs[s.path]
		if d == nil {
			continue
		}
		owner := s.owner
		if owner == "" {
			owner = p.ugc.docOwnerLocked(s.path)
		}
		if owner == "" || (owner != uid && blockedSet[owner]) {
			continue
		}
		ts := s.updatedAt
		if ut := d.GetUpdateTime(); ut != nil && ut.IsValid() && ut.AsTime().After(ts) {
			ts = ut.AsTime()
		}
		cand := &lockerCandidate{
			path:      s.path,
			owner:     owner,
			doc:       named(d, prefix, s.path),
			updatedAt: ts,
			ikasu:     s.ikasu,
		}
		if prev := latestByOwner[owner]; prev == nil || lockerNewer(cand, prev) {
			latestByOwner[owner] = cand
		}
	}
	p.ugc.mu.Unlock()

	newestOthers := make([]*lockerCandidate, 0, len(latestByOwner))
	for owner, c := range latestByOwner {
		if owner == uid {
			continue
		}
		newestOthers = append(newestOthers, c)
	}
	sort.Slice(newestOthers, func(i, j int) bool {
		return lockerNewer(newestOthers[i], newestOthers[j])
	})

	switch req.GetType() {
	case "Normal3":
		slots := make([]*ugcpb.Document, lockerNormal3Slots)
		for i := range slots {
			slots[i] = &ugcpb.Document{}
		}
		used := map[string]bool{uid: true}
		if self := latestByOwner[uid]; self != nil {
			slots[0] = self.doc
		}
		fillRange := func(start, end int, uids []string) {
			pos := start
			for _, target := range uids {
				if pos > end {
					break
				}
				if used[target] {
					continue
				}
				if c := latestByOwner[target]; c != nil {
					slots[pos] = c.doc
					used[target] = true
					pos++
				}
			}
		}
		fillRange(1, 4, extractParamUIDs(req.GetParams(), "UIDs"))
		fillRange(5, 15, extractParamUIDs(req.GetParams(), "UIDsInOrder"))

		pos := 16
		for _, c := range newestOthers {
			if pos >= lockerNormal3Slots {
				break
			}
			if used[c.owner] {
				continue
			}
			slots[pos] = c.doc
			used[c.owner] = true
			pos++
		}
		return &toyohrpb.SelectDocumentsResponse{Documents: slots}, nil

	case "UIDsInOrder":
		reqUIDs := extractParamUIDs(req.GetParams(), "UIDs")
		out := &toyohrpb.SelectDocumentsResponse{}
		seen := map[string]bool{}
		for _, target := range reqUIDs {
			if seen[target] {
				continue
			}
			if c := latestByOwner[target]; c != nil {
				seen[target] = true
				out.Documents = append(out.Documents, c.doc)
			}
		}
		return out, nil

	default:
		limit := lockerDefaultMaxSelect
		if params := req.GetParams().GetFields(); params != nil {
			for _, k := range []string{"limit", "count", "max_count"} {
				if v := params[k].GetIntegerValue(); v > 0 && int(v) < limit {
					limit = int(v)
				}
			}
		}
		out := &toyohrpb.SelectDocumentsResponse{}
		for _, c := range newestOthers {
			if len(out.Documents) >= limit {
				break
			}
			out.Documents = append(out.Documents, c.doc)
		}
		return out, nil
	}
}

func (p *plazaIndex) selectDocs(ctx context.Context, req *toyohrpb.SelectDocumentsRequest, kinds map[string]bool) (*toyohrpb.SelectDocumentsResponse, error) {
	uid := callerUID(ctx)
	if uid == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	friendSet := map[string]bool{}
	blockedSet := map[string]bool{}
	if me, ok := callerAccount(ctx); ok {
		for _, f := range me.Friends {
			friendSet[f.UserID()] = true
		}
		for _, b := range me.Blocks {
			if b != "" {
				blockedSet[userID(b)] = true
			}
		}
	}
	limit := plazaMaxSelect
	if params := req.GetParams().GetFields(); params != nil {
		for _, k := range []string{"limit", "count", "max_count"} {
			if v := params[k].GetIntegerValue(); v > 0 && int(v) < limit {
				limit = int(v)
			}
		}
	}

	p.mu.Lock()
	p.initLocked()
	candidates := make([]*plazaEntry, 0, len(p.items))
	for _, e := range p.items {
		if !kinds[e.Kind] || blockedSet[e.Owner] {
			continue
		}
		if (e.Kind == "locker" || e.Kind == "locker_photo") && e.Owner == uid {
			continue
		}
		candidates = append(candidates, e)
	}
	p.mu.Unlock()

	// Sort: friends first, then most recently updated, then highest Fresh count.
	sort.Slice(candidates, func(i, j int) bool {
		fi, fj := friendSet[candidates[i].Owner], friendSet[candidates[j].Owner]
		if fi != fj {
			return fi
		}
		if !candidates[i].UpdatedAt.Equal(candidates[j].UpdatedAt) {
			return candidates[i].UpdatedAt.After(candidates[j].UpdatedAt)
		}
		return candidates[i].IkasuCount > candidates[j].IkasuCount
	})

	prefix := selectTenant(ctx, req.GetTenant()) + ugcDocsPart
	out := &toyohrpb.SelectDocumentsResponse{}
	p.ugc.mu.Lock()
	for _, e := range candidates {
		if len(out.Documents) >= limit {
			break
		}
		d := p.ugc.docs[e.Path]
		if d == nil {
			continue
		}
		out.Documents = append(out.Documents, named(d, prefix, e.Path))
	}
	p.ugc.mu.Unlock()
	return out, nil
}

func (p *plazaIndex) eraseUsers(set map[string]bool) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.initLocked()
	removed := 0
	for path, e := range p.items {
		if set[e.Owner] || pathHasUser(path, set) {
			delete(p.items, path)
			removed++
			continue
		}
		for u := range set {
			if e.Voters[u] {
				delete(e.Voters, u)
				if e.IkasuCount > 0 {
					e.IkasuCount--
				}
				removed++
			}
		}
	}
	if removed == 0 {
		return 0, nil
	}
	if err := p.saveLocked(); err != nil {
		return 0, err
	}
	return removed, nil
}

type locker struct {
	toyohrpb.UnimplementedLockerServer
	idx *plazaIndex
}

func (l *locker) SelectDocuments(ctx context.Context, req *toyohrpb.SelectDocumentsRequest) (*toyohrpb.SelectDocumentsResponse, error) {
	t := strings.ToLower(req.GetType())
	var resp *toyohrpb.SelectDocumentsResponse
	var err error
	if strings.Contains(t, "photo") {
		resp, err = l.idx.selectDocs(ctx, req, map[string]bool{"locker_photo": true})
	} else {
		resp, err = l.idx.selectLockers(ctx, req)
	}
	if err != nil {
		return nil, err
	}
	populated := 0
	for _, d := range resp.GetDocuments() {
		if d.GetName() != "" {
			populated++
		}
	}
	log.Printf("[Locker] SelectDocuments type=%q -> %d slots (%d populated)", req.GetType(), len(resp.Documents), populated)
	return resp, nil
}

func (l *locker) IkasuDocument(ctx context.Context, req *toyohrpb.IkasuDocumentRequest) (*toyohrpb.IkasuDocumentResponse, error) {
	if err := l.idx.ikasu(ctx, req.GetName()); err != nil {
		return nil, err
	}
	return &toyohrpb.IkasuDocumentResponse{}, nil
}

func (l *locker) RegisterDocument(ctx context.Context, req *toyohrpb.LockerRegisterDocumentRequest) (*toyohrpb.LockerRegisterDocumentResponse, error) {
	if err := l.idx.register(ctx, req.GetName(), "locker", ""); err != nil {
		return nil, err
	}
	log.Printf("[Locker] RegisterDocument indexed")
	return &toyohrpb.LockerRegisterDocumentResponse{}, nil
}

type canola struct {
	toyohrpb.UnimplementedCanolaServer
	idx *plazaIndex
}

func (c *canola) SelectDocuments(ctx context.Context, req *toyohrpb.SelectDocumentsRequest) (*toyohrpb.SelectDocumentsResponse, error) {
	t := strings.ToLower(req.GetType())
	kinds := map[string]bool{"picture": true}
	if strings.Contains(t, "deck") {
		kinds = map[string]bool{"deck": true}
	}
	resp, err := c.idx.selectDocs(ctx, req, kinds)
	if err != nil {
		return nil, err
	}
	log.Printf("[Canola] SelectDocuments type=%q -> %d", req.GetType(), len(resp.Documents))
	return resp, nil
}

func (c *canola) IkasuDocument(ctx context.Context, req *toyohrpb.IkasuDocumentRequest) (*toyohrpb.IkasuDocumentResponse, error) {
	if err := c.idx.ikasu(ctx, req.GetName()); err != nil {
		return nil, err
	}
	return &toyohrpb.IkasuDocumentResponse{}, nil
}

func (c *canola) RegisterDocument(ctx context.Context, req *toyohrpb.CanolaRegisterDocumentRequest) (*toyohrpb.CanolaRegisterDocumentResponse, error) {
	if err := c.idx.register(ctx, req.GetName(), "picture", req.GetTweetId()); err != nil {
		return nil, err
	}
	log.Printf("[Canola] RegisterDocument indexed")
	return &toyohrpb.CanolaRegisterDocumentResponse{}, nil
}
