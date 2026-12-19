package npln

// gamerecord — nn.npln.toyohr.v1.GameRecord: player VS/Anarchy/X-Battle/Co-op attribute
// initialization, Bankara Challenges (Anarchy Series), Fest/Bankara/League/Weapon power
// measurements, Udemae (rank) reset, and Challenge/team tag lifecycle.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"math"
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

func dv(f float64) *commonpb.Value {
	return &commonpb.Value{ValueType: &commonpb.Value_DoubleValue{DoubleValue: f}}
}

func addRuleMMRDefaults(fields map[string]*commonpb.Value, suffix string, rate float64) {
	fields["mmr_initialized_"+suffix] = bv(true)
	fields["mmr_rate_"+suffix] = dv(rate)
	fields["mmr_rd_"+suffix] = dv(350)
	fields["mmr_vol_"+suffix] = dv(0.06)
}

func addXPowerDefaults(fields map[string]*commonpb.Value, suffix string) {
	fields["x_power_initialized_"+suffix] = bv(true)
	fields["x_power_is_initial_"+suffix] = bv(true)
	fields["x_power_"+suffix] = dv(2000)
	fields["x_power_rd_"+suffix] = dv(350)
	fields["x_power_vol_"+suffix] = dv(0.06)
	fields["x_power_status_"+suffix] = iv(0)
	fields["x_mmr_rate_"+suffix] = dv(2000)
	fields["x_mmr_rd_"+suffix] = dv(350)
	fields["x_mmr_vol_"+suffix] = dv(0.06)
	fields["battle_count_solo_x_"+suffix] = iv(0)
	fields["battle_count_pair_x_"+suffix] = iv(0)
	fields["total_count_solo_win_x_"+suffix] = iv(0)
	fields["total_count_solo_lose_x_"+suffix] = iv(0)
	fields["total_count_pair_win_x_"+suffix] = iv(0)
	fields["total_count_pair_lose_x_"+suffix] = iv(0)
	fields["pair_decay_rate_history_x_"+suffix] = arrVal()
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
	if req.GetInitialCoop() != nil || req.GetCoopShift() != nil || req.GetCoopGrade() != nil {
		fields := map[string]*commonpb.Value{
			"shift_id":          sv(req.GetCoopShift().GetShiftId()),
			"limited_shift_id":  sv(""),
			"mm_disable_limit":  iv(0),
			"total_grade_point": iv(int64(req.GetCoopGrade().GetTotalGradePoint())),
			"smell":             iv(0),
		}
		path := "services/GameRecord/users/" + uid + "/CoopUserAttribute/Data"
		attrs := g.ugc.initializeCoop(path, &commonpb.MapValue{Fields: fields}, req.GetCoopShift() != nil, req.GetCoopGrade() != nil)
		log.Printf("[GameRecord] InitializeAttributes %s -> CoopUserAttribute", req.GetInitializeType())
		return &toyohrpb.InitializeAttributesResponse{Attributes: attrs, Document: Tenant + ugcDocsPart + path}, nil
	}

	fields := map[string]*commonpb.Value{
		"season_id":       iv(int64(season)),
		"udemae":          iv(0),
		"udemae_point":    iv(0),
		"best_udemae":     iv(0),
		"is_udemae_reset": bv(false),
	}
	overwriteKeys := map[string]bool{"season_id": true}
	if initial := req.GetInitialVs(); initial != nil {
		rate := initial.GetInitialRate()
		if math.IsNaN(rate) || math.IsInf(rate, 0) || math.Abs(rate) > math.MaxFloat32 {
			return nil, status.Error(codes.InvalidArgument, "invalid initial rate")
		}
		addRuleMMRDefaults(fields, "tw", rate)
		overwriteKeys["mmr_initialized_tw"] = true
	}
	if req.GetArea() != nil {
		addRuleMMRDefaults(fields, "ar", 1500)
		overwriteKeys["mmr_initialized_ar"] = true
	}
	if req.GetLift() != nil {
		addRuleMMRDefaults(fields, "lf", 1500)
		overwriteKeys["mmr_initialized_lf"] = true
	}
	if req.GetGoal() != nil {
		addRuleMMRDefaults(fields, "gl", 1500)
		overwriteKeys["mmr_initialized_gl"] = true
	}
	if req.GetClam() != nil {
		addRuleMMRDefaults(fields, "cl", 1500)
		overwriteKeys["mmr_initialized_cl"] = true
	}
	if req.GetXPowerArea() != nil {
		addXPowerDefaults(fields, "ar")
		overwriteKeys["x_power_initialized_ar"] = true
	}
	if req.GetXPowerLift() != nil {
		addXPowerDefaults(fields, "lf")
		overwriteKeys["x_power_initialized_lf"] = true
	}
	if req.GetXPowerGoal() != nil {
		addXPowerDefaults(fields, "gl")
		overwriteKeys["x_power_initialized_gl"] = true
	}
	if req.GetXPowerClam() != nil {
		addXPowerDefaults(fields, "cl")
		overwriteKeys["x_power_initialized_cl"] = true
	}
	path := "services/GameRecord/users/" + uid + "/VsUserAttribute/Data"
	attrs := g.ugc.initializeVS(path, &commonpb.MapValue{Fields: fields}, overwriteKeys)
	log.Printf("[GameRecord] InitializeAttributes %s -> VsUserAttribute", req.GetInitializeType())
	return &toyohrpb.InitializeAttributesResponse{Attributes: attrs, Document: Tenant + ugcDocsPart + path}, nil
}

