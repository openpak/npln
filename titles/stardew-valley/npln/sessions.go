package npln

// sessions — nn.npln.matchmaking.v1.GameSessionService: the farm lobby. A host creates a game
// session (creation ticket -> tracked to SUCCEEDED), a joiner finds it (QueryGameSessions —
// Stardew's first title-specific RPC, confirmed 2026-09-01) and joins it. Every request the
// game sends is logged in full (prototext) while the Stardew flow is still being measured:
// each new field the game populates is the next thing to honour. In-memory only.
//
// ponytail: single process, one mutex, no persistence — a restart empties every farm lobby.

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/openpak/npln/internal/connectivity"
	commonpb "github.com/openpak/npln/proto/common"
	mmpb "github.com/openpak/npln/proto/matchmaking/v1"
	"github.com/openpak/npln/redact"
)

type sessionServer struct {
	mmpb.UnimplementedGameSessionServiceServer

	mu       sync.Mutex
	tickets  map[string]*mmpb.GameSessionCreationTicket // ticket id -> creation ticket (PENDING until tracked to SUCCEEDED)
	sessions map[string]*mmpb.GameSession               // session id -> session (no user_sessions)
	members  map[string][]*mmpb.UserSession             // session id -> participants
	aliases  map[string]string                          // short code -> session name
	pools    map[string]string                          // session id -> Matchmaker pool key, for pool sessions only
	configs  map[string]string                          // session id -> matchmaking config last segment
	versions map[string]string                          // session id -> its creator's title version (appversion.go)
	hosts    map[string]roomHost                        // session id -> its host's routing input (federation.go)
}

func newSessionServer() *sessionServer {
	return &sessionServer{
		tickets:  map[string]*mmpb.GameSessionCreationTicket{},
		sessions: map[string]*mmpb.GameSession{},
		members:  map[string][]*mmpb.UserSession{},
		aliases:  map[string]string{},
		pools:    map[string]string{},
		configs:  map[string]string{},
		versions: map[string]string{},
		hosts:    map[string]roomHost{},
	}
}

// diag logs a request in full while the Stardew flow is still being measured. A farm password
// is the one field that must not land in a log file, so it is blanked on a copy first.
func diag(what string, m proto.Message) {
	m = proto.Clone(m)
	switch r := m.(type) {
	case *mmpb.JoinGameSessionRequest:
		r.Password = ""
	case *mmpb.CreateGameSessionCreationTicketRequest:
		if gs := r.GetGameSessionCreationTicket().GetGameSession(); gs != nil {
			gs.Password = ""
		}
	case *mmpb.SyncGameSessionRequest:
		if gs := r.GetGameSession(); gs != nil {
			gs.Password = ""
		}
	}
	if redact.TraceBodies() {
		log.Printf("[MM][DIAG] %s =\n%s", what, prototext.Format(m))
	}
}

// userDef is the caller's definition with its concrete resource name: the client identifies its
// own session by the concrete id and bounces when it only sees "users/current".
func userDef(user string, in *mmpb.UserDefinition) *mmpb.UserDefinition {
	ud := &mmpb.UserDefinition{User: user}
	ud.Attributes, ud.LatencyData, ud.Team = in.GetAttributes(), in.GetLatencyData(), in.GetTeam()
	return ud
}

// firstUserDef is the definition the request carries for the caller, or nil.
func firstUserDef(uds []*mmpb.UserDefinition) *mmpb.UserDefinition {
	if len(uds) > 0 {
		return uds[0]
	}
	return nil
}

