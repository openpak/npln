package plateup

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	emit "github.com/openpak/rewards-emit"

	host "github.com/openpak/npln"
	"github.com/openpak/npln/internal/blob"
	commonpb "github.com/openpak/npln/proto/common"
	"github.com/openpak/npln/titles/plateup/lbpb"
	"github.com/openpak/npln/titles/stardew-valley/npln"
)

const (
	// RewardsLeaderboardMetric is emitted when a player posts a first score or beats
	// their previous fastest time on a PlateUp! weekly speedrun leaderboard.
	RewardsLeaderboardMetric = "leaderboard_new_best.plateup"

	lbBlobKind         = "plateup_leaderboards"
	lbBlobKey          = "all"
	maxDisplayNameRune = 64
	defaultBrowseLimit = 100
	maxBrowseLimit     = 300
	// orderAscending matches PlateUp!'s LeaderboardSnapshot score order (1 = lower ms is faster).
	orderAscending int32 = 1
)

type holderRecord struct {
	UID         string          `json:"uid"`
	DisplayName string          `json:"display_name,omitempty"`
	FieldsJSON  json.RawMessage `json:"fields,omitempty"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
}

type scoreRecord struct {
	UID        string          `json:"uid"`
	Score      int64           `json:"score"`
	FieldsJSON json.RawMessage `json:"fields,omitempty"`
	CreatedAt  time.Time       `json:"created_at"`
	UpdatedAt  time.Time       `json:"updated_at"`
}

type lbStoreData struct {
	Holders map[string]holderRecord            `json:"holders"`
	Charts  map[string]map[string]scoreRecord  `json:"charts"` // chartKey -> uid -> score
}

// LeaderboardServer serves nn.npln.leaderboard.v1.LeaderboardService for PlateUp!
// (UpdateHolder, RegisterScore, BrowseLeaderboard). Speedrun scores are stored in
// milliseconds and ranked ascending (lowest time is rank 1).
type LeaderboardServer struct {
	lbpb.UnimplementedLeaderboardServiceServer

	mu         sync.Mutex
	file       string
	loaded     bool
	disableDB  bool
	holders    map[string]holderRecord
	charts     map[string]map[string]scoreRecord
	rewards    *emit.Client
	callerFn   func(context.Context) string
	tenantFn   func(context.Context) string
	baasFn     func(uid string) string
	nowFn      func() time.Time
}

// Leaderboards is the process-wide PlateUp! leaderboard store.
var Leaderboards = NewLeaderboardServer()

// NewLeaderboardServer returns an initialized LeaderboardServer backed by Postgres
// npln.blobs (when NPLN_DATABASE_URL is configured) or plateup_leaderboards.json.
func NewLeaderboardServer() *LeaderboardServer {
	return &LeaderboardServer{
		holders:  map[string]holderRecord{},
		charts:   map[string]map[string]scoreRecord{},
		callerFn: npln.CallerUID,
		tenantFn: npln.TenantFromCtx,
		baasFn:   npln.BaasOf,
		nowFn:    func() time.Time { return time.Now().UTC() },
	}
}

func init() {
	host.RegisterEraser(func(_ context.Context, uids []string) (int, error) {
		set := make(map[string]bool, len(uids))
		for _, u := range uids {
			set[u] = true
		}
		return Leaderboards.EraseUsers(set)
	})
}

func (l *LeaderboardServer) now() time.Time {
	if l.nowFn != nil {
		return l.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (l *LeaderboardServer) caller(ctx context.Context) string {
	if l.callerFn != nil {
		return l.callerFn(ctx)
	}
	return npln.CallerUID(ctx)
}

func (l *LeaderboardServer) tenant(ctx context.Context) string {
	if l.tenantFn != nil {
		if t := l.tenantFn(ctx); t != "" {
			return t
		}
	}
	return DefaultTenant
}

func (l *LeaderboardServer) baasOf(uid string) string {
	if l.baasFn != nil {
		return l.baasFn(uid)
	}
	return npln.BaasOf(uid)
}

func (l *LeaderboardServer) rewardsClient() *emit.Client {
	if l.rewards != nil {
		return l.rewards
	}
	l.rewards = emit.FromEnv("npln-plateup")
	return l.rewards
}

func (l *LeaderboardServer) defaultFilePath() string {
	if dir := os.Getenv("NPLN_STATE_DIR"); dir != "" {
		return filepath.Join(dir, "plateup_leaderboards.json")
	}
	if st, err := os.Stat("/app/state"); err == nil && st.IsDir() {
		return "/app/state/plateup_leaderboards.json"
	}
	return "plateup_leaderboards.json"
}

func (l *LeaderboardServer) initLocked() {
	if l.loaded {
		return
	}
	l.loaded = true
	if l.file == "" {
		l.file = l.defaultFilePath()
	}
	var raw []byte
	var err error
	if !l.disableDB {
		if db := blob.Default(); db != nil {
			var ok bool
			raw, ok, err = db.Get(lbBlobKind, lbBlobKey)
			if err == nil && !ok {
				if raw, err = os.ReadFile(l.file); err == nil {
					_, err = db.Import(lbBlobKind, lbBlobKey, raw)
				}
			}
		} else {
			raw, err = os.ReadFile(l.file)
		}
	} else {
		raw, err = os.ReadFile(l.file)
	}
	if err == nil && len(raw) > 0 {
		var d lbStoreData
		if json.Unmarshal(raw, &d) == nil {
			if d.Holders != nil {
				l.holders = d.Holders
			}
			if d.Charts != nil {
				l.charts = d.Charts
			}
		}
	}
	if l.holders == nil {
		l.holders = map[string]holderRecord{}
	}
	if l.charts == nil {
		l.charts = map[string]map[string]scoreRecord{}
	}
}

func (l *LeaderboardServer) saveLocked() error {
	b, err := json.MarshalIndent(lbStoreData{Holders: l.holders, Charts: l.charts}, "", " ")
	if err != nil {
		return err
	}
	if !l.disableDB {
		if db := blob.Default(); db != nil {
			return db.Put(lbBlobKind, lbBlobKey, b)
		}
	}
	if l.file == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(l.file), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(l.file), ".plateup-lb-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, l.file); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func shortIDForUID(uid string) int64 {
	sum := sha256.Sum256([]byte("plateup-short-id:" + uid))
	v := int64(binary.BigEndian.Uint64(sum[:8]) & 0x7fffffffffffffff)
	if v == 0 {
		v = 1
	}
	return v
}

func trimRunes(s string, max int) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	out := make([]rune, 0, max)
	for _, r := range s {
		if len(out) >= max {
			break
		}
		out = append(out, r)
	}
	return string(out)
}

func marshalMapValue(mv *commonpb.MapValue) json.RawMessage {
	if mv == nil || len(mv.GetFields()) == 0 {
		return nil
	}
	b, err := protojson.Marshal(mv)
	if err != nil {
		return nil
	}
	return b
}

func unmarshalMapValue(raw json.RawMessage) *commonpb.MapValue {
	if len(raw) == 0 {
		return nil
	}
	var mv commonpb.MapValue
	if err := protojson.Unmarshal(raw, &mv); err != nil {
		return nil
	}
	return &mv
}

// resolveHolderUID extracts a holder UID from a resource name such as
// "tenants/current/holders/default", "tenants/t-.../holders/u-...", or bare "u-...".
func resolveHolderUID(raw, callerUID string) string {
	s := strings.TrimSpace(raw)
	if s == "" || s == "default" || s == "current" {
		return callerUID
	}
	if i := strings.LastIndexByte(s, '/'); i >= 0 {
		s = s[i+1:]
	}
	if s == "" || s == "default" || s == "current" {
		return callerUID
	}
	return s
}

// normalizeChartKey extracts "categories/<cat>/seasons/<season>" from a Browse or RegisterScore
// resource name, stripping the leading "tenants/<t>/" and any trailing "/scoreHolders/<id>".
func normalizeChartKey(name string) string {
	s := strings.Trim(strings.TrimSpace(name), "/")
	if strings.HasPrefix(s, "tenants/") {
		parts := strings.SplitN(s, "/", 3)
		if len(parts) < 3 {
			return ""
		}
		s = parts[2]
	}
	if i := strings.Index(s, "/scoreHolders/"); i >= 0 {
		s = s[:i]
	}
	return strings.Trim(s, "/")
}

func holderProto(tenant string, h holderRecord) *lbpb.Holder {
	return &lbpb.Holder{
		Name:        tenant + "/holders/" + h.UID,
		ShortId:     shortIDForUID(h.UID),
		DisplayName: h.DisplayName,
		Fields:      unmarshalMapValue(h.FieldsJSON),
		User:        tenant + "/users/" + h.UID,
		HolderId:    h.UID,
		CreateTime:  timestamppb.New(h.CreatedAt),
		UpdateTime:  timestamppb.New(h.UpdatedAt),
	}
}

// UpdateHolder implements nn.npln.leaderboard.v1.LeaderboardService/UpdateHolder.
func (l *LeaderboardServer) UpdateHolder(ctx context.Context, req *lbpb.UpdateHolderRequest) (*lbpb.Holder, error) {
	uid := l.caller(ctx)
	if uid == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	tenant := l.tenant(ctx)
	in := req.GetHolder()
	if in == nil {
		return nil, status.Error(codes.InvalidArgument, "holder is required")
	}
	targetUID := resolveHolderUID(in.GetName(), uid)
	if targetUID != uid {
		return nil, status.Error(codes.PermissionDenied, "cannot update another player's holder")
	}

	updateDisplay := false
	updateFields := false
	paths := req.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		updateDisplay = true
		updateFields = in.GetFields() != nil
	} else {
		for _, p := range paths {
			switch p {
			case "display_name":
				updateDisplay = true
			case "fields":
				updateFields = true
			}
		}
	}

	now := l.now()
	l.mu.Lock()
	l.initLocked()
	rec, ok := l.holders[uid]
	if !ok {
		rec = holderRecord{UID: uid, CreatedAt: now}
	}
	if updateDisplay {
		rec.DisplayName = trimRunes(in.GetDisplayName(), maxDisplayNameRune)
	}
	if updateFields {
		rec.FieldsJSON = marshalMapValue(in.GetFields())
	}
	rec.UpdatedAt = now
	l.holders[uid] = rec
	if err := l.saveLocked(); err != nil {
		log.Printf("[PlateUp LB] save holder failed: %v", err)
	}
	l.mu.Unlock()

	log.Printf("[PlateUp LB] UpdateHolder uid=%s", shortSeg(uid))
	return holderProto(tenant, rec), nil
}

// sortedEntriesLocked returns all score records for chartKey sorted ASCENDING (lowest ms = rank 1).
func (l *LeaderboardServer) sortedEntriesLocked(chartKey string) []scoreRecord {
	m := l.charts[chartKey]
	if len(m) == 0 {
		return nil
	}
	out := make([]scoreRecord, 0, len(m))
	for _, r := range m {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score < out[j].Score
		}
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.Before(out[j].UpdatedAt)
		}
		return out[i].UID < out[j].UID
	})
	return out
}

func computeTiedRanks(entries []scoreRecord) []int32 {
	tied := make([]int32, len(entries))
	for i := range entries {
		if i > 0 && entries[i].Score == entries[i-1].Score {
			tied[i] = tied[i-1]
		} else {
			tied[i] = int32(i + 1)
		}
	}
	return tied
}

func (l *LeaderboardServer) scoreProtoLocked(tenant, chartKey string, rec scoreRecord, rank, tiedRank int32) *lbpb.Score {
	h, ok := l.holders[rec.UID]
	if !ok {
		h = holderRecord{UID: rec.UID, CreatedAt: rec.CreatedAt, UpdatedAt: rec.UpdatedAt}
	}
	return &lbpb.Score{
		Name:       fmt.Sprintf("%s/%s/scoreHolders/%s", tenant, chartKey, rec.UID),
		Holder:     tenant + "/holders/" + rec.UID,
		Score:      rec.Score,
		ScoreId:    rec.UID,
		Fields:     unmarshalMapValue(rec.FieldsJSON),
		UpdateTime: timestamppb.New(rec.UpdatedAt),
		HolderData: holderProto(tenant, h),
		Rank: &lbpb.Rank{
			Rank:     rank,
			TiedRank: tiedRank,
		},
	}
}

// RegisterScore implements nn.npln.leaderboard.v1.LeaderboardService/RegisterScore.
func (l *LeaderboardServer) RegisterScore(ctx context.Context, req *lbpb.RegisterScoreRequest) (*lbpb.Score, error) {
	uid := l.caller(ctx)
	if uid == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	tenant := l.tenant(ctx)
	in := req.GetScore()
	if in == nil {
		return nil, status.Error(codes.InvalidArgument, "score is required")
	}
	scoreVal := in.GetScore()
	if scoreVal <= 0 {
		return nil, status.Error(codes.InvalidArgument, "score must be positive")
	}
	chartKey := normalizeChartKey(in.GetName())
	if chartKey == "" {
		return nil, status.Error(codes.InvalidArgument, "score.name must include category and season")
	}
	if in.GetHolder() != "" && resolveHolderUID(in.GetHolder(), uid) != uid {
		return nil, status.Error(codes.PermissionDenied, "cannot submit score for another player")
	}
	if idx := strings.Index(in.GetName(), "/scoreHolders/"); idx >= 0 {
		if target := resolveHolderUID(in.GetName()[idx+len("/scoreHolders/"):], uid); target != uid {
			return nil, status.Error(codes.PermissionDenied, "cannot submit score for another player")
		}
	}

	now := l.now()
	newBest := false

	l.mu.Lock()
	l.initLocked()
	if l.charts[chartKey] == nil {
		l.charts[chartKey] = map[string]scoreRecord{}
	}
	cur, existed := l.charts[chartKey][uid]
	// PlateUp! speedrun scores are milliseconds: lower is faster (better).
	isFaster := !existed || scoreVal < cur.Score
	if isFaster || req.GetAllowOverwrite() {
		created := cur.CreatedAt
		if created.IsZero() {
			created = now
		}
		cur = scoreRecord{
			UID:        uid,
			Score:      scoreVal,
			FieldsJSON: marshalMapValue(in.GetFields()),
			CreatedAt:  created,
			UpdatedAt:  now,
		}
		l.charts[chartKey][uid] = cur
		newBest = isFaster
		if err := l.saveLocked(); err != nil {
			log.Printf("[PlateUp LB] save score failed: %v", err)
		}
	}
	entries := l.sortedEntriesLocked(chartKey)
	tied := computeTiedRanks(entries)
	var rank, tiedRank int32
	for i, e := range entries {
		if e.UID == uid {
			rank = int32(i + 1)
			tiedRank = tied[i]
			break
		}
	}
	resp := l.scoreProtoLocked(tenant, chartKey, cur, rank, tiedRank)
	l.mu.Unlock()

	if newBest {
		if rw := l.rewardsClient(); rw.Enabled() {
			if baas := l.baasOf(uid); baas != "" {
				rw.Event(emit.Event{
					ID:     fmt.Sprintf("lb:plateup:%s:%s:%d", chartKey, baas, cur.Score),
					Metric: RewardsLeaderboardMetric,
					Player: &emit.Identity{Namespace: "switch", Subject: baas},
				})
			}
		}
	}

	log.Printf("[PlateUp LB] RegisterScore chart=%s score=%d rank=%d new_best=%v", chartKey, cur.Score, rank, newBest)
	return resp, nil
}

// BrowseLeaderboard implements nn.npln.leaderboard.v1.LeaderboardService/BrowseLeaderboard.
func (l *LeaderboardServer) BrowseLeaderboard(ctx context.Context, req *lbpb.BrowseLeaderboardRequest) (*lbpb.BrowseLeaderboardResponse, error) {
	uid := l.caller(ctx)
	if uid == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	tenant := l.tenant(ctx)
	chartKey := normalizeChartKey(req.GetName())
	if chartKey == "" {
		return nil, status.Error(codes.InvalidArgument, "name is required")
	}

	now := l.now()
	l.mu.Lock()
	l.initLocked()
	entries := l.sortedEntriesLocked(chartKey)
	tied := computeTiedRanks(entries)
	total := int32(len(entries))

	var scores []*lbpb.Score
	hasNext := false
	hasPrev := false

	switch cond := req.GetCondition().(type) {
	case *lbpb.BrowseLeaderboardRequest_Users:
		want := make(map[string]bool, len(cond.Users.GetHolders()))
		for _, h := range cond.Users.GetHolders() {
			if u := resolveHolderUID(h, uid); u != "" {
				want[u] = true
			}
		}
		if len(want) == 0 {
			want[uid] = true
		}
		for i, e := range entries {
			if want[e.UID] {
				scores = append(scores, l.scoreProtoLocked(tenant, chartKey, e, int32(i+1), tied[i]))
			}
		}

	case *lbpb.BrowseLeaderboardRequest_Around:
		limit := clampLimit(cond.Around.GetLimit())
		wantUID := resolveHolderUID(cond.Around.GetHolder(), uid)
		center := -1
		for i, e := range entries {
			if e.UID == wantUID {
				center = i
				break
			}
		}
		if center >= 0 {
			start := center - limit/2
			if start < 0 {
				start = 0
			}
			end := start + limit
			if end > len(entries) {
				end = len(entries)
			}
			hasPrev = start > 0
			hasNext = end < len(entries)
			scores = make([]*lbpb.Score, 0, end-start)
			for i := start; i < end; i++ {
				scores = append(scores, l.scoreProtoLocked(tenant, chartKey, entries[i], int32(i+1), tied[i]))
			}
		}

	case *lbpb.BrowseLeaderboardRequest_Range:
		limit := clampLimit(cond.Range.GetLimit())
		offset := int(cond.Range.GetOffset())
		if offset < 0 {
			offset = 0
		}
		if cond.Range.GetPageToken() != "" {
			if n, err := strconv.Atoi(cond.Range.GetPageToken()); err == nil && n >= 0 {
				offset = n
			}
		}
		if offset < len(entries) {
			end := offset + limit
			if end > len(entries) {
				end = len(entries)
			}
			hasPrev = offset > 0
			hasNext = end < len(entries)
			scores = make([]*lbpb.Score, 0, end-offset)
			for i := offset; i < end; i++ {
				scores = append(scores, l.scoreProtoLocked(tenant, chartKey, entries[i], int32(i+1), tied[i]))
			}
		}

	default:
		end := defaultBrowseLimit
		if end > len(entries) {
			end = len(entries)
		}
		hasNext = end < len(entries)
		scores = make([]*lbpb.Score, 0, end)
		for i := 0; i < end; i++ {
			scores = append(scores, l.scoreProtoLocked(tenant, chartKey, entries[i], int32(i+1), tied[i]))
		}
	}
	l.mu.Unlock()

	lb := &lbpb.Leaderboard{
		Name:            tenant + "/" + chartKey,
		Scores:          scores,
		UpdateTime:      timestamppb.New(now),
		TotalScoreCount: total,
		HasNextPage:     hasNext,
		HasPreviousPage: hasPrev,
		Order:           orderAscending,
	}
	log.Printf("[PlateUp LB] BrowseLeaderboard chart=%s -> %d/%d", chartKey, len(scores), total)
	return &lbpb.BrowseLeaderboardResponse{Leaderboard: lb}, nil
}

func clampLimit(v int32) int {
	if v <= 0 {
		return defaultBrowseLimit
	}
	if int(v) > maxBrowseLimit {
		return maxBrowseLimit
	}
	return int(v)
}

func shortSeg(s string) string {
	if len(s) <= 8 {
		return s
	}
	return s[:8]
}

// EraseUsers removes all holder profiles and leaderboard entries for the given NPLN user IDs.
func (l *LeaderboardServer) EraseUsers(set map[string]bool) (int, error) {
	if len(set) == 0 {
		return 0, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.initLocked()
	removed := 0
	for u := range set {
		if _, ok := l.holders[u]; ok {
			delete(l.holders, u)
			removed++
		}
	}
	for chart, m := range l.charts {
		for u := range set {
			if _, ok := m[u]; ok {
				delete(m, u)
				removed++
			}
		}
		if len(m) == 0 {
			delete(l.charts, chart)
		}
	}
	if removed == 0 {
		return 0, nil
	}
	if err := l.saveLocked(); err != nil {
		return removed, err
	}
	return removed, nil
}

// LeaderboardEntryView is a zero-PII public ranking row for GET /api/v1/leaderboards.json.
type LeaderboardEntryView struct {
	Rank        int32     `json:"rank"`
	TiedRank    int32     `json:"tied_rank"`
	ScoreMs     int64     `json:"score_ms"`
	DisplayName string    `json:"display_name,omitempty"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// LeaderboardChartView summarizes one PlateUp! speedrun leaderboard chart.
type LeaderboardChartView struct {
	Chart      string                 `json:"chart"`
	Order      string                 `json:"order"`
	TotalCount int                    `json:"total_count"`
	Top        []LeaderboardEntryView `json:"top"`
}

// View returns all leaderboard charts sorted by chart name, capped to topN rows per chart.
func (l *LeaderboardServer) View(topN int) []LeaderboardChartView {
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
		tied := computeTiedRanks(entries)
		limit := len(entries)
		if limit > topN {
			limit = topN
		}
		rows := make([]LeaderboardEntryView, 0, limit)
		for i := 0; i < limit; i++ {
			e := entries[i]
			rows = append(rows, LeaderboardEntryView{
				Rank:        int32(i + 1),
				TiedRank:    tied[i],
				ScoreMs:     e.Score,
				DisplayName: l.holders[e.UID].DisplayName,
				UpdatedAt:   e.UpdatedAt.UTC(),
			})
		}
		out = append(out, LeaderboardChartView{
			Chart:      k,
			Order:      "asc",
			TotalCount: len(entries),
			Top:        rows,
		})
	}
	return out
}

func serveLeaderboards(w http.ResponseWriter, r *http.Request) {
	topN := 100
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= maxBrowseLimit {
			topN = n
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"title":        "plateup",
		"leaderboards": Leaderboards.View(topN),
	})
}
