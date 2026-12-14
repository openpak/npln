package npln

// gamerecord — nn.npln.toyohr.v1.GameRecord: player Co-op/VS attribute initialization plus
// Challenge tag lifecycle (InitializeTag / GetTag / SelectTags).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/openpak/npln/internal/blob"
	commonpb "github.com/openpak/npln/proto/common"
	toyohrpb "github.com/openpak/npln/proto/toyohr/v1"
	ugcpb "github.com/openpak/npln/proto/ugcstore/v1"
)

type leagueTagRec struct {
	Name           string    `json:"name"`
	Users          []string  `json:"users"`
	LeagueSchedule string    `json:"league_schedule"`
	GameRule       int32     `json:"game_rule"`
	CreatedAt      time.Time `json:"created_at"`
}

type gameRecord struct {
	toyohrpb.UnimplementedGameRecordServer
	ugc       *ugcStore
	mu        sync.Mutex
	tagFile   string
	tags      map[string]leagueTagRec
	tagsReady bool
}

func newGameRecord(ugc *ugcStore) *gameRecord {
	rot := envOr("NPLN_ROTATION", "rotation.json")
	return &gameRecord{
		ugc:     ugc,
		tagFile: filepath.Join(filepath.Dir(rot), "leaguetags.json"),
		tags:    map[string]leagueTagRec{},
	}
}

func (g *gameRecord) initTagsLocked() {
	if g.tagsReady {
		return
	}
	g.tagsReady = true
	var b []byte
	var err error
	if db := blob.Default(); db != nil {
		var ok bool
		b, ok, err = db.Get("league_tags", "all")
		if err == nil && !ok {
			if b, err = os.ReadFile(g.tagFile); err == nil {
				_, err = db.Import("league_tags", "all", b)
			}
		}
	} else {
		b, err = os.ReadFile(g.tagFile)
	}
	if err == nil {
		_ = json.Unmarshal(b, &g.tags)
	}
	if g.tags == nil {
		g.tags = map[string]leagueTagRec{}
	}
}

func (g *gameRecord) saveTagsLocked() error {
	b, err := json.MarshalIndent(g.tags, "", " ")
	if err != nil {
		return err
	}
	if db := blob.Default(); db != nil {
		return db.Put("league_tags", "all", b)
	}
	return writeAtomicFile(g.tagFile, b, ".leaguetags-*.tmp", nil)
}

func (g *gameRecord) InitializeAttributes(ctx context.Context, req *toyohrpb.InitializeAttributesRequest) (*toyohrpb.InitializeAttributesResponse, error) {
	uid := callerUID(ctx)
	if uid == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	season := req.GetInitialVs().GetSeasonId()
	if season <= 0 {
		season = req.GetNewSeason().GetSeasonId()
	}
	if season <= 0 {
		season = scheduleSeasonID
	}
	kind, fields := "VsUserAttribute", map[string]*commonpb.Value{
		"season_id": iv(int64(season)), "udemae": iv(0), "udemae_point": iv(0), "best_udemae": iv(0),
		"is_udemae_reset": {ValueType: &commonpb.Value_BooleanValue{BooleanValue: false}},
	}
	if req.GetInitialCoop() != nil || req.GetCoopShift() != nil || req.GetCoopGrade() != nil {
		kind, fields = "CoopUserAttribute", map[string]*commonpb.Value{
			"shift_id": sv(req.GetCoopShift().GetShiftId()), "limited_shift_id": sv(""),
			"mm_disable_limit": iv(0), "total_grade_point": iv(int64(req.GetCoopGrade().GetTotalGradePoint())), "smell": iv(0),
		}
	}
	path := "services/GameRecord/users/" + uid + "/" + kind + "/Data"
	attrs := &commonpb.MapValue{Fields: fields}
	if kind == "VsUserAttribute" {
		if initial := req.GetInitialVs(); initial != nil {
			rate := initial.GetInitialRate()
			if math.IsNaN(rate) || math.IsInf(rate, 0) || math.Abs(rate) > math.MaxFloat32 {
				return nil, status.Error(codes.InvalidArgument, "invalid initial rate")
			}
			// OpenPak uses Glicko-2 starting uncertainty for unrated Turf War players.
			fields["mmr_initialized_tw"] = bv(true)
			for key, value := range map[string]float64{"mmr_rate_tw": rate, "mmr_rd_tw": 350, "mmr_vol_tw": 0.06} {
				fields[key] = &commonpb.Value{ValueType: &commonpb.Value_DoubleValue{DoubleValue: value}}
			}
		}
		attrs = g.ugc.initializeVS(path, attrs)
	} else {
		g.ugc.put(path, attrs)
	}
	log.Printf("[GameRecord] InitializeAttributes %s -> %s", req.GetInitializeType(), kind)
	return &toyohrpb.InitializeAttributesResponse{Attributes: attrs, Document: Tenant + ugcDocsPart + path}, nil
}

