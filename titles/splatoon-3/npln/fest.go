package npln

// fest — nn.npln.toyohr.v1.FestService. A Splatfest runs only when the operator defines one in
// the fest file (festfile.go, NPLN_FEST_FILE, default fests.json next to the rotation). Between
// Splatfests (no file, no fest inside its window, or a pack missing keys for its phase),
// SelectFestSchedule returns a future-dated idle placeholder schedule (JUEA-00000, now < open)
// rather than an empty response: the Lobby scene (Lby_Lobby00) places DObj_VSLobbyScreen and
// DObj_VSLobbyScreenSignage exclusively in Fest* layers, and an empty SelectFestSchedule skips
// FestSchedule::parseFromNpln, leaving FestSchedule.state at 0 (Invalid) instead of 1 (None),
// which suppresses the FestNone layer and leaves the Lobby big TV screen transparent. With
// now < open, the client skips decryption-key/result RPCs, skips reading any BCAT pack, preserves
// FestState::None (1) with no broadcast, and spawns the Lobby screen normally. CreateFestEntry
// still returns FAILED_PRECONDITION and Get* returns NOT_FOUND for the idle id.
//
// The schedule excludes packs missing keys for the current phase. Team entries
// use the same check, including requests from clients with cached schedules.

// Resource-name shapes follow what the game parses (docs/provenance.md): fests/{f}/entries/{e},
// festSchedules/{s}. The entry id is the caller's user id; GetFestEntry ignores the id the client
// sends and answers for the caller, since the id format the client builds is unobserved.

import (
	"context"
	"fmt"
	"log"
	"time"

	emit "github.com/openpak/rewards-emit"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	toyohrpb "github.com/openpak/npln/proto/toyohr/v1"
	stardew "github.com/openpak/npln/titles/stardew-valley/npln"
)

const idleFestID = "JUEA-00000"

var idleFestRegions = []string{"JP", "US", "EU", "AP"}

func idleFestSchedule(tenant, target string, now time.Time) *toyohrpb.FestSchedule {
	if target == "" {
		target = "default"
	}
	open := now.UTC().Truncate(24*time.Hour).AddDate(1, 0, 0)
	start := open.Add(7 * 24 * time.Hour)
	mid := start.Add(24 * time.Hour)
	end := mid.Add(24 * time.Hour)
	closeAt := end.Add(2 * time.Hour)

	pub := make(map[string]*toyohrpb.FestPublishment, len(idleFestRegions))
	for _, r := range idleFestRegions {
		pub[r] = &toyohrpb.FestPublishment{
			StartTime: timestamppb.New(open),
			EndTime:   timestamppb.New(closeAt),
		}
	}
	return &toyohrpb.FestSchedule{
		Name:        tenant + "/festSchedules/" + idleFestID,
		Fest:        tenant + "/fests/" + idleFestID,
		FestRegions: append([]string(nil), idleFestRegions...),
		Target:      target,
		Timetable: &toyohrpb.FestTimetable{
			OpenTime:  timestamppb.New(open),
			StartTime: timestamppb.New(start),
			MidTime:   timestamppb.New(mid),
			EndTime:   timestamppb.New(end),
			CloseTime: timestamppb.New(closeAt),
		},
		FestPublishments: pub,
	}
}

type fest struct {
	toyohrpb.UnimplementedFestServiceServer
}

func (f *fest) SelectFestSchedule(ctx context.Context, req *toyohrpb.SelectFestScheduleRequest) (*toyohrpb.SelectFestScheduleResponse, error) {
	now := time.Now().UTC()
	d := Fests.active(now, req.GetRegion())
	if d == nil {
		log.Printf("[Fest] SelectFestSchedule region=%q -> idle %s", req.GetRegion(), idleFestID)
		return &toyohrpb.SelectFestScheduleResponse{Schedule: idleFestSchedule(tenantFromCtx(ctx), req.GetTarget(), now)}, nil
	}
	log.Printf("[Fest] SelectFestSchedule region=%q -> fest %s", req.GetRegion(), d.ID)
	return &toyohrpb.SelectFestScheduleResponse{Schedule: d.schedule(tenantFromCtx(ctx), req.GetTarget())}, nil
}

func (f *fest) SelectFestBreakingNews(ctx context.Context, req *toyohrpb.SelectFestBreakingNewsRequest) (*toyohrpb.SelectFestBreakingNewsResponse, error) {
	if callerUID(ctx) == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	fid := festOfEntryName(req.GetParent())
	items := Fests.BreakingNews(tenantFromCtx(ctx), fid)
	log.Printf("[Fest] SelectFestBreakingNews fest=%q -> %d", short(fid), len(items))
	return &toyohrpb.SelectFestBreakingNewsResponse{BreakingNews: items}, nil
}

