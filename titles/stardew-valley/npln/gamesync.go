package npln

// gamesync — nn.npln.gamesync.v1.Gamesync, the session transport. After a farm is created or
// joined, the client's Pia/NPLN layer opens a second connection (SNI gamesync.npln.nintendo.net)
// to GameSession.host:port, exchanges its matchmaking id-token for a session token
// (IssueToken) and holds a bidirectional KeepUserSession stream: it sends echos (heartbeats) and
// watch targets; we answer with document snapshots. The NPLN layer waits for its own
// UserSession document and the session's mutable data before it considers itself connected —
// those are synthesized here from the farm session; everything the game writes itself
// (WriteDocuments) is stored and relayed to every watcher of that farm.
//
// Document names and field keys are the NPLN SDK's (measured from captures):
//   …/__us/<uss>, …/__pus/<uss>, …/__gs/s   UserSession: uid ussid ucsid upcsid pgn st tn att ltc
//   …/__stg/All                            GameSessionMutableData: gsid addr p mcn maxu rs{…}
//   …/__stu/<uss>                          per-user state: suid susid sussid suscid pl(bytes)
//
// ponytail: in-memory, one mutex; a restart drops every live farm.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"log"
	"os"
	"slices"
	"sort"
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

	commonpb "github.com/openpak/npln/proto/common"
	gspb "github.com/openpak/npln/proto/gamesync/v1"
	"github.com/openpak/npln/redact"
)

type gsSession struct {
	uid, gsName, gsid, uss string
	rank                   int // 1-based order of arrival in the farm: ussid/ucsid/upcsid must differ per player
	team                   string
	att                    *commonpb.MapValue
}

type watcher struct {
	gsid string
	uss  string
	wake chan struct{}
	// Registration and enqueueing happen under g.mu. Only the stream owner
	// sends responses, so a slow peer cannot reorder writes or hold g.mu.
	targets  map[string]*target
	events   chan watchEvent
	overflow chan struct{}
}

type target struct {
	tid, coll string
	docs      []string
	explicit  bool
}

type watchEvent struct {
	target     *target
	kind, name string
	fields     *commonpb.MapValue
}

// deliver queues each write once, including identical mailbox retransmissions.
// The caller holds g.mu. Stored fields are immutable after publication.
func (g *gamesyncServer) deliver(gsid, name, kind string, m *commonpb.MapValue) {
	g.deliverTo(gsid, "", name, kind, m)
}

// deliverTo queues a write to watchers in gsid; when onlyUss is non-empty, only watchers
// belonging to that user session receive it. Caller holds g.mu.
func (g *gamesyncServer) deliverTo(gsid, onlyUss, name, kind string, m *commonpb.MapValue) {
	for w := range g.watchers {
		if w.gsid != gsid || (onlyUss != "" && w.uss != onlyUss) {
			continue
		}
		for _, t := range w.targets {
			inCollection := t.coll != "" && strings.HasPrefix(name, t.coll+"/")
			if !inCollection && !slices.Contains(t.docs, name) {
				continue
			}
			select {
			case w.events <- watchEvent{t, kind, name, m}:
			default:
				// Resubscribe rather than silently losing a signaling message.
				select {
				case w.overflow <- struct{}{}:
				default:
				}
			}
		}
	}
}

// registerCircle takes the initial snapshot and installs the subscription
// in the same critical section. A concurrent write is either in the snapshot
// or queued after it. Only published stations belong to the Union Circle
// roster: a deleted station may still have an open transport for a while.
func (g *gamesyncServer) registerCircle(w *watcher, t *target, uss string) []watchEvent {
	g.mu.Lock()
	defer g.mu.Unlock()
	var initial []watchEvent
	if strings.HasSuffix(t.coll, "/__pus") {
		for _, s := range g.participantsLocked(w.gsid) {
			name := t.coll + "/" + s.uss
			if m := g.store[w.gsid+"|"+name]; m != nil {
				initial = append(initial, watchEvent{t, "EXIST", name, g.withStationLocked(w.gsid, s.uss, m)})
			}
		}
	} else if t.coll == "" && len(t.docs) == 1 && strings.Contains(t.docs[0], "/__stu/") && lastSeg(t.docs[0]) == uss {
		name := t.docs[0]
		m := g.store[w.gsid+"|"+name]
		if m == nil {
			m = stateUserFields(g.sess[uss], uss)
		}
		initial = append(initial, watchEvent{t, "EXIST", name, m})
	} else {
		return nil
	}
	t.explicit = true
	w.targets[t.tid] = t
	return initial
}

type gamesyncServer struct {
	gspb.UnimplementedGamesyncServer
	mm *sessionServer

	mu       sync.Mutex
	sess     map[string]*gsSession         // by user-session uuid
	store    map[string]*commonpb.MapValue // gsid + "|" + doc name -> fields written by the game
	watchers map[*watcher]struct{}
	reports  map[string]*pendingReport // gsid + "|" + resultName -> pending match-end reports
}

func newGamesync(mm *sessionServer) *gamesyncServer {
	return &gamesyncServer{
		mm:       mm,
		sess:     map[string]*gsSession{},
		store:    map[string]*commonpb.MapValue{},
		watchers: map[*watcher]struct{}{},
		reports:  map[string]*pendingReport{},
	}
}

func gsStr(s string) *commonpb.Value {
	return &commonpb.Value{ValueType: &commonpb.Value_StringValue{StringValue: s}}
}
func gsInt(n int64) *commonpb.Value {
	return &commonpb.Value{ValueType: &commonpb.Value_IntegerValue{IntegerValue: n}}
}
func gsBool(b bool) *commonpb.Value {
	return &commonpb.Value{ValueType: &commonpb.Value_BooleanValue{BooleanValue: b}}
}
func gsMap(f map[string]*commonpb.Value) *commonpb.Value {
	if f == nil {
		f = map[string]*commonpb.Value{}
	}
	return &commonpb.Value{ValueType: &commonpb.Value_MapValue{MapValue: &commonpb.MapValue{Fields: f}}}
}

