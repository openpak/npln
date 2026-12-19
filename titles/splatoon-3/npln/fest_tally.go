package npln

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	emit "github.com/openpak/rewards-emit"

	commonpb "github.com/openpak/npln/proto/common"
	toyohrpb "github.com/openpak/npln/proto/toyohr/v1"
)

type festBreakingRec struct {
	ID      string   `json:"id"`
	Team    string   `json:"team"`
	Winners []string `json:"winners"`
	Kind    string   `json:"kind"` // e.g. "10x", "100x", "333x"
}

type festTallyRec struct {
	SeenMatches   map[string]bool   `json:"seen_matches,omitempty"`
	TeamMatches   map[string]int64  `json:"team_matches,omitempty"`
	TeamWins      map[string]int64  `json:"team_wins,omitempty"`
	PlayerMatches map[string]int64  `json:"player_matches,omitempty"`
	PlayerTeam    map[string]string `json:"player_team,omitempty"`
	PlayerBaas    map[string]string `json:"player_baas,omitempty"`
	BreakingNews  []festBreakingRec `json:"breaking_news,omitempty"`
	UpdatedAt     time.Time         `json:"updated_at,omitempty"`
}

func (r *festTallyRec) ensureMaps() {
	if r.SeenMatches == nil {
		r.SeenMatches = map[string]bool{}
	}
	if r.TeamMatches == nil {
		r.TeamMatches = map[string]int64{}
	}
	if r.TeamWins == nil {
		r.TeamWins = map[string]int64{}
	}
	if r.PlayerMatches == nil {
		r.PlayerMatches = map[string]int64{}
	}
	if r.PlayerTeam == nil {
		r.PlayerTeam = map[string]string{}
	}
	if r.PlayerBaas == nil {
		r.PlayerBaas = map[string]string{}
	}
}

// FestParticipant describes one player's recorded participation in a Splatoon 3 Splatfest.
type FestParticipant struct {
	Subject string `json:"subject"`
	UID     string `json:"uid"`
	Team    string `json:"team"`
	Matches int64  `json:"matches"`
	Voted   bool   `json:"voted"`
}

func (s *festStore) ensureTallyLocked(festID string) *festTallyRec {
	if s.tallies == nil {
		s.tallies = map[string]*festTallyRec{}
	}
	t := s.tallies[festID]
	if t == nil {
		t = &festTallyRec{}
		s.tallies[festID] = t
	}
	t.ensureMaps()
	return t
}

func (s *festStore) saveTalliesLocked() error {
	b, err := json.MarshalIndent(s.tallies, "", " ")
	if err != nil {
		return err
	}
	if db := s.blob(); db != nil {
		return db.Put("festtallies", "all", b)
	}
	dir := filepath.Dir(s.tallyFile)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".festtallies-*.tmp")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(b)
	cerr := tmp.Close()
	if werr != nil {
		os.Remove(tmp.Name())
		return werr
	}
	if cerr != nil {
		os.Remove(tmp.Name())
		return cerr
	}
	if err := os.Rename(tmp.Name(), s.tallyFile); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}

