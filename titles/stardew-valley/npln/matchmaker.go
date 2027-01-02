package npln

// matchmaker — nn.npln.matchmaking.v1.Matchmaker: public matching by ticket, as Super Mario Bros.
// Wonder uses it (facts: titles/super-mario-bros-wonder/docs/provenance.md). A ticket names a
// config and carries a MatchingKey attribute; tickets agreeing on config, key and friend room
// land in one shared session until it is full. A friend pool is such a session tied to a base
// room (a FriendMatch room made through GameSessionService) by FriendGameSessionId: only that
// room's members may enter it, and it is never listed as a room of its own.
//
// Pool sessions live in the sessionServer's own maps, so gamesync, JoinGameSession and leaving
// treat them like any room; g.pools marks them (a pool has no host and closes when empty).
//
// ponytail: in-memory like the rest of the session state; a restart empties every pool.

import (
	"context"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonpb "github.com/openpak/npln/proto/common"
	mmpb "github.com/openpak/npln/proto/matchmaking/v1"
	"github.com/openpak/npln/redact"
)

// placeDelay is the pause between the SEARCHING and PLACING updates of a ticket and the result.
var placeDelay = 300 * time.Millisecond

// matchQueueTimeout caps how long a ticket stays in SEARCHING under WaitForFullMatch before
// transitioning to TIMED_OUT ("Not enough players"). Must stay below Splatoon 3's ~210 s
// TrackMatchmakingTicket client stream deadline so the server delivers TIMED_OUT cleanly
// instead of the client cancelling with RST_STREAM (twice, ~420 s) and raising 2321-4992.
var matchQueueTimeout = 180 * time.Second

// matchDeadlineMargin is how far ahead of an incoming gRPC call deadline (grpc-timeout)
// TrackMatchmakingTicket emits TIMED_OUT so the client receives a clean terminal state
// before its own deadline cancels the stream.
var matchDeadlineMargin = 10 * time.Second

func effectiveQueueTimeout(ctx context.Context) (time.Duration, time.Duration) {
	wait := matchQueueTimeout
	var rem time.Duration
	if deadline, ok := ctx.Deadline(); ok {
		rem = time.Until(deadline)
		if rem > matchDeadlineMargin {
			if capped := rem - matchDeadlineMargin; wait <= 0 || capped < wait {
				wait = capped
			}
		} else if rem > 0 && (wait <= 0 || rem/2 < wait) {
			wait = rem / 2
		}
	}
	return wait, rem
}

type mmTicket struct {
	t         *mmpb.MatchmakingTicket // as created: SEARCHING, concrete user definitions
	owner     string                  // caller user id
	tenant    string                  // caller tenant resource
	version   string                  // caller title version (appversion.go)
	key       string                  // poolKey(t)
	capacity  int32                   // target lobby size for WaitForFullMatch
	backfill  string                  // target game session id when this is a backfill ticket
	createdAt time.Time               // when queued (WaitForFullMatch)
	gsid      string                  // the session it was placed in, once matched
	state     mmpb.MatchmakingTicket_State
	ready     chan struct{} // closed when state leaves SEARCHING (WaitForFullMatch)
	closed    bool
}

func (t *mmTicket) finishLocked(st mmpb.MatchmakingTicket_State) {
	if t.closed {
		return
	}
	t.state = st
	t.closed = true
	if t.ready != nil {
		close(t.ready)
	}
}

type coopTimerEntry struct {
	anchor *mmTicket
	timer  *time.Timer
}

type matchmaker struct {
	mmpb.UnimplementedMatchmakerServer
	rooms *sessionServer

	mu         sync.Mutex
	tickets    map[string]*mmTicket       // ticket id -> ticket
	waiting    map[string][]*mmTicket     // poolKey -> FIFO queue of SEARCHING tickets (WaitForFullMatch)
	coopTimers map[string]*coopTimerEntry // poolKey -> pending partial-fill timer for coop_*
}

func newMatchmaker(rooms *sessionServer) *matchmaker {
	return &matchmaker{
		rooms:      rooms,
		tickets:    map[string]*mmTicket{},
		waiting:    map[string][]*mmTicket{},
		coopTimers: map[string]*coopTimerEntry{},
	}
}

func isPartialCoopConfig(cfg string) bool {
	name := lastSeg(cfg)
	return strings.HasPrefix(name, "coop_") && !strings.Contains(name, "private")
}

func strAttr(ud *mmpb.UserDefinition, k string) string {
	return ud.GetAttributes().GetFields()[k].GetStringValue()
}

func attrKey(ud *mmpb.UserDefinition, k string) string {
	v := ud.GetAttributes().GetFields()[k]
	if v == nil {
		return ""
	}
	switch x := v.GetValueType().(type) {
	case *commonpb.Value_StringValue:
		return x.StringValue
	case *commonpb.Value_IntegerValue:
		return strconv.FormatInt(x.IntegerValue, 10)
	case *commonpb.Value_BooleanValue:
		return strconv.FormatBool(x.BooleanValue)
	default:
		return ""
	}
}