// sessionClaims decodes one of OUR gss tokens (matchmaking id-token or gamesync access token).
func sessionClaims(tok string) (uid, gsid, usid, tid string, ok bool) {
	payload, ok := verifyJWT(tok)
	if !ok {
		return
	}
	var m struct {
		Sub      string                                `json:"sub"`
		Gamesync struct{ GSID, USID, UID, TID string } `json:"gamesync"`
	}
	if json.Unmarshal(payload, &m) != nil || m.Gamesync.GSID == "" {
		return "", "", "", "", false
	}
	uid = m.Gamesync.UID
	if uid == "" {
		uid = m.Sub
	}
	return uid, m.Gamesync.GSID, m.Gamesync.USID, m.Gamesync.TID, true
}

func callerUss(ctx context.Context) string {
	a := strings.TrimSpace(mdGet(ctx, "authorization"))
	a = strings.TrimPrefix(strings.TrimPrefix(a, "Bearer "), "bearer ")
	_, _, usid, _, _ := sessionClaims(a)
	return usid
}

// ussFromDocPath: the user-session uuid when the document name ends with one.
func ussFromDocPath(name string) string {
	if last := lastSeg(name); len(last) >= 8 && strings.Contains(last, "-") {
		return last
	}
	return ""
}

func (g *gamesyncServer) lookup(uss string) *gsSession {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.sess[uss]
}

// participants of a farm, ordered by rank. Caller holds no lock.
func (g *gamesyncServer) participants(gsid string) []*gsSession {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.participantsLocked(gsid)
}

func (g *gamesyncServer) participantsLocked(gsid string) []*gsSession {
	var out []*gsSession
	for _, s := range g.sess {
		if s.gsid == gsid {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].rank < out[j].rank })
	return out
}

func (g *gamesyncServer) IssueToken(ctx context.Context, req *gspb.IssueTokenRequest) (*gspb.IssueTokenResponse, error) {
	uid, gsid, usid, tid, ok := sessionClaims(req.GetMatchmakingIdToken())
	if !ok {
		log.Printf("[GS] IssueToken user_session=%s: matchmaking id-token not ours -> refused", redact.Seg(req.GetUserSession()))
		return nil, grpc.Errorf(16, "matchmaking id token not recognised") //nolint:staticcheck
	}
	uss := lastSeg(req.GetUserSession())
	if usid != "" {
		uss = usid
	}
	tenant := "tenants/" + tid
	gsName := tenant + "/gameSessions/" + gsid
	s := &gsSession{uid: uid, gsName: gsName, gsid: gsid, uss: uss}
	g.mm.mu.Lock()
	for _, m := range g.mm.members[gsid] {
		if lastSeg(m.GetName()) == uss {
			s.att = m.GetAttributes()
			s.team = m.GetTeam()
		}
	}
	g.mm.mu.Unlock()

	g.mu.Lock()
	for u, other := range g.sess { // a player re-entering the same session replaces its prior entry
		if u != uss && other.uid == uid && other.gsid == gsid {
			delete(g.sess, u)
		}
	}
	if old := g.sess[uss]; old != nil {
		s.rank = old.rank
	} else {
		for _, other := range g.sess {
			if other.gsid == gsid && other.rank > s.rank {
				s.rank = other.rank
			}
		}
		s.rank++
	}
	g.sess[uss] = s
	g.mu.Unlock()
	log.Printf("[GS] IssueToken uss=%s uid=%s farm=%s rank=%d", redact.Tag(uss), redact.Tag(uid), redact.Tag(gsid), s.rank)
	tok := mintSessionToken(uid, tenant, gsName, gsName+"/userSessions/"+uss, s.team, attrJSON(s.att), "{\"latencies\":{}}")
	return &gspb.IssueTokenResponse{Token: &gspb.Token{UserSession: req.GetUserSession(), AccessToken: tok, RefreshToken: tok, Ttl: durationpb.New(tokenTTL)}}, nil
}

func (g *gamesyncServer) RefreshToken(ctx context.Context, req *gspb.RefreshTokenRequest) (*gspb.RefreshTokenResponse, error) {
	uid, gsid, usid, tid, ok := sessionClaims(req.GetRefreshToken())
	if !ok {
		return nil, grpc.Errorf(16, "refresh token not recognised") //nolint:staticcheck
	}
	gsName := "tenants/" + tid + "/gameSessions/" + gsid
	tok := mintSessionToken(uid, "tenants/"+tid, gsName, gsName+"/userSessions/"+usid, "", "{}", "{\"latencies\":{}}")
	return &gspb.RefreshTokenResponse{Token: &gspb.Token{UserSession: req.GetUserSession(), AccessToken: tok, RefreshToken: tok, Ttl: durationpb.New(tokenTTL)}}, nil
}

// ---- document synthesis ----

func userSessionFields(s *gsSession) *commonpb.MapValue {
	uid, rank, team, att := "", 1, "", gsMap(nil)
	if s != nil {
		uid, team = s.uid, s.team
		if s.rank > 0 {
			rank = s.rank
		}
		if s.att != nil {
			att = gsMap(s.att.GetFields())
		}
	}
	return &commonpb.MapValue{Fields: map[string]*commonpb.Value{
		"uid": gsStr(uid), "ussid": gsInt(int64(rank)), "ucsid": gsInt(int64(rank)), "upcsid": gsInt(int64(rank)),
		"pgn": gsStr("All"), "st": gsInt(2), "tn": gsStr(team), "att": att, "ltc": gsMap(nil),
	}}
}

func stateUserFields(s *gsSession, uss string) *commonpb.MapValue {
	uid := ""
	if s != nil {
		uid = s.uid
	}
	return &commonpb.MapValue{Fields: map[string]*commonpb.Value{
		"suid": gsStr(uid), "susid": gsStr(uss), "sussid": gsInt(1), "suscid": gsInt(1),
		"pl": {ValueType: &commonpb.Value_BytesValue{BytesValue: nil}},
	}}
}