func (g *gameRecord) CreateBankaraChallenge(ctx context.Context, req *toyohrpb.CreateBankaraChallengeRequest) (*toyohrpb.BankaraChallenge, error) {
	uid := callerUID(ctx)
	if uid == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	id := newUUID4()
	if n := lastSeg(req.GetBankaraChallenge().GetName()); n != "" && !strings.ContainsAny(n, "/\\") {
		id = n
	}
	fields := map[string]*commonpb.Value{
		"win_count":  iv(0),
		"lose_count": iv(0),
		"state":      iv(1),
	}
	for k, v := range req.GetBankaraChallenge().GetFields().GetFields() {
		fields[k] = v
	}
	docPath := "services/GameRecord/users/" + uid + "/BankaraChallenges/" + id
	mv := &commonpb.MapValue{Fields: fields}
	g.ugc.put(docPath, mv)
	now := timestamppb.New(time.Now().UTC())
	tenant := tenantFromCtx(ctx)
	log.Printf("[GameRecord] CreateBankaraChallenge -> %s", id)
	return &toyohrpb.BankaraChallenge{
		Name:       tenant + "/users/" + uid + "/bankaraChallenges/" + id,
		Fields:     mv,
		CreateTime: now,
		UpdateTime: now,
		Document:   tenant + ugcDocsPart + docPath,
	}, nil
}

func (g *gameRecord) CreateFestPowerMeasurement(ctx context.Context, req *toyohrpb.CreateFestPowerMeasurementRequest) (*toyohrpb.FestPowerMeasurement, error) {
	uid := callerUID(ctx)
	if uid == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	id := newUUID4()
	if n := lastSeg(req.GetFestPowerMeasurement().GetName()); n != "" && !strings.ContainsAny(n, "/\\") {
		id = n
	}
	fields := map[string]*commonpb.Value{
		"fest_power_rate":       dv(1500),
		"fest_power_rd":         dv(350),
		"fest_power_vol":        dv(0.06),
		"fest_power_battle_num": iv(0),
	}
	for k, v := range req.GetFestPowerMeasurement().GetFields().GetFields() {
		fields[k] = v
	}
	docPath := "services/GameRecord/users/" + uid + "/FestPowerMeasurements/" + id
	mv := &commonpb.MapValue{Fields: fields}
	g.ugc.put(docPath, mv)
	now := timestamppb.New(time.Now().UTC())
	tenant := tenantFromCtx(ctx)
	log.Printf("[GameRecord] CreateFestPowerMeasurement -> %s", id)
	return &toyohrpb.FestPowerMeasurement{
		Name:       tenant + "/users/" + uid + "/festPowerMeasurements/" + id,
		Fields:     mv,
		CreateTime: now,
		UpdateTime: now,
		Document:   tenant + ugcDocsPart + docPath,
	}, nil
}