// RecordMatch records a completed Splatfest match verdict (deduplicated by requestID),
// persists tallies, and emits OpenPak Rewards join + match events.
func (s *festStore) RecordMatch(festID, requestID string, verdict *commonpb.MapValue, rewards *emit.Client, resolveBaas func(string) string) {
	festID = strings.TrimSpace(festID)
	requestID = strings.TrimSpace(requestID)
	if festID == "" || requestID == "" || verdict == nil {
		return
	}

	s.mu.Lock()
	s.refresh()
	var def *FestDef
	for i := range s.defs {
		if s.defs[i].ID == festID {
			d := s.defs[i]
			def = &d
			break
		}
	}
	if def == nil {
		s.mu.Unlock()
		return
	}
	t := s.ensureTallyLocked(festID)
	if t.SeenMatches[requestID] {
		s.mu.Unlock()
		return
	}

	slotSlots := []string{"team1", "team2", "team3"}
	slotToFestTeam := map[string]string{}
	playerTeam := map[string]string{}
	teamsMap := verdict.GetFields()["teams"].GetMapValue().GetFields()
	for idx, slot := range slotSlots {
		arr := teamsMap[slot].GetArrayValue().GetValues()
		if len(arr) == 0 {
			continue
		}
		var fallback string
		if idx < len(def.Teams) {
			fallback = def.Teams[idx]
		}
		slotVotes := map[string]int{}
		for _, item := range arr {
			uid := strings.TrimSpace(item.GetStringValue())
			if uid == "" {
				continue
			}
			ft := fallback
			if e, ok := s.ent[festID][uid]; ok && e.Team != "" {
				ft = e.Team
			}
			playerTeam[uid] = ft
			if ft != "" {
				slotVotes[ft]++
			}
		}
		bestTeam := fallback
		bestVotes := -1
		for ft, c := range slotVotes {
			if c > bestVotes {
				bestTeam = ft
				bestVotes = c
			}
		}
		if bestTeam != "" {
			slotToFestTeam[slot] = bestTeam
		}
	}
	for _, item := range verdict.GetFields()["users"].GetArrayValue().GetValues() {
		uid := strings.TrimSpace(item.GetStringValue())
		if uid == "" {
			continue
		}
		if _, ok := playerTeam[uid]; !ok {
			ft := ""
			if e, eok := s.ent[festID][uid]; eok {
				ft = e.Team
			}
			playerTeam[uid] = ft
		}
	}
	if len(playerTeam) == 0 {
		s.mu.Unlock()
		return
	}

	seenTeams := map[string]bool{}
	for _, ft := range playerTeam {
		if ft != "" && !seenTeams[ft] {
			seenTeams[ft] = true
			t.TeamMatches[ft]++
		}
	}
	specialWinnerUIDs := map[string]bool{}
	for _, winnerTeam := range winningTeamsFromResult(verdict.GetFields()["team_result"], *def, slotToFestTeam) {
		t.TeamWins[winnerTeam]++
		if evt := strings.TrimSpace(verdict.GetFields()["event_type"].GetStringValue()); evt != "" && evt != "0" && evt != "Normal" {
			var winners []string
			for uid, ft := range playerTeam {
				if ft == winnerTeam {
					winners = append(winners, uid)
					specialWinnerUIDs[uid] = true
				}
			}
			sort.Strings(winners)
			t.BreakingNews = append(t.BreakingNews, festBreakingRec{
				ID:      requestID,
				Team:    winnerTeam,
				Winners: winners,
				Kind:    evt,
			})
			if len(t.BreakingNews) > 20 {
				t.BreakingNews = t.BreakingNews[len(t.BreakingNews)-20:]
			}
		}
	}

	t.SeenMatches[requestID] = true
	t.UpdatedAt = time.Now().UTC()
	var emitTargets []string
	var specialTargets []string
	seenBaas := map[string]bool{}
	seenSpecialBaas := map[string]bool{}
	for uid, ft := range playerTeam {
		t.PlayerMatches[uid]++
		if ft != "" {
			t.PlayerTeam[uid] = ft
		}
		baas := s.ent[festID][uid].BaasUserID
		if baas == "" {
			baas = t.PlayerBaas[uid]
		}
		if baas == "" && resolveBaas != nil {
			baas = resolveBaas(uid)
		}
		if baas != "" {
			t.PlayerBaas[uid] = baas
			if !seenBaas[baas] {
				seenBaas[baas] = true
				emitTargets = append(emitTargets, baas)
			}
			if specialWinnerUIDs[uid] && !seenSpecialBaas[baas] {
				seenSpecialBaas[baas] = true
				specialTargets = append(specialTargets, baas)
			}
		}
	}
	_ = s.saveTalliesLocked()
	s.mu.Unlock()

	if rewards == nil {
		return
	}
	for _, baas := range emitTargets {
		who := &emit.Identity{Namespace: "switch", Subject: baas}
		rewards.Event(emit.Event{
			ID:     fmt.Sprintf("s3:fest:%s:%s:joined", festID, baas),
			Metric: "splatfests_joined",
			Player: who,
			Keys:   []string{"s3:" + festID},
		})
		rewards.Event(emit.Event{
			ID:     fmt.Sprintf("s3:fest:%s:%s:match:%s", festID, baas, requestID),
			Metric: "splatfest_matches.s3",
			Player: who,
			Delta:  1,
		})
	}
	for _, baas := range specialTargets {
		emitS3Reward(rewards, fmt.Sprintf("s3:fest:%s:%s:special:%s", festID, baas, requestID), "splatoon3_special_fest_wins", baas)
	}
}