func (g *gamesyncServer) mutableFields(s *gsSession) *commonpb.MapValue {
	gsid, addr, port, maxp, pw, pub, canPart := "", envOr("NPLN_RELAY_HOST", "127.0.0.1"), envInt("NPLN_RELAY_PORT", 21010), defaultMaxParticipants(), "", true, true
	var prp *commonpb.MapValue
	if s != nil {
		gsid = s.gsid
		g.mm.mu.Lock()
		if room := g.mm.sessions[s.gsid]; room != nil {
			addr, port, maxp, pw, pub, canPart, prp = room.GetHost(), room.GetPort(), room.GetMaxParticipantCount(), room.GetPassword(), room.GetIsPublic(), room.GetCanParticipate(), room.GetProperties()
		}
		g.mm.mu.Unlock()
	}
	return &commonpb.MapValue{Fields: map[string]*commonpb.Value{
		"gsid": gsStr(gsid), "addr": gsStr(addr), "p": gsInt(int64(port)), "mcn": gsStr(configName(prp)), "maxu": gsInt(int64(maxp)),
		"rs": gsMap(map[string]*commonpb.Value{
			"cp": gsBool(canPart), "ip": gsBool(pub && pw == ""), "pw": gsStr(pw), "ebf": gsBool(false),
			"bfmin": gsInt(1), "bfmax": gsInt(int64(maxp)), "prp": gsMap(prp.GetFields()),
		}),
	}}
}

// fields returns what a document name currently holds: the game's own write if there is one,
// else the SDK-level synthesis for that document family, else a present-but-empty document.
func (g *gamesyncServer) fields(name, streamUss string) *commonpb.MapValue {
	uss := ussFromDocPath(name)
	if uss == "" {
		uss = streamUss
	}
	s := g.lookup(uss)
	if s == nil && uss != streamUss {
		// A last segment that only looks like a session id (Splatoon 3's referee documents end in
		// "<time>_<game session>"): the document belongs to the reading stream's room.
		uss, s = streamUss, g.lookup(streamUss)
	}
	gsid := ""
	if s != nil {
		gsid = s.gsid
	}
	g.mu.Lock()
	stored := g.store[gsid+"|"+name]
	g.mu.Unlock()
	if stored != nil {
		switch {
		case strings.Contains(name, "/__pus/"), strings.Contains(name, "/__us/"), strings.HasSuffix(name, "/__gs/s"):
			return g.withStation(gsid, uss, stored)
		case strings.Contains(name, "/__gs/"):
			return g.withRoomFields(lastSeg(name), s, stored)
		}
		return stored
	}
	switch {
	case strings.Contains(name, "/__stu/"):
		return stateUserFields(s, uss)
	case strings.Contains(name, "/__pus/"), strings.Contains(name, "/__us/"), strings.HasSuffix(name, "/__gs/s"):
		return g.withStation(gsid, uss, userSessionFields(s))
	case strings.Contains(name, "/__stg/"):
		return g.mutableFields(s)
	case strings.Contains(name, "/__gs/"):
		if m := g.roomFields(lastSeg(name), s); m != nil {
			return m
		}
	}
	return &commonpb.MapValue{Fields: map[string]*commonpb.Value{"id": gsStr("")}}
}

// withStation fills in the server-assigned station IDs without exposing mailbox messages.
func (g *gamesyncServer) withStation(gsid, uss string, m *commonpb.MapValue) *commonpb.MapValue {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.withStationLocked(gsid, uss, m)
}

// withStationLocked: caller holds g.mu. Every member document that leaves the server goes
// through here — the initial listing, the wake re-pushes AND the write-path delivery — so a
// peer never sees the console's placeholder ids, not even for one push.
func (g *gamesyncServer) withStationLocked(gsid, uss string, m *commonpb.MapValue) *commonpb.MapValue {
	var out *commonpb.MapValue
	// Keep server-owned UserSession metadata (uid, pgn, st, tn, att, ltc) intact when a console
	// writes partial station fields into __pus/<uss> or __us/<uss>, and always overlay the
	// server-assigned station ids. A console writes its own member document with upcsid=0 (later
	// an empty map) and only ucsid/ussid set; Pia's NplnPlugin keys the NAT/TURN station tables
	// on upcsid (the lowest one is the host), so a peer served the console's placeholder builds
	// a station with id 0, never sets up its relay to the host, and the join times out at
	// WaitSetupRelayAddress (2318-1201).
	if s := g.sess[uss]; s != nil && s.gsid == gsid {
		out = mergeFields(userSessionFields(s), m)
		if s.uid != "" && out.Fields["uid"].GetStringValue() == "" {
			out.Fields["uid"] = gsStr(s.uid)
		}
		if len(s.att.GetFields()) > 0 && len(out.Fields["att"].GetMapValue().GetFields()) == 0 {
			out.Fields["att"] = gsMap(s.att.GetFields())
		}
		if s.rank > 0 {
			r := gsInt(int64(s.rank))
			out.Fields["ussid"], out.Fields["ucsid"], out.Fields["upcsid"] = r, r, r
		}
	} else {
		out = mergeFields(nil, m)
	}
	// docs/__pgn/All/__stu/<uss> is that player's MAILBOX — other consoles write relay
	// messages (roster, acks, NAT traversal) into it — not a station blob the player published.
	// Merging its `pl` into the member document handed a rejoining console the previous
	// joiner's last message glued onto the host's entry, and the roster was then dropped
	// (measured 2026-09-04 21:27: identical listings except for that field). Never merge it.
	return out
}

// roomFields are the room documents docs/__gs/{f,m,r,n,ck} in the schema
// measured on Nintendo's own answers: f = the session address block, m = the room settings,
// r = participant counters, n = lifetime, ck = the password key.
func (g *gamesyncServer) roomFields(sub string, s *gsSession) *commonpb.MapValue {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.roomFieldsLocked(sub, s)
}