func (g *gameRecord) PrepareBankaraPowerMeasurement(ctx context.Context, req *toyohrpb.PrepareBankaraPowerMeasurementRequest) (*toyohrpb.PrepareBankaraPowerMeasurementResponse, error) {
	uid := callerUID(ctx)
	if uid == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	tagID := lastSeg(req.GetTag())
	if tagID == "" {
		tagID = uid
	}
	id := fmt.Sprintf("%s_%d", tagID, req.GetRule())
	docPath := "services/GameRecord/users/" + uid + "/BankaraPowerMeasurements/" + id
	defaults := &commonpb.MapValue{Fields: map[string]*commonpb.Value{
		"bankara_power_rate":       dv(1500),
		"bankara_power_rd":         dv(350),
		"bankara_power_vol":        dv(0.06),
		"bankara_power_battle_num": iv(0),
		"bankara_power_is_initial": bv(true),
		"bankara_power_status":     iv(0),
	}}
	mv, ct, ut := g.ugc.getOrInit(docPath, defaults)
	tenant := tenantFromCtx(ctx)
	log.Printf("[GameRecord] PrepareBankaraPowerMeasurement rule=%d -> %s", req.GetRule(), id)
	return &toyohrpb.PrepareBankaraPowerMeasurementResponse{
		Measurement: &toyohrpb.BankaraPowerMeasurement{
			Name:       tenant + "/users/" + uid + "/bankaraPowerMeasurements/" + id,
			Fields:     mv,
			CreateTime: ct,
			UpdateTime: ut,
			Document:   tenant + ugcDocsPart + docPath,
		},
	}, nil
}

func (g *gameRecord) PrepareLeaguePowerMeasurement(ctx context.Context, req *toyohrpb.PrepareLeaguePowerMeasurementRequest) (*toyohrpb.PrepareLeaguePowerMeasurementResponse, error) {
	uid := callerUID(ctx)
	if uid == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	tagID := lastSeg(req.GetTag())
	if tagID == "" {
		tagID = uid
	}
	schedID := lastSeg(req.GetLeagueSchedule())
	id := fmt.Sprintf("%s_%d", tagID, req.GetRule())
	if schedID != "" {
		id = fmt.Sprintf("%s_%s_%d", schedID, tagID, req.GetRule())
	}
	docPath := "services/GameRecord/users/" + uid + "/LeaguePowerMeasurements/" + id
	defaults := &commonpb.MapValue{Fields: map[string]*commonpb.Value{
		"league_power_rate":       dv(1500),
		"league_power_rd":         dv(350),
		"league_power_vol":        dv(0.06),
		"league_power_battle_num": iv(0),
		"league_power_is_initial": bv(true),
	}}
	mv, ct, ut := g.ugc.getOrInit(docPath, defaults)
	tenant := tenantFromCtx(ctx)
	log.Printf("[GameRecord] PrepareLeaguePowerMeasurement rule=%d -> %s", req.GetRule(), id)
	return &toyohrpb.PrepareLeaguePowerMeasurementResponse{
		Measurement: &toyohrpb.LeaguePowerMeasurement{
			Name:       tenant + "/users/" + uid + "/leaguePowerMeasurements/" + id,
			Fields:     mv,
			CreateTime: ct,
			UpdateTime: ut,
			Document:   tenant + ugcDocsPart + docPath,
		},
	}, nil
}

