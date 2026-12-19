package npln

// delegation — GameSessionService/IssueUserDelegationToken and IssueMatchmakingIdToken.
//
// In party matchmaking (Splatoon 3 X Battle Duo join_room_2_no_referee_config, Anarchy Open,
// Salmon Run, Splatfest, and Challenges), non-host party members call IssueUserDelegationToken
// to authorize the room host (mandatary_user) to submit a multi-user MatchmakingTicket or fetch
// session tokens via IssueMatchmakingIdToken on their behalf.

import (
	"context"
	"encoding/json"
	"log"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	mmpb "github.com/openpak/npln/proto/matchmaking/v1"
	"github.com/openpak/npln/redact"
)

const delegationTokenTTL = 10 * time.Minute

type delegationClaims struct {
	Iss string  `json:"iss"`
	Sub string  `json:"sub"` // delegator UID
	Man string  `json:"man"` // mandatary UID
	Tid string  `json:"tid"`
	Act []int32 `json:"act"`
}

func mintDelegationToken(delegatorUID, mandataryUID, tenant string, actions []mmpb.DelegationAction) string {
	now := time.Now()
	acts := make([]int32, len(actions))
	for i, a := range actions {
		acts[i] = int32(a)
	}
	return signJWT(
		map[string]any{"alg": "ES256", "kid": kid},
		map[string]any{
			"exp": now.Add(delegationTokenTTL).Unix(),
			"iat": now.Unix(),
			"iss": "npln-delegation",
			"sub": delegatorUID,
			"man": mandataryUID,
			"tid": trimTenant(tenant),
			"act": acts,
		},
	)
}

func trimTenant(t string) string {
	if len(t) > len("tenants/") && t[:len("tenants/")] == "tenants/" {
		return t[len("tenants/"):]
	}
	return t
}

func delegationAllows(acts []int32, need mmpb.DelegationAction) bool {
	if need == mmpb.DelegationAction_DELEGATION_ACTION_UNSPECIFIED || len(acts) == 0 {
		return true
	}
	for _, raw := range acts {
		a := mmpb.DelegationAction(raw)
		if a == need || a == mmpb.DelegationAction_ANY_PARTICIPATION {
			return true
		}
	}
	return false
}

// delegatedUsers returns the set of delegator UIDs that validly delegated requiredAction to
// mandataryUID via the given signed user_delegation_tokens.
func delegatedUsers(tokens []string, mandataryUID string, requiredAction mmpb.DelegationAction) map[string]bool {
	out := map[string]bool{}
	if mandataryUID == "" || len(tokens) == 0 {
		return out
	}
	for _, tok := range tokens {
		payload, ok := verifyJWT(tok)
		if !ok {
			continue
		}
		var c delegationClaims
		if json.Unmarshal(payload, &c) != nil {
			continue
		}
		if c.Iss != "npln-delegation" || c.Sub == "" || c.Man != mandataryUID {
			continue
		}
		if !delegationAllows(c.Act, requiredAction) {
			continue
		}
		out[c.Sub] = true
	}
	return out
}