// validateTicketUsers checks the ticket's user_definitions: a solo ticket must name only the
// caller; a party ticket (2..4 users, e.g. Splatoon 3 X Battle Duo / Anarchy Open / Salmon Run /
// Splatfest / Challenge squads) must include the caller and every teammate must either have
// issued a valid user_delegation_token to the caller or currently share an active session with
// the caller.
func (m *matchmaker) validateTicketUsers(uds []*mmpb.UserDefinition, uid string, delegationTokens []string) error {
	if len(uds) == 0 || len(uds) > 4 {
		return status.Error(codes.InvalidArgument, "a ticket carries one to four user definitions")
	}
	if len(uds) == 1 {
		if u := lastSeg(uds[0].GetUser()); u != "" && u != "current" && u != uid {
			return status.Error(codes.PermissionDenied, "a ticket may only name its caller")
		}
		return nil
	}
	hasCaller := false
	others := make([]string, 0, len(uds)-1)
	seen := map[string]bool{}
	for _, ud := range uds {
		u := lastSeg(ud.GetUser())
		if u == "" || u == "current" {
			u = uid
		}
		if seen[u] {
			return status.Error(codes.InvalidArgument, "duplicate user in matchmaking ticket")
		}
		seen[u] = true
		if u == uid {
			hasCaller = true
		} else {
			others = append(others, u)
		}
	}
	if !hasCaller {
		return status.Error(codes.PermissionDenied, "a ticket must include its caller")
	}
	delegated := delegatedUsers(delegationTokens, uid, mmpb.DelegationAction_ANY_PARTICIPATION)
	g := m.rooms
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, other := range others {
		if delegated[other] {
			continue
		}
		shared := false
		for gsid, mem := range g.members {
			if g.sessions[gsid].GetState() == mmpb.GameSession_ACTIVE && hasUID(mem, uid) && hasUID(mem, other) {
				shared = true
				break
			}
		}
		if !shared {
			return status.Error(codes.PermissionDenied, "party members must delegate or share an active room with the caller")
		}
	}
	return nil
}

func (m *matchmaker) CreateMatchmakingTicket(ctx context.Context, req *mmpb.CreateMatchmakingTicketRequest) (*mmpb.MatchmakingTicket, error) {
	diag("CreateMatchmakingTicket", req)
	user, err := callerUser(ctx)
	if err != nil {
		return nil, err
	}
	callerID := lastSeg(user)
	in := req.GetMatchmakingTicket()
	bfGSID := lastSeg(in.GetBackfill().GetGameSession())
	cfg := lastSeg(in.GetMatchmakingConfig())
	if cfg == "" {
		return nil, status.Error(codes.InvalidArgument, "a ticket names a matchmaking config")
	}
	tn := tenantFromCtx(ctx)
	var uds []*mmpb.UserDefinition
	if bfGSID != "" {
		g := m.rooms
		g.mu.Lock()
		s := g.sessions[bfGSID]
		isMember := s != nil && s.GetState() == mmpb.GameSession_ACTIVE && hasUID(g.members[bfGSID], callerID)
		g.mu.Unlock()
		if s == nil || s.GetState() != mmpb.GameSession_ACTIVE {
			return nil, status.Error(codes.NotFound, "backfill game session is not active")
		}
		if !isMember {
			return nil, status.Error(codes.PermissionDenied, "caller is not a member of the backfill session")
		}
		for _, raw := range in.GetUserDefinitions() {
			u := raw.GetUser()
			if id := lastSeg(u); id == "" || id == "current" {
				u = user
			} else {
				u = tn + "/users/" + id
			}
			uds = append(uds, userDef(u, raw))
		}
	} else {
		if err := m.validateTicketUsers(in.GetUserDefinitions(), callerID, req.GetUserDelegationTokens()); err != nil {
			return nil, err
		}
		uds = make([]*mmpb.UserDefinition, len(in.GetUserDefinitions()))
		for i, raw := range in.GetUserDefinitions() {
			u := raw.GetUser()
			if id := lastSeg(u); id == "" || id == "current" {
				u = user
			} else {
				u = tn + "/users/" + id
			}
			uds[i] = userDef(u, raw)
		}
		if err := m.friendPoolAllowed(cfg, strAttr(uds[0], "FriendGameSessionId"), user); err != nil {
			return nil, err
		}
	}
	t := &mmpb.MatchmakingTicket{
		Name:              tn + "/matchmakingTickets/" + uuid4(),
		MatchmakingConfig: tn + "/matchmakingConfigs/" + cfg,
		Backfill:          in.GetBackfill(),
		UserDefinitions:   uds,
		State:             mmpb.MatchmakingTicket_SEARCHING,
	}
	key := poolKey(t)
	if bfGSID != "" {
		m.rooms.mu.Lock()
		if pk := m.rooms.pools[bfGSID]; pk != "" {
			key = pk
		}
		m.rooms.mu.Unlock()
	}
	capacity := capacityFromConfig(cfg)
	if capacity == 0 {
		capacity = defaultMaxParticipants()
	}
	tk := &mmTicket{
		t:         t,
		owner:     callerID,
		tenant:    tn,
		version:   callerVersion(ctx),
		key:       key,
		capacity:  capacity,
		backfill:  bfGSID,
		createdAt: time.Now(),
		state:     mmpb.MatchmakingTicket_SEARCHING,
		ready:     make(chan struct{}),
	}
	m.mu.Lock()
	if titleOptions.WaitForFullMatch {
		// Replace any earlier SEARCHING ticket from the same owner so a re-queueing player
		// cannot occupy multiple seats in one match.
		for id, prev := range m.tickets {
			if prev.owner == callerID && !prev.closed && prev.backfill == bfGSID {
				m.removeWaitingLocked(prev)
				prev.finishLocked(mmpb.MatchmakingTicket_CANCELLED)
				delete(m.tickets, id)
			}
		}
		m.tickets[lastSeg(t.Name)] = tk
		m.waiting[key] = append(m.waiting[key], tk)
		m.tryMatchLocked(key)
	} else {
		m.tickets[lastSeg(t.Name)] = tk
	}
	m.mu.Unlock()
	var matchKey string
	if len(uds) > 0 {
		matchKey = strAttr(uds[0], "MatchingKey")
	}
	log.Printf("[MM] Matchmaker ticket %s config=%s key=%s users=%d backfill=%s by %s", redact.Seg(t.Name), redact.Tag(cfg), redact.Tag(matchKey), len(uds), redact.Tag(bfGSID), redact.Seg(user))
	return proto.Clone(t).(*mmpb.MatchmakingTicket), nil
}

