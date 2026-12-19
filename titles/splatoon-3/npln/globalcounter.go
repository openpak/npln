package npln

// globalcounter — nn.npln.globalcounter.v1.GlobalCounterService (GetSeason) for Splatoon 3
// Big Run global Golden Egg totals and Grand Run community counters.
// Persisted in Postgres npln.blobs (kind "global_counters", key "all") or globalcounters.json.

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

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/openpak/npln/internal/blob"
	commonpb "github.com/openpak/npln/proto/common"
	gcpb "github.com/openpak/npln/proto/globalcounter/v1"
)

type gcSeasonRec struct {
	Count     int64           `json:"count"`
	Holders   map[string]bool `json:"holders,omitempty"`
	StartTime time.Time       `json:"start_time,omitempty"`
	EndTime   time.Time       `json:"end_time,omitempty"`
	UpdatedAt time.Time       `json:"updated_at,omitempty"`
}

type globalCounterServer struct {
	gcpb.UnimplementedGlobalCounterServiceServer
	mu      sync.Mutex
	file    string
	loaded  bool
	seasons map[string]*gcSeasonRec // normalized season key -> record
}

var GlobalCounters = newGlobalCounterServer()

func newGlobalCounterServer() *globalCounterServer {
	return &globalCounterServer{seasons: map[string]*gcSeasonRec{}}
}

func (g *globalCounterServer) Reset() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.loaded = false
	g.seasons = map[string]*gcSeasonRec{}
}

func (g *globalCounterServer) initLocked() {
	if g.loaded {
		return
	}
	g.loaded = true
	if g.file == "" {
		rot := envOr("NPLN_ROTATION", "rotation.json")
		g.file = filepath.Join(filepath.Dir(rot), "globalcounters.json")
	}
	var b []byte
	var err error
	if db := blob.Default(); db != nil {
		var ok bool
		b, ok, err = db.Get("global_counters", "all")
		if err == nil && !ok {
			if b, err = os.ReadFile(g.file); err == nil {
				_, err = db.Import("global_counters", "all", b)
			}
		}
	} else {
		b, err = os.ReadFile(g.file)
	}
	if err == nil {
		_ = json.Unmarshal(b, &g.seasons)
	}
	if g.seasons == nil {
		g.seasons = map[string]*gcSeasonRec{}
	}
}

func (g *globalCounterServer) saveLocked() error {
	b, err := json.MarshalIndent(g.seasons, "", " ")
	if err != nil {
		return err
	}
	if db := blob.Default(); db != nil {
		return db.Put("global_counters", "all", b)
	}
	return writeAtomicFile(g.file, b, ".globalcounters-*.tmp", nil)
}

func normalizeGCKey(name string) string {
	s := strings.TrimSpace(name)
	s = strings.TrimPrefix(s, Tenant+"/")
	s = strings.TrimPrefix(s, "tenants/current/")
	if strings.HasPrefix(s, "tenants/") {
		if parts := strings.SplitN(s, "/", 3); len(parts) == 3 {
			s = parts[2]
		}
	}
	return strings.Trim(s, "/")
}

// Add adds delta to a global counter season and tracks unique contributors.
func (g *globalCounterServer) Add(seasonKey string, delta int64, uids []string) {
	seasonKey = normalizeGCKey(seasonKey)
	if seasonKey == "" || delta <= 0 {
		return
	}
	now := time.Now().UTC()
	g.mu.Lock()
	defer g.mu.Unlock()
	g.initLocked()
	rec := g.seasons[seasonKey]
	if rec == nil {
		rec = &gcSeasonRec{Holders: map[string]bool{}, StartTime: now, EndTime: now.Add(30 * 24 * time.Hour)}
		g.seasons[seasonKey] = rec
	}
	if rec.Holders == nil {
		rec.Holders = map[string]bool{}
	}
	rec.Count += delta
	for _, u := range uids {
		if u != "" {
			rec.Holders[u] = true
		}
	}
	rec.UpdatedAt = now
	_ = g.saveLocked()
}

