package npln

// presence — nn.npln.friends.v1.PresenceService.
//
// Two streams, and the game's friend list depends on both:
//
//   - KeepAlive is bidirectional. We heartbeat, the client acks each heartbeat and PUBLISHES
//     its own state on the same stream; we keep what it publishes.
//   - SubscribePresences reports the caller's friends back, and must keep reporting as their
//     state CHANGES rather than sending one snapshot.

import (
	"context"
	"encoding/base64"
	"fmt"
	"log"
	"sort"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/types/known/durationpb"

	commonpb "github.com/openpak/npln/proto/common"
	friendspb "github.com/openpak/npln/proto/friends/v1"
	"github.com/openpak/npln/redact"
)

// The heartbeat contract the client times itself against: it pings on the interval and gives up
// after the deadline. Both values are the ones the real service announces.
const (
	presenceInterval = 30 * time.Second
	presenceDeadline = 50 * time.Second
)

func presenceHeartbeat() *friendspb.Heartbeat {
	return &friendspb.Heartbeat{
		Interval: durationpb.New(presenceInterval),
		Deadline: durationpb.New(presenceDeadline),
	}
}

// ---- who is online, and what they are doing ----

// live is every player currently holding a KeepAlive stream open, with whatever they last
// published about themselves. A player counts as online only while they are talking to THIS
// server: claiming otherwise sends their friends into a join that cannot succeed.
//
// ponytail: one mutex over the whole map. This is a per-title server and the map is touched once
// per ping per player; shard it if a lobby ever makes that a contention point.
var live = struct {
	sync.Mutex
	attrs    map[string]map[string]*commonpb.Value
	watchers map[chan struct{}]struct{}
}{attrs: map[string]map[string]*commonpb.Value{}, watchers: map[chan struct{}]struct{}{}}

