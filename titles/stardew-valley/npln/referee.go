package npln

// referee — the match verdict Splatoon 3 waits for, published on gamesync. Facts from earlier research
// notes on real Nintendo matches (titles/splatoon-3/docs/provenance.md):
//
//   - When every player is ready, each console writes "…/@@RefereeRequest/<time>_<game session>"
//     and watches the "@@RefereeResult" collection. The verdict goes -1 (accepted), then the console
//     writes "…/@@Profile/…" and the verdict goes 0 (kickoff); -1/0/1 in the wrong order are ignored,
//     and status -1 must carry the console's own game_mode/game_rule and one `users` entry per player. With no verdict the "players are getting ready"
//     countdown ends in a communication error. At the end of a match each writes
//     "…/@@RefereeReport/<time>_<game session>/User/<user session>" and waits for a verdict again.
//   - The verdict is ONE document, "…/@@RefereeResult/<time>_<game session>" (the first segment
//     only: the game watches direct members of the collection), whose `request_id` is that
//     "<time>_<game session>"; `status` is 0 at the start and 1 when the match is decided.
//   - It carries the request's own match context (stage, mode, rule, …) and, at the end, the
//     report's `team_result` and `personal_result`; `teams` maps team1/team2/team3 to user ids.
//
// Only titles with Options.Referee publish one; Stardew's titles never write these documents.
//
// ponytail: the end verdict passes the reporter's results through and keeps no history
// (VsResults, catalog points, Splatfest tallies); a private battle needs neither.

import (
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	commonpb "github.com/openpak/npln/proto/common"
	"github.com/openpak/npln/redact"
)

// refereeReportGrace bounds how long the referee waits for the remaining active match players to
// submit @@RefereeReport before publishing status=1 anyway (well inside Splatoon 3's ~30 s
// post-match referee timeout).
var refereeReportGrace = 3 * time.Second

type pendingReport struct {
	gsid        string
	resultName  string
	verdict     *commonpb.MapValue // first report's verdict, preserved across later reports
	reporters   map[string]bool    // uss and uid values that have reported
	reportCount int
	timer       *time.Timer
}

// refereeKickoff moves the room's accepted verdicts (status -1) to kickoff (status 0) once a
// console has written its @@Profile, the step the game takes after seeing -1. Caller holds g.mu.
func (g *gamesyncServer) refereeKickoff(gsid string) {
	for k, v := range g.store {
		name := strings.TrimPrefix(k, gsid+"|")
		if name == k || !strings.Contains(name, "@@RefereeResult/") || v.GetFields()["status"].GetIntegerValue() != -1 {
			continue
		}
		f := map[string]*commonpb.Value{}
		for kk, vv := range v.GetFields() {
			f[kk] = vv
		}
		f["status"] = gsInt(0)
		nv := &commonpb.MapValue{Fields: f}
		g.store[k] = nv
		g.deliver(gsid, name, "UPDATED", nv)
		log.Printf("[GS] referee kickoff room=%s %s", redact.Tag(gsid), nameShape(name))
	}
}

// refereeFields is the versus, co-op and challenge verdict's field inventory (as Nintendo sends it).
var refereeFields = map[string]bool{
	"bankara_open_schedule_id": true, "boss_id": true, "color_pattern": true, "competition_type": true,
	"coop_mode": true, "danger_rate": true, "deemed_result": true, "est_mmr_team1": true,
	"est_mmr_team2": true, "est_mmr_team3": true, "event_detail": true, "event_parameter": true,
	"event_type": true, "event_type_id": true, "fest_id": true, "fest_match_type": true,
	"fest_region": true, "fest_resource_id": true, "game_mode": true, "game_rule": true,
	"golden_ikura_num": true, "ikura_num": true, "is_thanks": true, "job_id": true,
	"job_type": true, "job_type_string": true, "kuma_weapons": true, "league_part_id": true,
	"main_weapons": true, "mm_region": true, "mode": true, "parent_npln_user_id": true,
	"personal_result": true, "player_info": true, "request_id": true, "scenario": true,
	"scenario_code": true, "schedule_stage": true, "season_id": true, "seed": true,
	"shift_id": true, "shift_time": true, "smell_num": true, "stage": true, "status": true,
	"tag_id": true, "team_result": true, "teams": true, "tournament_id": true, "trace_id": true,
	"users": true, "version": true,
}