// friendPoolAllowed: a Friend* config needs the base room, active, with the caller already in
// it (holding a room id is not membership); any other config may not name one.
func (m *matchmaker) friendPoolAllowed(cfg, room, user string) error {
	if !strings.HasPrefix(cfg, "Friend") {
		if room != "" {
			return status.Error(codes.InvalidArgument, "FriendGameSessionId needs a Friend config")
		}
		return nil
	}
	if room == "" {
		return status.Error(codes.InvalidArgument, "FriendGameSessionId required")
	}
	g := m.rooms
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.sessions[lastSeg(room)]
	if s == nil || s.GetState() != mmpb.GameSession_ACTIVE {
		return status.Error(codes.NotFound, "friend room is no longer active")
	}
	if !hasUID(g.members[lastSeg(room)], lastSeg(user)) {
		return status.Error(codes.PermissionDenied, "join the friend room before its matchmaking pool")
	}
	return nil
}

func (m *matchmaker) owned(name, uid string) *mmTicket {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t := m.tickets[lastSeg(name)]; t != nil && t.owner == uid {
		return t
	}
	return nil
}

func poolKey(t *mmpb.MatchmakingTicket) string {
	var ud *mmpb.UserDefinition
	if uds := t.GetUserDefinitions(); len(uds) > 0 {
		ud = uds[0]
	}
	parts := []string{
		lastSeg(t.GetMatchmakingConfig()),
		strAttr(ud, "MatchingKey"),
		lastSeg(strAttr(ud, "FriendGameSessionId")),
	}
	// Scope Splatoon 3 queues by its binary-verified ticket attributes (match_hash, x_rank_region,
	// fest_id, tournament_id) as well as mode/rule/shift/fest_region when supplied, and scope
	// Super Mario Party Jamboree random matchmaking by gameMode (matching00.nro) without splitting
	// on udemae rank, so players queueing into different modes/rotations do not collide.
	for _, k := range []string{
		"match_hash", "x_rank_region", "fest_id", "tournament_id",
		"game_mode", "gameMode", "game_rule", "fest_region", "shift_id", "league_part_id",
	} {
		if v := attrKey(ud, k); v != "" {
			parts = append(parts, k+"="+v)
		}
	}
	return strings.Join(parts, "\x00")
}

// removeWaitingLocked removes tk from its pool's waiting slice. Caller holds m.mu.
func (m *matchmaker) removeWaitingLocked(tk *mmTicket) {
	q := m.waiting[tk.key]
	for i, w := range q {
		if w == tk {
			q = append(q[:i], q[i+1:]...)
			if len(q) == 0 {
				delete(m.waiting, tk.key)
			} else {
				m.waiting[tk.key] = q
			}
			m.syncCoopTimerLocked(tk.key)
			return
		}
	}
}

// syncCoopTimerLocked ensures a pool with waiting public coop_* tickets has a
// partial-fill timer anchored to its oldest eligible ticket, and stops/clears
// the timer once none remain. Caller holds m.mu.
func (m *matchmaker) syncCoopTimerLocked(key string) {
	if m.coopTimers == nil {
		m.coopTimers = map[string]*coopTimerEntry{}
	}
	var oldest *mmTicket
	if titleOptions.WaitForFullMatch && titleOptions.CoopPartialWait > 0 {
		for _, tk := range m.waiting[key] {
			if !tk.closed && tk.backfill == "" && isPartialCoopConfig(tk.t.GetMatchmakingConfig()) {
				oldest = tk
				break
			}
		}
	}
	cur := m.coopTimers[key]
	if oldest == nil {
		if cur != nil {
			cur.timer.Stop()
			delete(m.coopTimers, key)
		}
		return
	}
	if cur != nil && cur.anchor == oldest {
		return
	}
	if cur != nil {
		cur.timer.Stop()
	}
	wait := titleOptions.CoopPartialWait
	if !oldest.createdAt.IsZero() {
		if elapsed := time.Since(oldest.createdAt); elapsed >= wait {
			wait = 0
		} else {
			wait -= elapsed
		}
	}
	anchor := oldest
	m.coopTimers[key] = &coopTimerEntry{
		anchor: anchor,
		timer: time.AfterFunc(wait, func() {
			m.onCoopPartialTimer(key, anchor)
		}),
	}
}