func (f *fest) CreateFestEntry(ctx context.Context, req *toyohrpb.CreateFestEntryRequest) (*toyohrpb.FestEntry, error) {
	id := lastSeg(req.GetParent())
	d := Fests.byID(id)
	now := time.Now()
	if d == nil || now.Before(d.Open) || !now.Before(d.Close) || !d.readyAt(now) {
		log.Printf("[Fest] CreateFestEntry fest=%q not running -> FAILED_PRECONDITION", short(id))
		return nil, status.Error(codes.FailedPrecondition, "no Splatfest is running")
	}
	uid := callerUID(ctx)
	if uid == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	in := req.GetFestEntry()
	team := lastSeg(in.GetFestTeam())
	if !d.hasTeam(team) {
		log.Printf("[Fest] CreateFestEntry fest=%s unknown team %q -> INVALID_ARGUMENT", id, short(in.GetFestTeam()))
		return nil, status.Error(codes.InvalidArgument, "unknown team")
	}
	baas := stardew.BaasOf(uid)
	if baas == "" {
		if pid, _ := banSubject(ctx); pid != 0 {
			if acc, aerr := lookupAccount(pid); aerr == nil && acc != nil {
				baas = acc.BaasUserID
			}
		}
	}
	e, err := Fests.enterWithBaas(id, uid, baas, in.GetFestTeam(), in.GetFestRegion())
	if err != nil {
		log.Printf("[Fest] CreateFestEntry store: %v", err)
		return nil, status.Error(codes.Internal, "entry not stored")
	}
	if s3Rewards != nil && baas != "" {
		s3Rewards.Event(emit.Event{
			ID:     fmt.Sprintf("s3:fest:%s:%s:joined", id, baas),
			Metric: "splatfests_joined",
			Player: &emit.Identity{Namespace: "switch", Subject: baas},
			Keys:   []string{"s3:" + id},
		})
	}
	log.Printf("[Fest] CreateFestEntry fest=%s team=%s (entry kept)", id, short(e.Team))
	return entryMsg(tenantFromCtx(ctx), id, uid, e), nil
}

// getFestEntry answers the caller's own entry, or NOT_FOUND after a headers frame.
func getFestEntry(_ any, ss grpc.ServerStream) error {
	req := &toyohrpb.GetFestEntryRequest{}
	if err := ss.RecvMsg(req); err != nil {
		return err
	}
	ctx := ss.Context()
	fid := festOfEntryName(req.GetName())
	if uid := callerUID(ctx); uid != "" {
		if e, ok := Fests.entry(fid, uid); ok {
			return ss.SendMsg(entryMsg(tenantFromCtx(ctx), fid, uid, e))
		}
	}
	if err := sendEmptyHeaders(ss); err != nil {
		return err
	}
	return notFound("FestEntry", req.GetName())
}

func getFestResult(_ any, ss grpc.ServerStream) error {
	req := &toyohrpb.GetFestResultRequest{}
	if err := ss.RecvMsg(req); err != nil {
		return err
	}
	fid := festOfResultName(req.GetName())
	if fid != "" {
		if res, ok := Fests.BuildFestResult(req.GetName(), fid, time.Now().UTC()); ok {
			return ss.SendMsg(res)
		}
	}
	if err := sendEmptyHeaders(ss); err != nil {
		return err
	}
	return notFound("FestResult", req.GetName())
}

func getFestDecryptionKey(_ any, ss grpc.ServerStream) error {
	req := &toyohrpb.GetFestDecryptionKeyRequest{}
	if err := ss.RecvMsg(req); err != nil {
		return err
	}
	fid := festOfEntryName(req.GetName())
	if fid != "" {
		if key, ok := Fests.BuildDecryptionKey(req.GetName(), fid, time.Now().UTC()); ok {
			return ss.SendMsg(key)
		}
	}
	if err := sendEmptyHeaders(ss); err != nil {
		return err
	}
	return notFound("FestDecryptionKey", req.GetName())
}

func festRawHandlers() map[string]rawHandler {
	return map[string]rawHandler{
		"GetFestEntry":         getFestEntry,
		"GetFestResult":        getFestResult,
		"GetFestDecryptionKey": getFestDecryptionKey,
	}
}