// attrJSON / ltcyJSON render a UserDefinition into the gss token's typed-value strings.
func attrJSON(attrs *commonpb.MapValue) string {
	m := map[string]any{}
	for k, v := range attrs.GetFields() {
		switch x := v.GetValueType().(type) {
		case *commonpb.Value_StringValue:
			m[k] = map[string]any{"type": "string", "value": x.StringValue}
		case *commonpb.Value_IntegerValue:
			m[k] = map[string]any{"type": "integer", "value": x.IntegerValue}
		case *commonpb.Value_DoubleValue:
			m[k] = map[string]any{"type": "double", "value": x.DoubleValue}
		case *commonpb.Value_BooleanValue:
			m[k] = map[string]any{"type": "boolean", "value": x.BooleanValue}
		}
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func ltcyJSON(ld *mmpb.LatencyData) string {
	lat := map[string]any{}
	for region, d := range ld.GetLatencies() {
		lat[region] = map[string]any{"nanos": d.GetSeconds()*1_000_000_000 + int64(d.GetNanos())}
	}
	b, _ := json.Marshal(map[string]any{"latencies": lat})
	return string(b)
}

func matched(ctx context.Context, ud *mmpb.UserDefinition, gsName, userSess string) *mmpb.MatchedUserSession {
	return &mmpb.MatchedUserSession{
		UserDefinition:     ud,
		UserSession:        userSess,
		MatchmakingIdToken: mintSessionToken(lastSeg(ud.GetUser()), tenantFromCtx(ctx), gsName, userSess, ud.GetTeam(), attrJSON(ud.GetAttributes()), ltcyJSON(ud.GetLatencyData())),
	}
}

func (g *sessionServer) addMember(gsid string, us *mmpb.UserSession) (count int32) {
	list := g.members[gsid]
	for i, m := range list {
		if m.GetUser() == us.GetUser() { // same player rejoining: replace, never double-count
			list[i] = us
			g.members[gsid] = list
			return int32(len(list))
		}
	}
	g.members[gsid] = append(list, us)
	return int32(len(list))
}

// callerUID returns the authenticated caller's user id from the bearer token, or "".
func callerUID(ctx context.Context) string {
	if u, err := callerUser(ctx); err == nil {
		return lastSeg(u)
	}
	return ""
}

// CallerUID returns the authenticated caller's NPLN user id ("u-…") from ctx, or "".
func CallerUID(ctx context.Context) string { return callerUID(ctx) }

// TenantFromCtx returns the caller's NPLN tenant resource ("tenants/t-…-lp1").
func TenantFromCtx(ctx context.Context) string { return tenantFromCtx(ctx) }

// withMembers renders a session for the wire: user_sessions (field 12) is filled from the live
// participant list; the stored copy stays bare. Password is stripped for non-members.
func (g *sessionServer) withMembers(gsid, viewerUID string) *mmpb.GameSession {
	s := proto.Clone(g.sessions[gsid]).(*mmpb.GameSession)
	s.UserSessions = append([]*mmpb.UserSession(nil), g.members[gsid]...)
	s.CurrentParticipantCount = int32(len(s.UserSessions))
	if viewerUID == "" || !hasUID(g.members[gsid], viewerUID) {
		s.Password = ""
	}
	return s
}

func defaultMaxParticipants() int32 {
	if titleOptions.DefaultMaxParticipants > 0 {
		return titleOptions.DefaultMaxParticipants
	}
	return 4 // Stardew farms hold up to 4 players
}

// ---- hosting ----

func (g *sessionServer) CreateGameSessionCreationTicket(ctx context.Context, req *mmpb.CreateGameSessionCreationTicketRequest) (*mmpb.GameSessionCreationTicket, error) {
	diag("CreateGameSessionCreationTicket", req)
	hostUser, err := callerUser(ctx)
	if err != nil {
		return nil, err
	}
	tn := tenantFromCtx(ctx)
	in := req.GetGameSessionCreationTicket()
	ticketName := tn + "/gameSessionCreationTickets/" + uuid4()
	gsName := tn + "/gameSessions/" + uuid4()

	hostUD := userDef(hostUser, firstUserDef(in.GetUserDefinitions()))
	room := &mmpb.GameSession{
		Name:                    gsName,
		MaxParticipantCount:     defaultMaxParticipants(),
		CurrentParticipantCount: 1,
		CanParticipate:          true,
		State:                   mmpb.GameSession_ACTIVE,
		CreateTime:              timestamppb.Now(),
		// host:port is REQUIRED (empty -> 2321-4608 at once): the session transport the client dials next.
		Host: envOr("NPLN_RELAY_HOST", "127.0.0.1"),
		Port: envInt("NPLN_RELAY_PORT", 21010),
	}
	room.IsPublic = true // a farm is listed to friends even when the host sends no flag (measured: the create carries none)
	if n := capacityFromConfig(in.GetMatchmakingConfig()); n > 0 {
		room.MaxParticipantCount = n
	}
	if rg := in.GetGameSession(); rg != nil {
		room.Password = rg.GetPassword()
		if rg.GetIsPublic() {
			room.IsPublic = true
		}
		if rg.GetMaxParticipantCount() > 0 {
			room.MaxParticipantCount = rg.GetMaxParticipantCount()
		}
	}
	cfgName := lastSeg(in.GetMatchmakingConfig())
	if strings.HasPrefix(cfgName, "Friend") || strings.HasPrefix(cfgName, "privateMatchmaking") {
		room.IsPublic = false // Wonder's FriendMatch and Dinkum's privateMatchmaking* rooms are non-public
	}
	// Keep the host's session properties EXACTLY as sent (only _Pia_SystemData). Measured via the
	// client's own join filter (main FUN_07bb3d30 + criteria matcher at 0x76ecee4): the joiner
	// compares each session's config id against its search criteria (bit1). Injecting Nintendo/S3's
	// _BaseConfigName/_AliasSuffix gave the farm a config id that fails Stardew's match, so every
	// returned farm was dropped from the list. The host advertises only _Pia_SystemData; mirror that.
	room.Properties = in.GetGameSession().GetProperties()
	cfg := in.GetMatchmakingConfig()
	if cfg != "" {
		cfg = tn + "/matchmakingConfigs/" + lastSeg(cfg) // echoed with the concrete tenant, as Nintendo does
		if titleOptions.ConfigProperties {
			room.Properties = mergeFields(room.Properties, &commonpb.MapValue{Fields: map[string]*commonpb.Value{
				"_BaseConfigName": {ValueType: &commonpb.Value_StringValue{StringValue: lastSeg(cfg)}},
				"_AliasSuffix":    {ValueType: &commonpb.Value_StringValue{StringValue: ""}},
			}})
		}
	}
	userSess := gsName + "/userSessions/" + uuid4()
	t := &mmpb.GameSessionCreationTicket{
		Name:                ticketName,
		MatchmakingConfig:   cfg,
		UserDefinitions:     []*mmpb.UserDefinition{hostUD},
		State:               mmpb.GameSessionCreationTicket_PENDING,
		GameSession:         room,
		MatchedUserSessions: []*mmpb.MatchedUserSession{matched(ctx, hostUD, gsName, userSess)},
	}

	g.mu.Lock()
	// A host re-loading its farm creates a fresh session each time; drop its PRIOR sessions so the
	// store holds one farm per host instead of accumulating stale duplicates (which the joiner's
	// QueryGameSessions then returns as N copies). The host is member rank 1 (first added).
	for gsid, mem := range g.members {
		if _, pooled := g.pools[gsid]; !pooled && len(mem) > 0 && mem[0].GetUser() == hostUser {
			g.deleteSessionLocked(gsid)
			log.Printf("[MM] evict stale farm session=%s (host %s re-hosted)", redact.Tag(gsid), redact.Seg(hostUser))
		}
	}
	g.tickets[lastSeg(ticketName)] = t
	g.sessions[lastSeg(gsName)] = room
	g.configs[lastSeg(gsName)] = lastSeg(cfg)
	g.versions[lastSeg(gsName)] = callerVersion(ctx)
	g.hosts[lastSeg(gsName)] = hostOf(lastSeg(hostUser))
	g.addMember(lastSeg(gsName), &mmpb.UserSession{Name: userSess, User: hostUD.GetUser(), State: mmpb.UserSession_ACTIVE, Team: hostUD.GetTeam(), Attributes: hostUD.GetAttributes(), LatencyData: hostUD.GetLatencyData(), CreateTime: timestamppb.Now()})
	g.mu.Unlock()
	log.Printf("[MM] Create host=%s ticket=%s session=%s cfg=%s props=%s @ %s:%d", redact.Seg(hostUD.GetUser()), redact.Seg(ticketName), redact.Seg(gsName), lastSeg(cfg), propSchema(room.Properties), room.Host, room.Port)

	// Returned PENDING; Track streams PENDING -> SUCCEEDED so the host's state machine sees the transition.
	pending := &mmpb.GameSessionCreationTicket{Name: ticketName, MatchmakingConfig: t.MatchmakingConfig, UserDefinitions: t.UserDefinitions, State: mmpb.GameSessionCreationTicket_PENDING}
	if p := in.GetGameSession().GetProperties(); p != nil {
		pending.GameSession = &mmpb.GameSession{Properties: p} // Nintendo's PENDING ticket already carries the requested properties
	}
	return pending, nil
}

// createTrackDelay is the pause between PENDING and SUCCEEDED while tracking a creation ticket.
var createTrackDelay = 300 * time.Millisecond

func ticketOwner(t *mmpb.GameSessionCreationTicket) string {
	if uds := t.GetUserDefinitions(); len(uds) > 0 {
		return lastSeg(uds[0].GetUser())
	}
	return ""
}

func (g *sessionServer) TrackGameSessionCreationTicket(req *mmpb.TrackGameSessionCreationTicketRequest, stream grpc.ServerStreamingServer[mmpb.GameSessionCreationTicket]) error {
	ctx := stream.Context()
	caller, err := callerUser(ctx)
	if err != nil {
		return err
	}
	id := lastSeg(req.GetName())
	g.mu.Lock()
	t := g.tickets[id]
	if t == nil {
		g.mu.Unlock()
		return stream.Send(&mmpb.GameSessionCreationTicket{Name: req.GetName(), State: mmpb.GameSessionCreationTicket_FAILED})
	}
	if ticketOwner(t) != lastSeg(caller) {
		g.mu.Unlock()
		return status.Error(codes.PermissionDenied, "not the caller's ticket")
	}
	name, cfg := t.Name, t.MatchmakingConfig
	uds := proto.Clone(&mmpb.GameSessionCreationTicket{UserDefinitions: t.UserDefinitions}).(*mmpb.GameSessionCreationTicket).UserDefinitions
	alreadySucceeded := t.State == mmpb.GameSessionCreationTicket_SUCCEEDED
	g.mu.Unlock()

	if !alreadySucceeded {
		if err := stream.Send(&mmpb.GameSessionCreationTicket{Name: name, MatchmakingConfig: cfg, UserDefinitions: uds, State: mmpb.GameSessionCreationTicket_PENDING}); err != nil {
			return err
		}
		if createTrackDelay > 0 {
			timer := time.NewTimer(createTrackDelay)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			}
		}
	}

	g.mu.Lock()
	t = g.tickets[id]
	if t == nil || t.State == mmpb.GameSessionCreationTicket_CANCELLED {
		g.mu.Unlock()
		return stream.Send(&mmpb.GameSessionCreationTicket{Name: name, MatchmakingConfig: cfg, UserDefinitions: uds, State: mmpb.GameSessionCreationTicket_CANCELLED})
	}
	t.State = mmpb.GameSessionCreationTicket_SUCCEEDED
	out := proto.Clone(t).(*mmpb.GameSessionCreationTicket)
	g.mu.Unlock()
	log.Printf("[MM] Track %s -> SUCCEEDED session=%s (stream closes)", redact.Seg(out.Name), redact.Seg(out.GetGameSession().GetName()))
	return stream.Send(out) // the client treats the ticket as complete only when the stream closes OK
}

func (g *sessionServer) CancelGameSessionCreationTicket(ctx context.Context, req *mmpb.CancelGameSessionCreationTicketRequest) (*emptypb.Empty, error) {
	caller, err := callerUser(ctx)
	if err != nil {
		return nil, err
	}
	id := lastSeg(req.GetName())
	g.mu.Lock()
	defer g.mu.Unlock()
	t := g.tickets[id]
	if t == nil {
		return &emptypb.Empty{}, nil
	}
	if ticketOwner(t) != lastSeg(caller) {
		return nil, status.Error(codes.PermissionDenied, "not the caller's ticket")
	}
	if t.GetState() == mmpb.GameSessionCreationTicket_SUCCEEDED {
		return nil, status.Error(codes.FailedPrecondition, "game session creation ticket already succeeded")
	}
	gsid := lastSeg(t.GetGameSession().GetName())
	delete(g.tickets, id)
	g.deleteSessionLocked(gsid)
	log.Printf("[MM] Cancel ticket %s", redact.Seg(req.GetName()))
	return &emptypb.Empty{}, nil
}

// deleteSessionLocked removes a session and any short aliases pointing to it. Caller holds g.mu.
func (g *sessionServer) deleteSessionLocked(gsid string) {
	delete(g.sessions, gsid)
	delete(g.configs, gsid)
	delete(g.versions, gsid)
	delete(g.hosts, gsid)
	delete(g.members, gsid)
	delete(g.pools, gsid)
	for code, gs := range g.aliases {
		if lastSeg(gs) == gsid {
			delete(g.aliases, code)
		}
	}
}

// capacityFromConfig reads the lobby size a matchmaking config name implies: Peace Walker's
// carry it as a trailing number ("Mmc_CoOps2" holds 2), Wonder's by family (world-map and
// friend rooms 12, courses 4). 0 when the name says nothing. Only those families are read:
// other titles' names may end in digits that mean something else.
func capacityFromConfig(cfg string) int32 {
	name := lastSeg(cfg)
	for _, p := range []string{"WorldMapMatch", "FriendWorldMapMatch", "FriendMatch"} {
		if strings.HasPrefix(name, p) {
			return 12
		}
	}
	if strings.HasPrefix(name, "CourseMatch") {
		return 4
	}
	if name == "privateMatchmakingMax2Test" {
		return 2
	}
	// Super Mario Party Jamboree matchmaking configs (verified from v2.4.0 matching00.nro / menu00.nro):
	// BqP1/P2/P4/P8/P20MatchmakingConfigs and BqP4NoEasePaticipantConfigs (CreateGameSessionCreationTicket
	// omits max_participant_count on the wire, relying on the config name).
	switch name {
	case "BqP1MatchmakingConfigs":
		return 1
	case "BqP2MatchmakingConfigs":
		return 2
	case "BqP4MatchmakingConfigs", "BqP4NoEasePaticipantConfigs":
		return 4
	case "BqP8MatchmakingConfigs":
		return 8
	case "BqP20MatchmakingConfigs":
		return 20
	}
	// Splatoon 3 matchmaking configs (verified from v11.3.0 binary):
	// private_match = 10 (8 players + 2 spectators); join_room_{2,4,8} = 2/4/8;
	// minigame_config (Tableturf online) = 2; coop_* (Salmon Run/Big Run/Eggstra Work) = 4;
	// regular_match, bankara_match_*, x_match_*, fest_match_*, league_match_* = 8.
	switch {
	case strings.Contains(name, "private_match"):
		return 10
	case strings.HasPrefix(name, "join_room_2_"):
		return 2
	case strings.HasPrefix(name, "join_room_4_"):
		return 4
	case strings.HasPrefix(name, "join_room_8_"):
		return 8
	case name == "minigame_config":
		return 2
	case strings.HasPrefix(name, "coop_"):
		return 4
	case name == "regular_match_config",
		strings.HasPrefix(name, "bankara_match_"),
		strings.HasPrefix(name, "x_match_"),
		strings.HasPrefix(name, "fest_match_"),
		strings.HasPrefix(name, "league_match_"):
		return 8
	}
	if !strings.HasPrefix(name, "Mmc_") {
		return 0
	}
	head := strings.TrimRightFunc(name, func(r rune) bool { return r >= '0' && r <= '9' })
	n, err := strconv.Atoi(name[len(head):]) // "" (no trailing number) is an error too
	if err != nil || n < 2 || n > 16 {
		return 0
	}
	return int32(n)
}

// ---- finding and joining ----

func (g *sessionServer) GetGameSession(ctx context.Context, req *mmpb.GetGameSessionRequest) (*mmpb.GameSession, error) {
	viewer := callerUID(ctx)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.sessions[lastSeg(req.GetName())] == nil {
		return nil, status.Errorf(codes.NotFound, "game session %q not found", req.GetName())
	}
	return g.withMembers(lastSeg(req.GetName()), viewer), nil
}

func (g *sessionServer) BatchGetGameSessions(ctx context.Context, req *mmpb.BatchGetGameSessionsRequest) (*mmpb.BatchGetGameSessionsResponse, error) {
	viewer := callerUID(ctx)
	g.mu.Lock()
	defer g.mu.Unlock()
	out := &mmpb.BatchGetGameSessionsResponse{}
	for _, n := range req.GetNames() {
		if g.sessions[lastSeg(n)] != nil {
			out.GameSessions = append(out.GameSessions, g.withMembers(lastSeg(n), viewer))
		}
	}
	return out, nil
}

// QueryGameSessions lists joinable farms. Filters honoured: users (sessions any of them is in —
// "friends' farms"), properties (every requested field must match), min_vacancy_count.
// ponytail: linear scan; fine for a private network.
func (g *sessionServer) QueryGameSessions(ctx context.Context, req *mmpb.QueryGameSessionsRequest) (*mmpb.QueryGameSessionsResponse, error) {
	diag("QueryGameSessions", req)
	searchCfg := lastSeg(req.GetGameSessionSearchConfig())
	if searchCfg == "FriendSearch" || (titleOptions.IndexedSessionProperties && len(req.GetUsers()) > 0) {
		if err := friendSearchAllowed(ctx, req.GetUsers()); err != nil {
			return nil, err
		}
	}
	mine := callerVersion(ctx)
	viewer := callerUID(ctx)
	g.mu.Lock()
	defer g.mu.Unlock()
	out := &mmpb.QueryGameSessionsResponse{}
	active := 0
	var skips []string
	recordSkip := func(id, reason string) {
		if len(skips) < 5 {
			skips = append(skips, fmt.Sprintf("[MM] QueryGameSessions: skip %s reason=%s", redact.Tag(id), reason))
		}
	}
	for id, s := range g.sessions {
		if s.GetState() != mmpb.GameSession_ACTIVE || friendPool(s) {
			continue
		}
		active++
		if !g.versionFits(id, mine) {
			log.Printf("[MM] QueryGameSessions: %s hidden (version %s, caller %s)", redact.Tag(id), g.versions[id], mine)
			continue
		}
		if titleOptions.IndexedSessionProperties {
			if sessCfg := g.configs[id]; !searchConfigMatchesSession(searchCfg, sessCfg) {
				recordSkip(id, fmt.Sprintf("cfg(have=%s want=%s)", sessCfg, searchCfg))
				continue
			}
		}
		full := g.withMembers(id, viewer)
		if len(req.GetUsers()) == 0 {
			if !full.GetIsPublic() {
				recordSkip(id, "private")
				continue
			}
			if !full.GetCanParticipate() {
				recordSkip(id, "closed")
				continue
			}
		}
		if req.GetMinVacancyCount() > 0 && full.MaxParticipantCount-full.CurrentParticipantCount < req.GetMinVacancyCount() {
			recordSkip(id, "vacancy")
			continue
		}
		if k, haveKind, wantKind, ok := propsMismatch(full.GetProperties(), req.GetProperties(), titleOptions.IndexedSessionProperties); !ok {
			recordSkip(id, fmt.Sprintf("props(key=%s have=%s want=%s)", k, haveKind, wantKind))
			continue
		}
		if !hasAnyUser(full, req.GetUsers()) {
			recordSkip(id, "users")
			continue
		}
		out.GameSessions = append(out.GameSessions, full)
		if ps := req.GetPageSize(); ps > 0 && len(out.GameSessions) >= int(ps) {
			break
		}
	}
	log.Printf("[MM] QueryGameSessions cfg=%s users=%d props=%s active=%d -> %d session(s)", searchCfg, len(req.GetUsers()), propSchema(req.GetProperties()), active, len(out.GameSessions))
	if len(out.GameSessions) == 0 {
		for _, line := range skips {
			log.Print(line)
		}
	}
	if len(out.GameSessions) > 0 {
		diag("QueryGameSessions response", out)
	}
	return out, nil
}

func valKind(v *commonpb.Value) string {
	if v == nil {
		return "missing"
	}
	if v.GetValueType() == nil {
		return "empty"
	}
	switch x := v.GetValueType().(type) {
	case *commonpb.Value_NullValue:
		return "null"
	case *commonpb.Value_BooleanValue:
		return "bool"
	case *commonpb.Value_IntegerValue:
		return "int"
	case *commonpb.Value_FloatValue:
		return "float"
	case *commonpb.Value_DoubleValue:
		return "double"
	case *commonpb.Value_TimestampValue:
		return "ts"
	case *commonpb.Value_StringValue:
		return "str"
	case *commonpb.Value_BytesValue:
		return "bytes"
	case *commonpb.Value_ArrayValue:
		return fmt.Sprintf("array(%d)", len(x.ArrayValue.GetValues()))
	case *commonpb.Value_MapValue:
		return fmt.Sprintf("map(%d)", len(x.MapValue.GetFields()))
	case *commonpb.Value_ReferenceValue:
		return "ref"
	default:
		return "unknown"
	}
}

func propSchema(m *commonpb.MapValue) string {
	fields := m.GetFields()
	if len(fields) == 0 {
		return "none"
	}
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s(%s)", k, valKind(fields[k])))
	}
	return strings.Join(parts, ",")
}