func (m *matchmaker) onCoopPartialTimer(key string, anchor *mmTicket) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur := m.coopTimers[key]; cur != nil && cur.anchor == anchor {
		delete(m.coopTimers, key)
	}
	if !titleOptions.WaitForFullMatch || titleOptions.CoopPartialWait <= 0 {
		return
	}
	m.tryMatchLocked(key)
	m.tryPartialCoopLocked(key, anchor)
	m.syncCoopTimerLocked(key)
}

// pickPartialBatch chooses the greedy FIFO subset of candidates up to capacity,
// starting with candidates[0], keeping all user IDs distinct.
func pickPartialBatch(candidates []*mmTicket, capacity int32) []*mmTicket {
	if capacity <= 0 || len(candidates) == 0 {
		return nil
	}
	usedUIDs := map[string]bool{}
	var chosen []*mmTicket
	var count int32
	for _, tk := range candidates {
		uids := ticketUIDs(tk)
		sz := int32(len(uids))
		if sz == 0 || count+sz > capacity {
			continue
		}
		clash := false
		for _, u := range uids {
			if usedUIDs[u] {
				clash = true
				break
			}
		}
		if clash {
			continue
		}
		for _, u := range uids {
			usedUIDs[u] = true
		}
		chosen = append(chosen, tk)
		count += sz
		if count == capacity {
			break
		}
	}
	return chosen
}

// tryPartialCoopLocked forms partial 1..(capacity-1) matches for public coop_*
// tickets that have waited at least CoopPartialWait. Caller holds m.mu.
func (m *matchmaker) tryPartialCoopLocked(key string, firedAnchor *mmTicket) {
	now := time.Now()
	g := m.rooms
	g.mu.Lock()
	defer g.mu.Unlock()

	for {
		var anchor *mmTicket
		for _, tk := range m.waiting[key] {
			if tk.closed || tk.backfill != "" || !isPartialCoopConfig(tk.t.GetMatchmakingConfig()) {
				continue
			}
			if tk == firedAnchor || (!tk.createdAt.IsZero() && now.Sub(tk.createdAt) >= titleOptions.CoopPartialWait) {
				anchor = tk
				break
			}
		}
		if anchor == nil {
			break
		}
		var cands []*mmTicket
		batchVer := anchor.version
		for _, tk := range m.waiting[key] {
			if tk.closed || tk.backfill != "" || !isPartialCoopConfig(tk.t.GetMatchmakingConfig()) {
				continue
			}
			if tk.version != "" {
				if batchVer == "" {
					batchVer = tk.version
				} else if tk.version != batchVer {
					continue
				}
			}
			cands = append(cands, tk)
		}
		target := anchor.capacity
		if target <= 0 {
			target = defaultMaxParticipants()
		}
		batch := pickPartialBatch(cands, target)
		if len(batch) == 0 {
			break
		}
		batchVer = ""
		for _, tk := range batch {
			if tk.version != "" {
				batchVer = tk.version
				break
			}
		}
		lead := batch[0]
		gsid := m.newPoolLocked(lead.tenant, lead.t, key, batchVer, lead.owner)
		s := g.sessions[gsid]
		for _, tk := range batch {
			for _, memberUD := range tk.t.GetUserDefinitions() {
				us := s.GetName() + "/userSessions/" + uuid4()
				g.addMember(gsid, &mmpb.UserSession{
					Name:        us,
					User:        memberUD.GetUser(),
					State:       mmpb.UserSession_ACTIVE,
					Team:        memberUD.GetTeam(),
					Attributes:  memberUD.GetAttributes(),
					LatencyData: memberUD.GetLatencyData(),
					CreateTime:  timestamppb.Now(),
				})
			}
			m.removeWaitingLocked(tk)
			tk.gsid = gsid
			tk.finishLocked(mmpb.MatchmakingTicket_SUCCEEDED)
		}
		log.Printf("[MM] partial coop match formed session=%s config=%s (%d/%d from %d tickets)", redact.Tag(gsid), redact.Tag(lastSeg(lead.t.GetMatchmakingConfig())), len(g.members[gsid]), s.GetMaxParticipantCount(), len(batch))
	}
}

func ticketUIDs(tk *mmTicket) []string {
	uds := tk.t.GetUserDefinitions()
	uids := make([]string, 0, len(uds))
	for _, ud := range uds {
		if u := lastSeg(ud.GetUser()); u != "" {
			uids = append(uids, u)
		}
	}
	return uids
}

