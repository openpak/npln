// Package npln is the Stardew Valley NPLN service: nn.npln.* over gRPC/HTTP2/TLS, the control
// plane the Switch client talks to for identity, friends and farm sessions. Independently
// written; the transport quirks below were measured on a working NPLN server.
package npln

import (
	"context"
	"crypto/rand"
	"fmt"
	"github.com/openpak/npln/redact"
	"github.com/openpak/npln/rpclog"
	"log"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"

	"github.com/openpak/npln/bans"
	"github.com/openpak/npln/internal/counted"
	emit "github.com/openpak/rewards-emit"

	authpb "github.com/openpak/npln/proto/auth/v1"
	commonpb "github.com/openpak/npln/proto/common"
	friendspb "github.com/openpak/npln/proto/friends/v1"
	gspb "github.com/openpak/npln/proto/gamesync/v1"
	hydropb "github.com/openpak/npln/proto/hydro/v1"
	mmpb "github.com/openpak/npln/proto/matchmaking/v1"
	msgpb "github.com/openpak/npln/proto/messaging/v1"
	ugcpb "github.com/openpak/npln/proto/ugcstore/v1"
)

// Tenant is the hosted title's NPLN tenant (observed in every RPC's npln-tenant-id).
// Stardew Valley's by default; NewServer sets it for a title that reuses this service set.
//
// ponytail: a package variable, because the binary hosts one title per process (see
// cmd/nplnd). Make it a Server field the day two tenants share a process.
var Tenant = StardewTenant

// StardewTenant is Stardew Valley's tenant.
const StardewTenant = "tenants/t-9f607adf-lp1"

// AppID is Stardew Valley's title id; each title passes its own to NewServer for the access
// token's npln.app_id claim.
const AppID = "0100e65002bb8000"

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func envInt(k string, d int32) int32 {
	if n, err := strconv.Atoi(os.Getenv(k)); err == nil {
		return int32(n)
	}
	return d
}

func uuid4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func lastSeg(name string) string {
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		return name[i+1:]
	}
	return name
}

func mdGet(ctx context.Context, k string) string {
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if v := md.Get(k); len(v) > 0 {
			return v[0]
		}
	}
	return ""
}

// tenantFromCtx: resource names must live under the CALLER's tenant (the client rejects foreign ones).
func tenantFromCtx(ctx context.Context) string {
	if t := mdGet(ctx, "npln-tenant-id"); t != "" {
		return "tenants/" + t
	}
	return Tenant
}

// uidFromCtx: the caller's user id from the `uid` metadata ("u-…"), resolves "users/current".
func uidFromCtx(ctx context.Context) string { return mdGet(ctx, "uid") }

func short(s string) string {
	if len(s) > 24 {
		return s[:24] + "…"
	}
	return s
}

// Nintendo's gateway stamps npln-grpc-type on every response; the client is used to reading it.
func typeUnary(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
	_ = grpc.SetHeader(ctx, metadata.Pairs("npln-grpc-type", "Unary"))
	provenByBearer(ctx)
	auth := mdGet(ctx, "authorization")
	log.Printf("[RPC] %s tenant=%s uid=%s auth=%s", info.FullMethod, redact.Seg(mdGet(ctx, "npln-tenant-id")), redact.Seg(uidFromCtx(ctx)), redact.Has(auth))
	resp, err := h(ctx, req)
	if err != nil {
		if code := status.Code(err); code == codes.NotFound {
			log.Printf("[RPC] %s -> status code=%s", info.FullMethod, code)
		} else {
			log.Printf("[RPC] %s -> ERROR code=%s", info.FullMethod, code)
		}
	}
	return resp, err
}

func typeStream(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, h grpc.StreamHandler) error {
	kind := "ServerStreaming"
	switch {
	case info.IsClientStream && info.IsServerStream:
		kind = "BidirectionalStreaming"
	case info.IsClientStream:
		kind = "ClientStreaming"
	}
	_ = ss.SetHeader(metadata.Pairs("npln-grpc-type", kind))
	provenByBearer(ss.Context())
	log.Printf("[RPC] %s (%s) uid=%s", info.FullMethod, kind, redact.Seg(uidFromCtx(ss.Context())))
	err := h(srv, ss)
	if err != nil {
		if code := status.Code(err); code == codes.NotFound {
			log.Printf("[RPC] %s -> status code=%s", info.FullMethod, code)
		} else {
			log.Printf("[RPC] %s -> ERROR code=%s", info.FullMethod, code)
		}
	}
	return err
}