// searchConfigMatchesSession keeps lobby searches scoped to lobby sessions and quest searches
// scoped to quest sessions on titles using IndexedSessionProperties (e.g. Monster Hunter Rise's
// Lobby_MR_* vs Lobby4Max_MR and NormalQuest14_MR_V2).
func searchConfigMatchesSession(searchCfg, sessCfg string) bool {
	if searchCfg == "" || sessCfg == "" {
		return true
	}
	if strings.HasPrefix(searchCfg, "Lobby") {
		return strings.HasPrefix(sessCfg, "Lobby")
	}
	if strings.Contains(searchCfg, "Quest") {
		return strings.Contains(sessCfg, "Quest")
	}
	return true
}

// propsMismatch checks every requested property against have; empty/NullValue entries act as
// "any", an empty StringValue ("") matches an absent key (e.g. Super Mario Party Jamboree's
// BqGameSessionSearchConfigs passes searchWord="" while newly created sessions omit searchWord
// until AllowReentry/RecreateSessionFiber stamps one), and an ArrayValue query against a scalar
// stored property matches any listed element. When ignoreUnmapped is true (IndexedSessionProperties),
// query keys absent from have are skipped while keys present on have (such as "Gr") still match strictly.
func propsMismatch(have, want *commonpb.MapValue, ignoreUnmapped bool) (string, string, string, bool) {
	fields := want.GetFields()
	if len(fields) == 0 {
		return "", "", "", true
	}
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	haveFields := have.GetFields()
	for _, k := range keys {
		v := fields[k]
		if v == nil || v.GetValueType() == nil {
			continue
		}
		if _, isNull := v.GetValueType().(*commonpb.Value_NullValue); isNull {
			continue
		}
		hv, exists := haveFields[k]
		if !exists {
			if ignoreUnmapped {
				continue
			}
			if sv, isStr := v.GetValueType().(*commonpb.Value_StringValue); isStr && sv.StringValue == "" {
				continue
			}
		}
		if av, isArr := v.GetValueType().(*commonpb.Value_ArrayValue); isArr && len(av.ArrayValue.GetValues()) > 0 && hv != nil {
			if _, haveIsArr := hv.GetValueType().(*commonpb.Value_ArrayValue); !haveIsArr {
				matched := false
				for _, elem := range av.ArrayValue.GetValues() {
					if proto.Equal(hv, elem) {
						matched = true
						break
					}
				}
				if matched {
					continue
				}
				return k, valKind(hv), valKind(v), false
			}
		}
		if !proto.Equal(hv, v) {
			return k, valKind(hv), valKind(v), false
		}
	}
	return "", "", "", true
}

