package npln

import (
	"context"
	"errors"
	"log"
	"strings"
	"sync"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/openpak/npln/bans"
	authpb "github.com/openpak/npln/proto/auth/v1"
	"github.com/openpak/npln/redact"
)

type authServer struct {
	authpb.UnimplementedAuthServer
	appID, alternate string
	tenant           string
}

// edition only selects a configured ID. Identity and version checks still run separately.
func (s *authServer) edition(ai string) (string, error) {
	if ai == "" || strings.EqualFold(ai, s.appID) {
		return s.appID, nil
	}
	if s.alternate != "" && strings.EqualFold(ai, s.alternate) {
		return s.alternate, nil
	}
	return "", status.Error(codes.PermissionDenied, "wrong title")
}

func (s *authServer) tokenEdition(ctx context.Context, ext *authpb.ExternalIdToken, tenant string) (string, error) {
	if s.alternate == "" {
		return s.appID, nil
	}
	if tenantFromCtx(ctx) != s.tenant || (tenant != "" && tenant != s.tenant) {
		return "", status.Error(codes.PermissionDenied, "wrong tenant")
	}
	ai, _ := appClaims(ext.GetNsaIdToken())
	return s.edition(ai)
}

// CreateUser projects an already linked OpenPak identity into this game's
// tenant. As in IssuePrearrangedUserToken the user path is deterministic, so
// concurrent retries need no additional account records or client-supplied IDs.
func (s *authServer) CreateUser(ctx context.Context, req *authpb.CreateUserRequest) (*authpb.User, error) {
	if req.GetParent() == "" {
		return nil, status.Error(codes.InvalidArgument, "tenant required")
	}
	if req.GetParent() != s.tenant || tenantFromCtx(ctx) != s.tenant {
		return nil, status.Error(codes.PermissionDenied, "wrong tenant")
	}
	ext := req.GetExternalIdToken()
	ai, _ := appClaims(ext.GetNsaIdToken())
	app, err := s.edition(ai)
	if err != nil {
		return nil, err
	}
	pid, path, err := gatedIdentity(ext, s.tenant)
	if err != nil {
		return nil, err
	}
	proven(ctx, pid, path, app)
	return &authpb.User{Name: path}, nil
}

// IssuePrearrangedUserToken is Stardew's first RPC (confirmed 2026-09-01), sent on two connections.
func (s *authServer) IssuePrearrangedUserToken(ctx context.Context, req *authpb.IssuePrearrangedUserTokenRequest) (*authpb.IssuePrearrangedUserTokenResponse, error) {
	app, err := s.tokenEdition(ctx, req.GetExternalIdToken(), req.GetTenant())
	if err != nil {
		return nil, err
	}
	pid, userPath, err := gatedIdentity(req.GetExternalIdToken(), req.GetTenant())
	if err != nil {
		return nil, err
	}
	proven(ctx, pid, userPath, app)
	log.Printf("[Auth] IssuePrearrangedUserToken pid=%s user=%s", redact.Tag(pid), redact.Seg(userPath))
	return &authpb.IssuePrearrangedUserTokenResponse{
		User:  &authpb.User{Name: userPath, ShortId: int64(req.GetUserIndex())},
		Token: newToken(pid, userPath, req.GetTenant(), app),
	}, nil
}