func winningTeamsFromResult(val *commonpb.Value, d FestDef, slotToFest map[string]string) []string {
	if val == nil {
		return nil
	}
	resolveName := func(raw string) string {
		s := strings.TrimSpace(strings.ToLower(raw))
		if s == "" {
			return ""
		}
		if mapped := slotToFest[s]; mapped != "" {
			return mapped
		}
		switch s {
		case "team1":
			if len(d.Teams) > 0 {
				return d.Teams[0]
			}
		case "team2":
			if len(d.Teams) > 1 {
				return d.Teams[1]
			}
		case "team3":
			if len(d.Teams) > 2 {
				return d.Teams[2]
			}
		}
		for _, t := range d.Teams {
			if strings.EqualFold(t, s) {
				return t
			}
		}
		return ""
	}
	numScore := func(v *commonpb.Value) (float64, bool) {
		switch x := v.GetValueType().(type) {
		case *commonpb.Value_IntegerValue:
			return float64(x.IntegerValue), true
		case *commonpb.Value_DoubleValue:
			return x.DoubleValue, true
		case *commonpb.Value_MapValue:
			f := x.MapValue.GetFields()
			for _, k := range []string{"win", "is_win"} {
				if vv := f[k]; vv != nil {
					if iv, ok := vv.GetValueType().(*commonpb.Value_IntegerValue); ok && iv.IntegerValue > 0 {
						return 1e9 + float64(iv.IntegerValue), true
					}
					if bv, ok := vv.GetValueType().(*commonpb.Value_BooleanValue); ok && bv.BooleanValue {
						return 1e9, true
					}
				}
			}
			for _, k := range []string{"score", "paint", "point", "result"} {
				if vv := f[k]; vv != nil {
					if iv, ok := vv.GetValueType().(*commonpb.Value_IntegerValue); ok {
						return float64(iv.IntegerValue), true
					}
					if dv, ok := vv.GetValueType().(*commonpb.Value_DoubleValue); ok {
						return dv.DoubleValue, true
					}
				}
			}
		}
		return 0, false
	}
	pickStrictBest := func(scores map[string]float64) []string {
		if len(scores) < 2 {
			return nil
		}
		var bestTeam string
		var best float64
		first := true
		tied := false
		for team, sc := range scores {
			if first || sc > best {
				bestTeam = team
				best = sc
				tied = false
				first = false
			} else if sc == best {
				tied = true
			}
		}
		if tied || best <= 0 || bestTeam == "" {
			return nil
		}
		return []string{bestTeam}
	}

	switch x := val.GetValueType().(type) {
	case *commonpb.Value_StringValue:
		if t := resolveName(x.StringValue); t != "" {
			return []string{t}
		}
	case *commonpb.Value_ArrayValue:
		scores := map[string]float64{}
		for i, item := range x.ArrayValue.GetValues() {
			if i >= len(d.Teams) {
				break
			}
			if sc, ok := numScore(item); ok {
				scores[d.Teams[i]] = sc
			}
		}
		return pickStrictBest(scores)
	case *commonpb.Value_MapValue:
		f := x.MapValue.GetFields()
		for _, k := range []string{"winner", "winning_team"} {
			if sv := f[k].GetStringValue(); sv != "" {
				if t := resolveName(sv); t != "" {
					return []string{t}
				}
			}
		}
		scores := map[string]float64{}
		for k, item := range f {
			team := resolveName(k)
			if team == "" {
				continue
			}
			if sc, ok := numScore(item); ok {
				scores[team] = sc
			}
		}
		return pickStrictBest(scores)
	}
	return nil
}