func propsMatch(have, want *commonpb.MapValue) bool {
	_, _, _, ok := propsMismatch(have, want, false)
	return ok
}

// friendSearchAllowed: a FriendSearch names whose rooms to look in, and each of them must be the
// caller or one of the caller's friends; otherwise it would list a stranger's private rooms.
func friendSearchAllowed(ctx context.Context, users []string) error {
	if len(users) == 0 {
		return status.Error(codes.InvalidArgument, "FriendSearch names no user")
	}
	me, err := callerUser(ctx)
	if err != nil {
		return err
	}
	pid, ok := callerPID(ctx)
	if !ok {
		return status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	acct, err := lookupAccount(pid)
	if err != nil {
		log.Printf("[MM] FriendSearch: account lookup for pid=%s: %s", redact.Tag(pid), redact.Err(err))
		return status.Error(codes.Unavailable, "friend list unavailable")
	}
	allowed := map[string]bool{lastSeg(me): true}
	for _, f := range acct.Friends {
		allowed[f.UserID()] = true
	}
	for _, u := range users {
		if id := lastSeg(u); id != "current" && !allowed[id] {
			return status.Errorf(codes.PermissionDenied, "FriendSearch: %s is not a friend", id)
		}
	}
	return nil
}

func hasAnyUser(s *mmpb.GameSession, users []string) bool {
	if len(users) == 0 {
		return true
	}
	for _, us := range s.GetUserSessions() {
		for _, u := range users {
			if lastSeg(us.GetUser()) == lastSeg(u) {
				return true
			}
		}
	}
	return false
}

func (g *sessionServer) JoinGameSession(ctx context.Context, req *mmpb.JoinGameSessionRequest) (*mmpb.JoinGameSessionResponse, error) {
	diag("JoinGameSession", req)
	user, err := callerUser(ctx)
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	gsid := lastSeg(req.GetName())
	s := g.sessions[gsid]
	ud := userDef(user, firstUserDef(req.GetUserDefinitions()))
	if s == nil || (friendPool(s) && !memberOf(g.members[gsid], ud.GetUser())) {
		// a friend pool is entered through the Matchmaker from its base room, never by name
		return nil, status.Errorf(codes.NotFound, "game session %q not found", req.GetName())
	}
	if mine := callerVersion(ctx); !memberOf(g.members[gsid], ud.GetUser()) && !g.versionFits(gsid, mine) {
		// Another version's session does not exist for this player.
		log.Printf("[MM] Join %s refused for %s (version %s, theirs %s)", redact.Tag(gsid), redact.Seg(ud.GetUser()), g.versions[gsid], mine)
		return nil, status.Errorf(codes.NotFound, "game session %q not found", req.GetName())
	}
	if !s.GetCanParticipate() && !memberOf(g.members[gsid], ud.GetUser()) {
		return nil, status.Error(codes.FailedPrecondition, "game session is closed")
	}
	if s.GetPassword() != "" && req.GetPassword() != s.GetPassword() {
		return nil, status.Error(codes.PermissionDenied, "wrong password")
	}
	if int32(len(g.members[gsid])) >= s.GetMaxParticipantCount() && !memberOf(g.members[gsid], ud.GetUser()) {
		return nil, status.Error(codes.ResourceExhausted, "game session is full")
	}
	userSess := s.GetName() + "/userSessions/" + uuid4()
	n := g.addMember(gsid, &mmpb.UserSession{Name: userSess, User: ud.GetUser(), State: mmpb.UserSession_ACTIVE, Team: ud.GetTeam(), Attributes: ud.GetAttributes(), LatencyData: ud.GetLatencyData(), CreateTime: timestamppb.Now()})
	log.Printf("[MM] Join %s <- %s (%d/%d)", redact.Tag(gsid), redact.Seg(ud.GetUser()), n, s.GetMaxParticipantCount())
	return &mmpb.JoinGameSessionResponse{
		GameSession:         g.withMembers(gsid, lastSeg(user)),
		MatchedUserSessions: []*mmpb.MatchedUserSession{matched(ctx, ud, s.GetName(), userSess)},
	}, nil
}

// dropMember removes a departed player from the farm's member list; when the host (rank 1, first
// member) goes, or nobody is left, the farm is gone too — otherwise QueryGameSessions keeps
// listing a farm nobody hosts and joiners time out against it. Locks g.mu only.
func (g *sessionServer) dropMember(gsid, user string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	list := g.members[gsid]
	if len(list) == 0 {
		return
	}
	_, pooled := g.pools[gsid]
	if !pooled && lastSeg(list[0].GetUser()) == lastSeg(user) {
		g.deleteSessionLocked(gsid)
		log.Printf("[MM] host %s left: farm %s closed", redact.Seg(user), redact.Tag(gsid))
		return
	}
	kept := list[:0]
	for _, m := range list {
		if lastSeg(m.GetUser()) != lastSeg(user) {
			kept = append(kept, m)
		}
	}
	g.members[gsid] = kept
	if s := g.sessions[gsid]; s != nil {
		s.CurrentParticipantCount = int32(len(kept))
	}
	if pooled && len(kept) == 0 { // a pool has no host: it closes with its last member
		g.deleteSessionLocked(gsid)
		log.Printf("[MM] pool session %s emptied and closed", redact.Tag(gsid))
		return
	}
	log.Printf("[MM] %s left farm %s (%d left)", redact.Seg(user), redact.Tag(gsid), len(kept))
}

// friendPool: a Matchmaker session tied to a base room through FriendGameSessionId. It is
// never listed nor joinable as a room of its own (docs/provenance.md of Wonder).
func friendPool(s *mmpb.GameSession) bool {
	return s.GetProperties().GetFields()["FriendGameSessionId"].GetStringValue() != ""
}

func memberOf(list []*mmpb.UserSession, user string) bool {
	for _, m := range list {
		if m.GetUser() == user {
			return true
		}
	}
	return false
}

func preservedConfigProps(cur, next *commonpb.MapValue) *commonpb.MapValue {
	curFields, nextFields := cur.GetFields(), next.GetFields()
	var keep map[string]*commonpb.Value
	for _, k := range []string{"_BaseConfigName", "_AliasSuffix"} {
		if _, has := nextFields[k]; !has {
			if v, ok := curFields[k]; ok {
				if keep == nil {
					keep = map[string]*commonpb.Value{}
				}
				keep[k] = v
			}
		}
	}
	if keep == nil {
		return nil
	}
	return &commonpb.MapValue{Fields: keep}
}

// SyncGameSession lets the host push its current session (properties, capacity, public flag).
// Only the host: the first member is the one that created the farm.
func (g *sessionServer) SyncGameSession(ctx context.Context, req *mmpb.SyncGameSessionRequest) (*mmpb.SyncGameSessionResponse, error) {
	if !req.GetKeepAliveOnly() {
		diag("SyncGameSession", req)
	}
	caller, err := callerUser(ctx)
	if err != nil {
		return nil, err
	}
	gsid := lastSeg(req.GetGameSession().GetName())
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.sessions[gsid]
	if s == nil {
		return nil, status.Errorf(codes.NotFound, "game session %q not found", req.GetGameSession().GetName())
	}
	if mem := g.members[gsid]; len(mem) == 0 || lastSeg(mem[0].GetUser()) != lastSeg(caller) {
		return nil, status.Error(codes.PermissionDenied, "only the host syncs a game session")
	}
	if in := req.GetGameSession(); !req.GetKeepAliveOnly() && in != nil {
		if in.Properties != nil {
			props := in.Properties
			if titleOptions.ConfigProperties {
				if keep := preservedConfigProps(s.Properties, in.Properties); keep != nil {
					props = mergeFields(in.Properties, keep)
				}
			}
			s.Properties = props
		}
		if in.GetMaxParticipantCount() > 0 {
			s.MaxParticipantCount = in.GetMaxParticipantCount()
		}
		s.IsPublic, s.Password, s.CanParticipate = in.GetIsPublic(), in.GetPassword(), in.GetCanParticipate()
		if in.GetState() != mmpb.GameSession_STATE_UNSPECIFIED {
			s.State = in.GetState()
		}
	}
	return &mmpb.SyncGameSessionResponse{UserSessions: append([]*mmpb.UserSession(nil), g.members[gsid]...)}, nil
}

func (g *sessionServer) ListUserSessions(ctx context.Context, req *mmpb.ListUserSessionsRequest) (*mmpb.ListUserSessionsResponse, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return &mmpb.ListUserSessionsResponse{UserSessions: append([]*mmpb.UserSession(nil), g.members[lastSeg(req.GetParent())]...)}, nil
}

func (g *sessionServer) GetUserSession(ctx context.Context, req *mmpb.GetUserSessionRequest) (*mmpb.UserSession, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, list := range g.members {
		for _, us := range list {
			if us.GetName() == req.GetName() {
				return us, nil
			}
		}
	}
	return nil, status.Errorf(codes.NotFound, "user session %q not found", req.GetName())
}

// ---- invites by code ----

// shortAliases is the collection name the NPLN SDK parses, capital G and all: the SDK compares
// it byte for byte (23 bytes, Dinkum's NPLN 1.43.3, read from its code 2026-09-18) and aborts the
// game when the room-code answer says "gameSessionShortAliases".
const shortAliases = "/GameSessionShortAliases/"

// roomCodeLetters: Dinkum's room-code screen takes 6 characters, all caps, and refuses I, O, Z
// and symbols (seen on a console, 2026-09-18). Letters only, so the code fits whether or not
// the field takes digits.
const roomCodeLetters = "ABCDEFGHJKLMNPQRSTUVWXY"

func roomCode() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = roomCodeLetters[int(b[i])%len(roomCodeLetters)]
	}
	return string(b)
}