func (g *sessionServer) IssueUserDelegationToken(ctx context.Context, req *mmpb.IssueUserDelegationTokenRequest) (*mmpb.IssueUserDelegationTokenResponse, error) {
	diag("IssueUserDelegationToken", req)
	caller, err := callerUser(ctx)
	if err != nil {
		return nil, err
	}
	callerID := lastSeg(caller)
	tn := tenantFromCtx(ctx)

	delegator := lastSeg(req.GetDelegatorUser())
	if delegator == "" || delegator == "current" {
		delegator = callerID
	}
	if delegator != callerID {
		return nil, status.Error(codes.PermissionDenied, "a player may only issue a delegation token for themselves")
	}
	mandatary := lastSeg(req.GetMandataryUser())
	if mandatary == "current" {
		mandatary = callerID
	}
	if mandatary == "" {
		return nil, status.Error(codes.InvalidArgument, "mandatary_user is required")
	}

	actions := append([]mmpb.DelegationAction(nil), req.GetDelegationActions()...)
	tok := mintDelegationToken(delegator, mandatary, tn, actions)
	if tok == "" {
		return nil, status.Error(codes.Internal, "failed to sign user delegation token")
	}
	log.Printf("[MM] IssueUserDelegationToken delegator=%s mandatary=%s actions=%d", redact.Tag(delegator), redact.Tag(mandatary), len(actions))
	return &mmpb.IssueUserDelegationTokenResponse{
		UserDelegationDetail: &mmpb.UserDelegationDetail{
			DelegatorUser:       tn + "/users/" + delegator,
			MandataryUser:       tn + "/users/" + mandatary,
			Attributes:          req.GetAttributes(),
			DelegationActions:   actions,
			UserDelegationToken: tok,
			Ttl:                 durationpb.New(delegationTokenTTL),
		},
	}, nil
}

func (g *sessionServer) IssueMatchmakingIdToken(ctx context.Context, req *mmpb.IssueMatchmakingIdTokenRequest) (*mmpb.IssueMatchmakingIdTokenResponse, error) {
	diag("IssueMatchmakingIdToken", req)
	caller, err := callerUser(ctx)
	if err != nil {
		return nil, err
	}
	callerID := lastSeg(caller)
	gsid := lastSeg(req.GetGameSession())
	if gsid == "" {
		return nil, status.Error(codes.InvalidArgument, "game_session is required")
	}

	delegated := delegatedUsers(req.GetUserDelegationTokens(), callerID, mmpb.DelegationAction_ANY_PARTICIPATION)
	wantUsers := req.GetUsers()
	if len(wantUsers) == 0 {
		wantUsers = []string{caller}
	}
	resolved := make([]string, 0, len(wantUsers))
	seen := map[string]bool{}
	for _, raw := range wantUsers {
		uid := lastSeg(raw)
		if uid == "" || uid == "current" {
			uid = callerID
		}
		if seen[uid] {
			continue
		}
		seen[uid] = true
		if uid != callerID && !delegated[uid] {
			return nil, status.Error(codes.PermissionDenied, "missing valid user delegation token for requested user")
		}
		resolved = append(resolved, uid)
	}

	g.mu.Lock()
	s := g.sessions[gsid]
	if s == nil || s.GetState() != mmpb.GameSession_ACTIVE {
		g.mu.Unlock()
		return nil, status.Errorf(codes.NotFound, "game session %q not found", req.GetGameSession())
	}
	members := append([]*mmpb.UserSession(nil), g.members[gsid]...)
	full := g.withMembers(gsid, callerID)
	g.mu.Unlock()

	byUID := make(map[string]*mmpb.UserSession, len(members))
	for _, us := range members {
		byUID[lastSeg(us.GetUser())] = us
	}

	include := req.GetIncludeIdTokenUsers()
	out := make([]*mmpb.MatchedUserSession, 0, len(resolved))
	for _, uid := range resolved {
		us := byUID[uid]
		if us == nil {
			return nil, status.Errorf(codes.NotFound, "user session for %q not found in game session", uid)
		}
		ud := &mmpb.UserDefinition{
			User:        us.GetUser(),
			Attributes:  us.GetAttributes(),
			LatencyData: us.GetLatencyData(),
			Team:        us.GetTeam(),
		}
		if len(include) == 0 || wantsToken(include, uid) {
			out = append(out, matched(ctx, ud, full.GetName(), us.GetName()))
		} else {
			out = append(out, &mmpb.MatchedUserSession{UserDefinition: ud, UserSession: us.GetName()})
		}
	}
	log.Printf("[MM] IssueMatchmakingIdToken session=%s users=%d by %s", redact.Tag(gsid), len(out), redact.Seg(caller))
	return &mmpb.IssueMatchmakingIdTokenResponse{
		MatchedUserSessions: out,
		GameSession:         full,
	}, nil
}