func (s *authServer) IssueToken(ctx context.Context, req *authpb.IssueTokenRequest) (*authpb.IssueTokenResponse, error) {
	app, err := s.tokenEdition(ctx, req.GetExternalIdToken(), tenantFromCtx(ctx))
	if err != nil {
		return nil, err
	}
	pid, userPath, err := gatedIdentity(req.GetExternalIdToken(), tenantFromCtx(ctx))
	if err != nil {
		p, ok := ctx.Value(connProofKey{}).(*connProof)
		if bans.IsRefused(err) || isOutdated(err) || !ok || req.GetUser() == "" {
			return nil, err
		}
		pid, userPath, app = p.identity()
		if userPath != req.GetUser() {
			return nil, err
		}
		app, err = s.edition(app)
		if err != nil {
			return nil, err
		}
		if errors.Is(bans.Default.Check(pid), bans.ErrBanned) {
			return nil, bans.Refused()
		}
		// Dinkum re-issues when it hosts, with a 32-byte non-JWT in place of the id token
		// (2026-09-18), on the connection that proved this same user moments before. Nobody else
		// can be on that connection, so the earlier proof stands; any other user still fails.
		log.Printf("[Auth] IssueToken: token not provable, user already proven on this connection -> re-issued")
	}
	proven(ctx, pid, userPath, app)
	log.Printf("[Auth] IssueToken pid=%s user=%s", redact.Tag(pid), redact.Seg(userPath))
	return &authpb.IssueTokenResponse{Token: newToken(pid, userPath, tenantFromCtx(ctx), app)}, nil
}

func (s *authServer) IssueAnonymousUserToken(ctx context.Context, req *authpb.IssueAnonymousUserTokenRequest) (*authpb.IssueAnonymousUserTokenResponse, error) {
	app, err := s.tokenEdition(ctx, req.GetExternalIdToken(), req.GetTenant())
	if err != nil {
		return nil, err
	}
	pid, userPath, err := gatedIdentity(req.GetExternalIdToken(), req.GetTenant())
	if err != nil {
		return nil, err
	}
	return &authpb.IssueAnonymousUserTokenResponse{Token: newToken(pid, userPath, req.GetTenant(), app)}, nil
}

// RefreshToken re-issues for an identity ALREADY proven (bearer or signed refresh token); never anonymous.
func (s *authServer) RefreshToken(ctx context.Context, req *authpb.RefreshTokenRequest) (*authpb.RefreshTokenResponse, error) {
	if s.alternate != "" && tenantFromCtx(ctx) != s.tenant {
		return nil, status.Error(codes.PermissionDenied, "wrong tenant")
	}
	pid, _, ai, ok := bearerIdentity(ctx)
	if !ok {
		pid, ai, ok = refreshIdentity(req.GetRefreshToken())
	}
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "refresh token without a proven identity")
	}
	app, err := s.edition(ai)
	if err != nil {
		return nil, err
	}
	// A token issue: a banned account gets none, and an unanswerable check refuses too.
	if err := bans.Default.Check(pid); errors.Is(err, bans.ErrBanned) {
		return nil, bans.Refused()
	} else if err != nil {
		return nil, status.Error(codes.Unavailable, "account check unavailable")
	}
	// The user the request names is not consulted: the new token is for whoever proved the PID.
	userPath, err := userPathForPID(ctx, pid)
	if err != nil {
		return nil, err
	}
	log.Printf("[Auth] RefreshToken pid=%s", redact.Tag(pid))
	return &authpb.RefreshTokenResponse{Token: newToken(pid, userPath, tenantFromCtx(ctx), app)}, nil
}

// ValidateToken: the bearer's signature is checked by callerPID on every call; the account gate
// happened at issue time (the adapter only knows verified, linked accounts).
func (s *authServer) ValidateToken(ctx context.Context, _ *emptypb.Empty) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, nil
}

// connProof is what one connection has proven: the last identity an id token established on it.
type connProof struct {
	mu        sync.Mutex
	pid       uint64
	path, app string
}

type connProofKey struct{}

func (p *connProof) identity() (uint64, string, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pid, p.path, p.app
}

func proven(ctx context.Context, pid uint64, userPath, app string) {
	if p, ok := ctx.Value(connProofKey{}).(*connProof); ok {
		p.mu.Lock()
		p.pid, p.path, p.app = pid, userPath, app
		p.mu.Unlock()
	}
}

// provenByBearer counts a call's valid access token (signed by us) as proof for its connection.
// A console that reconnects after a server restart keeps using its token and never logs in
// again, then re-issues when it hosts (2026-09-18).
func provenByBearer(ctx context.Context) {
	if pid, uid, app, ok := bearerIdentity(ctx); ok && uid != "" {
		proven(ctx, pid, tenantFromCtx(ctx)+"/users/"+uid, app)
	}
}