func (g *gameRecord) PrepareWeaponPowerMeasurement(ctx context.Context, req *toyohrpb.PrepareWeaponPowerMeasurementRequest) (*toyohrpb.PrepareWeaponPowerMeasurementResponse, error) {
	uid := callerUID(ctx)
	if uid == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	wid := req.GetWeaponId()
	docPath := fmt.Sprintf("services/GameRecord/users/%s/WeaponPowerMeasurement/%d", uid, wid)
	defaults := &commonpb.MapValue{Fields: map[string]*commonpb.Value{
		"weapon_id":     iv(int64(wid)),
		"mmr_rate":      dv(1500),
		"mmr_rd":        dv(350),
		"mmr_vol":       dv(0.06),
		"battle_num":    iv(0),
		"is_initial":    bv(true),
		"weapon_power":  dv(1500),
		"highest_power": dv(1500),
	}}
	mv, ct, ut := g.ugc.getOrInit(docPath, defaults)
	tenant := tenantFromCtx(ctx)
	log.Printf("[GameRecord] PrepareWeaponPowerMeasurement weapon=%d", wid)
	return &toyohrpb.PrepareWeaponPowerMeasurementResponse{
		Measurement: &toyohrpb.WeaponPowerMeasurement{
			Name:       fmt.Sprintf("%s/users/%s/weaponPowerMeasurements/%d", tenant, uid, wid),
			Fields:     mv,
			CreateTime: ct,
			UpdateTime: ut,
			Document:   tenant + ugcDocsPart + docPath,
		},
	}, nil
}

func (g *gameRecord) ResetUdemae(ctx context.Context, req *toyohrpb.ResetUdemaeRequest) (*toyohrpb.ResetUdemaeResponse, error) {
	uid := callerUID(ctx)
	if uid == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	season := req.GetSeasonId()
	if season <= 0 {
		season = scheduleSeasonID
	}
	path := "services/GameRecord/users/" + uid + "/VsUserAttribute/Data"

	g.ugc.mu.Lock()
	cur := g.ugc.docs[path]
	fields := map[string]*commonpb.Value{}
	if cur != nil && cur.GetFields() != nil {
		for k, v := range cur.GetFields().GetFields() {
			fields[k] = v
		}
	}
	curUdemae := fields["udemae"].GetIntegerValue()
	// Splatoon 3 rank reset lowers players to B- (index 3) or down one tier if below B-.
	newUdemae := curUdemae
	switch {
	case curUdemae > 3:
		newUdemae = 3
	case curUdemae > 0:
		newUdemae = curUdemae - 1
	}
	fields["season_id"] = iv(int64(season))
	fields["udemae"] = iv(newUdemae)
	fields["udemae_point"] = iv(0)
	fields["is_udemae_reset"] = bv(true)
	mv := &commonpb.MapValue{Fields: fields}
	g.ugc.putLocked(path, mv)
	g.ugc.mu.Unlock()

	log.Printf("[GameRecord] ResetUdemae %d -> %d (season=%d)", curUdemae, newUdemae, season)
	return &toyohrpb.ResetUdemaeResponse{
		Udemae:     int32(newUdemae),
		Attributes: mv,
		Document:   Tenant + ugcDocsPart + path,
	}, nil
}