// RecordVerdict feeds Big Run Golden Egg totals into the global counter.
func (g *globalCounterServer) RecordVerdict(verdict *commonpb.MapValue) {
	if verdict == nil {
		return
	}
	f := verdict.GetFields()
	eggs := f["golden_ikura_num"].GetIntegerValue()
	if eggs <= 0 {
		return
	}
	mode := strings.TrimSpace(f["coop_mode"].GetStringValue())
	if !strings.EqualFold(mode, "BigRun") {
		return
	}
	shiftID := strings.TrimSpace(f["shift_id"].GetStringValue())
	if shiftID == "" {
		shiftID = "current"
	}
	g.Add("counters/BigRun/seasons/"+shiftID, eggs, collectVerdictUIDs(f))
}

func (g *globalCounterServer) GetSeason(ctx context.Context, req *gcpb.GetSeasonRequest) (*gcpb.Season, error) {
	if callerUID(ctx) == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	tenant := tenantFromCtx(ctx)
	key := normalizeGCKey(req.GetName())
	if key == "" {
		return nil, status.Error(codes.InvalidArgument, "missing counter season name")
	}

	g.mu.Lock()
	g.initLocked()
	rec := g.seasons[key]
	var count, holders int64
	var start, end time.Time
	if rec != nil {
		count = rec.Count
		holders = int64(len(rec.Holders))
		start, end = rec.StartTime, rec.EndTime
	}
	g.mu.Unlock()

	now := time.Now().UTC()
	if start.IsZero() {
		start = now.Add(-24 * time.Hour)
	}
	if end.IsZero() {
		end = now.Add(7 * 24 * time.Hour)
	}
	log.Printf("[GlobalCounter] GetSeason %s -> count=%d holders=%d", key, count, holders)
	return &gcpb.Season{
		Name:        tenant + "/" + key,
		Count:       count,
		HolderCount: holders,
		StartTime:   timestamppb.New(start),
		EndTime:     timestamppb.New(end),
		Field_8:     wrapperspb.Bool(true),
		Field_9:     wrapperspb.Bool(false),
	}, nil
}

func (g *globalCounterServer) eraseUsers(set map[string]bool) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.initLocked()
	removed := 0
	for _, rec := range g.seasons {
		if rec == nil || len(rec.Holders) == 0 {
			continue
		}
		for u := range set {
			if rec.Holders[u] {
				delete(rec.Holders, u)
				removed++
			}
		}
	}
	if removed == 0 {
		return 0, nil
	}
	if err := g.saveLocked(); err != nil {
		return 0, err
	}
	return removed, nil
}

// GlobalCounterView is a zero-PII summary of one Big Run / community global counter season.
type GlobalCounterView struct {
	Season      string    `json:"season"`
	Count       int64     `json:"count"`
	HolderCount int64     `json:"holder_count"`
	StartTime   time.Time `json:"start_time,omitempty"`
	EndTime     time.Time `json:"end_time,omitempty"`
	UpdatedAt   time.Time `json:"updated_at,omitempty"`
}

// View returns all global counter seasons sorted by season key.
func (g *globalCounterServer) View() []GlobalCounterView {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.initLocked()
	keys := make([]string, 0, len(g.seasons))
	for k := range g.seasons {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]GlobalCounterView, 0, len(keys))
	for _, k := range keys {
		rec := g.seasons[k]
		if rec == nil {
			continue
		}
		out = append(out, GlobalCounterView{
			Season:      k,
			Count:       rec.Count,
			HolderCount: int64(len(rec.Holders)),
			StartTime:   rec.StartTime.UTC(),
			EndTime:     rec.EndTime.UTC(),
			UpdatedAt:   rec.UpdatedAt.UTC(),
		})
	}
	return out
}