// CreateGameSessionShortAlias mints the room code, every name spelled with the real tenant.
// Only the room host (or a member of a hostless matchmaker pool) may mint a code for it.
func (g *sessionServer) CreateGameSessionShortAlias(ctx context.Context, req *mmpb.CreateGameSessionShortAliasRequest) (*mmpb.GameSessionShortAlias, error) {
	caller, err := callerUser(ctx)
	if err != nil {
		return nil, err
	}
	gsid := lastSeg(req.GetGameSessionShortAlias().GetGameSession())
	g.mu.Lock()
	defer g.mu.Unlock()
	if gsid == "" || g.sessions[gsid] == nil {
		return nil, status.Errorf(codes.NotFound, "game session %q not found", req.GetGameSessionShortAlias().GetGameSession())
	}
	mem := g.members[gsid]
	_, pooled := g.pools[gsid]
	if pooled {
		if !hasUID(mem, lastSeg(caller)) {
			return nil, status.Error(codes.PermissionDenied, "only a session member creates a short alias")
		}
	} else if len(mem) == 0 || lastSeg(mem[0].GetUser()) != lastSeg(caller) {
		return nil, status.Error(codes.PermissionDenied, "only the host creates a short alias")
	}
	code := roomCode()
	for g.aliases[code] != "" {
		code = roomCode()
	}
	gs := tenantFromCtx(ctx) + "/gameSessions/" + gsid
	g.aliases[code] = gs
	if titleOptions.ConfigProperties {
		g.sessions[gsid].Properties = mergeFields(g.sessions[gsid].Properties, &commonpb.MapValue{Fields: map[string]*commonpb.Value{
			"_AliasSuffix": {ValueType: &commonpb.Value_StringValue{StringValue: code}},
		}})
	}
	return &mmpb.GameSessionShortAlias{Name: tenantFromCtx(ctx) + shortAliases + code, GameSession: gs, ExpireTime: timestamppb.New(time.Now().Add(time.Hour))}, nil
}