// unknownService logs any method we do not serve yet: that log line IS the next work item.
func unknownService(_ any, ss grpc.ServerStream) error {
	rpclog.Unimplemented(ss)
	m, _ := grpc.MethodFromServerStream(ss)
	log.Printf("[RPC] UNIMPLEMENTED %s uid=%s — next handler to write", m, redact.Seg(uidFromCtx(ss.Context())))
	return grpc.Errorf(12, "method %s not implemented", m) //nolint:staticcheck // codes.Unimplemented
}

// connTracer logs connection lifetime: "h2 established" with zero RPCs is the client-side cancel signature.
type connTracer struct{ open atomic.Int64 }

func (*connTracer) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context { return ctx }
func (*connTracer) HandleRPC(context.Context, stats.RPCStats)                       {}

// TagConn gives every connection its own record of the identity it has proven (auth.go).
func (*connTracer) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	return context.WithValue(ctx, connProofKey{}, &connProof{})
}
func (c *connTracer) HandleConn(_ context.Context, s stats.ConnStats) {
	switch s.(type) {
	case *stats.ConnBegin:
		log.Printf("[CONN] begin (h2 established) open=%d", c.open.Add(1))
	case *stats.ConnEnd:
		log.Printf("[CONN] end open=%d", c.open.Add(-1))
	}
}

// Options are the per-title differences a title on this service set may ask for.
type Options struct {
	// AlternateAppID allows a second edition on the same tenant.
	AlternateAppID string

	// DefaultMaxParticipants overrides Stardew's 4-player fallback when a title's
	// CreateGameSessionCreationTicket omits max_participant_count and its matchmaking
	// config does not imply a capacity in capacityFromConfig (e.g. Human: Fall Flat's
	// MainMatchmakingConfig holds up to 8 players).
	DefaultMaxParticipants int32

	// LatencyServers supplies fresh resource names and regions for a title's latency list.
	// The session service fills in the configured OpenPak UDP endpoint. Nil uses one candidate.
	LatencyServers func(tenant string) []*mmpb.LatencyMeasurementServer

	// ConfigProperties adds _BaseConfigName (the matchmaking config's last segment) and an
	// empty _AliasSuffix to a created session's properties, as Nintendo's backend does. Off by
	// default: Stardew's joiners drop any farm whose properties carry them. It also makes the
	// gamesync `mcn` the session's own config name instead of Stardew's "Farm4Player".
	ConfigProperties bool

	// IndexedSessionProperties adapts QueryGameSessions for titles (such as Monster Hunter Rise)
	// that store session attributes under numeric keys ("0".."14") while querying with named
	// GameSessionSearchConfig parameters (e.g. AssetAndReVersion, Guid00..03, Recruit*/Self*).
	// Shared keys present on the session (such as "Gr") still match strictly, named query keys
	// absent from the session are skipped, Lobby_* queries only match Lobby* sessions, user
	// queries enforce friendSearchAllowed, and open queries require IsPublic && CanParticipate.
	IndexedSessionProperties bool

	// UnionCircle uses explicit roster writes and ordered peer messages.
	UnionCircle bool

	// The services beyond Stardew's set, each registered only for a title that asks for it (a
	// title without one keeps logging UNIMPLEMENTED for it, as before):
	// CallerFirst puts the local player first in the ticket result, without changing room order.
	CallerFirst bool
	Matchmaker  bool // matchmaking.v1 Matchmaker: ticket pools, friend pools (matchmaker.go)
	// WaitForFullMatch holds public Matchmaker tickets in SEARCHING until queued tickets for
	// the same pool key and version fill the config's full participant count (e.g. 8 for
	// Splatoon 3 Versus, 4 for Salmon Run, 2 for Tableturf), rather than immediately returning
	// SUCCEEDED with a 1-player session.
	WaitForFullMatch bool
	// CoopPartialWait, when positive alongside WaitForFullMatch, lets public Salmon Run
	// (coop_*, excluding private configs) launch with 1..3 players once the oldest waiting
	// ticket has waited this long without filling all 4 seats. Public Versus always waits
	// for a full lobby.
	CoopPartialWait time.Duration
	Messaging        bool   // messaging.v1 Messaging (messaging.go)
	UploadRelay      string // fixed title slug for bounded attachment uploads
	UGC              bool   // ugcstore.v1 Ugcstore and Screening (ugcstore.go)
	Hydro            bool   // hydro.v1 Datastore (hydro.go)

	// Referee publishes Splatoon 3's match verdicts on gamesync (referee.go).
	Referee bool

	// OnRefereeVerdict runs asynchronously after a final match verdict (status 1) is published.
	OnRefereeVerdict func(gsid, requestID string, verdict *commonpb.MapValue)

	// Rewards reports online sessions to the rewards service under RewardsMetric (for example
	// "turf_sessions.s3"): a player counts once they have shared a game session with at least one
	// other player for REWARDS_SESSION_MIN (default 3 minutes). Nil or no metric means off.
	Rewards       *emit.Client
	RewardsMetric string

	// OnSessionTick runs on every rewards watcher tick with the live session snapshots so a title
	// can emit additional authoritative metrics (for example hosted sessions, full-party lobbies,
	// or played levels parsed from session properties) using the same durable store and clock.
	OnSessionTick func(now time.Time, rooms []SessionRewardRoom, rw *emit.Client, store counted.Store, min time.Duration)
}