// pickBatch chooses the FIFO-earliest subset of candidates whose total user count equals target,
// with all chosen UIDs distinct and disjoint from excludeUIDs. All candidates must already be
// version-compatible with each other.
func pickBatch(candidates []*mmTicket, target int32, excludeUIDs map[string]bool) []*mmTicket {
	if target <= 0 || len(candidates) == 0 {
		return nil
	}
	filtered := make([]*mmTicket, 0, len(candidates))
	uidLists := make([][]string, 0, len(candidates))
	uidCount := map[string]int{}
	var total int32
	for _, tk := range candidates {
		sz := int32(len(tk.t.GetUserDefinitions()))
		if sz == 0 || sz > target {
			continue
		}
		uids := ticketUIDs(tk)
		overlap := false
		for _, u := range uids {
			if excludeUIDs[u] {
				overlap = true
				break
			}
		}
		if overlap {
			continue
		}
		filtered = append(filtered, tk)
		uidLists = append(uidLists, uids)
		total += sz
		for _, u := range uids {
			uidCount[u]++
		}
	}
	if total < target {
		return nil
	}
	hasConflict := make([]bool, len(filtered))
	for i, uids := range uidLists {
		for _, u := range uids {
			if uidCount[u] > 1 {
				hasConflict[i] = true
				break
			}
		}
	}
	suffixSum := make([]int32, len(filtered)+1)
	for i := len(filtered) - 1; i >= 0; i-- {
		suffixSum[i] = suffixSum[i+1] + int32(len(filtered[i].t.GetUserDefinitions()))
	}
	usedUIDs := map[string]bool{}
	var chosen []*mmTicket
	var dfs func(start int, need int32) bool
	dfs = func(start int, need int32) bool {
		if need == 0 {
			return true
		}
		if start >= len(filtered) || suffixSum[start] < need {
			return false
		}
		var triedDisjoint [5]bool
		for i := start; i < len(filtered); i++ {
			tk := filtered[i]
			sz := int32(len(tk.t.GetUserDefinitions()))
			if sz > need {
				continue
			}
			if !hasConflict[i] && sz < int32(len(triedDisjoint)) && triedDisjoint[sz] {
				continue
			}
			clash := false
			for _, u := range uidLists[i] {
				if usedUIDs[u] {
					clash = true
					break
				}
			}
			if clash {
				continue
			}
			for _, u := range uidLists[i] {
				usedUIDs[u] = true
			}
			chosen = append(chosen, tk)
			if dfs(i+1, need-sz) {
				return true
			}
			chosen = chosen[:len(chosen)-1]
			for _, u := range uidLists[i] {
				delete(usedUIDs, u)
			}
			if !hasConflict[i] && sz < int32(len(triedDisjoint)) {
				triedDisjoint[sz] = true
			}
		}
		return false
	}
	if !dfs(0, target) {
		return nil
	}
	return chosen
}

// tryMatchLocked checks whether waiting tickets under key can fill a pending backfill session
// or form one or more complete matches. Caller holds m.mu (acquires rooms.mu inside; lock order
// is always m.mu -> rooms.mu).
func (m *matchmaker) tryMatchLocked(key string) {
	q := m.waiting[key]
	if len(q) == 0 {
		return
	}
	// Prune any orphaned tickets that were never tracked past matchQueueTimeout.
	if matchQueueTimeout > 0 {
		now := time.Now()
		kept := q[:0]
		for _, tk := range q {
			if !tk.closed && !tk.createdAt.IsZero() && now.Sub(tk.createdAt) >= matchQueueTimeout {
				tk.finishLocked(mmpb.MatchmakingTicket_TIMED_OUT)
				delete(m.tickets, lastSeg(tk.t.Name))
				continue
			}
			if !tk.closed {
				kept = append(kept, tk)
			}
		}
		if len(kept) == 0 {
			delete(m.waiting, key)
			return
		}
		m.waiting[key] = kept
	}

	g := m.rooms
	g.mu.Lock()
	defer g.mu.Unlock()

	// 1. Satisfy active backfill tickets first so in-progress lobbies refill before new ones open.
	for {
		progressed := false
		for _, bf := range append([]*mmTicket(nil), m.waiting[key]...) {
			if bf.closed || bf.backfill == "" {
				continue
			}
			s := g.sessions[bf.backfill]
			if s == nil || s.GetState() != mmpb.GameSession_ACTIVE {
				m.removeWaitingLocked(bf)
				bf.finishLocked(mmpb.MatchmakingTicket_FAILED)
				progressed = true
				continue
			}
			existing := map[string]bool{}
			for _, us := range g.members[bf.backfill] {
				existing[lastSeg(us.GetUser())] = true
			}
			vacancy := s.GetMaxParticipantCount() - int32(len(g.members[bf.backfill]))
			if vacancy <= 0 {
				m.removeWaitingLocked(bf)
				bf.gsid = bf.backfill
				bf.finishLocked(mmpb.MatchmakingTicket_SUCCEEDED)
				progressed = true
				continue
			}
			var cands []*mmTicket
			for _, tk := range m.waiting[key] {
				if tk.closed || tk.backfill != "" || !g.versionFits(bf.backfill, tk.version) {
					continue
				}
				cands = append(cands, tk)
			}
			batch := pickBatch(cands, vacancy, existing)
			if batch == nil {
				continue
			}
			added := 0
			for _, tk := range batch {
				for _, memberUD := range tk.t.GetUserDefinitions() {
					us := s.GetName() + "/userSessions/" + uuid4()
					g.addMember(bf.backfill, &mmpb.UserSession{
						Name:        us,
						User:        memberUD.GetUser(),
						State:       mmpb.UserSession_ACTIVE,
						Team:        memberUD.GetTeam(),
						Attributes:  memberUD.GetAttributes(),
						LatencyData: memberUD.GetLatencyData(),
						CreateTime:  timestamppb.Now(),
					})
					added++
				}
				m.removeWaitingLocked(tk)
				tk.gsid = bf.backfill
				tk.finishLocked(mmpb.MatchmakingTicket_SUCCEEDED)
			}
			m.removeWaitingLocked(bf)
			bf.gsid = bf.backfill
			bf.finishLocked(mmpb.MatchmakingTicket_SUCCEEDED)
			log.Printf("[MM] backfill matched session=%s (+%d -> %d/%d)", redact.Tag(bf.backfill), added, len(g.members[bf.backfill]), s.GetMaxParticipantCount())
			progressed = true
		}
		if !progressed {
			break
		}
	}

	// 2. Form complete full-capacity matches from remaining normal tickets in FIFO order.
	for {
		var normals []*mmTicket
		for _, tk := range m.waiting[key] {
			if !tk.closed && tk.backfill == "" {
				normals = append(normals, tk)
			}
		}
		if len(normals) == 0 {
			break
		}
		// Build the ordered set of target versions to evaluate without mixing two distinct
		// concrete title versions in one session.
		var versions []string
		seenVer := map[string]bool{}
		for _, tk := range normals {
			if tk.version != "" && !seenVer[tk.version] {
				seenVer[tk.version] = true
				versions = append(versions, tk.version)
			}
		}
		if len(versions) == 0 {
			versions = []string{""}
		}
		var batch []*mmTicket
		for _, ver := range versions {
			var cands []*mmTicket
			for _, tk := range normals {
				if ver == "" {
					if tk.version == "" {
						cands = append(cands, tk)
					}
				} else if tk.version == "" || tk.version == ver {
					cands = append(cands, tk)
				}
			}
			if len(cands) == 0 {
				continue
			}
			target := cands[0].capacity
			if target <= 0 {
				target = defaultMaxParticipants()
			}
			if b := pickBatch(cands, target, nil); b != nil {
				batch = b
				break
			}
		}
		if batch == nil {
			break
		}
		batchVer := ""
		for _, tk := range batch {
			if tk.version != "" {
				batchVer = tk.version
				break
			}
		}
		anchor := batch[0]
		gsid := m.newPoolLocked(anchor.tenant, anchor.t, key, batchVer, anchor.owner)
		s := g.sessions[gsid]
		for _, tk := range batch {
			for _, memberUD := range tk.t.GetUserDefinitions() {
				us := s.GetName() + "/userSessions/" + uuid4()
				g.addMember(gsid, &mmpb.UserSession{
					Name:        us,
					User:        memberUD.GetUser(),
					State:       mmpb.UserSession_ACTIVE,
					Team:        memberUD.GetTeam(),
					Attributes:  memberUD.GetAttributes(),
					LatencyData: memberUD.GetLatencyData(),
					CreateTime:  timestamppb.Now(),
				})
			}
			m.removeWaitingLocked(tk)
			tk.gsid = gsid
			tk.finishLocked(mmpb.MatchmakingTicket_SUCCEEDED)
		}
		log.Printf("[MM] full match formed session=%s config=%s (%d/%d from %d tickets)", redact.Tag(gsid), redact.Tag(lastSeg(anchor.t.GetMatchmakingConfig())), len(g.members[gsid]), s.GetMaxParticipantCount(), len(batch))
	}
	m.syncCoopTimerLocked(key)
}

