package npln

// Online sessions for rewards: a player counts once they have shared a game session (a room, a
// private battle, a matchmaker pool) with at least one other player for sessionMin of unbroken
// time. It proves presence in an online lobby together, not a finished match. One event per
// (game session, player); the session id is the event id and the distinct key.

import (
	"context"
	"fmt"
	"log"
	"os"
	"sort"
	"sync"
	"time"

	emit "github.com/openpak/rewards-emit"

	"github.com/openpak/npln/internal/counted"
	commonpb "github.com/openpak/npln/proto/common"
)

// sessionMin is how long two players must share a session before it counts.
func sessionMin() time.Duration {
	if d, err := time.ParseDuration(os.Getenv("REWARDS_SESSION_MIN")); err == nil && d > 0 {
		return d
	}
	return 3 * time.Minute
}

// Who a user id belongs to: the BAAS user id (the "switch" identity subject) once login proved
// it, else the pid of a bearer seen on a call, resolved through the adapter on demand.
var players = struct {
	sync.Mutex
	baas map[string]string
	pid  map[string]uint64
}{baas: map[string]string{}, pid: map[string]uint64{}}

func rememberPlayerIdentity(uid, baas string, pid uint64) {
	players.Lock()
	defer players.Unlock()
	players.baas[uid], players.pid[uid] = baas, pid
}

func notePlayerPID(uid string, pid uint64) {
	players.Lock()
	defer players.Unlock()
	if _, ok := players.pid[uid]; !ok {
		players.pid[uid] = pid
	}
}

func rememberPlayerBaas(uid, baas string) {
	if uid == "" || baas == "" {
		return
	}
	players.Lock()
	players.baas[uid] = baas
	players.Unlock()
}

// BaasOf resolves a user id to its BAAS user id, "" when unknown.
func BaasOf(uid string) string {
	if b := baasOf(uid); b != "" {
		return b
	}
	if v, ok := playerByUID.Load(uid); ok {
		return v.(player).baas
	}
	return ""
}

// baasOf resolves a user id to its BAAS user id, "" when unknown.
func baasOf(uid string) string {
	players.Lock()
	b, pid := players.baas[uid], players.pid[uid]
	players.Unlock()
	if b != "" || pid == 0 {
		return b
	}
	acc, err := lookupAccount(pid)
	if err != nil || acc.UserID() != uid {
		return ""
	}
	players.Lock()
	players.baas[uid] = acc.BaasUserID
	players.Unlock()
	return acc.BaasUserID
}

type sessionPair struct{ gsid, uid string }

type sessionClock struct {
	min     time.Duration
	since   map[string]time.Time
	emitted map[string]bool
	counted map[string]bool // reported and stored durably; survives a restart, never pruned
}

func newSessionClock(min time.Duration) *sessionClock {
	return &sessionClock{min: min, since: map[string]time.Time{}, emitted: map[string]bool{}, counted: map[string]bool{}}
}

// tick takes the sessions now (id -> participant user ids) and returns the pairs that just
// crossed the minimum. A session with fewer than two players resets its players.
func (c *sessionClock) tick(now time.Time, gs map[string][]string) (done []sessionPair) {
	seen := map[string]bool{}
	for g, uids := range gs {
		if len(uids) < 2 {
			continue
		}
		for _, uid := range uids {
			k := g + "/" + uid
			seen[k] = true
			if _, ok := c.since[k]; !ok {
				c.since[k] = now
			}
			if !c.emitted[k] && !c.counted[k] && now.Sub(c.since[k]) >= c.min {
				c.emitted[k] = true
				done = append(done, sessionPair{g, uid})
			}
		}
	}
	for k := range c.since {
		if !seen[k] {
			delete(c.since, k)
		}
	}
	for k := range c.emitted {
		if !seen[k] {
			delete(c.emitted, k)
		}
	}
	sort.Slice(done, func(i, j int) bool { return done[i].gsid+done[i].uid < done[j].gsid+done[j].uid })
	return done
}

// SessionRewardRoom is a point-in-time snapshot of one active matchmaking room for per-title
// rewards observers (OnSessionTick).
type SessionRewardRoom struct {
	ID         string
	HostUID    string
	Members    []string
	Properties *commonpb.MapValue
}

func (g *sessionServer) sessionRewardRooms() []SessionRewardRoom {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]SessionRewardRoom, 0, len(g.members))
	for gsid, list := range g.members {
		if len(list) == 0 {
			continue
		}
		uids := make([]string, 0, len(list))
		for _, m := range list {
			uids = append(uids, lastSeg(m.GetUser()))
		}
		var props *commonpb.MapValue
		if s := g.sessions[gsid]; s != nil {
			props = s.GetProperties()
		}
		out = append(out, SessionRewardRoom{
			ID:         gsid,
			HostUID:    uids[0],
			Members:    uids,
			Properties: props,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (g *sessionServer) sessionSnapshot() map[string][]string {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make(map[string][]string, len(g.members))
	for gsid, list := range g.members {
		for _, m := range list {
			out[gsid] = append(out[gsid], lastSeg(m.GetUser()))
		}
	}
	return out
}

// watchSessions reports the online sessions to rewards under metric. It returns a stop
// function; with rewards unconfigured, or no metric, it does nothing.
func (g *sessionServer) watchSessions(rw *emit.Client, metric string, min, every time.Duration, store counted.Store) (stop func()) {
	if !rw.Enabled() || metric == "" {
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		clock := newSessionClock(min)
		if store != nil {
			if done, err := store.Load(metric); err != nil {
				log.Printf("[Rewards] counted sessions not loaded: %v", err)
			} else {
				clock.counted = done
			}
		}
		onTick := titleOptions.OnSessionTick
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			now := time.Now()
			for _, p := range clock.tick(now, g.sessionSnapshot()) {
				baas := baasOf(p.uid)
				if baas == "" {
					log.Printf("[Rewards] no identity for a session player yet; retrying next tick")
					delete(clock.emitted, p.gsid+"/"+p.uid) // not reported: ask again
					continue
				}
				rw.Event(emit.Event{
					ID: fmt.Sprintf("%s:%s:%s", metric, p.gsid, baas), Metric: metric,
					Player: &emit.Identity{Namespace: "switch", Subject: baas}, Keys: []string{p.gsid},
				})
				clock.counted[p.gsid+"/"+p.uid] = true
				if store != nil {
					if err := store.Mark(metric, p.gsid+"/"+p.uid); err != nil {
						log.Printf("[Rewards] counted session not stored: %v", err)
					}
				}
			}
			if onTick != nil {
				onTick(now, g.sessionRewardRooms(), rw, store, min)
			}
			select {
			case <-t.C:
			case <-done:
				return
			}
		}
	}()
	return func() { close(done) }
}

// openCounted opens the durable record of counted sessions: Postgres at NPLN_DATABASE_URL (two
// connections at most), else a file in NPLN_STATE_DIR (default /app/state, the title's volume).
func openCounted() counted.Store {
	dir := os.Getenv("NPLN_STATE_DIR")
	if dir == "" {
		dir = "/app/state"
	}
	st, err := counted.Open(context.Background(), os.Getenv("NPLN_DATABASE_URL"), dir)
	if err != nil {
		log.Printf("[Rewards] counted-session store unavailable, counting from memory only: %v", err)
		return nil
	}
	return st
}

func countedFor(rw *emit.Client) counted.Store {
	if !rw.Enabled() {
		return nil
	}
	return openCounted()
}