// roomFieldsLocked: caller holds g.mu; lock order g.mu -> g.mm.mu.
func (g *gamesyncServer) roomFieldsLocked(sub string, s *gsSession) *commonpb.MapValue {
	gsid, addr, port, maxp, pw, pub, canPart := "", envOr("NPLN_RELAY_HOST", "127.0.0.1"), envInt("NPLN_RELAY_PORT", 21010), defaultMaxParticipants(), "", true, true
	var prp *commonpb.MapValue
	count := 1
	if s != nil {
		gsid = s.gsid
		count = len(g.participantsLocked(s.gsid))
		g.mm.mu.Lock()
		if room := g.mm.sessions[s.gsid]; room != nil {
			addr, port, maxp, pw, pub, canPart, prp = room.GetHost(), room.GetPort(), room.GetMaxParticipantCount(), room.GetPassword(), room.GetIsPublic(), room.GetCanParticipate(), room.GetProperties()
		}
		g.mm.mu.Unlock()
	}
	if count < 1 {
		count = 1
	}
	settings := func() *commonpb.MapValue {
		bfmax := maxp - 3
		if bfmax < 1 {
			bfmax = 1
		}
		return &commonpb.MapValue{Fields: map[string]*commonpb.Value{
			"bfmax": gsInt(int64(bfmax)), "bfmin": gsInt(1), "cp": gsBool(canPart), "ebf": gsBool(false),
			"ip": gsBool(pub), "pw": gsStr(pw), "prp": gsMap(prp.GetFields()),
		}}
	}
	switch sub {
	case "f":
		sum := sha256.Sum256([]byte("stardew-gs-rs:" + gsid))
		return &commonpb.MapValue{Fields: map[string]*commonpb.Value{
			"addr": gsStr(addr), "gsid": gsStr(gsid), "maxu": gsInt(int64(maxp)), "mcn": gsStr(configName(prp)),
			"p": gsInt(int64(port)), "rs": {ValueType: &commonpb.Value_BytesValue{BytesValue: sum[:]}}, "tid": gsStr(lastSeg(Tenant)),
		}}
	case "m", "s":
		return settings()
	case "r":
		return &commonpb.MapValue{Fields: map[string]*commonpb.Value{"ipc": gsInt(int64(count)), "dpc": gsInt(0)}}
	case "n":
		return &commonpb.MapValue{Fields: map[string]*commonpb.Value{
			"etn": gsBool(false),
			"ett": {ValueType: &commonpb.Value_TimestampValue{TimestampValue: timestamppb.New(time.Now().Add(24 * time.Hour))}},
		}}
	case "ck":
		return &commonpb.MapValue{Fields: map[string]*commonpb.Value{"k": gsStr(pw)}}
	}
	return nil
}

// withRoomFields overlays stored partial updates onto server-synthesized docs/__gs/{f,m,r,n,ck}
// fields so partial client writes (such as Monster Hunter Rise writing {cp,ebf,ip} to docs/__gs/m)
// never wipe out prp, pw, bfmax or bfmin.
func (g *gamesyncServer) withRoomFields(sub string, s *gsSession, stored *commonpb.MapValue) *commonpb.MapValue {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.withRoomFieldsLocked(sub, s, stored)
}

// withRoomFieldsLocked: caller holds g.mu; lock order g.mu -> g.mm.mu.
func (g *gamesyncServer) withRoomFieldsLocked(sub string, s *gsSession, stored *commonpb.MapValue) *commonpb.MapValue {
	base := g.roomFieldsLocked(sub, s)
	if base == nil {
		return stored
	}
	out := mergeFields(base, stored)
	if basePrp := base.GetFields()["prp"].GetMapValue(); basePrp != nil {
		if storedPrp := stored.GetFields()["prp"].GetMapValue(); storedPrp != nil {
			out.Fields["prp"] = gsMap(mergeFields(storedPrp, basePrp).GetFields())
		}
	}
	return out
}

// stardewConfigName is the `mcn` every title on the set served before titles carried their
// own; Stardew and Dinkum play with it, so a title that stamps no config properties keeps it.
const stardewConfigName = "Farm4Player"

// configName is a session's `mcn`: the session's own _BaseConfigName for a title that stamps
// config properties (Nintendo's backend serves that, docs/provenance.md), else Stardew's.
func configName(prp *commonpb.MapValue) string {
	if titleOptions.ConfigProperties {
		if n := prp.GetFields()["_BaseConfigName"].GetStringValue(); n != "" {
			return n
		}
	}
	return stardewConfigName
}

func doc(name string, f *commonpb.MapValue, now *timestamppb.Timestamp) *gspb.Document {
	return &gspb.Document{Name: name, Fields: f, CreateTime: now, UpdateTime: now}
}

func change(tid string, t gspb.DocumentChange_DocumentChangeType, d *gspb.Document) *gspb.KeepUserSessionResponse {
	return &gspb.KeepUserSessionResponse{ResponseType: &gspb.KeepUserSessionResponse_DocumentChange{DocumentChange: &gspb.DocumentChange{TargetId: tid, DocumentChangeType: t, Document: d}}}
}

func targetChange(tid string, t gspb.TargetChange_TargetChangeType) *gspb.KeepUserSessionResponse {
	return &gspb.KeepUserSessionResponse{ResponseType: &gspb.KeepUserSessionResponse_TargetChange{TargetChange: &gspb.TargetChange{TargetId: tid, TargetChangeType: t}}}
}

// collectionDocs: every document under a collection — the farm's participants for the SDK's
// UserSession collections, plus whatever the game wrote there.
func (g *gamesyncServer) collectionDocs(coll, streamUss string) []string {
	coll = strings.TrimRight(coll, "/")
	seen := map[string]bool{}
	var names []string
	if strings.HasSuffix(coll, "__us") || strings.HasSuffix(coll, "__pus") {
		if s := g.lookup(streamUss); s != nil {
			for _, p := range g.participants(s.gsid) {
				names = append(names, coll+"/"+p.uss)
				seen[coll+"/"+p.uss] = true
			}
		}
	}
	gsid := ""
	if s := g.lookup(streamUss); s != nil {
		gsid = s.gsid
	}
	g.mu.Lock()
	for k := range g.store {
		if strings.HasPrefix(k, gsid+"|"+coll+"/") {
			if n := strings.TrimPrefix(k, gsid+"|"); !seen[n] && !strings.Contains(strings.TrimPrefix(n, coll+"/"), "/") {
				names = append(names, n)
			}
		}
	}
	g.mu.Unlock()
	sort.Strings(names[len(seen):])
	return names
}