func (g *gameRecord) upsertTag(tenant string, rawUsers []string, fallbackUID, leagueSchedule string, rule int32) (string, leagueTagRec, error) {
	users := make([]string, 0, len(rawUsers)+1)
	seen := map[string]bool{}
	for _, u := range rawUsers {
		id := lastSeg(u)
		if id == "current" {
			id = fallbackUID
		}
		if id != "" && !seen[id] {
			seen[id] = true
			users = append(users, id)
		}
	}
	if len(users) == 0 && fallbackUID != "" {
		users = append(users, fallbackUID)
	}
	sort.Strings(users)
	keySrc := fmt.Sprintf("%s|%d|%s", leagueSchedule, rule, joinComma(users))
	sum := sha256.Sum256([]byte(keySrc))
	tagID := "tag-" + hex.EncodeToString(sum[:8])
	tagName := tenant + "/tags/" + tagID

	g.mu.Lock()
	g.initTagsLocked()
	rec, ok := g.tags[tagID]
	if !ok {
		rec = leagueTagRec{
			Name:           tagName,
			Users:          users,
			LeagueSchedule: leagueSchedule,
			GameRule:       rule,
			CreatedAt:      time.Now().UTC(),
		}
		g.tags[tagID] = rec
		if err := g.saveTagsLocked(); err != nil {
			g.mu.Unlock()
			return "", leagueTagRec{}, err
		}
	}
	g.mu.Unlock()
	return tagID, rec, nil
}

func (g *gameRecord) InitializeTag(ctx context.Context, req *toyohrpb.InitializeTagRequest) (*toyohrpb.InitializeTagResponse, error) {
	uid := callerUID(ctx)
	if uid == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	tagID, rec, err := g.upsertTag(tenantFromCtx(ctx), req.GetUsers(), uid, req.GetLeagueSchedule(), req.GetGameRule())
	if err != nil {
		return nil, status.Error(codes.Internal, "tag not saved")
	}
	log.Printf("[GameRecord] InitializeTag users=%d rule=%d -> %s", len(rec.Users), req.GetGameRule(), tagID)
	return &toyohrpb.InitializeTagResponse{}, nil
}

func (g *gameRecord) PrepareTag(ctx context.Context, req *toyohrpb.PrepareTagRequest) (*toyohrpb.PrepareTagResponse, error) {
	uid := callerUID(ctx)
	if uid == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	tenant := resolveTenant(req.GetTenant())
	tagID, rec, err := g.upsertTag(tenant, req.GetUsers(), uid, "", 0)
	if err != nil {
		return nil, status.Error(codes.Internal, "tag not saved")
	}
	fullUsers := make([]string, len(rec.Users))
	for i, u := range rec.Users {
		fullUsers[i] = tenant + "/users/" + u
	}
	log.Printf("[GameRecord] PrepareTag users=%d -> %s", len(rec.Users), tagID)
	return &toyohrpb.PrepareTagResponse{
		Tag: &toyohrpb.Tag{
			Name:           rec.Name,
			Users:          fullUsers,
			LeagueSchedule: rec.LeagueSchedule,
		},
	}, nil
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
func (u *ugcStore) initializeVS(path string, defaults *commonpb.MapValue, overwrite map[string]bool) *commonpb.MapValue {
	u.mu.Lock()
	defer u.mu.Unlock()
	fields := defaults.Fields
	if old := u.docs[path].GetFields(); old != nil {
		for k, v := range old.GetFields() {
			if !overwrite[k] {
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

func (u *ugcStore) initializeCoop(path string, defaults *commonpb.MapValue, hasShift, hasGrade bool) *commonpb.MapValue {
	u.mu.Lock()
	defer u.mu.Unlock()
	fields := defaults.Fields
	if old := u.docs[path].GetFields(); old != nil {
		for k, v := range old.GetFields() {
			if (k == "shift_id" && hasShift) || (k == "total_grade_point" && hasGrade) {
				continue
			}
			fields[k] = v
		}
		if proto.Equal(old, defaults) {
			return defaults
		}
	}
	u.putLocked(path, defaults)
	return defaults
}

func (u *ugcStore) getOrInit(path string, defaults *commonpb.MapValue) (*commonpb.MapValue, *timestamppb.Timestamp, *timestamppb.Timestamp) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if cur := u.docs[path]; cur != nil && cur.GetFields() != nil {
		return cur.GetFields(), cur.GetCreateTime(), cur.GetUpdateTime()
	}
	u.putLocked(path, defaults)
	d := u.docs[path]
	return d.GetFields(), d.GetCreateTime(), d.GetUpdateTime()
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