func (g *sessionServer) GetGameSessionShortAlias(ctx context.Context, req *mmpb.GetGameSessionShortAliasRequest) (*mmpb.GameSessionShortAlias, error) {
	code := strings.ToUpper(lastSeg(req.GetName())) // typed codes may come in any case
	g.mu.Lock()
	gs := g.aliases[code]
	if gs != "" && g.sessions[lastSeg(gs)] == nil {
		delete(g.aliases, code)
		gs = ""
	}
	g.mu.Unlock()
	if gs == "" {
		return nil, status.Errorf(codes.NotFound, "alias %q not found", req.GetName())
	}
	return &mmpb.GameSessionShortAlias{Name: tenantFromCtx(ctx) + shortAliases + code, GameSession: gs, ExpireTime: timestamppb.New(time.Now().Add(time.Hour))}, nil
}

// ---- connectivity ----

// roomOf is the session uid entered most recently and the routing input of its host. With no
// session (ICE asked before any room) the caller stands for its own future room.
func (g *sessionServer) roomOf(uid string) (string, roomHost) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var gsid string
	var at time.Time
	for id, list := range g.members {
		for _, m := range list {
			if lastSeg(m.GetUser()) != uid {
				continue
			}
			if t := m.GetCreateTime().AsTime(); gsid == "" || t.After(at) {
				gsid, at = id, t
			}
		}
	}
	if h, ok := g.hosts[gsid]; ok {
		return gsid, h
	}
	return gsid, hostOf(uid)
}

