package npln

// fest — nn.npln.toyohr.v1.FestService. A Splatfest exists only when the operator defines one in
// the fest file (festfile.go, NPLN_FEST_FILE, default fests.json next to the rotation); with no
// file, or no fest inside its window, the service answers what the game reads between Splatfests
// (an empty schedule, FAILED_PRECONDITION on entry, NOT_FOUND on every Get).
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

	toyohrpb "github.com/openpak/npln/proto/toyohr/v1"
	stardew "github.com/openpak/npln/titles/stardew-valley/npln"
)

type fest struct {
	toyohrpb.UnimplementedFestServiceServer
}

func (f *fest) SelectFestSchedule(ctx context.Context, req *toyohrpb.SelectFestScheduleRequest) (*toyohrpb.SelectFestScheduleResponse, error) {
	d := Fests.active(time.Now(), req.GetRegion())
	if d == nil {
		return &toyohrpb.SelectFestScheduleResponse{}, nil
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
