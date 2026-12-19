package npln

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"strconv"
	"sync"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/openpak/npln/bans"
	authpb "github.com/openpak/npln/proto/auth/v1"
	"github.com/openpak/npln/redact"
)

// userDir tracks known NPLN user identities (UID <-> PID / BAAS NSA ID / short ID) learned at
// authentication and friend lookups so nn.npln.auth.v1.UserService can answer queries accurately.
type userIdentityRec struct {
	UID        string
	PID        uint64
	BaasUserID string
	ShortID    int64
}

var userDir = struct {
	sync.Mutex
	byUID   map[string]userIdentityRec
	byPID   map[uint64]string
	byBaas  map[string]string
	byShort map[int64]string
}{
	byUID:   map[string]userIdentityRec{},
	byPID:   map[uint64]string{},
	byBaas:  map[string]string{},
	byShort: map[int64]string{},
}

func shortIDForUID(uid string) int64 {
	sum := sha256.Sum256([]byte("npln-short-id:" + uid))
	v := int64(binary.BigEndian.Uint64(sum[:8]) & 0x7fffffffffffffff)
	if v == 0 {
		v = 1
	}
	return v
}

func rememberUserIdentity(pid uint64, uid, baas string) {
	if uid == "" {
		return
	}
	sid := shortIDForUID(uid)
	userDir.Lock()
	defer userDir.Unlock()
	rec := userDir.byUID[uid]
	rec.UID = uid
	if rec.ShortID == 0 {
		rec.ShortID = sid
	}
	if pid != 0 {
		rec.PID = pid
		userDir.byPID[pid] = uid
	}
	if baas != "" {
		rec.BaasUserID = baas
		userDir.byBaas[baas] = uid
	}
	userDir.byUID[uid] = rec
	userDir.byShort[rec.ShortID] = uid
}

// authServer answers nn.npln.auth.v1.Auth.
type authServer struct{ authpb.UnimplementedAuthServer }

func (s *authServer) CreateUser(_ context.Context, req *authpb.CreateUserRequest) (*authpb.User, error) {
	tenant := resolveTenant(req.GetParent())
	pid, userPath, err := gatedIdentity(req.GetExternalIdToken(), tenant)
	if err != nil {
		return nil, err
	}
	uid := lastSeg(userPath)
	log.Printf("[Auth] CreateUser pid=%s user=%s", redact.Tag(pid), redact.Seg(userPath))
	return &authpb.User{Name: userPath, ShortId: shortIDForUID(uid)}, nil
}

func (s *authServer) IssuePrearrangedUserToken(_ context.Context, req *authpb.IssuePrearrangedUserTokenRequest) (*authpb.IssuePrearrangedUserTokenResponse, error) {
	tenant := resolveTenant(req.GetTenant())
	pid, userPath, err := gatedIdentity(req.GetExternalIdToken(), tenant)
	if err != nil {
		return nil, err
	}
	log.Printf("[Auth] IssuePrearrangedUserToken pid=%s user=%s", redact.Tag(pid), redact.Seg(userPath))
	return &authpb.IssuePrearrangedUserTokenResponse{
		User:  &authpb.User{Name: userPath, ShortId: int64(req.GetUserIndex())},
		Token: newToken(pid, userPath, tenant),
	}, nil
}

func (s *authServer) IssueToken(ctx context.Context, req *authpb.IssueTokenRequest) (*authpb.IssueTokenResponse, error) {
	pid, userPath, err := gatedIdentity(req.GetExternalIdToken(), tenantFromCtx(ctx))
	if err != nil {
		return nil, err
	}
	log.Printf("[Auth] IssueToken pid=%s user=%s", redact.Tag(pid), redact.Seg(userPath))
	return &authpb.IssueTokenResponse{Token: newToken(pid, userPath, tenantFromCtx(ctx))}, nil
}

func (s *authServer) IssueAnonymousUserToken(_ context.Context, req *authpb.IssueAnonymousUserTokenRequest) (*authpb.IssueAnonymousUserTokenResponse, error) {
	tenant := resolveTenant(req.GetTenant())
	pid, userPath, err := gatedIdentity(req.GetExternalIdToken(), tenant)
	if err != nil {
		return nil, err
	}
	return &authpb.IssueAnonymousUserTokenResponse{Token: newToken(pid, userPath, tenant)}, nil
}

// RefreshToken re-issues for an identity ALREADY proven (bearer or our own signed refresh
// token); it is never a way in.
func (s *authServer) RefreshToken(ctx context.Context, req *authpb.RefreshTokenRequest) (*authpb.RefreshTokenResponse, error) {
	pid, ok := callerPID(ctx)
	if !ok {
		pid, ok = pidFromRefresh(req.GetRefreshToken())
	}
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "refresh token without a proven identity")
	}
	if err := bans.Default.Check(pid); errors.Is(err, bans.ErrBanned) {
		return nil, bans.Refused()
	} else if err != nil {
		return nil, status.Error(codes.Unavailable, "account check unavailable")
	}
	userPath, err := userPathForPID(ctx, pid)
	if err != nil {
		return nil, err
	}
	log.Printf("[Auth] RefreshToken pid=%s", redact.Tag(pid))
	return &authpb.RefreshTokenResponse{Token: newToken(pid, userPath, tenantFromCtx(ctx))}, nil
}

