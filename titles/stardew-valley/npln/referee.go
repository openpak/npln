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

	"google.golang.org/protobuf/proto"

	commonpb "github.com/openpak/npln/proto/common"
	"github.com/openpak/npln/redact"
)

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

// publishVerdict stores and delivers the verdict for a written document, if it is a referee
// request or report. Caller holds g.mu.
func (g *gamesyncServer) publishVerdict(gsid, name string, written *commonpb.MapValue) {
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
	if strings.Contains(name, "@@RefereeReport/") {
		if prev := g.store[gsid+"|"+resultName]; prev != nil && prev.GetFields()["status"].GetIntegerValue() == 1 {
			return
		}
	}
	log.Printf("[GS] referee request %s users=%s teams=%s", nameShape(name), valueShape(written.GetFields()["users"]), valueShape(written.GetFields()["teams"]))
	g.store[gsid+"|"+resultName] = v
	g.deliver(gsid, resultName, "UPDATED", v)
	log.Printf("[GS] referee verdict room=%s %s status=%d fields=%d", redact.Tag(gsid), nameShape(resultName), v.GetFields()["status"].GetIntegerValue(), len(v.GetFields()))
	if cb := titleOptions.OnRefereeVerdict; cb != nil && v.GetFields()["status"].GetIntegerValue() == 1 {
		reqID := v.GetFields()["request_id"].GetStringValue()
		if clone, ok := proto.Clone(v).(*commonpb.MapValue); ok {
			go cb(gsid, reqID, clone)
		}
	}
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
