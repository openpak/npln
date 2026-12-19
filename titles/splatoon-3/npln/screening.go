package npln

// screening — nn.npln.toyohr.v1.UserScreening (CreateReport, SelectSnapshot; GetViolation stays
// raw in lobby.go) and nn.npln.ugcstore.v1.Screening (CreateReport, IssueUploadUri).
//
// Reports are validated, logged in zero-PII form for moderation triage, and kept in a bounded
// in-memory ring buffer. Snapshots resolve player snapshot documents from ugcStore.

import (
	"context"
	"crypto/rand"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	toyohrpb "github.com/openpak/npln/proto/toyohr/v1"
	ugcpb "github.com/openpak/npln/proto/ugcstore/v1"
	"github.com/openpak/npln/redact"
)

const (
	maxReportBytes = 16 << 10
	maxReportsKeep = 1000
)

func newUUID4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func (u *userScreening) CreateReport(ctx context.Context, req *toyohrpb.CreateReportRequest) (*toyohrpb.Report, error) {
	uid := callerUID(ctx)
	if uid == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	if proto.Size(req.GetReport()) > maxReportBytes {
		return nil, status.Errorf(codes.InvalidArgument, "report exceeds %d bytes", maxReportBytes)
	}
	r := proto.Clone(req.GetReport()).(*toyohrpb.Report)
	if r == nil {
		r = &toyohrpb.Report{}
	}
	tenant := tenantFromCtx(ctx)
	r.Name = tenant + "/reports/" + newUUID4()
	r.CreateTime = timestamppb.New(time.Now().UTC())

	u.mu.Lock()
	u.reports = append(u.reports, r)
	if len(u.reports) > maxReportsKeep {
		u.reports = u.reports[len(u.reports)-maxReportsKeep:]
	}
	u.mu.Unlock()

	log.Printf("[UserScreening] CreateReport by=%s target_type=%s category=%s reason_len=%d",
		redact.Tag(uid), redact.Tag(r.GetScreeningTargetType()), redact.Tag(r.GetCategory()), len(r.GetReason()))
	return r, nil
}

func (u *userScreening) SelectSnapshot(ctx context.Context, req *toyohrpb.SelectSnapshotRequest) (*toyohrpb.SelectSnapshotResponse, error) {
	uid := callerUID(ctx)
	if uid == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	targetUID := lastSeg(req.GetUser())
	if targetUID == "" || targetUID == "current" {
		targetUID = uid
	}
	prefix := "services/toyohr/interfaces/userscreening/users/" + targetUID + "/"
	var snapID, val, lang string
	if u.ugc != nil {
		u.ugc.mu.Lock()
		for path, d := range u.ugc.docs {
			if strings.HasPrefix(path, prefix) {
				snapID = lastSeg(path)
				if f := d.GetFields().GetFields(); f != nil {
					if s := f["string_value"].GetStringValue(); s != "" {
						val = s
					}
					if l := f["language"].GetStringValue(); l != "" {
						lang = l
					}
				}
				break
			}
		}
		u.ugc.mu.Unlock()
	}
	if snapID == "" {
		_ = grpc.SendHeader(ctx, metadata.Pairs("content-length", "0"))
		return nil, notFound("Snapshot", tenantFromCtx(ctx)+"/users/"+targetUID+"/snapshots")
	}
	return &toyohrpb.SelectSnapshotResponse{
		Name:        tenantFromCtx(ctx) + "/users/" + targetUID + "/snapshots/" + snapID,
		StringValue: val,
		Language:    lang,
	}, nil
}

type ugcScreeningServer struct {
	ugcpb.UnimplementedScreeningServer
	ugc     *ugcStore
	mu      sync.Mutex
	reports []*ugcpb.Report
}

func (s *ugcScreeningServer) CreateReport(ctx context.Context, req *ugcpb.CreateReportRequest) (*ugcpb.Report, error) {
	uid := callerUID(ctx)
	if uid == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	if proto.Size(req.GetReport()) > maxReportBytes {
		return nil, status.Errorf(codes.InvalidArgument, "report exceeds %d bytes", maxReportBytes)
	}
	r := proto.Clone(req.GetReport()).(*ugcpb.Report)
	if r == nil {
		r = &ugcpb.Report{}
	}
	r.Name = tenantFromCtx(ctx) + "/reports/" + newUUID4()
	r.CreateTime = timestamppb.New(time.Now().UTC())

	s.mu.Lock()
	s.reports = append(s.reports, r)
	if len(s.reports) > maxReportsKeep {
		s.reports = s.reports[len(s.reports)-maxReportsKeep:]
	}
	s.mu.Unlock()

	log.Printf("[UgcScreening] CreateReport by=%s target_type=%s category=%s reason_len=%d",
		redact.Tag(uid), redact.Tag(r.GetScreeningTargetType()), redact.Tag(r.GetCategory()), len(r.GetReason()))
	return r, nil
}

func (s *ugcScreeningServer) IssueUploadUri(ctx context.Context, req *ugcpb.IssueUploadUriRequest) (*ugcpb.IssueUploadUriResponse, error) {
	if s.ugc == nil {
		return nil, status.Error(codes.Unavailable, "ugc store unavailable")
	}
	return s.ugc.IssueUploadUri(ctx, req)
}