func (g *sessionServer) AllocateIceServerSet(ctx context.Context, req *mmpb.AllocateIceServerSetRequest) (*mmpb.IceServerSet, error) {
	diag("AllocateIceServerSet", req)
	// Shape observed in Nintendo's own answers: a STUN server AND a
	// TURN server (shared-secret credentials "<exp>:<user>" / base64(HMAC-SHA1)), `ttl` PRESENT
	// but empty, client cache 90 s. With the set incomplete (no TURN, or a field missing) Pia
	// rejects it silently and never sends a single STUN probe — which is exactly what left our
	// host's session mesh unstarted (glue stuck in CreateSessionAsync, no station, no lobby data).
	tn := tenantFromCtx(ctx)
	// The credentials are minted for the caller, whoever the request names.
	user, err := callerUser(ctx)
	if err != nil {
		return nil, err
	}
	// The request names no session: the caller's is the one it entered last (a host asks right
	// after creating, a joiner right after joining). Its host's region decides for everyone in it.
	gsid, h := g.roomOf(lastSeg(user))
	stunHost, stunPort, turnHost, turnPort := iceFor(routingTable(), gsid, h)
	exp := time.Now().Add(time.Hour).Unix()
	turnUser := fmt.Sprintf("%d:%s", exp, user)
	var password string
	shared, err := sharedICE(ctx, h.country)
	if err != nil {
		connectivity.RecordICE(true, false)
		return nil, err
	}
	if shared != nil {
		stunHost, stunPort, _ = connectivity.Endpoint(shared.STUN)
		turnHost, turnPort, _ = connectivity.Endpoint(shared.TURN)
		turnUser, password = shared.Username, shared.Password
	} else {
		mac := hmac.New(sha1.New, []byte(os.Getenv("NPLN_TURN_SECRET")))
		mac.Write([]byte(turnUser))
		password = base64.StdEncoding.EncodeToString(mac.Sum(nil))
	}
	connectivity.RecordICE(shared != nil, true)
	set := &mmpb.IceServerSet{
		Name:       tn + "/iceServerSets/static",
		StunServer: &mmpb.StunServer{Host: stunHost, Port: stunPort, Protocol: mmpb.StunServer_UDP},
		TurnServers: []*mmpb.TurnServer{{
			Host: turnHost, Port: turnPort, Protocol: mmpb.TurnServer_UDP,
			Username: turnUser, Password: password,
		}},
		Ttl:                 &durationpb.Duration{},
		ClientCacheDuration: durationpb.New(90 * time.Second),
		UpdateTime:          timestamppb.Now(),
	}
	log.Printf("[MM] AllocateIceServerSet user=%s session=%s -> STUN %s:%d TURN %s:%d", redact.Seg(user), redact.Tag(gsid), stunHost, set.StunServer.Port, turnHost, set.TurnServers[0].Port)
	if shared != nil {
		log.Print("[Connectivity] ICE allocated by shared service")
	}
	return set, nil
}

