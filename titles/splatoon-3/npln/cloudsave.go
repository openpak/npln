package npln

// cloudsave — nn.npln.toyohr.v1.CloudSave, the player's server-side save record.
//
// The record is one MapValue (save_data) per player. Facts this follows (docs/provenance.md):
//
//   - The client names its record "tenants/current/saveRecords/current" and gets back a record
//     named under the real tenant.
//   - A player with no record yet uploads the save it built locally with CreateSaveRecord.
//   - WriteSaveRecord carries a PARTIAL save_data: maps merge key by key at every depth, anything
//     else (scalar, array, timestamp, bytes) replaces the stored value, and an empty array is stored
//     as null. The response timestamp is the record's new update_time, which the client sends back
//     as update_time on its next write.
//   - The four-digit name tag ("Identifier") is the server's to assign; ChangeUserName returns it.
//
// Records are kept as one protobuf file per player in NPLN_SAVE_DIR (default: "saves" next to the
// rotation file, i.e. on the state volume). Nothing in a record is logged.

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/openpak/npln/internal/blob"
	commonpb "github.com/openpak/npln/proto/common"
	toyohrpb "github.com/openpak/npln/proto/toyohr/v1"
	"github.com/openpak/npln/redact"
)

func saveDir() string {
	if d := os.Getenv("NPLN_SAVE_DIR"); d != "" {
		return d
	}
	return filepath.Join(filepath.Dir(envOr("NPLN_ROTATION", "rotation.json")), "saves")
}

type saveStore struct {
	mu  sync.Mutex
	dir string
	db  *blob.Store // tests; the shared store uses blob.Default()
}

// pg is the Postgres store when NPLN_DATABASE_URL is set (the shared store only), else nil.
func (s *saveStore) pg() *blob.Store {
	if s.db != nil {
		return s.db
	}
	if s.dir == "" {
		return blob.Default()
	}
	return nil
}

var saves = &saveStore{}

func (s *saveStore) path(uid string) (string, error) {
	// uid comes from a token we signed ("u-" + base32), never from the request; still refuse
	// anything that could leave the directory.
	if uid == "" || strings.ContainsAny(uid, "/\\.") {
		return "", fmt.Errorf("bad user id")
	}
	dir := s.dir
	if dir == "" {
		dir = saveDir()
	}
	return filepath.Join(dir, uid+".pb"), nil
}

// importAll copies every save file into Postgres at start (files stay), so a backup of the
// database holds all players, not only those who loaded since the move. Idempotent.
func (s *saveStore) importAll() {
	db := s.pg()
	if db == nil {
		return
	}
	files, _ := filepath.Glob(filepath.Join(saveDir(), "*.pb"))
	n := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		uid := strings.TrimSuffix(filepath.Base(f), ".pb")
		if ins, err := db.Import("cloudsave", uid, b); err == nil && ins {
			n++
		}
	}
	log.Printf("[CloudSave] %d save file(s) found, %d imported into Postgres", len(files), n)
}

