package npln

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	emit "github.com/openpak/rewards-emit"

	commonpb "github.com/openpak/npln/proto/common"
)

type eventTallyRec struct {
	SeenMatches     map[string]bool   `json:"seen_matches,omitempty"`
	PlayerMatches   map[string]int64  `json:"player_matches,omitempty"`
	PlayerBestScore map[string]int64  `json:"player_best_score,omitempty"`
	PlayerBaas      map[string]string `json:"player_baas,omitempty"`
	TopScore        int64             `json:"top_score,omitempty"`
	UpdatedAt       time.Time         `json:"updated_at,omitempty"`
}

func (r *eventTallyRec) ensureMaps() {
	if r.SeenMatches == nil {
		r.SeenMatches = map[string]bool{}
	}
	if r.PlayerMatches == nil {
		r.PlayerMatches = map[string]int64{}
	}
	if r.PlayerBestScore == nil {
		r.PlayerBestScore = map[string]int64{}
	}
	if r.PlayerBaas == nil {
		r.PlayerBaas = map[string]string{}
	}
}

// EventParticipant describes one player's recorded participation in Big Run, Eggstra Work, or a Challenge.
type EventParticipant struct {
	Subject   string `json:"subject"`
	UID       string `json:"uid"`
	Matches   int64  `json:"matches"`
	BestScore int64  `json:"best_score,omitempty"`
}

func tallyKey(kind, id string) string { return kind + ":" + id }

func (s *eventStore) ensureTallyLocked(kind, id string) *eventTallyRec {
	if s.tallies == nil {
		s.tallies = map[string]*eventTallyRec{}
	}
	k := tallyKey(kind, id)
	t := s.tallies[k]
	if t == nil {
		t = &eventTallyRec{}
		s.tallies[k] = t
	}
	t.ensureMaps()
	return t
}

func (s *eventStore) saveTalliesLocked() error {
	b, err := json.MarshalIndent(s.tallies, "", " ")
	if err != nil {
		return err
	}
	if db := s.blob(); db != nil {
		return db.Put("eventtallies", "all", b)
	}
	return writeAtomicFile(s.tallyFile, b, ".eventtallies-*.tmp", nil)
}

// RecordVerdict records completed Big Run, Eggstra Work, or Challenge verdicts (deduplicated by requestID)
// and emits OpenPak Rewards events.
func (s *eventStore) RecordVerdict(requestID string, verdict *commonpb.MapValue, rewards *emit.Client, resolveBaas func(string) string) {
	requestID = strings.TrimSpace(requestID)
	if requestID == "" || verdict == nil {
		return
	}
	fields := verdict.GetFields()
	coopMode := strings.TrimSpace(fields["coop_mode"].GetStringValue())
	shiftID := strings.TrimSpace(fields["shift_id"].GetStringValue())
	leaguePartID := strings.TrimSpace(fields["league_part_id"].GetStringValue())
	eventTypeID := strings.TrimSpace(fields["event_type_id"].GetStringValue())
	if coopMode == "" && leaguePartID == "" && eventTypeID == "" {
		return
	}

	now := time.Now().UTC()
	s.mu.Lock()
	s.refresh()

	var kind, eventID, metric, eventPrefix string
	switch {
	case strings.EqualFold(coopMode, "BigRun"):
		kind = EventKindBigRun
		metric = "s3_big_run_shifts"
		eventPrefix = "s3:bigrun:"
		for _, d := range s.data.BigRuns {
			if (shiftID != "" && d.ShiftID() == shiftID) || (shiftID == "" && d.Phase(now) == "live") {
				eventID = d.ID
				break
			}
		}
	case strings.EqualFold(coopMode, "TeamContest"):
		kind = EventKindEggstraWork
		metric = "s3_eggstra_work_shifts"
		eventPrefix = "s3:eggstra:"
		for _, d := range s.data.EggstraWorks {
			if (shiftID != "" && d.ShiftID() == shiftID) || (shiftID == "" && d.Phase(now) == "live") {
				eventID = d.ID
				break
			}
		}
	case leaguePartID != "" || eventTypeID != "":
		kind = EventKindChallenge
		metric = "s3_challenge_matches"
		eventPrefix = "s3:challenge:"
		for _, d := range s.data.Challenges {
			if (leaguePartID != "" && strings.Contains(leaguePartID, "/leagueSchedules/"+d.ID+"/")) ||
				(eventTypeID != "" && d.EventTypeID == eventTypeID && d.Phase(now) == "live") ||
				(leaguePartID != "" && d.Phase(now) == "live") {
				eventID = d.ID
				break
			}
		}
	}
	if eventID == "" {
		s.mu.Unlock()
		return
	}

	t := s.ensureTallyLocked(kind, eventID)
	if t.SeenMatches[requestID] {
		s.mu.Unlock()
		return
	}

	players := collectVerdictUIDs(fields)
	if len(players) == 0 {
		s.mu.Unlock()
		return
	}

	score := fields["golden_ikura_num"].GetIntegerValue()
	if kind == EventKindChallenge {
		score = 0
	}
	winningUIDs := map[string]bool{}
	if kind == EventKindChallenge {
		winningUIDs = challengeWinners(fields)
	}

	t.SeenMatches[requestID] = true
	t.UpdatedAt = now
	if score > t.TopScore {
		t.TopScore = score
	}
	var emitTargets []string
	seenBaas := map[string]bool{}
	for _, uid := range players {
		t.PlayerMatches[uid]++
		if kind == EventKindChallenge {
			if winningUIDs[uid] {
				t.PlayerBestScore[uid]++
				if t.PlayerBestScore[uid] > t.TopScore {
					t.TopScore = t.PlayerBestScore[uid]
				}
			}
		} else if score > t.PlayerBestScore[uid] {
			t.PlayerBestScore[uid] = score
		}
		baas := t.PlayerBaas[uid]
		if baas == "" && resolveBaas != nil {
			baas = resolveBaas(uid)
		}
		if baas != "" {
			t.PlayerBaas[uid] = baas
			if !seenBaas[baas] {
				seenBaas[baas] = true
				emitTargets = append(emitTargets, baas)
			}
		}
	}
	_ = s.saveTalliesLocked()
	s.mu.Unlock()

	if rewards == nil {
		return
	}
	for _, baas := range emitTargets {
		rewards.Event(emit.Event{
			ID:     fmt.Sprintf("%s%s:%s:%s", eventPrefix, eventID, baas, requestID),
			Metric: metric,
			Player: &emit.Identity{Namespace: "switch", Subject: baas},
			Delta:  1,
		})
	}
}