func notifyPresenceWatchersLocked() {
	for ch := range live.watchers {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func watchPresence() (chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	live.Lock()
	live.watchers[ch] = struct{}{}
	live.Unlock()
	return ch, func() {
		live.Lock()
		delete(live.watchers, ch)
		live.Unlock()
	}
}

// publish merges an update into what we already know. The client sends partial updates, so
// replacing the map wholesale would drop attributes it set earlier and still considers current.
func publish(uid string, attrs map[string]*commonpb.Value) {
	if uid == "" {
		return
	}
	live.Lock()
	cur := live.attrs[uid]
	if cur == nil {
		cur = map[string]*commonpb.Value{}
		live.attrs[uid] = cur
	}
	for k, v := range attrs {
		cur[k] = v
	}
	notifyPresenceWatchersLocked()
	live.Unlock()
}

func goOnline(uid string) {
	if uid == "" {
		return
	}
	live.Lock()
	if live.attrs[uid] == nil {
		live.attrs[uid] = map[string]*commonpb.Value{}
	}
	notifyPresenceWatchersLocked()
	live.Unlock()
}

func goOffline(uid string) {
	live.Lock()
	delete(live.attrs, uid)
	notifyPresenceWatchersLocked()
	live.Unlock()
}

// stateOf reports a player's presence and the attributes they published.
func stateOf(uid string) (friendspb.State, map[string]*commonpb.Value) {
	live.Lock()
	defer live.Unlock()
	a, ok := live.attrs[uid]
	if !ok {
		return friendspb.State_OFFLINE, nil
	}
	out := make(map[string]*commonpb.Value, len(a))
	for k, v := range a {
		out[k] = v
	}
	return friendspb.State_ONLINE, out
}

type presenceServer struct {
	friendspb.UnimplementedPresenceServiceServer
}

// presencesFor builds one Presence per friend of the caller.
func presencesFor(ctx context.Context) []*friendspb.Presence {
	me, ok := callerAccount(ctx)
	if !ok {
		return nil
	}
	tenant := tenantFromCtx(ctx)
	out := make([]*friendspb.Presence, 0, len(me.Friends))
	for _, f := range me.Friends {
		state, attrs := stateOf(f.UserID())
		out = append(out, &friendspb.Presence{
			Name:       tenant + "/users/" + f.UserID() + "/presence",
			State:      state,
			Attributes: attrs,
		})
	}
	return out
}

// fingerprint is what we compare to decide a presence CHANGED. Attributes are part of it: the
// friend list's "Join" affordance appears on an attribute transition, not on ONLINE alone.
func fingerprint(p *friendspb.Presence) string {
	attrs := p.GetAttributes()
	keys := make([]string, 0, len(attrs))
	for k := range attrs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	s := fmt.Sprintf("%d", p.GetState())
	for _, k := range keys {
		s += "|" + k + "=" + attrs[k].String()
	}
	return s
}

// resumeToken describes the ENUMERATED SET, never a delta. The client cross-references it with
// the set it holds; a token describing only what just changed makes the two diverge, which has
// been measured emptying a large friend list with a communication error.
func resumeToken(ps []*friendspb.Presence) string {
	var raw []byte
	for _, p := range ps {
		uid := lastSeg(trimSuffix(p.GetName(), "/presence"))
		if uid == "" {
			continue
		}
		var entry []byte
		entry = protowire.AppendTag(entry, 1, protowire.BytesType)
		entry = protowire.AppendString(entry, uid)
		entry = protowire.AppendTag(entry, 2, protowire.BytesType)
		entry = protowire.AppendBytes(entry, nil)
		raw = protowire.AppendTag(raw, 1, protowire.BytesType)
		raw = protowire.AppendBytes(raw, entry)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

func trimSuffix(s, suf string) string {
	if len(s) >= len(suf) && s[len(s)-len(suf):] == suf {
		return s[:len(s)-len(suf)]
	}
	return s
}

func (p *presenceServer) SubscribePresences(req *friendspb.SubscribePresencesRequest, stream friendspb.PresenceService_SubscribePresencesServer) error {
	ctx := stream.Context()
	send := func(r *friendspb.SubscribePresencesResponse) bool { return stream.Send(r) == nil }
	heartbeat := func() bool {
		return send(&friendspb.SubscribePresencesResponse{
			Response: &friendspb.SubscribePresencesResponse_Heartbeat{Heartbeat: presenceHeartbeat()},
		})
	}

	// The opening heartbeat comes first: it is where the client learns the contract.
	if !heartbeat() {
		return nil
	}

	presences := presencesFor(ctx)
	// A targeted subscription asks for named presences. Answering with the whole list instead
	// diverges the cursor the client keeps on its side.
	if want := req.GetPresences(); len(want) > 0 {
		keep := make(map[string]bool, len(want))
		for _, w := range want {
			keep[w] = true
		}
		var filtered []*friendspb.Presence
		for _, pr := range presences {
			if keep[pr.GetName()] {
				filtered = append(filtered, pr)
			}
		}
		presences = filtered
	}
	log.Printf("[Presence] SubscribePresences user=%s asked=%d -> %d presence(s)",
		redact.Seg(req.GetUser()), len(req.GetPresences()), len(presences))

	// An EMPTY presences message is not sent at all — it does not occur in observed traffic, and
	// a fresh account goes straight from the heartbeat to enumeration_done.
	if len(presences) > 0 {
		if !send(&friendspb.SubscribePresencesResponse{
			Response: &friendspb.SubscribePresencesResponse_Presences_{
				Presences: &friendspb.SubscribePresencesResponse_Presences{
					Presences: presences, ResumeToken: resumeToken(presences),
				},
			},
		}) {
			return nil
		}
	}

	// Without "I have finished enumerating" the client waits forever for the rest of the list.
	if !send(&friendspb.SubscribePresencesResponse{
		Response: &friendspb.SubscribePresencesResponse_EnumerationDone{
			EnumerationDone: &friendspb.SubscribePresencesResponse_PresenceEnumerationDone{},
		},
	}) {
		return nil
	}

	known := make(map[string]string, len(presences))
	for _, pr := range presences {
		known[pr.GetName()] = fingerprint(pr)
	}

	wantFilter := map[string]bool(nil)
	if want := req.GetPresences(); len(want) > 0 {
		wantFilter = make(map[string]bool, len(want))
		for _, w := range want {
			wantFilter[w] = true
		}
	}
	pushChanged := func() bool {
		all := presencesFor(ctx)
		if wantFilter != nil {
			var filtered []*friendspb.Presence
			for _, pr := range all {
				if wantFilter[pr.GetName()] {
					filtered = append(filtered, pr)
				}
			}
			all = filtered
		}
		var changed []*friendspb.Presence
		for _, pr := range all {
			if f := fingerprint(pr); known[pr.GetName()] != f {
				known[pr.GetName()] = f
				changed = append(changed, pr)
			}
		}
		if len(changed) > 0 {
			log.Printf("[Presence] %d change(s) across %d friend(s)", len(changed), len(all))
			return send(&friendspb.SubscribePresencesResponse{
				Response: &friendspb.SubscribePresencesResponse_Presences_{
					Presences: &friendspb.SubscribePresencesResponse_Presences{
						Presences: changed, ResumeToken: resumeToken(all),
					},
				},
			})
		}
		return true
	}

	wake, unwatch := watchPresence()
	defer unwatch()

	t := time.NewTicker(presenceInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-wake:
			if !pushChanged() {
				return nil
			}
		case <-t.C:
			if !pushChanged() {
				return nil
			}
			if !heartbeat() {
				return nil
			}
		}
	}
}

// KeepAlive: we open with a heartbeat, heartbeat again on our own timer, and answer each
// presence update. We never answer an ack: Splatoon 3 acks every heartbeat at once, so answering
// acks is a heartbeat/ack loop, measured 2026-10-10 on a Harbor console at ~2,000 heartbeats a
// minute for as long as the game ran (the same storm Stardew's server had on 2026-09-18).
func (p *presenceServer) KeepAlive(stream friendspb.PresenceService_KeepAliveServer) error {
	ctx := stream.Context()
	// The bearer names the player. Whether this stream always carries one is unmeasured; if a
	// console run shows it does not, NPLN_TRUST_UID_METADATA=1 is the knob, not a code change.
	uid := callerUID(ctx)
	if uid == "" {
		log.Printf("[Presence] KeepAlive with no identity: no usable bearer token")
	}
	goOnline(uid)
	defer goOffline(uid)

	var mu sync.Mutex // Send is not safe from two goroutines
	beat := func() error {
		mu.Lock()
		defer mu.Unlock()
		return stream.Send(&friendspb.KeepAliveResponse{Heartbeat: presenceHeartbeat()})
	}
	if beat() != nil {
		return nil
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		t := time.NewTicker(keepAliveBeat)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-t.C:
				if beat() != nil {
					return
				}
			}
		}
	}()

	for {
		req, err := stream.Recv()
		if err != nil {
			return nil
		}
		if up := req.GetUpdatePresence(); up != nil {
			attrs := up.GetPresence().GetAttributes()
			publish(uid, attrs)
			log.Printf("[Presence] UpdatePresence from %s: %d attribute(s)", redact.Tag(uid), len(attrs))
			if beat() != nil {
				return nil
			}
		}
	}
}

// keepAliveBeat is how often we heartbeat unprompted: well inside the announced deadline.
var keepAliveBeat = 10 * time.Second