// load returns the stored record, or nil when the player has none.
func (s *saveStore) load(uid string) (*toyohrpb.SaveRecord, error) {
	p, err := s.path(uid)
	if err != nil {
		return nil, err
	}
	var b []byte
	if db := s.pg(); db != nil {
		var ok bool
		if b, ok, err = db.Get("cloudsave", uid); err != nil {
			return nil, err
		}
		if !ok { // first read after the move to Postgres: import the old file, keep it
			if b, err = os.ReadFile(p); os.IsNotExist(err) {
				return nil, nil
			} else if err != nil {
				return nil, err
			}
			if _, err = db.Import("cloudsave", uid, b); err != nil {
				return nil, err
			}
			log.Printf("[CloudSave] imported %s into Postgres", uid)
		}
	} else if b, err = os.ReadFile(p); os.IsNotExist(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var rec toyohrpb.SaveRecord
	if err := proto.Unmarshal(b, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

func (s *saveStore) store(uid string, rec *toyohrpb.SaveRecord) error {
	p, err := s.path(uid)
	if err != nil {
		return err
	}
	b, err := proto.Marshal(rec)
	if err != nil {
		return err
	}
	if db := s.pg(); db != nil {
		return db.Put("cloudsave", uid, b)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func recordName(uid string) string { return Tenant + "/saveRecords/" + uid }

// nameTag is the player's stable four-digit tag, derived from the user id.
func nameTag(uid string) string {
	sum := sha256.Sum256([]byte("splatoon3-name-tag:" + uid))
	return fmt.Sprintf("%04d", binary.BigEndian.Uint32(sum[:4])%10000)
}

func ensureTag(uid string, rec *toyohrpb.SaveRecord) string {
	if rec.SaveData == nil {
		rec.SaveData = &commonpb.MapValue{}
	}
	if rec.SaveData.Fields == nil {
		rec.SaveData.Fields = map[string]*commonpb.Value{}
	}
	if v := rec.SaveData.Fields["Identifier"].GetStringValue(); v != "" {
		return v
	}
	tag := nameTag(uid)
	rec.SaveData.Fields["Identifier"] = sv(tag)
	return tag
}

// starterUnlockPolicy reads the optional starter-unlock environment configuration:
//   - NPLN_S3_UNLOCK_PRIVATE: default true ("0"/"false"/"off" disables). Sets
//     LobbyVersus.IsWatchedAfterFirstBattle = true so Level 1 accounts are not soft-locked
//     behind an 8-player public Turf War match before entering Private Battles.
//   - NPLN_S3_STARTER_LEVEL: default 4 (clamped to 1..10; "0"/"1"/"false"/"no"/"off" disables
//     the level bump). When > 1, raises 0-indexed PlayerRank to level-1 (resetting per-level
//     PlayerRankExp to 0 and adding the matching WeaponLicense delta), unlocking Shops, Catalog,
//     Lockers, Murch/Spyke, and Salmon Run at Level 4, and sets
//     LobbyVersus.IsWatchedUnlockBankaraMatch = true when level >= 10. Never downgrades an
//     existing higher-level save.
func starterUnlockPolicy() (unlockPrivate bool, starterLevel int64) {
	unlockPrivate = true
	if raw := strings.ToLower(strings.TrimSpace(os.Getenv("NPLN_S3_UNLOCK_PRIVATE"))); raw != "" {
		switch raw {
		case "0", "false", "no", "off":
			unlockPrivate = false
		}
	}
	starterLevel = 4
	if raw := strings.ToLower(strings.TrimSpace(os.Getenv("NPLN_S3_STARTER_LEVEL"))); raw != "" {
		switch raw {
		case "0", "1", "false", "no", "off":
			starterLevel = 1
		default:
			if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
				if n < 1 {
					n = 1
				} else if n > 10 {
					n = 10
				}
				starterLevel = n
			}
		}
	}
	if starterLevel > 1 {
		unlockPrivate = true
	}
	return unlockPrivate, starterLevel
}

// privateBattleXPAllowed reports whether server-side CloudSave persistence accepts reward
// progression (XP, Cash, Weapon Licenses, Gear EXP, Catalog, Weapon Freshness) written by
// VersusReward events whose MatchMode is 5 (Private Battle). Enabled by default via
// NPLN_S3_PRIVATE_XP; setting "0"/"false"/"no"/"off" switches it off immediately server-side
// even for clients still carrying the Private Battle XP ExeFS patch.
func privateBattleXPAllowed() bool {
	if raw := strings.ToLower(strings.TrimSpace(os.Getenv("NPLN_S3_PRIVATE_XP"))); raw != "" {
		switch raw {
		case "0", "false", "no", "off":
			return false
		}
	}
	return true
}

var privateBattleRewardKeys = map[string]bool{
	"PlayerRank":         true,
	"PlayerRankExp":      true,
	"WeaponLicense":      true,
	"Money":              true,
	"HaveWeaponMap":      true,
	"HaveGearHeadMap":    true,
	"HaveGearClothesMap": true,
	"HaveGearShoesMap":   true,
	"Season":             true,
}

func filterWriteSaveData(req *toyohrpb.WriteSaveRecordRequest) *commonpb.MapValue {
	in := req.GetSaveRecord().GetSaveData()
	if in == nil || privateBattleXPAllowed() {
		return in
	}
	if lastSeg(req.GetSaveEventType()) != "VersusReward" {
		return in
	}
	if req.GetEventParam().GetFields()["MatchMode"].GetIntegerValue() != 5 {
		return in
	}
	filtered := &commonpb.MapValue{Fields: make(map[string]*commonpb.Value, len(in.GetFields()))}
	for k, v := range in.GetFields() {
		if privateBattleRewardKeys[k] {
			continue
		}
		filtered.Fields[k] = v
	}
	return filtered
}

func ensureLobbyVersusMap(rec *toyohrpb.SaveRecord) map[string]*commonpb.Value {
	if rec.SaveData == nil {
		rec.SaveData = &commonpb.MapValue{}
	}
	if rec.SaveData.Fields == nil {
		rec.SaveData.Fields = map[string]*commonpb.Value{}
	}
	lv := rec.SaveData.Fields["LobbyVersus"].GetMapValue()
	if lv == nil {
		lv = &commonpb.MapValue{Fields: map[string]*commonpb.Value{}}
		rec.SaveData.Fields["LobbyVersus"] = &commonpb.Value{ValueType: &commonpb.Value_MapValue{MapValue: lv}}
	}
	if lv.Fields == nil {
		lv.Fields = map[string]*commonpb.Value{}
	}
	return lv.Fields
}

// applyStarterUnlock applies the configured starter unlock policy to rec in-place and reports
// whether any field changed. Safe and idempotent: never downgrades existing progress.
func applyStarterUnlock(rec *toyohrpb.SaveRecord) bool {
	if rec == nil {
		return false
	}
	unlockPrivate, starterLevel := starterUnlockPolicy()
	if !unlockPrivate && starterLevel <= 1 {
		return false
	}
	changed := false
	lv := ensureLobbyVersusMap(rec)
	if unlockPrivate {
		if v := lv["IsWatchedAfterFirstBattle"]; v == nil || !v.GetBooleanValue() {
			lv["IsWatchedAfterFirstBattle"] = bv(true)
			changed = true
		}
	}
	if starterLevel > 1 {
		targetRank := starterLevel - 1 // Splatoon 3 PlayerRank is 0-indexed (0 = Level 1, 9 = Level 10).
		curRank := rec.SaveData.Fields["PlayerRank"].GetIntegerValue()
		if curRank < targetRank {
			delta := targetRank - curRank
			rec.SaveData.Fields["PlayerRank"] = iv(targetRank)
			rec.SaveData.Fields["PlayerRankExp"] = iv(0)
			curLic := rec.SaveData.Fields["WeaponLicense"].GetIntegerValue()
			rec.SaveData.Fields["WeaponLicense"] = iv(curLic + delta)
			changed = true
		}
		if starterLevel >= 10 {
			if v := lv["IsWatchedUnlockBankaraMatch"]; v == nil || !v.GetBooleanValue() {
				lv["IsWatchedUnlockBankaraMatch"] = bv(true)
				changed = true
			}
		}
	}
	return changed
}

// normStored stores an empty array as null, at every depth.
func normStored(v *commonpb.Value) *commonpb.Value {
	if av := v.GetArrayValue(); av != nil {
		if len(av.GetValues()) == 0 {
			return &commonpb.Value{ValueType: &commonpb.Value_NullValue{NullValue: structpb.NullValue_NULL_VALUE}}
		}
		out := &commonpb.ArrayValue{}
		for _, x := range av.GetValues() {
			out.Values = append(out.Values, normStored(x))
		}
		return &commonpb.Value{ValueType: &commonpb.Value_ArrayValue{ArrayValue: out}}
	}
	if mv := v.GetMapValue(); mv != nil {
		out := &commonpb.MapValue{Fields: map[string]*commonpb.Value{}}
		for k, x := range mv.GetFields() {
			out.Fields[k] = normStored(x)
		}
		return &commonpb.Value{ValueType: &commonpb.Value_MapValue{MapValue: out}}
	}
	return proto.Clone(v).(*commonpb.Value)
}

// mergeSave applies a partial save_data onto the stored one: maps merge recursively, anything
// else replaces.
func mergeSave(dst, src *commonpb.MapValue) {
	if dst.Fields == nil {
		dst.Fields = map[string]*commonpb.Value{}
	}
	for k, v := range src.GetFields() {
		if sm := v.GetMapValue(); sm != nil {
			if dm := dst.Fields[k].GetMapValue(); dm != nil {
				mergeSave(dm, sm)
				continue
			}
		}
		dst.Fields[k] = normStored(v)
	}
}

type cloudSave struct {
	toyohrpb.UnimplementedCloudSaveServer
}

func saveCaller(ctx context.Context) (string, error) {
	uid := callerUID(ctx)
	if uid == "" {
		return "", status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	return uid, nil
}

// getSaveRecord is raw (rawunary.go): a stored record is one message; no record is NOT_FOUND
// after the headers, never a default record (a default record reads to the client as an existing,
// empty save, and it then never uploads its own).
func getSaveRecord(_ any, ss grpc.ServerStream) error {
	var req toyohrpb.GetSaveRecordRequest
	if err := ss.RecvMsg(&req); err != nil {
		return err
	}
	uid, err := saveCaller(ss.Context())
	if err != nil {
		return err
	}
	saves.mu.Lock()
	rec, err := saves.load(uid)
	if err == nil && rec != nil && applyStarterUnlock(rec) {
		now := time.Now().UTC()
		if prev := rec.GetUpdateTime().AsTime(); !now.After(prev) {
			now = prev.Add(time.Millisecond)
		}
		rec.UpdateTime = timestamppb.New(now)
		if serr := saves.store(uid, rec); serr != nil {
			log.Printf("[CloudSave] get starter-unlock store: %s", redact.Err(serr))
		} else {
			log.Printf("[CloudSave] get: applied starter unlock")
		}
	}
	saves.mu.Unlock()
	if err != nil {
		log.Printf("[CloudSave] get: %s", redact.Err(err))
		return status.Error(codes.Internal, "save record unavailable")
	}
	if rec == nil {
		log.Printf("[CloudSave] get: no record yet -> NOT_FOUND")
		if err := sendEmptyHeaders(ss); err != nil {
			return err
		}
		return notFound("SaveRecord", req.GetName())
	}
	log.Printf("[CloudSave] get: %d keys", len(rec.GetSaveData().GetFields()))
	return ss.SendMsg(rec)
}

func (c *cloudSave) CreateSaveRecord(ctx context.Context, req *toyohrpb.CreateSaveRecordRequest) (*toyohrpb.SaveRecord, error) {
	uid, err := saveCaller(ctx)
	if err != nil {
		return nil, err
	}
	saves.mu.Lock()
	defer saves.mu.Unlock()
	if old, err := saves.load(uid); err == nil && old != nil {
		log.Printf("[CloudSave] create: a record already exists -> ALREADY_EXISTS")
		return nil, status.Error(codes.AlreadyExists, "save record already exists")
	}
	rec := proto.Clone(req.GetSaveRecord()).(*toyohrpb.SaveRecord)
	if rec == nil {
		rec = &toyohrpb.SaveRecord{}
	}
	data := &commonpb.MapValue{Fields: map[string]*commonpb.Value{}}
	mergeSave(data, rec.GetSaveData())
	rec.SaveData = data
	ensureTag(uid, rec)
	applyStarterUnlock(rec)
	now := timestamppb.New(time.Now().UTC())
	rec.Name, rec.CreateTime, rec.UpdateTime = recordName(uid), now, now
	if err := saves.store(uid, rec); err != nil {
		log.Printf("[CloudSave] create: %s", redact.Err(err))
		return nil, status.Error(codes.Internal, "save record not stored")
	}
	log.Printf("[CloudSave] create: %d keys", len(rec.GetSaveData().GetFields()))
	return rec, nil
}

func (c *cloudSave) ValidateSaveRecord(ctx context.Context, req *toyohrpb.ValidateSaveRecordRequest) (*toyohrpb.ValidateSaveRecordResponse, error) {
	if _, err := saveCaller(ctx); err != nil {
		return nil, err
	}
	return &toyohrpb.ValidateSaveRecordResponse{}, nil
}

func (c *cloudSave) WriteSaveRecord(ctx context.Context, req *toyohrpb.WriteSaveRecordRequest) (*toyohrpb.WriteSaveRecordResponse, error) {
	uid, err := saveCaller(ctx)
	if err != nil {
		return nil, err
	}
	saves.mu.Lock()
	defer saves.mu.Unlock()
	rec, err := saves.load(uid)
	if err != nil {
		log.Printf("[CloudSave] write: %s", redact.Err(err))
		return nil, status.Error(codes.Internal, "save record unavailable")
	}
	if rec == nil {
		log.Printf("[CloudSave] write without a record -> NOT_FOUND")
		return nil, status.Error(codes.NotFound, "save record not found")
	}
	if req.GetUpdateTime() != nil && rec.GetUpdateTime() != nil && !req.GetUpdateTime().AsTime().Equal(rec.GetUpdateTime().AsTime()) {
		// ponytail: logged, not refused. The real service's answer to a stale update_time is
		// unmeasured; refusing it blind could lose a player's progress.
		log.Printf("[CloudSave] write: update_time is not the stored one (applied anyway)")
	}
	if rec.SaveData == nil {
		rec.SaveData = &commonpb.MapValue{}
	}
	mergeSave(rec.SaveData, filterWriteSaveData(req))
	ensureTag(uid, rec)
	applyStarterUnlock(rec)
	now := time.Now().UTC()
	if prev := rec.GetUpdateTime().AsTime(); !now.After(prev) {
		now = prev.Add(time.Millisecond) // strictly increasing: it is the client's next token
	}
	rec.UpdateTime = timestamppb.New(now)
	if err := saves.store(uid, rec); err != nil {
		log.Printf("[CloudSave] write: %s", redact.Err(err))
		return nil, status.Error(codes.Internal, "save record not stored")
	}
	log.Printf("[CloudSave] write %s: %d keys changed", lastSeg(req.GetSaveEventType()), len(req.GetSaveRecord().GetSaveData().GetFields()))
	return &toyohrpb.WriteSaveRecordResponse{Timestamp: rec.UpdateTime}, nil
}

func (c *cloudSave) ChangeUserName(ctx context.Context, req *toyohrpb.ChangeUserNameRequest) (*toyohrpb.ChangeUserNameResponse, error) {
	uid, err := saveCaller(ctx)
	if err != nil {
		return nil, err
	}
	saves.mu.Lock()
	defer saves.mu.Unlock()
	rec, err := saves.load(uid)
	if err != nil || rec == nil {
		return nil, status.Error(codes.NotFound, "save record not found")
	}
	tag := ensureTag(uid, rec)
	rec.SaveData.Fields["UserName"] = sv(req.GetUserName())
	now := timestamppb.New(time.Now().UTC())
	rec.UpdateTime = now
	if err := saves.store(uid, rec); err != nil {
		log.Printf("[CloudSave] rename: %s", redact.Err(err))
		return nil, status.Error(codes.Internal, "save record not stored")
	}
	return &toyohrpb.ChangeUserNameResponse{Identifier: tag, Timestamp1: now, Timestamp2: now}, nil
}

func (c *cloudSave) DeleteSaveRecord(ctx context.Context, req *toyohrpb.DeleteSaveRecordRequest) (*toyohrpb.DeleteSaveRecordResponse, error) {
	uid, err := saveCaller(ctx)
	if err != nil {
		return nil, err
	}
	saves.mu.Lock()
	defer saves.mu.Unlock()
	if db := saves.pg(); db != nil {
		if _, err := db.DeleteKeys("cloudsave", []string{uid}); err != nil {
			log.Printf("[CloudSave] delete postgres: %s", redact.Err(err))
			return nil, status.Error(codes.Internal, "save record not deleted")
		}
	}
	p, err := saves.path(uid)
	if err != nil {
		return nil, err
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return nil, status.Error(codes.Internal, "save record not deleted")
	}
	return &toyohrpb.DeleteSaveRecordResponse{}, nil
}