// Participants returns linked Splatoon 3 Splatfest participants (voters and match players)
// along with the count of participants lacking a resolved BAAS subject id.
func (s *festStore) Participants(id string, resolveBaas func(string) string) ([]FestParticipant, int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh()
	exists := false
	for _, d := range s.defs {
		if d.ID == id {
			exists = true
			break
		}
	}
	ent := s.ent[id]
	t := s.tallies[id]
	if !exists && len(ent) == 0 && t == nil {
		return nil, 0, false
	}
	uids := map[string]bool{}
	for uid := range ent {
		uids[uid] = true
	}
	if t != nil {
		for uid := range t.PlayerMatches {
			uids[uid] = true
		}
	}
	out := make([]FestParticipant, 0, len(uids))
	unlinked := 0
	for uid := range uids {
		e, voted := ent[uid]
		team := e.Team
		baas := e.BaasUserID
		var matches int64
		if t != nil {
			matches = t.PlayerMatches[uid]
			if team == "" {
				team = t.PlayerTeam[uid]
			}
			if baas == "" {
				baas = t.PlayerBaas[uid]
			}
		}
		if baas == "" && resolveBaas != nil {
			baas = resolveBaas(uid)
		}
		if baas == "" {
			unlinked++
			continue
		}
		out = append(out, FestParticipant{
			Subject: baas,
			UID:     uid,
			Team:    team,
			Matches: matches,
			Voted:   voted,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Matches != out[j].Matches {
			return out[i].Matches > out[j].Matches
		}
		return out[i].Subject < out[j].Subject
	})
	return out, unlinked, true
}

func teamRatios(teams []string, counts map[string]int64) []*toyohrpb.FestTeamRatio {
	var total int64
	for _, t := range teams {
		total += counts[t]
	}
	out := make([]*toyohrpb.FestTeamRatio, 0, len(teams))
	for _, t := range teams {
		r := 0.0
		if total > 0 {
			r = float64(counts[t]) * 100.0 / float64(total)
		}
		out = append(out, &toyohrpb.FestTeamRatio{FestTeam: t, Ratio: r})
	}
	return out
}

func uniqueLeader(teams []string, vals map[string]int64) string {
	var best string
	var bestV int64
	tied := false
	for _, t := range teams {
		v := vals[t]
		if v <= 0 {
			continue
		}
		if best == "" || v > bestV {
			best = t
			bestV = v
			tied = false
		} else if v == bestV {
			tied = true
		}
	}
	if tied {
		return ""
	}
	return best
}

func (s *festStore) overallPointsLocked(d FestDef) (map[string]int64, map[string]int64, map[string]int64, map[string]int64) {
	votes := map[string]int64{}
	for _, e := range s.ent[d.ID] {
		votes[e.Team]++
	}
	matches := map[string]int64{}
	wins := map[string]int64{}
	if t := s.tallies[d.ID]; t != nil {
		for k, v := range t.TeamMatches {
			matches[k] = v
		}
		for k, v := range t.TeamWins {
			wins[k] = v
		}
	}
	points := map[string]int64{}
	for _, t := range d.Teams {
		points[t] = 0
	}
	if w := uniqueLeader(d.Teams, votes); w != "" {
		points[w] += 10
	}
	if w := uniqueLeader(d.Teams, matches); w != "" {
		points[w] += 15
	}
	if w := uniqueLeader(d.Teams, wins); w != "" {
		points[w] += 15
	}
	return points, votes, matches, wins
}

func (s *festStore) computeLeaderLocked(d FestDef) string {
	points, _, _, _ := s.overallPointsLocked(d)
	return uniqueLeader(d.Teams, points)
}

// BuildFestResult returns a FestResult once the festival reaches midpoint (or final).
func (s *festStore) BuildFestResult(name, id string, now time.Time) (*toyohrpb.FestResult, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh()
	var def *FestDef
	for i := range s.defs {
		if s.defs[i].ID == id {
			d := s.defs[i]
			def = &d
			break
		}
	}
	if def == nil || now.Before(def.Mid) {
		return nil, false
	}
	points, votes, matches, wins := s.overallPointsLocked(*def)
	voteRatios := teamRatios(def.Teams, votes)
	matchRatios := teamRatios(def.Teams, matches)
	winRatios := teamRatios(def.Teams, wins)
	res := &toyohrpb.FestResult{
		Name:          name,
		Yobisai:       &toyohrpb.YobisaiResult{IsValid: true, TeamRatios: voteRatios},
		HonsaiMidterm: &toyohrpb.HonsaiMidtermResult{IsValid: true, TeamRatios: winRatios},
	}
	if !now.Before(def.End) {
		res.HonsaiFinal = &toyohrpb.HonsaiFinalResult{
			IsValid:     true,
			TeamRatios1: voteRatios,
			TeamRatios2: matchRatios,
			TeamRatios3: winRatios,
		}
		pts := make([]*toyohrpb.FestTeamPoint, 0, len(def.Teams))
		for _, t := range def.Teams {
			pts = append(pts, &toyohrpb.FestTeamPoint{FestTeam: t, Points: points[t]})
		}
		res.Overall = &toyohrpb.OverallResult{IsValid: true, Points: pts}
	}
	return res, true
}

// BuildDecryptionKey returns phase-gated decryption keys when configured on the Splatfest.
func (s *festStore) BuildDecryptionKey(name, id string, now time.Time) (*toyohrpb.FestDecryptionKey, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh()
	var def *FestDef
	for i := range s.defs {
		if s.defs[i].ID == id {
			d := s.defs[i]
			def = &d
			break
		}
	}
	if def == nil || now.Before(def.Open) || !def.readyAt(now) {
		return nil, false
	}
	k := def.Keys
	out := &toyohrpb.FestDecryptionKey{
		Name:      name,
		NoticeKey: k.NoticeKey,
	}
	if !now.Before(def.Start) {
		out.StartKey = k.StartKey
		out.TeamAlphaKey = k.TeamAlphaKey
		out.TeamBravoKey = k.TeamBravoKey
		out.TeamCharlieKey = k.TeamCharlieKey
	}
	if !now.Before(def.End) {
		out.ResultWinningTeamKey = k.ResultWinningTeamKey
		out.WinningTeam = s.computeLeaderLocked(*def)
	}
	return out, true
}

// BreakingNews returns recent special Splatfest battle wins (10x/100x/333x) for SelectFestBreakingNews.
func (s *festStore) BreakingNews(tenant, festID string) []*toyohrpb.FestBreakingNews {
	if festID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh()
	t := s.tallies[festID]
	if t == nil || len(t.BreakingNews) == 0 {
		return nil
	}
	out := make([]*toyohrpb.FestBreakingNews, 0, len(t.BreakingNews))
	for _, b := range t.BreakingNews {
		users := make([]string, len(b.Winners))
		for i, u := range b.Winners {
			users[i] = tenant + "/users/" + u
		}
		out = append(out, &toyohrpb.FestBreakingNews{
			Name:    tenant + "/fests/" + festID + "/breakingNews/" + b.ID,
			Field_2: users,
			Field_4: b.Team,
			Field_5: b.Kind,
		})
	}
	return out
}
