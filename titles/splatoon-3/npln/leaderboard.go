package npln

// leaderboard — nn.npln.leaderboard.v1.LeaderboardService (BrowseLeaderboard,
// RetrieveQuantileScores) for Splatoon 3 X Battle, Challenges, Eggstra Work, and Splatfest
// rankings. Persisted in Postgres npln.blobs (kind "leaderboards", key "all") or
// leaderboards.json next to NPLN_ROTATION.

import (
	"context"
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

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/openpak/npln/internal/blob"
	commonpb "github.com/openpak/npln/proto/common"
	lbpb "github.com/openpak/npln/proto/leaderboard/v1"
)

type lbEntry struct {
	UID       string    `json:"uid"`
	Nickname  string    `json:"nickname,omitempty"`
	Score     int64     `json:"score"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type leaderboardServer struct {
	lbpb.UnimplementedLeaderboardServiceServer
	mu     sync.Mutex
	file   string
	loaded bool
	charts map[string]map[string]lbEntry // chartKey -> uid -> entry
}

var Leaderboards = newLeaderboardServer()

func newLeaderboardServer() *leaderboardServer {
	return &leaderboardServer{charts: map[string]map[string]lbEntry{}}
}

func (l *leaderboardServer) Reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loaded = false
	l.charts = map[string]map[string]lbEntry{}
}

func (l *leaderboardServer) initLocked() {
	if l.loaded {
		return
	}
	l.loaded = true
	if l.file == "" {
		rot := envOr("NPLN_ROTATION", "rotation.json")
		l.file = filepath.Join(filepath.Dir(rot), "leaderboards.json")
	}
	var b []byte
	var err error
	if db := blob.Default(); db != nil {
		var ok bool
		b, ok, err = db.Get("leaderboards", "all")
		if err == nil && !ok {
			if b, err = os.ReadFile(l.file); err == nil {
				_, err = db.Import("leaderboards", "all", b)
			}
		}
	} else {
		b, err = os.ReadFile(l.file)
	}
	if err == nil {
		_ = json.Unmarshal(b, &l.charts)
	}
	if l.charts == nil {
		l.charts = map[string]map[string]lbEntry{}
	}
}

func (l *leaderboardServer) saveLocked() error {
	b, err := json.MarshalIndent(l.charts, "", " ")
	if err != nil {
		return err
	}
	if db := blob.Default(); db != nil {
		return db.Put("leaderboards", "all", b)
	}
	return writeAtomicFile(l.file, b, ".leaderboards-*.tmp", nil)
}

func normalizeLBChartKey(name string) string {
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

// RecordScore records or improves a player's score on a leaderboard chart.
func (l *leaderboardServer) RecordScore(chartKey, uid, nickname string, score int64) {
	chartKey = normalizeLBChartKey(chartKey)
	uid = strings.TrimSpace(uid)
	if chartKey == "" || uid == "" || score <= 0 {
		return
	}
	now := time.Now().UTC()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.initLocked()
	if l.charts[chartKey] == nil {
		l.charts[chartKey] = map[string]lbEntry{}
	}
	cur, ok := l.charts[chartKey][uid]
	if ok && cur.Score >= score {
		return
	}
	created := cur.CreatedAt
	if created.IsZero() {
		created = now
	}
	l.charts[chartKey][uid] = lbEntry{
		UID:       uid,
		Nickname:  nickname,
		Score:     score,
		CreatedAt: created,
		UpdatedAt: now,
	}
	_ = l.saveLocked()
}

// RecordVerdict updates X Battle, Eggstra Work, Big Run, and Challenge leaderboards from
// completed match verdicts.
func (l *leaderboardServer) RecordVerdict(verdict *commonpb.MapValue) {
	if verdict == nil {
		return
	}
	f := verdict.GetFields()
	if score := f["golden_ikura_num"].GetIntegerValue(); score > 0 {
		mode := strings.TrimSpace(f["coop_mode"].GetStringValue())
		shiftID := strings.TrimSpace(f["shift_id"].GetStringValue())
		if mode != "" && shiftID != "" {
			chart := fmt.Sprintf("categories/%s/seasons/%s", mode, shiftID)
			for _, uid := range collectVerdictUIDs(f) {
				l.RecordScore(chart, uid, "", score)
			}
		}
	}
	if leaguePart := strings.TrimSpace(f["league_part_id"].GetStringValue()); leaguePart != "" {
		if score := f["est_mmr_team1"].GetIntegerValue(); score > 0 {
			for _, uid := range collectVerdictUIDs(f) {
				l.RecordScore("categories/League/seasons/"+lastSeg(leaguePart), uid, "", score)
			}
		}
	}
}

func (l *leaderboardServer) sortedEntriesLocked(chartKey string) []lbEntry {
	m := l.charts[chartKey]
	if len(m) == 0 {
		return nil
	}
	out := make([]lbEntry, 0, len(m))
	for _, e := range m {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.Before(out[j].UpdatedAt)
		}
		return out[i].UID < out[j].UID
	})
	return out
}

func (l *leaderboardServer) BrowseLeaderboard(ctx context.Context, req *lbpb.BrowseLeaderboardRequest) (*lbpb.BrowseLeaderboardResponse, error) {
	if callerUID(ctx) == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	tenant := tenantFromCtx(ctx)
	chartKey := normalizeLBChartKey(req.GetName())

	l.mu.Lock()
	l.initLocked()
	entries := l.sortedEntriesLocked(chartKey)
	l.mu.Unlock()

	total := int64(len(entries))
	if total == 0 {
		return &lbpb.BrowseLeaderboardResponse{}, nil
	}

	limit := 100
	offset := 0
	switch {
	case req.GetTop() != nil:
		if req.GetTop().GetLimit() > 0 && int(req.GetTop().GetLimit()) < limit {
			limit = int(req.GetTop().GetLimit())
		}
		if req.GetTop().GetOffset() > 0 {
			offset = int(req.GetTop().GetOffset())
		}
	case req.GetRange() != nil:
		if req.GetRange().GetLimit() > 0 && int(req.GetRange().GetLimit()) < limit {
			limit = int(req.GetRange().GetLimit())
		}
		if req.GetRange().GetOffset() > 0 {
			offset = int(req.GetRange().GetOffset())
		}
	case req.GetAround() != nil:
		if req.GetAround().GetLimit() > 0 && int(req.GetAround().GetLimit()) < limit {
			limit = int(req.GetAround().GetLimit())
		}
		wantUID := lastSeg(req.GetAround().GetHolder())
		for i, e := range entries {
			if e.UID == wantUID {
				offset = i - limit/2
				if offset < 0 {
					offset = 0
				}
				break
			}
		}
	}

	if offset >= len(entries) {
		return &lbpb.BrowseLeaderboardResponse{}, nil
	}
	end := offset + limit
	if end > len(entries) {
		end = len(entries)
	}

	// Precompute tied ranks.
	tiedRanks := make([]int64, len(entries))
	for i := range entries {
		if i > 0 && entries[i].Score == entries[i-1].Score {
			tiedRanks[i] = tiedRanks[i-1]
		} else {
			tiedRanks[i] = int64(i + 1)
		}
	}

	out := make([]*lbpb.RankScore, 0, end-offset)
	for i := offset; i < end; i++ {
		e := entries[i]
		rank := int64(i + 1)
		out = append(out, &lbpb.RankScore{
			Name: fmt.Sprintf("%s/%s/scores/%s", tenant, chartKey, e.UID),
			Holders: []*lbpb.Holder{{
				Name:     tenant + "/holders/" + e.UID,
				User:     tenant + "/users/" + e.UID,
				ShortId:  shortIDForUID(e.UID),
				Nickname: e.Nickname,
			}},
			Chart:      tenant + "/" + chartKey,
			Season:     tenant + "/" + chartKey,
			Score:      e.Score,
			CreateTime: timestamppb.New(e.CreatedAt),
			UpdateTime: timestamppb.New(e.UpdatedAt),
			RecordTime: timestamppb.New(e.UpdatedAt),
			Rank:       rank,
			TiedRank:   tiedRanks[i],
			TotalCount: total,
		})
	}
	log.Printf("[Leaderboard] BrowseLeaderboard %s -> %d/%d", chartKey, len(out), total)
	return &lbpb.BrowseLeaderboardResponse{RankScores: out}, nil
}

func (l *leaderboardServer) RetrieveQuantileScores(ctx context.Context, req *lbpb.RetrieveQuantileScoresRequest) (*lbpb.RetrieveQuantileScoresResponse, error) {
	if callerUID(ctx) == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	tenant := tenantFromCtx(ctx)
	chartKey := normalizeLBChartKey(req.GetName())

	l.mu.Lock()
	l.initLocked()
	entries := l.sortedEntriesLocked(chartKey)
	l.mu.Unlock()

	now := timestamppb.New(time.Now().UTC())
	out := make([]*lbpb.QuantileScore, 0, len(req.GetQuantiles()))
	for i, q := range req.GetQuantiles() {
		qf := q.GetQuantile()
		var score int64
		if len(entries) > 0 {
			// Quantile in [0, 1] (top fraction): 0.05 = top 5%.
			frac := qf
			if frac > 1 {
				frac = frac / 100.0
			}
			if frac < 0 {
				frac = 0
			}
			if frac > 1 {
				frac = 1
			}
			idx := int(math.Floor(frac * float64(len(entries)-1)))
			if idx >= len(entries) {
				idx = len(entries) - 1
			}
			score = entries[idx].Score
		}
		name := q.GetName()
		if name == "" {
			name = fmt.Sprintf("%s/%s/quantiles/%d", tenant, chartKey, i)
		}
		out = append(out, &lbpb.QuantileScore{
			Name:       name,
			Quantile:   qf,
			Score:      score,
			UpdateTime: now,
		})
	}
	return &lbpb.RetrieveQuantileScoresResponse{QuantileScores: out}, nil
}

func (l *leaderboardServer) eraseUsers(set map[string]bool) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.initLocked()
	removed := 0
	for _, m := range l.charts {
		for u := range set {
			if _, ok := m[u]; ok {
				delete(m, u)
				removed++
			}
		}
	}
	if removed == 0 {
		return 0, nil
	}
	if err := l.saveLocked(); err != nil {
		return 0, err
	}
	return removed, nil
}

// LeaderboardEntryView is a zero-PII public ranking row for /api/v1/leaderboards.json.
type LeaderboardEntryView struct {
	Rank      int64     `json:"rank"`
	TiedRank  int64     `json:"tied_rank"`
	Score     int64     `json:"score"`
	Nickname  string    `json:"nickname,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// LeaderboardChartView summarizes one Splatoon 3 leaderboard chart.
type LeaderboardChartView struct {
	Chart      string                 `json:"chart"`
	TotalCount int64                  `json:"total_count"`
	Top        []LeaderboardEntryView `json:"top"`
}

// View returns all leaderboard charts sorted by chart name, capped to topN rows per chart.
func (l *leaderboardServer) View(topN int) []LeaderboardChartView {
	if topN <= 0 {
		topN = 100
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.initLocked()
	keys := make([]string, 0, len(l.charts))
	for k := range l.charts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]LeaderboardChartView, 0, len(keys))
	for _, k := range keys {
		entries := l.sortedEntriesLocked(k)
		if len(entries) == 0 {
			continue
		}
		limit := len(entries)
		if limit > topN {
			limit = topN
		}
		rows := make([]LeaderboardEntryView, 0, limit)
		var tiedRank int64
		for i := 0; i < limit; i++ {
			if i == 0 || entries[i].Score != entries[i-1].Score {
				tiedRank = int64(i + 1)
			}
			rows = append(rows, LeaderboardEntryView{
				Rank:      int64(i + 1),
				TiedRank:  tiedRank,
				Score:     entries[i].Score,
				Nickname:  entries[i].Nickname,
				UpdatedAt: entries[i].UpdatedAt.UTC(),
			})
		}
		out = append(out, LeaderboardChartView{
			Chart:      k,
			TotalCount: int64(len(entries)),
			Top:        rows,
		})
	}
	return out
}