func (g *gameRecord) InitializeTag(ctx context.Context, req *toyohrpb.InitializeTagRequest) (*toyohrpb.InitializeTagResponse, error) {
	uid := callerUID(ctx)
	if uid == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	users := make([]string, 0, len(req.GetUsers())+1)
	seen := map[string]bool{}
	for _, u := range req.GetUsers() {
		id := lastSeg(u)
		if id != "" && !seen[id] {
			seen[id] = true
			users = append(users, id)
		}
	}
	if len(users) == 0 {
		users = append(users, uid)
	}
	sort.Strings(users)
	keySrc := req.GetLeagueSchedule() + "|" + string(rune('0'+req.GetGameRule())) + "|" + joinComma(users)
	sum := sha256.Sum256([]byte(keySrc))
	tagID := "tag-" + hex.EncodeToString(sum[:8])
	tagName := tenantFromCtx(ctx) + "/tags/" + tagID

	g.mu.Lock()
	g.initTagsLocked()
	if _, ok := g.tags[tagID]; !ok {
		g.tags[tagID] = leagueTagRec{
			Name:           tagName,
			Users:          users,
			LeagueSchedule: req.GetLeagueSchedule(),
			GameRule:       req.GetGameRule(),
			CreatedAt:      time.Now().UTC(),
		}
		if err := g.saveTagsLocked(); err != nil {
			g.mu.Unlock()
			return nil, status.Error(codes.Internal, "tag not saved")
		}
	}
	g.mu.Unlock()
	log.Printf("[GameRecord] InitializeTag users=%d rule=%d -> %s", len(users), req.GetGameRule(), tagID)
	return &toyohrpb.InitializeTagResponse{}, nil
}

func (g *gameRecord) GetTag(ctx context.Context, req *toyohrpb.GetTagRequest) (*toyohrpb.GetTagResponse, error) {
	if callerUID(ctx) == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	tagID := lastSeg(req.GetName())
	if tagID == "" {
		return nil, status.Error(codes.InvalidArgument, "missing tag name")
	}
	g.mu.Lock()
	g.initTagsLocked()
	_, ok := g.tags[tagID]
	g.mu.Unlock()
	if !ok {
		_ = grpc.SendHeader(ctx, metadata.Pairs("content-length", "0"))
		return nil, notFound("Tag", req.GetName())
	}
	return &toyohrpb.GetTagResponse{}, nil
}

func (g *gameRecord) SelectTags(ctx context.Context, _ *toyohrpb.SelectTagsRequest) (*toyohrpb.SelectTagsResponse, error) {
	if callerUID(ctx) == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	return &toyohrpb.SelectTagsResponse{}, nil
}

func (g *gameRecord) eraseUsers(set map[string]bool) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.initTagsLocked()
	removed := 0
	for id, rec := range g.tags {
		var keep []string
		changed := false
		for _, u := range rec.Users {
			if set[u] {
				changed = true
			} else {
				keep = append(keep, u)
			}
		}
		if !changed {
			continue
		}
		removed++
		if len(keep) == 0 {
			delete(g.tags, id)
		} else {
			rec.Users = keep
			g.tags[id] = rec
		}
	}
	if removed == 0 {
		return 0, nil
	}
	if err := g.saveTagsLocked(); err != nil {
		return 0, err
	}
	return removed, nil
}

func joinComma(xs []string) string {
	if len(xs) == 0 {
		return ""
	}
	out := xs[0]
	for _, x := range xs[1:] {
		out += "," + x
	}
	return out
}

// Only fill missing VS defaults. A retry or a different rule must not
// erase progress. Do the read and write under the same lock as UGC commits.
func (u *ugcStore) initializeVS(path string, defaults *commonpb.MapValue) *commonpb.MapValue {
	u.mu.Lock()
	defer u.mu.Unlock()
	fields := defaults.Fields
	if old := u.docs[path].GetFields(); old != nil {
		for k, v := range old.GetFields() {
			if k != "season_id" && !(k == "mmr_initialized_tw" && fields[k] != nil) {
				fields[k] = v
			}
		}
		if proto.Equal(old, defaults) {
			return defaults
		}
	}
	u.putLocked(path, defaults)
	return defaults
}

// put stores a document the server itself creates (not a player's commit).
func (u *ugcStore) put(path string, fields *commonpb.MapValue) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.putLocked(path, fields)
}
func (u *ugcStore) putLocked(path string, fields *commonpb.MapValue) {
	now := timestamppb.Now()
	d := &ugcpb.Document{Name: path, Fields: fields, CreateTime: now, UpdateTime: now}
	if cur := u.docs[path]; cur != nil {
		d.CreateTime = cur.GetCreateTime()
	}
	u.docs[path] = d
	u.save()
}