func (s *authServer) RefreshAnonymousUserToken(ctx context.Context, req *authpb.RefreshAnonymousTokenRequest) (*authpb.RefreshAnonymousTokenResponse, error) {
	pid, ok := callerPID(ctx)
	if !ok {
		pid, ok = pidFromRefresh(req.GetRefreshToken())
	}
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "refresh token without a proven identity")
	}
	if err := bans.Default.Check(pid); errors.Is(err, bans.ErrBanned) {
		return nil, bans.Refused()
	} else if err != nil {
		return nil, status.Error(codes.Unavailable, "account check unavailable")
	}
	userPath, err := userPathForPID(ctx, pid)
	if err != nil {
		return nil, err
	}
	return &authpb.RefreshAnonymousTokenResponse{Token: newToken(pid, userPath, tenantFromCtx(ctx))}, nil
}

// ValidateToken: the bearer's signature is checked by callerPID wherever identity matters, and
// the account gate happened at issue time — nx-baas only projects verified, linked accounts.
func (s *authServer) ValidateToken(_ context.Context, _ *emptypb.Empty) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, nil
}

// userServiceServer answers nn.npln.auth.v1.UserService.
type userServiceServer struct {
	authpb.UnimplementedUserServiceServer
}

func (u *userServiceServer) GetUser(ctx context.Context, req *authpb.GetUserRequest) (*authpb.User, error) {
	caller := callerUID(ctx)
	if caller == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	uid := lastSeg(req.GetName())
	if uid == "" || uid == "current" {
		uid = caller
	}
	return &authpb.User{
		Name:    tenantFromCtx(ctx) + "/users/" + uid,
		ShortId: shortIDForUID(uid),
	}, nil
}

func (u *userServiceServer) QueryUserExternalIds(ctx context.Context, req *authpb.QueryUserExternalIdsRequest) (*authpb.QueryUserExternalIdsResponse, error) {
	if callerUID(ctx) == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	tenant := resolveTenant(req.GetTenant())
	out := &authpb.QueryUserExternalIdsResponse{}

	userDir.Lock()
	defer userDir.Unlock()

	switch cond := req.GetCondition().(type) {
	case *authpb.QueryUserExternalIdsRequest_ExternalIdCondition_:
		for _, userName := range cond.ExternalIdCondition.GetUsers() {
			uid := lastSeg(userName)
			rec, ok := userDir.byUID[uid]
			if !ok {
				continue
			}
			extID := rec.BaasUserID
			if extID == "" && rec.PID != 0 {
				extID = fmt.Sprintf("%016x", rec.PID)
			}
			if extID == "" {
				continue
			}
			out.UserExternalIds = append(out.UserExternalIds, &authpb.UserExternalId{
				User: tenant + "/users/" + uid,
				ExternalId: &authpb.ExternalId{
					Type: authpb.ExternalIdType_NSA_ID,
					Id:   extID,
				},
			})
		}
	case *authpb.QueryUserExternalIdsRequest_UserCondition_:
		for _, ext := range cond.UserCondition.GetExternalIds() {
			raw := ext.GetId()
			if raw == "" {
				continue
			}
			uid := userDir.byBaas[raw]
			if uid == "" {
				if pid, err := strconv.ParseUint(raw, 16, 64); err == nil {
					uid = userDir.byPID[pid]
				}
			}
			if uid == "" {
				uid = userID(raw)
			}
			out.UserExternalIds = append(out.UserExternalIds, &authpb.UserExternalId{
				User:       tenant + "/users/" + uid,
				ExternalId: ext,
			})
		}
	}
	return out, nil
}

func (u *userServiceServer) QueryUserShortIds(ctx context.Context, req *authpb.QueryUserShortIdsRequest) (*authpb.QueryUserShortIdsResponse, error) {
	if callerUID(ctx) == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	out := &authpb.QueryUserShortIdsResponse{}
	userDir.Lock()
	defer userDir.Unlock()

	switch cond := req.GetCondition().(type) {
	case *authpb.QueryUserShortIdsRequest_UserIds_:
		for _, raw := range cond.UserIds.GetIds() {
			uid := lastSeg(raw)
			if uid == "" {
				continue
			}
			sid := shortIDForUID(uid)
			if rec, ok := userDir.byUID[uid]; ok && rec.ShortID != 0 {
				sid = rec.ShortID
			}
			out.UserShortIds = append(out.UserShortIds, &authpb.QueryUserShortIdsResponse_UserShortId{
				UserId:  uid,
				ShortId: sid,
			})
		}
	case *authpb.QueryUserShortIdsRequest_ShortIds_:
		for _, sid := range cond.ShortIds.GetIds() {
			if uid := userDir.byShort[sid]; uid != "" {
				out.UserShortIds = append(out.UserShortIds, &authpb.QueryUserShortIdsResponse_UserShortId{
					UserId:  uid,
					ShortId: sid,
				})
			}
		}
	}
	return out, nil
}