func (g *gamesyncServer) KeepUserSession(stream grpc.BidiStreamingServer[gspb.KeepUserSessionRequest, gspb.KeepUserSessionResponse]) error {
	ctx := stream.Context()
	streamUss := callerUss(ctx)
	log.Printf("[GS] KeepUserSession opened uss=%s", redact.Tag(streamUss))
	send := stream.Send
	targets := map[string]*target{}
	w := &watcher{
		uss: streamUss, wake: make(chan struct{}, 1), targets: targets,
		events: make(chan watchEvent, 256), overflow: make(chan struct{}, 1),
	}
	if s := g.lookup(streamUss); s != nil {
		w.gsid = s.gsid
	}
	last := map[string][]byte{} // tid|name -> deterministic bytes of the last delivered fields
	push := func(tid, kind, name string, m *commonpb.MapValue, force bool) error {
		b, _ := proto.MarshalOptions{Deterministic: true}.Marshal(m)
		k := tid + "|" + name
		prev, seen := last[k]
		same := seen && !force && kind == "UPDATED" && string(prev) == string(b)
		if kind == "DELETED" {
			if titleOptions.UnionCircle && !seen && strings.Contains(name, "/__pus/") {
				return nil
			}
			delete(last, k)
		} else {
			last[k] = b
		}
		if same {
			return nil
		}
		logPush(streamUss, tid, kind, name, m)
		dc := gspb.DocumentChange_UPDATED
		switch kind {
		case "EXIST":
			dc = gspb.DocumentChange_EXIST
		case "DELETED":
			dc = gspb.DocumentChange_DELETED
		}
		return send(change(tid, dc, doc(name, m, timestamppb.Now())))
	}
	g.mu.Lock()
	g.watchers[w] = struct{}{}
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		delete(g.watchers, w)
		gone := g.sess[streamUss]
		delete(g.store, w.gsid+"|docs/__pgn/All/__stu/"+streamUss)
		delete(g.sess, streamUss) // the stream IS the session: closed stream = player gone
		for _, n := range []string{"docs/__pgn/All/__pus/" + streamUss, "docs/__us/" + streamUss} {
			delete(g.store, w.gsid+"|"+n)
			g.deliver(w.gsid, n, "DELETED", nil) // tell the others (the host) this station is gone
		}
		g.recheckPendingReportsLocked(w.gsid)
		g.mu.Unlock()
		if gone != nil {
			g.mm.dropMember(gone.gsid, gone.uid) // matchmaking membership follows the gamesync session
		}
		g.wakeFarm(w.gsid)
		log.Printf("[GS] KeepUserSession closed uss=%s", redact.Tag(streamUss))
	}()

	// gRPC permits one reader and one writer. Route all responses through
	// this loop, including the initial listing and the periodic refresh.
	requests := make(chan *gspb.KeepUserSessionRequest)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		defer close(requests)
		for {
			req, err := stream.Recv()
			if err != nil {
				return
			}
			select {
			case requests <- req:
			case <-stop:
				return
			}
		}
	}()
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	refresh := func() error {
		for _, t := range targets {
			if t.explicit {
				continue
			}
			names := t.docs
			if t.coll != "" {
				names = g.collectionDocs(t.coll, streamUss)
			}
			for _, n := range names {
				if err := push(t.tid, "UPDATED", n, g.fields(n, streamUss), false); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for {
		var req *gspb.KeepUserSessionRequest
		select {
		case <-ctx.Done():
			return nil
		case <-w.overflow:
			return status.Error(codes.Unavailable, "GameSync subscriber fell behind")
		case e := <-w.events:
			if targets[e.target.tid] != e.target {
				continue
			}
			force := e.kind == "UPDATED" && (strings.Contains(e.name, "/__stu/") || strings.Contains(e.name, "@@RefereeResult/"))
			if err := push(e.target.tid, e.kind, e.name, e.fields, force); err != nil {
				return err
			}
			continue
		case <-ticker.C:
			if err := refresh(); err != nil {
				return err
			}
			continue
		case <-w.wake:
			if err := refresh(); err != nil {
				return err
			}
			continue
		case req = <-requests:
			if req == nil {
				return nil
			}
		}
		if e := req.GetEcho(); e != "" {
			if err := send(&gspb.KeepUserSessionResponse{ResponseType: &gspb.KeepUserSessionResponse_Echo{Echo: e}}); err != nil {
				return err
			}
			continue
		}
		if ut := req.GetUpdateTarget(); ut != nil && ut.GetTarget() != nil {
			tg := ut.GetTarget()
			tid := lastSeg(tg.GetName())
			t := &target{tid: tid}
			if d := tg.GetDocuments(); d != nil {
				t.docs = d.GetDocuments()
			}
			if c := tg.GetCollection(); c != nil {
				t.coll = strings.TrimRight(c.GetCollection(), "/")
			}
			log.Printf("[GS] update_target %s docs=%d collection=%s", redact.Tag(tid), len(t.docs), redact.Tag(t.coll))
			if titleOptions.Referee {
				log.Printf("[GS] watch %s docs=%d", nameShape(t.coll), len(t.docs))
			}
			if err := send(targetChange(tid, gspb.TargetChange_UPDATED)); err != nil {
				return err
			}
			var initial []watchEvent
			if titleOptions.UnionCircle {
				initial = g.registerCircle(w, t, streamUss)
			}
			for _, e := range initial {
				if err := push(tid, e.kind, e.name, e.fields, false); err != nil {
					return err
				}
			}
			names := t.docs
			if t.explicit {
				names = nil
			} else if t.coll != "" {
				names = g.collectionDocs(t.coll, streamUss)
			}
			if titleOptions.Referee {
				shapes := make([]string, 0, len(names))
				for _, n := range names {
					shapes = append(shapes, nameShape(n))
				}
				log.Printf("[GS] watch %s lists %v", nameShape(t.coll), shapes)
			}
			for _, n := range names {
				if err := push(tid, "EXIST", n, g.fields(n, streamUss), false); err != nil {
					return err
				}
			}
			log.Printf("[GS] target %s LISTED to=%s", redact.Tag(tid), redact.Seg(streamUss))
			if err := send(targetChange(tid, gspb.TargetChange_LISTED)); err != nil {
				return err
			}
			if !t.explicit {
				g.mu.Lock()
				targets[tid] = t
				g.mu.Unlock()
			}
			continue
		}
		if dt := req.GetDeleteTarget(); dt != nil {
			tid := lastSeg(dt.GetName())
			g.mu.Lock()
			delete(targets, tid)
			g.mu.Unlock()
			for k := range last {
				if strings.HasPrefix(k, tid+"|") {
					delete(last, k)
				}
			}
			if err := send(targetChange(tid, gspb.TargetChange_DELETED)); err != nil {
				return err
			}
		}
	}
}

// logPush traces mailbox/station document deliveries (docs/__pgn/All/__stu/<uss>) so a lost
// signaling message can be told apart from one the client ignored.
func logPush(streamUss, tid, kind, name string, m *commonpb.MapValue) {
	if strings.Contains(name, "/__pus/") {
		keys := make([]string, 0, len(m.GetFields()))
		for k := range m.GetFields() {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		log.Printf("[GS] push to=%s tid=%s %s %s fields=%s", redact.Seg(streamUss), redact.Tag(tid), kind, redact.Seg(name), strings.Join(keys, ","))
		return
	}
	if !strings.Contains(name, "/__stu/") && kind != "DELETED" {
		return
	}
	pl := m.GetFields()["pl"].GetBytesValue()
	log.Printf("[GS] push to=%s tid=%s %s %s from=%s pl=%dB", redact.Tag(streamUss), redact.Tag(tid), kind, redact.Seg(name), redact.Seg(m.GetFields()["susid"].GetStringValue()), len(pl))
}

func (g *gamesyncServer) wakeFarm(gsid string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for w := range g.watchers {
		if w.gsid == gsid || gsid == "" {
			select {
			case w.wake <- struct{}{}:
			default:
			}
		}
	}
}

// ---- store ----

// mergeFields returns a NEW map holding dst's fields overlaid with src's. It never mutates dst:
// stored documents are handed to gRPC marshalling on other goroutines outside the lock, and
// mutating them in place raced with that ("concurrent map iteration and map write" — the server
// died mid-join, 2026-09-02). Copy-on-write makes every stored MapValue immutable once published.
func mergeFields(dst, src *commonpb.MapValue) *commonpb.MapValue {
	out := &commonpb.MapValue{Fields: make(map[string]*commonpb.Value, len(dst.GetFields())+len(src.GetFields()))}
	for k, v := range dst.GetFields() {
		out.Fields[k] = v
	}
	for k, v := range src.GetFields() {
		out.Fields[k] = v
	}
	return out
}

// mergeDocFields behaves like mergeFields and additionally deep-merges nested `prp` maps so
// consecutive partial room-property updates retain earlier keys without mutating dst.
func mergeDocFields(dst, src *commonpb.MapValue) *commonpb.MapValue {
	out := mergeFields(dst, src)
	if oldPrp := dst.GetFields()["prp"].GetMapValue(); oldPrp != nil {
		if newPrp := src.GetFields()["prp"].GetMapValue(); newPrp != nil {
			out.Fields["prp"] = gsMap(mergeFields(oldPrp, newPrp).GetFields())
		}
	}
	return out
}

func transformValue(ft *gspb.FieldTransform) *commonpb.Value {
	switch x := ft.GetTransformType().(type) {
	case *gspb.FieldTransform_SetServerValue:
		return &commonpb.Value{ValueType: &commonpb.Value_TimestampValue{TimestampValue: timestamppb.Now()}}
	case *gspb.FieldTransform_Increment:
		return x.Increment
	case *gspb.FieldTransform_Maximum:
		return x.Maximum
	case *gspb.FieldTransform_Minimum:
		return x.Minimum
	}
	return gsMap(nil)
}

func fieldKeys(m *commonpb.MapValue) string {
	keys := make([]string, 0, len(m.GetFields()))
	for k := range m.GetFields() {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}

func opName(op *gspb.WriteOperation) string {
	switch {
	case op.GetUpdateDocument() != nil:
		return op.GetUpdateDocument().GetDocument().GetName()
	case op.GetMergeDocument() != nil:
		return op.GetMergeDocument().GetDocument().GetName()
	case op.GetTransformDocument() != nil:
		return op.GetTransformDocument().GetName()
	case op.GetDeleteDocument() != nil:
		return op.GetDeleteDocument().GetName()
	}
	return ""
}

// stationDocOwner returns the user-session id addressed by a per-user station/presence
// document path (…/__pus/<uss> or …/__us/<uss>).
func stationDocOwner(name string) (string, bool) {
	segs := strings.Split(name, "/")
	for i, s := range segs {
		if (s == "__pus" || s == "__us") && i+1 < len(segs) && segs[i+1] != "" {
			return segs[i+1], true
		}
	}
	return "", false
}

// refereeDocUser returns the user/session id addressed by a per-user referee document
// (…/@@RefereeReport/<req>/User/<id> or …/@@Profile/<req>/User/<id>).
func refereeDocUser(name string) (string, bool) {
	if !strings.Contains(name, "@@RefereeReport/") && !strings.Contains(name, "@@Profile/") {
		return "", false
	}
	segs := strings.Split(name, "/")
	for i, s := range segs {
		if s == "User" && i+1 < len(segs) && segs[i+1] != "" {
			return segs[i+1], true
		}
	}
	return "", false
}

// isRoomMemberLocked reports whether caller belongs to gsid. When matchmaking tracks a live
// session for gsid, membership is verified against its roster; otherwise the active gamesync
// session entry suffices. Caller holds g.mu; lock order g.mu -> g.mm.mu.
func (g *gamesyncServer) isRoomMemberLocked(gsid string, caller *gsSession) bool {
	if gsid == "" || caller == nil || caller.gsid != gsid {
		return false
	}
	if g.mm == nil {
		return true
	}
	g.mm.mu.Lock()
	defer g.mm.mu.Unlock()
	if g.mm.sessions[gsid] == nil {
		return true
	}
	list := g.mm.members[gsid]
	if len(list) == 0 {
		return false
	}
	for _, m := range list {
		if lastSeg(m.GetName()) == caller.uss || (caller.uid != "" && lastSeg(m.GetUser()) == caller.uid) {
			return true
		}
	}
	return false
}

// isRoomHostLocked reports whether caller is the room host (member 0 in matchmaking when
// present, else lowest-rank gamesync participant). Caller holds g.mu; lock order g.mu -> g.mm.mu.
func (g *gamesyncServer) isRoomHostLocked(gsid string, caller *gsSession) bool {
	if gsid == "" || caller == nil || caller.gsid != gsid {
		return false
	}
	if g.mm != nil {
		g.mm.mu.Lock()
		list := g.mm.members[gsid]
		hasMembers := len(list) > 0
		var hostMatch bool
		if hasMembers {
			hostMatch = lastSeg(list[0].GetName()) == caller.uss || (caller.uid != "" && lastSeg(list[0].GetUser()) == caller.uid)
		}
		g.mm.mu.Unlock()
		if hasMembers {
			return hostMatch
		}
	}
	parts := g.participantsLocked(gsid)
	return len(parts) > 0 && parts[0].uss == caller.uss
}

func (g *gamesyncServer) apply(ctx context.Context, ops []*gspb.WriteOperation) ([]*gspb.WriteResult, string, error) {
	uss := callerUss(ctx)
	if uss == "" {
		return nil, "", status.Error(codes.Unauthenticated, "gamesync session token required")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	caller := g.sess[uss]
	if caller == nil || caller.gsid == "" || !g.isRoomMemberLocked(caller.gsid, caller) {
		return nil, "", status.Error(codes.PermissionDenied, "caller is not an active session member")
	}
	gsid := caller.gsid
	isHost := g.isRoomHostLocked(gsid, caller)

	for _, op := range ops {
		name := opName(op)
		if target, ok := stationDocOwner(name); ok && target != caller.uss && !isHost {
			return nil, "", status.Error(codes.PermissionDenied, "cannot modify another member's station document")
		}
		if strings.Contains(name, "@@RefereeResult/") || strings.HasSuffix(name, "/@@RefereeResult") || name == "@@RefereeResult" {
			return nil, "", status.Error(codes.PermissionDenied, "referee verdict is server-owned")
		}
		if target, ok := refereeDocUser(name); ok && target != caller.uss && (caller.uid == "" || target != caller.uid) {
			return nil, "", status.Error(codes.PermissionDenied, "cannot modify another member's referee document")
		}
	}

	results := make([]*gspb.WriteResult, 0, len(ops))
	for _, op := range ops {
		k := gsid + "|" + opName(op)
		switch {
		case op.GetUpdateDocument() != nil:
			g.store[k] = mergeDocFields(g.store[k], op.GetUpdateDocument().GetDocument().GetFields())
			results = append(results, &gspb.WriteResult{ResultType: &gspb.WriteResult_UpdateResult{UpdateResult: &gspb.UpdateResult{}}})
		case op.GetMergeDocument() != nil:
			g.store[k] = mergeDocFields(g.store[k], op.GetMergeDocument().GetDocument().GetFields())
			results = append(results, &gspb.WriteResult{ResultType: &gspb.WriteResult_UpdateResult{UpdateResult: &gspb.UpdateResult{}}})
		case op.GetTransformDocument() != nil:
			fts := op.GetTransformDocument().GetFieldTransforms()
			vals := make([]*commonpb.Value, len(fts))
			cur := mergeFields(g.store[k], nil)
			for i, ft := range fts {
				vals[i] = transformValue(ft)
				cur.Fields[strings.Trim(ft.GetFieldPath(), "`")] = vals[i] // the game quotes field paths in backticks
			}
			g.store[k] = cur
			results = append(results, &gspb.WriteResult{ResultType: &gspb.WriteResult_TransformResult{TransformResult: &gspb.TransformResult{Results: vals}}})
		case op.GetDeleteDocument() != nil:
			delete(g.store, k)
			results = append(results, &gspb.WriteResult{ResultType: &gspb.WriteResult_DeleteResult{DeleteResult: &gspb.DeleteResult{}}})
		default:
			results = append(results, &gspb.WriteResult{})
		}
		kind := "UPDATED"
		if op.GetDeleteDocument() != nil {
			kind = "DELETED"
		}
		log.Printf("[GS] write farm=%s %s %s fields=%s", redact.Tag(gsid), kind, redact.Tag(opName(op)), fieldKeys(g.store[k]))
		if isHost && op.GetDeleteDocument() == nil {
			g.mirrorProps(gsid, g.store[k])
		}
		doc := g.store[k]
		if n := opName(op); doc != nil {
			switch {
			case strings.Contains(n, "/__pus/"), strings.Contains(n, "/__us/"), strings.HasSuffix(n, "/__gs/s"):
				doc = g.withStationLocked(gsid, ussFromDocPath(n), doc) // never deliver placeholder ids (upcsid=0)
			case strings.Contains(n, "/__gs/"):
				doc = g.withRoomFieldsLocked(lastSeg(n), caller, doc) // keep server-synthesized room settings (prp, pw, bfmax, bfmin)
			}
		}
		g.deliver(gsid, opName(op), kind, doc)
		if op.GetDeleteDocument() == nil {
			g.publishVerdictFrom(gsid, opName(op), g.store[k], caller.uss)
		}
		if os.Getenv("NPLN_GS_DIAG") != "" && redact.TraceBodies() {
			log.Printf("[GS][DIAG] %s = %s", opName(op), prototext.MarshalOptions{Multiline: false}.Format(g.store[k]))
		}
	}
	return results, gsid, nil
}

// mirrorProps republishes a written document's `prp` map (the Pia session properties — the
// host's UpdateNetworkProperty job writes `prp._Pia_SystemData` with the lobby application data
// appended, plus `ip`, `cp` and `pw`) into the farm's GameSession, so QueryGameSessions hands
// searchers the updated blob and visibility/participation flags. Supports both docs/__gs/m
// (top-level prp/ip/cp/pw) and docs/__stg/All (nested under rs). Caller holds g.mu; lock order
// g.mu -> g.mm.mu as in roomFieldsLocked.
func (g *gamesyncServer) mirrorProps(gsid string, doc *commonpb.MapValue) {
	fields := doc.GetFields()
	if rs := fields["rs"].GetMapValue(); rs != nil && fields["prp"] == nil && fields["ip"] == nil && fields["cp"] == nil && fields["pw"] == nil {
		fields = rs.GetFields()
	}
	prp, ip, cp, pw := fields["prp"].GetMapValue(), fields["ip"], fields["cp"], fields["pw"]
	if gsid == "" || (prp == nil && ip == nil && cp == nil && pw == nil) {
		return
	}
	g.mm.mu.Lock()
	defer g.mm.mu.Unlock()
	s := g.mm.sessions[gsid]
	if s == nil {
		return
	}
	if prp != nil {
		s.Properties = mergeFields(s.Properties, prp)
		log.Printf("[GS] mirror prp -> farm %s properties=%s", redact.Tag(gsid), fieldKeys(s.Properties))
	}
	if b, ok := ip.GetValueType().(*commonpb.Value_BooleanValue); ok {
		s.IsPublic = b.BooleanValue
	}
	if b, ok := cp.GetValueType().(*commonpb.Value_BooleanValue); ok {
		s.CanParticipate = b.BooleanValue
	}
	if sv, ok := pw.GetValueType().(*commonpb.Value_StringValue); ok {
		s.Password = sv.StringValue
	}
}

func (g *gamesyncServer) WriteDocuments(ctx context.Context, req *gspb.WriteDocumentsRequest) (*gspb.WriteDocumentsResponse, error) {
	res, gsid, err := g.apply(ctx, req.GetWriteOperations())
	if err != nil {
		return nil, err
	}
	g.wakeFarm(gsid)
	return &gspb.WriteDocumentsResponse{WriteResults: res, CommitTime: timestamppb.Now()}, nil
}

func (g *gamesyncServer) LazyWriteDocuments(ctx context.Context, req *gspb.LazyWriteDocumentsRequest) (*gspb.LazyWriteDocumentsResponse, error) {
	var ops []*gspb.WriteOperation
	for _, l := range req.GetWriteOperations() {
		switch x := l.GetOperationType().(type) {
		case *gspb.LazyWriteOperation_MergeDocument:
			ops = append(ops, &gspb.WriteOperation{OperationType: &gspb.WriteOperation_MergeDocument{MergeDocument: x.MergeDocument}})
		case *gspb.LazyWriteOperation_TransformDocument:
			ops = append(ops, &gspb.WriteOperation{OperationType: &gspb.WriteOperation_TransformDocument{TransformDocument: x.TransformDocument}})
		}
	}
	_, gsid, err := g.apply(ctx, ops)
	if err != nil {
		return nil, err
	}
	g.wakeFarm(gsid)
	return &gspb.LazyWriteDocumentsResponse{CommitTime: timestamppb.Now()}, nil
}

func (g *gamesyncServer) BeginTransaction(ctx context.Context, req *gspb.BeginTransactionRequest) (*gspb.BeginTransactionResponse, error) {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return &gspb.BeginTransactionResponse{Transaction: b}, nil
}

func (g *gamesyncServer) CommitTransaction(ctx context.Context, req *gspb.CommitTransactionRequest) (*gspb.CommitTransactionResponse, error) {
	res, gsid, err := g.apply(ctx, req.GetWriteOperations())
	if err != nil {
		return nil, err
	}
	g.wakeFarm(gsid)
	return &gspb.CommitTransactionResponse{WriteResults: res, CommitTime: timestamppb.Now()}, nil
}

func (g *gamesyncServer) RollbackTransaction(ctx context.Context, req *gspb.RollbackTransactionRequest) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, nil
}

func (g *gamesyncServer) GetDocument(ctx context.Context, req *gspb.GetDocumentRequest) (*gspb.Document, error) {
	log.Printf("[GS] GetDocument %s", redact.Tag(req.GetName()))
	return doc(req.GetName(), g.fields(req.GetName(), callerUss(ctx)), timestamppb.Now()), nil
}

func (g *gamesyncServer) ReadDocuments(ctx context.Context, req *gspb.ReadDocumentsRequest) (*gspb.ReadDocumentsResponse, error) {
	now := timestamppb.Now()
	out := &gspb.ReadDocumentsResponse{ReadTime: now}
	for _, n := range req.GetDocuments() {
		out.Results = append(out.Results, &gspb.ReadResult{Result: &gspb.ReadResult_Found{Found: doc(n, g.fields(n, callerUss(ctx)), now)}})
	}
	log.Printf("[GS] ReadDocuments %d", len(req.GetDocuments()))
	return out, nil
}

func (g *gamesyncServer) ListDocuments(ctx context.Context, req *gspb.ListDocumentsRequest) (*gspb.ListDocumentsResponse, error) {
	now := timestamppb.Now()
	out := &gspb.ListDocumentsResponse{}
	uss := callerUss(ctx)
	for _, n := range g.collectionDocs(req.GetParent(), uss) {
		out.Documents = append(out.Documents, doc(n, g.fields(n, uss), now))
	}
	log.Printf("[GS] ListDocuments %s -> %d", redact.Tag(req.GetParent()), len(out.Documents))
	return out, nil
}

func (g *gamesyncServer) QueryCollectionIds(ctx context.Context, req *gspb.QueryCollectionIdsRequest) (*gspb.QueryCollectionIdsResponse, error) {
	gsid := ""
	if s := g.lookup(callerUss(ctx)); s != nil {
		gsid = s.gsid
	}
	prefix := gsid + "|" + strings.TrimRight(req.GetDocument(), "/") + "/"
	ids := map[string]bool{}
	g.mu.Lock()
	for k := range g.store {
		if strings.HasPrefix(k, prefix) {
			ids[strings.SplitN(strings.TrimPrefix(k, prefix), "/", 2)[0]] = true
		}
	}
	g.mu.Unlock()
	out := &gspb.QueryCollectionIdsResponse{}
	for id := range ids {
		out.CollectionIds = append(out.CollectionIds, id)
	}
	sort.Strings(out.CollectionIds)
	return out, nil
}

func (g *gamesyncServer) CreateRound(ctx context.Context, req *gspb.CreateRoundRequest) (*gspb.Round, error) {
	if r := req.GetRound(); r != nil {
		return r, nil
	}
	return &gspb.Round{}, nil
}