// place seats the ticket's player(s) in its pool: the session the caller already holds a seat in,
// else the first one with enough vacancy for the whole party, else a new one.
func (m *matchmaker) place(ctx context.Context, t *mmpb.MatchmakingTicket) (string, string) {
	g := m.rooms
	uds := t.GetUserDefinitions()
	ud := uds[0]
	key := poolKey(t)
	mine := callerVersion(ctx)
	need := int32(len(uds))
	g.mu.Lock()
	defer g.mu.Unlock()
	var gsid string
	for id, k := range g.pools {
		if k != key || g.sessions[id].GetState() != mmpb.GameSession_ACTIVE || !g.versionFits(id, mine) {
			continue
		}
		for _, us := range g.members[id] {
			if lastSeg(us.GetUser()) == lastSeg(ud.GetUser()) {
				return id, us.GetName() // a repeated ticket keeps its seat
			}
		}
		if gsid == "" && g.sessions[id].GetMaxParticipantCount()-int32(len(g.members[id])) >= need {
			gsid = id
		}
	}
	if gsid == "" {
		gsid = m.newPool(ctx, t, key)
	}
	var firstUS string
	for _, memberUD := range uds {
		us := g.sessions[gsid].GetName() + "/userSessions/" + uuid4()
		if firstUS == "" {
			firstUS = us
		}
		g.addMember(gsid, &mmpb.UserSession{
			Name:        us,
			User:        memberUD.GetUser(),
			State:       mmpb.UserSession_ACTIVE,
			Team:        memberUD.GetTeam(),
			Attributes:  memberUD.GetAttributes(),
			LatencyData: memberUD.GetLatencyData(),
			CreateTime:  timestamppb.Now(),
		})
	}
	return gsid, firstUS
}

// newPool opens a pool session. Caller holds rooms.mu.
func (m *matchmaker) newPool(ctx context.Context, t *mmpb.MatchmakingTicket, key string) string {
	owner := ""
	if uds := t.GetUserDefinitions(); len(uds) > 0 {
		owner = lastSeg(uds[0].GetUser())
	}
	return m.newPoolLocked(tenantFromCtx(ctx), t, key, callerVersion(ctx), owner)
}