// refereeSeason is the season id a verdict carries when the request names none.
var refereeSeason int64 = 1

// refereeVerdict returns the verdict document for a written request or report, or "" when name is
// neither. Caller holds g.mu.
func (g *gamesyncServer) refereeVerdict(gsid, name string, written *commonpb.MapValue) (string, *commonpb.MapValue) {
	end := false
	i := strings.Index(name, "@@RefereeRequest/")
	if i < 0 {
		if i = strings.Index(name, "@@RefereeReport/"); i < 0 {
			return "", nil
		}
		end = true
	}
	rest := name[i+strings.IndexByte(name[i:], '/')+1:]
	if j := strings.IndexByte(rest, '/'); j >= 0 {
		rest = rest[:j]
	}
	if rest == "" {
		return "", nil
	}
	resultName := name[:i] + "@@RefereeResult/" + rest

	out := map[string]*commonpb.Value{}
	if prev := g.store[gsid+"|"+resultName]; prev != nil { // the end verdict keeps the start's context
		for k, v := range prev.GetFields() {
			out[k] = v
		}
	}
	for k, v := range written.GetFields() {
		if refereeFields[k] {
			out[k] = v
		}
	}
	setDefault := func(k string, v *commonpb.Value) {
		if _, ok := out[k]; !ok {
			out[k] = v
		}
	}
	out["request_id"] = gsStr(rest)
	out["trace_id"] = gsStr(strings.ReplaceAll(gsid, "-", ""))
	setDefault("season_id", gsInt(refereeSeason))
	setDefault("fest_id", gsStr(""))
	setDefault("league_part_id", gsStr(""))
	setDefault("tournament_id", gsStr(""))
	if _, ok := out["teams"]; !ok {
		out["teams"] = g.refereeTeams(gsid, out)
	}
	if _, ok := out["users"]; !ok { // one entry per player: the game compares the count
		var us []*commonpb.Value
		for _, t := range out["teams"].GetMapValue().GetFields() {
			us = append(us, t.GetArrayValue().GetValues()...)
		}
		out["users"] = &commonpb.Value{ValueType: &commonpb.Value_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: us}}}
	}
	if end {
		out["status"] = gsInt(1)
	} else {
		out["status"] = gsInt(-1) // accepted; kickoff (0) follows the consoles' @@Profile
	}
	return resultName, &commonpb.MapValue{Fields: out}
}

// refereeTeams assigns the room's players to teams when the request names none:
//   - Co-op (Salmon Run / Big Run / Eggstra Work): all players on team1.
//   - Tricolor Turf War: 2 players on team1 (attackers), 4 on team2 (defenders), 2 on team3 (attackers).
//   - Standard Versus / Private Battle: alternating team1 and team2 by arrival rank.
//
// Caller holds g.mu.
func (g *gamesyncServer) refereeTeams(gsid string, out map[string]*commonpb.Value) *commonpb.Value {
	var ss []*gsSession
	for _, s := range g.sess {
		if s.gsid == gsid && s.uid != "" {
			ss = append(ss, s)
		}
	}
	sort.Slice(ss, func(i, j int) bool { return ss[i].rank < ss[j].rank })
	teams := map[string][]*commonpb.Value{"team1": nil, "team2": nil, "team3": nil}
	isCoop := out["coop_mode"].GetStringValue() != ""
	isTricolor := false
	for _, k := range []string{"game_mode", "mode", "game_rule", "event_type"} {
		if strings.Contains(strings.ToLower(out[k].GetStringValue()), "tricolor") {
			isTricolor = true
			break
		}
	}
	if !isTricolor && g.mm != nil {
		g.mm.mu.Lock()
		if strings.Contains(strings.ToLower(g.mm.configs[gsid]), "tricolor") {
			isTricolor = true
		}
		g.mm.mu.Unlock()
	}
	for i, s := range ss {
		var t string
		switch {
		case isCoop:
			t = "team1"
		case isTricolor:
			switch {
			case i < 2:
				t = "team1"
			case i < 6:
				t = "team2"
			default:
				t = "team3"
			}
		default:
			if i%2 == 0 {
				t = "team1"
			} else {
				t = "team2"
			}
		}
		teams[t] = append(teams[t], gsStr(s.uid))
	}
	m := map[string]*commonpb.Value{}
	for t, v := range teams {
		m[t] = &commonpb.Value{ValueType: &commonpb.Value_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: v}}}
	}
	return &commonpb.Value{ValueType: &commonpb.Value_MapValue{MapValue: &commonpb.MapValue{Fields: m}}}
}