// titleOptions are the hosted title's Options; a package variable for the same reason as Tenant.
var titleOptions Options

// NewServer wires every service. creds==nil gives plaintext h2c (behind a TLS-terminating edge).
// tenant is the title's NPLN tenant ("tenants/t-…-lp1"); "" keeps Stardew Valley's. title, at
// most one, is the title's Options.
func NewServer(creds credentials.TransportCredentials, tenant, appID string, title ...Options) *grpc.Server {
	if tenant != "" {
		Tenant = tenant
	}
	titleOptions = Options{}
	if len(title) > 0 {
		titleOptions = title[0]
	}
	startRouting()
	opts := []grpc.ServerOption{
		grpc.ChainUnaryInterceptor(typeUnary, bans.Default.Unary(banSubject), rpclog.Unary),
		grpc.ChainStreamInterceptor(typeStream, bans.Default.Stream(banSubject), rpclog.Stream),
		grpc.UnknownServiceHandler(unknownService),
		grpc.StatsHandler(&connTracer{}),
		// The client pings often, also without streams; grpc-go's default policy answers with
		// GOAWAY(ENHANCE_YOUR_CALM) and kills every in-flight RPC (measured on a working server).
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 5 * time.Second, PermitWithoutStream: true}),
		// Probe the console ourselves: a client that vanishes without closing (power loss,
		// emulator killed) keeps its KeepUserSession stream — and its farm seat — until the
		// connection is declared dead. 15 s idle ping + 10 s timeout = gone within ~25 s.
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: 15 * time.Second, Timeout: 10 * time.Second}),
	}
	if creds != nil {
		opts = append(opts, grpc.Creds(creds))
	}
	s := grpc.NewServer(opts...)
	authpb.RegisterAuthServer(s, &authServer{appID: appID, alternate: titleOptions.AlternateAppID, tenant: Tenant})
	friendspb.RegisterFriendsServer(s, &friendsServer{})
	friendspb.RegisterPresenceServiceServer(s, &presenceServer{})
	mm := newSessionServer()
	trackRooms(mm)
	mmpb.RegisterGameSessionServiceServer(s, mm)
	gspb.RegisterGamesyncServer(s, newGamesync(mm)) // session transport: same listener (host:port points here)
	mm.watchSessions(titleOptions.Rewards, titleOptions.RewardsMetric, sessionMin(), 20*time.Second, countedFor(titleOptions.Rewards))
	if titleOptions.Matchmaker {
		mmpb.RegisterMatchmakerServer(s, trackedMatchmaker(mm))
	}
	if titleOptions.Messaging {
		msgpb.RegisterMessagingServer(s, trackedMessaging(mm))
	}
	if titleOptions.UGC {
		u := newUGCStore(envOr("NPLN_UGC_FILE", "ugcstore.json"))
		if titleOptions.UploadRelay != "" {
			u.relay = "https://web-lp1.share.srv.nintendo.net/_openpak/" + titleOptions.UploadRelay + "/"
		}
		ugcpb.RegisterUgcstoreServer(s, trackedUGC(u))
		ugcpb.RegisterScreeningServer(s, &screening{})
	}
	if titleOptions.Hydro {
		hydropb.RegisterDatastoreServer(s, trackedHydro(newHydro()))
	}
	return s
}

// RegisterSessions puts this package's room services (GameSessionService and Gamesync, plus the
// Matchmaker when opts.Matchmaker) on a server another title built itself, for a title whose own
// copy of these services never hosted a session. The title's access tokens must be signed with
// the same NPLN_JWT_KEY, as every title's are. tenant is the title's NPLN tenant.
func RegisterSessions(s *grpc.Server, tenant string, opts Options) {
	if tenant != "" {
		Tenant = tenant
	}
	titleOptions = opts
	startRouting()
	mm := newSessionServer()
	trackRooms(mm)
	mmpb.RegisterGameSessionServiceServer(s, mm)
	gspb.RegisterGamesyncServer(s, newGamesync(mm))
	if opts.Matchmaker {
		mmpb.RegisterMatchmakerServer(s, trackedMatchmaker(mm))
	}
	mm.watchSessions(opts.Rewards, opts.RewardsMetric, sessionMin(), 20*time.Second, countedFor(opts.Rewards))
}