// newPoolLocked opens a pool session without requiring a request context. Caller holds rooms.mu.
func (m *matchmaker) newPoolLocked(tenant string, t *mmpb.MatchmakingTicket, key, version, owner string) string {
	cfg := lastSeg(t.GetMatchmakingConfig())
	var ud *mmpb.UserDefinition
	if uds := t.GetUserDefinitions(); len(uds) > 0 {
		ud = uds[0]
	}
	gsName := tenant + "/gameSessions/" + uuid4()
	props := map[string]*commonpb.Value{"_BaseConfigName": gsStr(cfg), "_AliasSuffix": gsStr("")}
	if k := strAttr(ud, "MatchingKey"); k != "" {
		props["MatchingKey"] = gsStr(k)
	}
	room := lastSeg(strAttr(ud, "FriendGameSessionId"))
	if room != "" {
		props["FriendGameSessionId"] = gsStr(room)
	}
	capacity := capacityFromConfig(cfg)
	if capacity == 0 {
		capacity = defaultMaxParticipants()
	}
	s := &mmpb.GameSession{
		Name:                gsName,
		MaxParticipantCount: capacity,
		CanParticipate:      true,
		IsPublic:            room == "",
		State:               mmpb.GameSession_ACTIVE,
		Host:                envOr("NPLN_RELAY_HOST", "127.0.0.1"),
		Port:                envInt("NPLN_RELAY_PORT", 21010),
		CreateTime:          timestamppb.Now(),
		Properties:          &commonpb.MapValue{Fields: props},
	}
	gsid := lastSeg(gsName)
	m.rooms.sessions[gsid] = s
	m.rooms.configs[gsid] = cfg
	m.rooms.pools[gsid] = key
	m.rooms.versions[gsid] = version
	m.rooms.hosts[gsid] = hostOf(owner) // a pool's host is the player who opened it
	log.Printf("[MM] pool session %s opened: config=%s capacity=%d friend room=%s", redact.Tag(gsid), redact.Tag(cfg), capacity, redact.Tag(room))
	return gsid
}

// wantsToken: include_id_token_users names the caller, by resource name, by id or as "current".
func wantsToken(include []string, uid string) bool {
	for _, u := range include {
		if id := lastSeg(u); id == uid || id == "current" {
			return true
		}
	}
	return false
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *matchmaker) TrackMatchmakingTicket(req *mmpb.TrackMatchmakingTicketRequest, stream grpc.ServerStreamingServer[mmpb.MatchmakingTicket]) error {
	ctx := stream.Context()
	user, err := callerUser(ctx)
	if err != nil {
		return err
	}
	tk := m.owned(req.GetName(), lastSeg(user))
	if tk == nil {
		return status.Error(codes.PermissionDenied, "not the caller's ticket")
	}
	var gsid string
	if titleOptions.WaitForFullMatch {
		searching := proto.Clone(tk.t).(*mmpb.MatchmakingTicket)
		searching.State = mmpb.MatchmakingTicket_SEARCHING
		if err := stream.Send(searching); err != nil {
			m.mu.Lock()
			if !tk.closed {
				m.removeWaitingLocked(tk)
				tk.finishLocked(mmpb.MatchmakingTicket_CANCELLED)
				delete(m.tickets, lastSeg(tk.t.Name))
			}
			m.mu.Unlock()
			return err
		}
		var timerC <-chan time.Time
		var timer *time.Timer
		waitTimeout, ctxRem := effectiveQueueTimeout(ctx)
		if waitTimeout > 0 {
			timer = time.NewTimer(waitTimeout)
			timerC = timer.C
		}
		log.Printf("[MM] Matchmaker ticket %s waiting in SEARCHING (timeout=%s ctx_deadline=%s)", redact.Seg(tk.t.Name), waitTimeout.Round(time.Millisecond), ctxRem.Round(time.Millisecond))
		var finalState mmpb.MatchmakingTicket_State
		select {
		case <-tk.ready:
			if timer != nil {
				timer.Stop()
			}
			m.mu.Lock()
			finalState, gsid = tk.state, tk.gsid
			m.mu.Unlock()
		case <-timerC:
			m.mu.Lock()
			if !tk.closed {
				m.removeWaitingLocked(tk)
				tk.finishLocked(mmpb.MatchmakingTicket_TIMED_OUT)
				delete(m.tickets, lastSeg(tk.t.Name))
			}
			finalState, gsid = tk.state, tk.gsid
			m.mu.Unlock()
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			m.mu.Lock()
			if !tk.closed {
				m.removeWaitingLocked(tk)
				tk.finishLocked(mmpb.MatchmakingTicket_CANCELLED)
				delete(m.tickets, lastSeg(tk.t.Name))
			}
			m.mu.Unlock()
			return ctx.Err()
		}
		if finalState != mmpb.MatchmakingTicket_SUCCEEDED {
			done := proto.Clone(tk.t).(*mmpb.MatchmakingTicket)
			done.State = finalState
			log.Printf("[MM] Matchmaker ticket %s -> %s", redact.Seg(tk.t.Name), finalState)
			return stream.Send(done)
		}
		placing := proto.Clone(tk.t).(*mmpb.MatchmakingTicket)
		placing.State = mmpb.MatchmakingTicket_PLACING
		if err := stream.Send(placing); err != nil {
			return err
		}
		if err := sleepCtx(ctx, placeDelay); err != nil {
			return err
		}
	} else {
		m.mu.Lock()
		gsid = tk.gsid
		m.mu.Unlock()
		if gsid == "" || m.rooms.sessionOf(gsid) == nil {
			gsid, _ = m.place(ctx, tk.t)
			m.mu.Lock()
			tk.gsid = gsid
			m.mu.Unlock()
		}
		for _, st := range []mmpb.MatchmakingTicket_State{mmpb.MatchmakingTicket_SEARCHING, mmpb.MatchmakingTicket_PLACING} {
			phase := proto.Clone(tk.t).(*mmpb.MatchmakingTicket)
			phase.State = st
			if err := stream.Send(phase); err != nil {
				return err
			}
			if err := sleepCtx(ctx, placeDelay); err != nil {
				return err
			}
		}
	}
	done := proto.Clone(tk.t).(*mmpb.MatchmakingTicket)
	done.State = mmpb.MatchmakingTicket_SUCCEEDED
	g := m.rooms
	g.mu.Lock()
	if g.sessions[gsid] == nil {
		g.mu.Unlock()
		done.State = mmpb.MatchmakingTicket_FAILED
		return stream.Send(done)
	}
	done.GameSession = g.withMembers(gsid, lastSeg(user))
	members := append([]*mmpb.UserSession(nil), g.members[gsid]...)
	g.mu.Unlock()
	// Scarlet and Violet use entry zero for GameSync. Reorder only this
	// reply's copy so each player finds their own session and token there.
	if titleOptions.CallerFirst {
		for i, us := range members {
			if lastSeg(us.GetUser()) == lastSeg(user) {
				copy(members[1:i+1], members[:i])
				members[0] = us
				break
			}
		}
	}
	callerID := lastSeg(user)
	partyMembers := map[string]bool{callerID: true}
	for _, ud := range tk.t.GetUserDefinitions() {
		if u := lastSeg(ud.GetUser()); u != "" && u != "current" {
			partyMembers[u] = true
		}
	}
	for u := range delegatedUsers(req.GetUserDelegationTokens(), callerID, mmpb.DelegationAction_ANY_PARTICIPATION) {
		partyMembers[u] = true
	}
	for _, us := range members {
		ud := &mmpb.UserDefinition{User: us.GetUser(), Attributes: us.GetAttributes(), LatencyData: us.GetLatencyData(), Team: us.GetTeam()}
		ms := &mmpb.MatchedUserSession{UserDefinition: ud, UserSession: us.GetName()}
		usUID := lastSeg(us.GetUser())
		if partyMembers[usUID] && wantsToken(req.GetIncludeIdTokenUsers(), usUID) {
			ms = matched(ctx, ud, done.GameSession.GetName(), us.GetName())
		}
		done.MatchedUserSessions = append(done.MatchedUserSessions, ms)
	}
	log.Printf("[MM] Matchmaker ticket %s -> SUCCEEDED session=%s (%d/%d)", redact.Seg(tk.t.Name), redact.Tag(gsid), len(members), done.GameSession.GetMaxParticipantCount())
	return stream.Send(done)
}