// expectedReportersLocked returns the currently connected participants expected to submit
// @@RefereeReport for resultName: the active participants named in the match's @@RefereeResult
// `users` list (so Private Battle spectators and disconnected players do not block quorum),
// falling back to all connected room participants when `users` is absent or unmatched.
// Caller holds g.mu.
func (g *gamesyncServer) expectedReportersLocked(gsid, resultName string) []*gsSession {
	parts := g.participantsLocked(gsid)
	if len(parts) == 0 {
		return nil
	}
	if prev := g.store[gsid+"|"+resultName]; prev != nil {
		if users := prev.GetFields()["users"].GetArrayValue().GetValues(); len(users) > 0 {
			want := make(map[string]bool, len(users))
			for _, u := range users {
				if s := u.GetStringValue(); s != "" {
					want[s] = true
				}
			}
			var filtered []*gsSession
			for _, p := range parts {
				if want[p.uss] || (p.uid != "" && want[p.uid]) {
					filtered = append(filtered, p)
				}
			}
			if len(filtered) > 0 {
				return filtered
			}
		}
	}
	return parts
}

func (g *gamesyncServer) allReportedLocked(pr *pendingReport) bool {
	for _, p := range g.expectedReportersLocked(pr.gsid, pr.resultName) {
		if !pr.reporters[p.uss] && (p.uid == "" || !pr.reporters[p.uid]) {
			return false
		}
	}
	return true
}

// finalizeReportLocked commits and delivers a pending status=1 verdict once all active match
// players have reported (or the grace timer fires). Caller holds g.mu.
func (g *gamesyncServer) finalizeReportLocked(key string) {
	pr := g.reports[key]
	if pr == nil {
		return
	}
	if pr.timer != nil {
		pr.timer.Stop()
		pr.timer = nil
	}
	delete(g.reports, key)
	if prev := g.store[key]; prev != nil && prev.GetFields()["status"].GetIntegerValue() == 1 {
		return
	}
	g.store[key] = pr.verdict
	g.deliver(pr.gsid, pr.resultName, "UPDATED", pr.verdict)
	log.Printf("[GS] referee verdict room=%s %s status=1 fields=%d reports=%d", redact.Tag(pr.gsid), nameShape(pr.resultName), len(pr.verdict.GetFields()), pr.reportCount)
	if cb := titleOptions.OnRefereeVerdict; cb != nil {
		reqID := pr.verdict.GetFields()["request_id"].GetStringValue()
		if clone, ok := proto.Clone(pr.verdict).(*commonpb.MapValue); ok {
			go cb(pr.gsid, reqID, clone)
		}
	}
}

// recheckPendingReportsLocked finalizes any pending report in gsid whose remaining unreported
// player just disconnected. Caller holds g.mu.
func (g *gamesyncServer) recheckPendingReportsLocked(gsid string) {
	if gsid == "" || len(g.reports) == 0 {
		return
	}
	var ready []string
	for k, pr := range g.reports {
		if pr.gsid == gsid && g.allReportedLocked(pr) {
			ready = append(ready, k)
		}
	}
	for _, k := range ready {
		g.finalizeReportLocked(k)
	}
}

// publishVerdict stores and delivers the verdict for a written document, if it is a referee
// request or report. Caller holds g.mu.
func (g *gamesyncServer) publishVerdict(gsid, name string, written *commonpb.MapValue) {
	g.publishVerdictFrom(gsid, name, written, "")
}

