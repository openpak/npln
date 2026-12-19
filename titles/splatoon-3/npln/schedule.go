package npln

// schedule — nn.npln.toyohr.v1.Schedule, served from the rotation file.
//
// The rotation is data, not code: internal/rotation loads and validates it, cmd/genrotation
// writes one. Nothing recorded from the real service lives in this repository.
//
// The rule that shapes everything here: all four schedule kinds are read by the game as ONE set.
// A stale set is rejected with a visible error and the lobby says stage information is
// unavailable; an inconsistent set — kinds whose windows disagree about the present — aborts the
// game outright. So every response comes from the same loaded file, and the file was validated to
// be mutually consistent before the server started.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"sort"
	"strconv"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonpb "github.com/openpak/npln/proto/common"
	toyohrpb "github.com/openpak/npln/proto/toyohr/v1"
	"github.com/openpak/npln/titles/splatoon-3/rotation"
)

type scheduleServer struct {
	toyohrpb.UnimplementedScheduleServer
	cur *atomic.Pointer[rotation.File] // swapped when the rotation is renewed; read once per call
}

// etag identifies a response so the client can skip one it already holds.
func etag(m proto.Message) string {
	b, err := proto.Marshal(m)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// window is the span a request asks about: from its current_time (or ours, if it sent none) for
// the duration it asked for.
func window(ts *timestamppb.Timestamp, d time.Duration) (time.Time, time.Time) {
	from := time.Now().UTC()
	if ts != nil && ts.IsValid() {
		from = ts.AsTime()
	}
	if d <= 0 {
		d = 24 * time.Hour
	}
	return from, from.Add(d)
}

func overlaps(ws, we, s, e time.Time) bool { return s.Before(we) && e.After(ws) }

func ts(t time.Time) *timestamppb.Timestamp { return timestamppb.New(t) }

// targetName is the schedule target a request names ("tenants/current/targets/<id>"), under the
// real tenant. The game parses every vs, coop and league schedule name and the vs params name as
// "tenants/{tenant}/targets/{target}/<collection>/{id}" (seasons are "tenants/{tenant}/
// seasonSchedules/{id}", no target) and aborts with 2162-0001 on a name that does not parse.
func targetName(target string) string {
	id := lastSeg(target)
	if id == "" {
		id = "default"
	}
	return Tenant + "/targets/" + id
}

// SetID names the rotation a response came from. It is the same for every kind in one file,
// which is exactly the property the game needs them to share, and changes when it is renewed.
func SetID(rot *rotation.File) string {
	return fmt.Sprintf("openpak-%d", rot.Vs[0].Start.Unix())
}

func (s *scheduleServer) SelectVsSchedules(_ context.Context, req *toyohrpb.SelectVsSchedulesRequest) (*toyohrpb.SelectVsSchedulesResponse, error) {
	rot := s.cur.Load()
	from, to := window(req.GetCurrentTime(), req.GetSelectDuration().AsDuration())
	out := &toyohrpb.SelectVsSchedulesResponse{}
	// One window before the present too: Nintendo's list starts with the slot already running
	// and the one before it (docs/provenance.md).
	for i, w := range rot.Vs {
		if !overlaps(from.Add(-2*time.Hour), to, w.Start, w.End) {
			continue
		}
		r := rotation.RankedRules(w.Start)
		sc := &toyohrpb.VsSchedule{
			Name:            fmt.Sprintf("%s/vsSchedules/%d", targetName(req.GetTarget()), i),
			StartTime:       ts(w.Start),
			EndTime:         ts(w.End),
			RegularSettings: &toyohrpb.RegularSettings{Stages: w.Regular},
			XSettings:       &toyohrpb.XSettings{Rule: r[2], Stages: w.X.Stages},
			LeagueSettings:  &toyohrpb.LeagueSettings{Rule: r[3], Stages: w.League.Stages},
			ScheduleSetId:   SetID(rot),
		}
		for j, b := range w.Bankara {
			rule := b.Rule
			if j < 2 {
				rule = r[j]
			}
			sc.BankaraSettings = append(sc.BankaraSettings, &toyohrpb.BankaraSettings{Rule: rule, Stages: b.Stages})
		}
		out.Schedules = append(out.Schedules, sc)
	}
	out.Etag = etag(out)
	log.Printf("[Schedule] SelectVsSchedules %s..%s -> %d", from.Format(time.RFC3339), to.Format(time.RFC3339), len(out.Schedules))
	return out, nil
}

// CoopShiftEntry is the unified view of a Normal, Big Run, or Eggstra Work shift served to both gRPC and /api/v1/schedule.json.
type CoopShiftEntry struct {
	Kind         string    `json:"kind"`
	ID           string    `json:"id,omitempty"`
	Title        string    `json:"title,omitempty"`
	Start        time.Time `json:"start"`
	End          time.Time `json:"end"`
	ShiftID      string    `json:"shift_id"`
	Stage        int32     `json:"stage"`
	Boss         string    `json:"boss"`
	MainWeapons  []int64   `json:"main_weapons"`
	KumaWeapon   int32     `json:"kuma_weapon"`
	KumaWeapons  []int64   `json:"kuma_weapons,omitempty"`
	RewardType   string    `json:"reward_type,omitempty"`
	RewardGearID int32     `json:"reward_gear_id,omitempty"`
	Rewards      []int64   `json:"rewards,omitempty"`
	GoldBorder   int64     `json:"gold_border,omitempty"`
	SilverBorder int64     `json:"silver_border,omitempty"`
	BronzeBorder int64     `json:"bronze_border,omitempty"`
	IsSpecial    bool      `json:"is_special,omitempty"`
	SpecialAry   []int64   `json:"special_ary,omitempty"`
	RandomAry    []int64   `json:"random_ary,omitempty"`
	WaveAry      []int64   `json:"wave_ary,omitempty"`
}

// BuildCoopShifts merges the normal rotation shifts with any active/upcoming Big Runs (slot list 1, non-overlapping)
// and Eggstra Work contests (slot list 2).
func BuildCoopShifts(rot *rotation.File, from, to time.Time) []CoopShiftEntry {
	if rot == nil {
		return nil
	}
	bigRuns := Events.ActiveBigRuns(from, to.Add(4*24*time.Hour))
	var list1 []CoopShiftEntry
	for _, w := range rot.Coop {
		if !overlaps(from, to, w.Start, w.End) {
			continue
		}
		segs := []rotation.Window{{Start: w.Start, End: w.End}}
		for _, br := range bigRuns {
			var next []rotation.Window
			for _, seg := range segs {
				if !overlaps(seg.Start, seg.End, br.Start, br.End) {
					next = append(next, seg)
					continue
				}
				if seg.Start.Before(br.Start) {
					next = append(next, rotation.Window{Start: seg.Start, End: br.Start})
				}
				if br.End.Before(seg.End) {
					next = append(next, rotation.Window{Start: br.End, End: seg.End})
				}
			}
			segs = next
		}
		for _, seg := range segs {
			if !overlaps(from, to, seg.Start, seg.End) {
				continue
			}
			list1 = append(list1, CoopShiftEntry{
				Kind:         "normal",
				Start:        seg.Start.UTC(),
				End:          seg.End.UTC(),
				ShiftID:      seg.Start.UTC().Format("20060102150405"),
				Stage:        CoopStage(seg.Start),
				Boss:         "SakelienGiant",
				MainWeapons:  []int64{-1, -1, -1, -1},
				KumaWeapon:   -1,
				RewardType:   "Head",
				RewardGearID: 21010,
			})
		}
	}
	for _, br := range bigRuns {
		list1 = append(list1, CoopShiftEntry{
			Kind:         EventKindBigRun,
			ID:           br.ID,
			Title:        br.Title,
			Start:        br.Start.UTC(),
			End:          br.End.UTC(),
			ShiftID:      br.ShiftID(),
			Stage:        br.Stage,
			Boss:         br.Boss,
			MainWeapons:  append([]int64(nil), br.MainWeapons...),
			KumaWeapon:   br.KumaWeapon,
			KumaWeapons:  append([]int64(nil), br.KumaWeapons...),
			RewardType:   br.RewardType,
			RewardGearID: br.RewardGearID,
			Rewards:      append([]int64(nil), br.Rewards...),
			GoldBorder:   br.GoldBorder,
			SilverBorder: br.SilverBorder,
			BronzeBorder: br.BronzeBorder,
			IsSpecial:    br.IsSpecial,
		})
	}
	sort.Slice(list1, func(i, j int) bool { return list1[i].Start.Before(list1[j].Start) })
	if len(list1) > 10 {
		list1 = list1[:10]
	}

	list2 := make([]CoopShiftEntry, 0, 5)
	for _, ew := range Events.ActiveEggstraWorks(from, to.Add(31*24*time.Hour)) {
		list2 = append(list2, CoopShiftEntry{
			Kind:        EventKindEggstraWork,
			ID:          ew.ID,
			Title:       ew.Title,
			Start:       ew.Start.UTC(),
			End:         ew.End.UTC(),
			ShiftID:     ew.ShiftID(),
			Stage:       ew.Stage,
			Boss:        ew.Boss,
			MainWeapons: append([]int64(nil), ew.MainWeapons...),
			KumaWeapon:  ew.KumaWeapon,
			KumaWeapons: append([]int64(nil), ew.KumaWeapons...),
			Rewards:     append([]int64(nil), ew.Rewards...),
			SpecialAry:  append([]int64(nil), ew.SpecialAry...),
			RandomAry:   append([]int64(nil), ew.RandomAry...),
			WaveAry:     append([]int64(nil), ew.WaveAry...),
		})
	}
	return append(list1, list2...)
}

func int64ArrValue(xs []int64) *commonpb.Value {
	vs := make([]*commonpb.Value, len(xs))
	for i, x := range xs {
		vs[i] = iv(x)
	}
	return arrVal(vs...)
}

func (s *scheduleServer) SelectCoopSchedules(_ context.Context, req *toyohrpb.SelectCoopSchedulesRequest) (*toyohrpb.SelectCoopSchedulesResponse, error) {
	rot := s.cur.Load()
	// The game needs the current shift and the two after it; ask three days of the rotation.
	from, to := window(req.GetCurrentTime(), 3*24*time.Hour)
	shifts := BuildCoopShifts(rot, from, to)
	out := &toyohrpb.SelectCoopSchedulesResponse{}
	for i, sh := range shifts {
		sc := &toyohrpb.CoopSchedule{
			Name:          fmt.Sprintf("%s/coopSchedules/%d", targetName(req.GetTarget()), i),
			ScheduleSetId: SetID(rot),
			StartTime:     ts(sh.Start),
			EndTime:       ts(sh.End),
			ShiftId:       sh.ShiftID,
			Timestamp:     ts(sh.Start),
		}
		switch sh.Kind {
		case EventKindBigRun:
			attrs := map[string]*commonpb.Value{
				"BigRunParams": mapVal(map[string]*commonpb.Value{
					"RewardBorders": mapVal(map[string]*commonpb.Value{
						"Gold":   iv(sh.GoldBorder),
						"Silver": iv(sh.SilverBorder),
						"Bronze": iv(sh.BronzeBorder),
					}),
					"IsSpecial": bv(sh.IsSpecial),
				}),
			}
			if len(sh.KumaWeapons) > 0 {
				attrs["KumaWeapons"] = int64ArrValue(sh.KumaWeapons)
			}
			sc.BigRun = &toyohrpb.CoopSchedule_BigRun{
				Unk1:         1,
				Stage:        sh.Stage,
				Boss:         sh.Boss,
				MainWeapons:  sh.MainWeapons,
				KumaWeapon:   sh.KumaWeapon,
				RewardType:   sh.RewardType,
				RewardGearId: sh.RewardGearID,
				Rewards:      sh.Rewards,
				Attributes:   &commonpb.MapValue{Fields: attrs},
			}
		case EventKindEggstraWork:
			attrs := map[string]*commonpb.Value{
				"ContestParams": mapVal(map[string]*commonpb.Value{
					"SpecialAry": int64ArrValue(sh.SpecialAry),
					"RandomAry":  int64ArrValue(sh.RandomAry),
					"WaveAry":    int64ArrValue(sh.WaveAry),
				}),
			}
			if len(sh.KumaWeapons) > 0 {
				attrs["KumaWeapons"] = int64ArrValue(sh.KumaWeapons)
			}
			sc.TeamContest = &toyohrpb.CoopSchedule_TeamContest{
				Unk1:        1,
				Stage:       sh.Stage,
				Boss:        sh.Boss,
				MainWeapons: sh.MainWeapons,
				KumaWeapon:  sh.KumaWeapon,
				Rewards:     sh.Rewards,
				Attributes:  &commonpb.MapValue{Fields: attrs},
			}
		default:
			sc.Normal = &toyohrpb.CoopSchedule_Normal{
				Stage:        sh.Stage,
				Boss:         sh.Boss,
				MainWeapons:  sh.MainWeapons,
				KumaWeapon:   sh.KumaWeapon,
				RewardType:   sh.RewardType,
				RewardGearId: sh.RewardGearID,
			}
		}
		out.Schedules = append(out.Schedules, sc)
	}
	out.Etag = etag(out)
	log.Printf("[Schedule] SelectCoopSchedules -> %d", len(out.Schedules))
	return out, nil
}

const scheduleSeasonID = 1 // The rotation supplies windows only. Zero is absent from the game table.

func (s *scheduleServer) SelectSeasonSchedules(_ context.Context, req *toyohrpb.SelectSeasonSchedulesRequest) (*toyohrpb.SelectSeasonSchedulesResponse, error) {
	rot := s.cur.Load()
	from, to := window(req.GetCurrentTime(), 0)
	out := &toyohrpb.SelectSeasonSchedulesResponse{}
	for i, w := range rot.Season {
		if !overlaps(from, to, w.Start, w.End) {
			continue
		}
		out.Schedules = append(out.Schedules, &toyohrpb.SeasonSchedule{
			Name:          fmt.Sprintf("%s/seasonSchedules/%d", Tenant, i),
			Field_2:       scheduleSeasonID,
			StartTime:     ts(w.Start),
			EndTime:       ts(w.End),
			ScheduleSetId: SetID(rot),
		})
	}
	out.Etag = etag(out)
	log.Printf("[Schedule] SelectSeasonSchedules -> %d", len(out.Schedules))
	return out, nil
}

// coopStages are the Salmon Run stage ids the shift check accepts; each shift takes the next.
var coopStages = []int32{1, 2, 4, 6, 7, 8, 9}

func CoopStage(start time.Time) int32 {
	n := start.Unix() / 86400
	if n < 0 {
		n = -n
	}
	return coopStages[n%int64(len(coopStages))]
}

// SelectLeagueSchedules serves operator-defined Challenge events (1..6 slots, required EventTypeId),
// or 0 schedules when none is active/upcoming (which the game accepts).
func (s *scheduleServer) SelectLeagueSchedules(_ context.Context, req *toyohrpb.SelectLeagueSchedulesRequest) (*toyohrpb.SelectLeagueSchedulesResponse, error) {
	rot := s.cur.Load()
	from, _ := window(req.GetCurrentTime(), 0)
	challenges := Events.ActiveChallenges(from)
	out := &toyohrpb.SelectLeagueSchedulesResponse{}
	for _, c := range challenges {
		base := targetName(req.GetTarget()) + "/leagueSchedules/" + c.ID
		attrs := map[string]*commonpb.Value{
			"EventTypeId": sv(c.EventTypeID),
		}
		if c.URL != "" {
			attrs["Url"] = sv(c.URL)
		}
		if c.URLForQR != "" {
			attrs["UrlForQr"] = sv(c.URLForQR)
		}
		slots := make([]*toyohrpb.LeagueSchedule_Slot, len(c.Slots))
		for j, sl := range c.Slots {
			slots[j] = &toyohrpb.LeagueSchedule_Slot{
				Name:      base + "/slots/" + strconv.Itoa(j+1),
				StartTime: ts(sl.Start),
				EndTime:   ts(sl.End),
			}
		}
		out.Schedules = append(out.Schedules, &toyohrpb.LeagueSchedule{
			Name:          base,
			Rule:          c.Rule,
			Stages:        append([]int32(nil), c.Stages...),
			Attributes:    &commonpb.MapValue{Fields: attrs},
			ScheduleSetId: SetID(rot),
			Timestamp:     ts(c.Start),
			Slots:         slots,
			StartTime:     ts(c.Start),
			EndTime:       ts(c.End),
		})
	}
	log.Printf("[Schedule] SelectLeagueSchedules -> %d", len(out.Schedules))
	return out, nil
}

// SelectVsParams carries timestamps of its own and must sit on the same time base as the
// schedules. Serving it from a different instant than the rotation leaves the game unable to tie
// the current rotation to its parameters.
func (s *scheduleServer) SelectVsParams(_ context.Context, req *toyohrpb.SelectVsParamsRequest) (*toyohrpb.SelectVsParamsResponse, error) {
	rot := s.cur.Load()
	from, _ := window(req.GetCurrentTime(), 0)
	cur := from
	for _, w := range rot.Vs {
		if !from.Before(w.Start) && from.Before(w.End) {
			cur = w.Start
			break
		}
	}
	out := &toyohrpb.SelectVsParamsResponse{
		Params: &toyohrpb.VsParams{
			Name:        targetName(req.GetTarget()) + "/vsParams/current",
			Timestamp_1: ts(cur),
			Timestamp_2: ts(cur),
			Attributes: &commonpb.MapValue{Fields: map[string]*commonpb.Value{
				// Enables Splatoon 3 v12.0.0+ X Battle Duo (pair/friend room) matchmaking.
				"XMatchmakeV12": bv(true),
			}},
			ParamsSetId: SetID(rot),
		},
	}
	out.Etag = etag(out)
	return out, nil
}