func collectVerdictUIDs(fields map[string]*commonpb.Value) []string {
	seen := map[string]bool{}
	var out []string
	add := func(uid string) {
		uid = strings.TrimSpace(uid)
		if uid != "" && !seen[uid] {
			seen[uid] = true
			out = append(out, uid)
		}
	}
	for _, item := range fields["users"].GetArrayValue().GetValues() {
		add(item.GetStringValue())
	}
	for _, arr := range fields["teams"].GetMapValue().GetFields() {
		for _, item := range arr.GetArrayValue().GetValues() {
			add(item.GetStringValue())
		}
	}
	for _, p := range fields["player_info"].GetArrayValue().GetValues() {
		add(p.GetMapValue().GetFields()["npln_user_id"].GetStringValue())
	}
	return out
}

func challengeWinners(fields map[string]*commonpb.Value) map[string]bool {
	out := map[string]bool{}
	teams := fields["teams"].GetMapValue().GetFields()
	res := fields["team_result"]
	if res == nil || len(teams) == 0 {
		return out
	}
	var winnerSlot string
	if s := strings.TrimSpace(res.GetStringValue()); s != "" {
		winnerSlot = s
	} else if m := res.GetMapValue().GetFields(); m != nil {
		if s := strings.TrimSpace(m["winner"].GetStringValue()); s != "" {
			winnerSlot = s
		} else {
			var best float64
			for _, slot := range []string{"team1", "team2"} {
				v := m[slot]
				if v == nil {
					continue
				}
				sc := float64(v.GetIntegerValue())
				if sc == 0 {
					sc = v.GetDoubleValue()
				}
				if vm := v.GetMapValue().GetFields(); vm != nil {
					if vm["win"].GetIntegerValue() > 0 || vm["win"].GetBooleanValue() {
						sc = 1e9
					} else if s2 := vm["score"].GetIntegerValue(); s2 > 0 {
						sc = float64(s2)
					}
				}
				if sc > best {
					best = sc
					winnerSlot = slot
				}
			}
		}
	}
	if winnerSlot == "" {
		return out
	}
	for _, item := range teams[winnerSlot].GetArrayValue().GetValues() {
		if uid := strings.TrimSpace(item.GetStringValue()); uid != "" {
			out[uid] = true
		}
	}
	return out
}

// Participants returns linked Switch BAAS participants for a Big Run, Eggstra Work, or Challenge event.
func (s *eventStore) Participants(kind, id string, resolveBaas func(string) string) ([]EventParticipant, int, bool) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	id = strings.TrimSpace(id)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh()

	exists := false
	switch kind {
	case EventKindBigRun:
		for _, d := range s.data.BigRuns {
			if d.ID == id {
				exists = true
				break
			}
		}
	case EventKindEggstraWork:
		for _, d := range s.data.EggstraWorks {
			if d.ID == id {
				exists = true
				break
			}
		}
	case EventKindChallenge:
		for _, d := range s.data.Challenges {
			if d.ID == id {
				exists = true
				break
			}
		}
	default:
		return nil, 0, false
	}

	t := s.tallies[tallyKey(kind, id)]
	if !exists && t == nil {
		return nil, 0, false
	}
	if t == nil {
		return []EventParticipant{}, 0, true
	}
	out := make([]EventParticipant, 0, len(t.PlayerMatches))
	unlinked := 0
	for uid, matches := range t.PlayerMatches {
		baas := t.PlayerBaas[uid]
		if baas == "" && resolveBaas != nil {
			baas = resolveBaas(uid)
		}
		if baas == "" {
			unlinked++
			continue
		}
		out = append(out, EventParticipant{
			Subject:   baas,
			UID:       uid,
			Matches:   matches,
			BestScore: t.PlayerBestScore[uid],
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].BestScore != out[j].BestScore {
			return out[i].BestScore > out[j].BestScore
		}
		if out[i].Matches != out[j].Matches {
			return out[i].Matches > out[j].Matches
		}
		return out[i].Subject < out[j].Subject
	})
	return out, unlinked, true
}

func (s *eventStore) eraseUsers(set map[string]bool) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.init()
	n := 0
	for _, t := range s.tallies {
		if t == nil {
			continue
		}
		for u := range set {
			if t.PlayerMatches[u] > 0 || t.PlayerBestScore[u] > 0 || t.PlayerBaas[u] != "" {
				n++
				delete(t.PlayerMatches, u)
				delete(t.PlayerBestScore, u)
				delete(t.PlayerBaas, u)
			}
		}
	}
	if n == 0 {
		return 0, nil
	}
	if err := s.saveTalliesLocked(); err != nil {
		return 0, err
	}
	return n, nil
}