func (g *gamesyncServer) publishVerdictFrom(gsid, name string, written *commonpb.MapValue, callerUss string) {
	if !titleOptions.Referee || gsid == "" || len(g.participantsLocked(gsid)) == 0 {
		return
	}
	if strings.Contains(name, "@@Profile/") {
		g.refereeKickoff(gsid)
		return
	}
	resultName, v := g.refereeVerdict(gsid, name, written)
	if v == nil {
		return
	}
	key := gsid + "|" + resultName
	if strings.Contains(name, "@@RefereeReport/") {
		reporter, _ := refereeDocUser(name)
		targetUss := callerUss
		if targetUss == "" {
			targetUss = reporter
		}
		if prev := g.store[key]; prev != nil && prev.GetFields()["status"].GetIntegerValue() == 1 {
			// A straggler submitted its report after the grace timer already finalized status=1:
			// keep the finalized verdict immutable and avoid re-firing OnRefereeVerdict, but
			// re-deliver status=1 to the straggler so it exits WaitRefereeResult cleanly instead
			// of timing out ~30 s later with a communication error.
			g.deliverTo(gsid, targetUss, resultName, "UPDATED", prev)
			log.Printf("[GS] referee late report room=%s %s -> re-delivered status=1 to %s", redact.Tag(gsid), nameShape(resultName), redact.Tag(targetUss))
			return
		}
		if g.reports == nil {
			g.reports = map[string]*pendingReport{}
		}
		pr := g.reports[key]
		if pr == nil {
			log.Printf("[GS] referee request %s users=%s teams=%s", nameShape(name), valueShape(written.GetFields()["users"]), valueShape(written.GetFields()["teams"]))
			pr = &pendingReport{
				gsid:       gsid,
				resultName: resultName,
				verdict:    v,
				reporters:  map[string]bool{},
			}
			g.reports[key] = pr
		}
		newReporter := false
		if targetUss != "" {
			if !pr.reporters[targetUss] {
				newReporter = true
			}
			pr.reporters[targetUss] = true
			if s := g.sess[targetUss]; s != nil && s.uid != "" {
				pr.reporters[s.uid] = true
			}
		}
		if reporter != "" {
			if !pr.reporters[reporter] {
				newReporter = true
			}
			pr.reporters[reporter] = true
		}
		if newReporter {
			pr.reportCount++
		}
		if g.allReportedLocked(pr) || refereeReportGrace <= 0 {
			g.finalizeReportLocked(key)
			return
		}
		if pr.timer == nil {
			expected := len(g.expectedReportersLocked(gsid, resultName))
			log.Printf("[GS] referee report queued room=%s %s (waiting for remaining players, expected=%d, grace=%s)", redact.Tag(gsid), nameShape(resultName), expected, refereeReportGrace)
			grace := refereeReportGrace
			pr.timer = time.AfterFunc(grace, func() {
				g.mu.Lock()
				g.finalizeReportLocked(key)
				g.mu.Unlock()
			})
		}
		return
	}
	log.Printf("[GS] referee request %s users=%s teams=%s", nameShape(name), valueShape(written.GetFields()["users"]), valueShape(written.GetFields()["teams"]))
	g.store[key] = v
	g.deliver(gsid, resultName, "UPDATED", v)
	log.Printf("[GS] referee verdict room=%s %s status=%d fields=%d", redact.Tag(gsid), nameShape(resultName), v.GetFields()["status"].GetIntegerValue(), len(v.GetFields()))
}

// nameShape is a document or collection name for the log with every id-like segment (one holding
// a digit and longer than 6 characters, e.g. a session uuid or "<time>_<session>") replaced.
func nameShape(n string) string {
	seg := strings.Split(n, "/")
	for i, x := range seg {
		if len(x) > 6 && strings.ContainsAny(x, "0123456789") {
			seg[i] = "<id>"
		}
	}
	return strings.Join(seg, "/")
}

// valueShape describes a value's structure for the log: types, keys and lengths, never contents.
func valueShape(v *commonpb.Value) string {
	switch x := v.GetValueType().(type) {
	case nil:
		return "-"
	case *commonpb.Value_StringValue:
		return fmt.Sprintf("str(%d)", len(x.StringValue))
	case *commonpb.Value_IntegerValue:
		return "int"
	case *commonpb.Value_ArrayValue:
		vs := x.ArrayValue.GetValues()
		if len(vs) == 0 {
			return "[]"
		}
		return fmt.Sprintf("[%d x %s]", len(vs), valueShape(vs[0]))
	case *commonpb.Value_MapValue:
		keys := make([]string, 0, len(x.MapValue.GetFields()))
		for k, vv := range x.MapValue.GetFields() {
			keys = append(keys, k+":"+valueShape(vv))
		}
		sort.Strings(keys)
		return "{" + strings.Join(keys, ",") + "}"
	default:
		return fmt.Sprintf("%T", x)
	}
}