func (g *sessionServer) ListLatencyMeasurementServers(ctx context.Context, req *mmpb.ListLatencyMeasurementServersRequest) (*mmpb.ListLatencyMeasurementServersResponse, error) {
	// The console pings each server with a STUN Binding Request and accepts any reply from that
	// exact address that echoes its transaction id, so the STUN server is the latency server. A
	// default of 127.0.0.1 sent a real Switch's probes to its own loopback: Splatoon 3 then gave
	// up online about 6 s later, while Harbor carried on (titles/splatoon-3/docs/provenance.md).
	host := envOr("NPLN_LATENCY_HOST", envOr("NPLN_STUN_HOST", "127.0.0.1"))
	port := envInt("NPLN_LATENCY_PORT", envInt("NPLN_STUN_PORT", 3478))
	tenant := tenantFromCtx(ctx)
	servers := []*mmpb.LatencyMeasurementServer{
		{Name: tenant + "/latencyMeasurementServers/eu-01-udp", Region: "europe-west2"},
	}
	if titleOptions.LatencyServers != nil {
		servers = titleOptions.LatencyServers(tenant)
	}
	// A candidate whose GCP region has a node gets that node's STUN, so the console measures a
	// real path; every other candidate answers from here, as before federation.
	t := routingTable()
	var tester bool
	if _, uid, ok := bearer(ctx); ok {
		tester = playerOf(uid).tester
	}
	for _, server := range servers {
		server.Host = host
		server.Port = port
		if addr := latencyNode(t, server.GetRegion(), tester); addr != "" {
			server.Host, server.Port = hostPort(addr, 3478)
		}
		server.Protocol = mmpb.LatencyMeasurementServer_UDP
	}
	return &mmpb.ListLatencyMeasurementServersResponse{LatencyMeasurementServers: servers}, nil
}