func hasUID(list []*mmpb.UserSession, uid string) bool {
	for _, us := range list {
		if lastSeg(us.GetUser()) == uid {
			return true
		}
	}
	return false
}

func (g *sessionServer) sessionOf(gsid string) *mmpb.GameSession {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.sessions[gsid]
}

// CancelMatchmakingTicket forgets the ticket and wakes any waiting tracker with CANCELLED.
// A seat already taken is left to gamesync: the player's session ends when its KeepUserSession
// stream does, as for any room.
func (m *matchmaker) CancelMatchmakingTicket(ctx context.Context, req *mmpb.CancelMatchmakingTicketRequest) (*emptypb.Empty, error) {
	user, err := callerUser(ctx)
	if err != nil {
		return nil, err
	}
	id := lastSeg(req.GetName())
	m.mu.Lock()
	tk := m.tickets[id]
	if tk == nil {
		m.mu.Unlock()
		return &emptypb.Empty{}, nil
	}
	if tk.owner != lastSeg(user) {
		m.mu.Unlock()
		return nil, status.Error(codes.PermissionDenied, "not the caller's ticket")
	}
	m.removeWaitingLocked(tk)
	tk.finishLocked(mmpb.MatchmakingTicket_CANCELLED)
	delete(m.tickets, id)
	m.mu.Unlock()
	log.Printf("[MM] Matchmaker ticket %s cancelled by %s", redact.Seg(req.GetName()), redact.Seg(user))
	return &emptypb.Empty{}, nil
}

// CreateAcceptance records the caller's answer. No ticket here ever asks for one (none goes
// REQUIRING_ACCEPTANCE), so this only echoes it, for the caller alone.
func (m *matchmaker) CreateAcceptance(ctx context.Context, req *mmpb.CreateAcceptanceRequest) (*mmpb.Acceptance, error) {
	diag("CreateAcceptance", req)
	user, err := callerUser(ctx)
	if err != nil {
		return nil, err
	}
	return &mmpb.Acceptance{
		Name:     strings.TrimRight(req.GetParent(), "/") + "/acceptances/" + uuid4(),
		Users:    []string{user},
		Accepted: req.GetAcceptance().GetAccepted(),
	}, nil
}
