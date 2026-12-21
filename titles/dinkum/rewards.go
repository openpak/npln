package dinkum

import (
	"fmt"
	"log"
	"sort"
	"sync"
	"time"

	emit "github.com/openpak/rewards-emit"

	"github.com/openpak/npln/internal/counted"
	"github.com/openpak/npln/titles/stardew-valley/npln"
)

const (
	// MetricIslandsHosted counts distinct online island sessions hosted by the player (2+ players for sessionMin).
	MetricIslandsHosted = "dinkum_islands_hosted"
	// MetricFullIslandParty counts distinct full 4-player online island sessions held for sessionMin.
	MetricFullIslandParty = "dinkum_full_island_party"
	// MetricIslandsVisited counts distinct other players' islands visited online for sessionMin (keyed by host BAAS id).
	MetricIslandsVisited = "dinkum_islands_visited"
)

type metricClock struct {
	metric  string
	loaded  bool
	since   map[string]time.Time // activeTrackKey -> unbroken start time
	emitted map[string]bool      // activeTrackKey -> already emitted while continuously active
	counted map[string]bool      // durableKey -> already reported (loaded from counted.Store)
}

func newMetricClock(metric string) *metricClock {
	return &metricClock{
		metric:  metric,
		since:   map[string]time.Time{},
		emitted: map[string]bool{},
		counted: map[string]bool{},
	}
}

type trackedEntry struct {
	trackKey   string // resets when the condition stops holding
	durableKey string // persisted in counted.Store to dedupe across restarts/sessions
	uid        string // NPLN user id
	distinct   string // rewards distinct key
}

func (c *metricClock) step(now time.Time, min time.Duration, entries []trackedEntry, rw *emit.Client, store counted.Store, baasOf func(string) string) {
	if !c.loaded {
		c.loaded = true
		if store != nil {
			if done, err := store.Load(c.metric); err != nil {
				log.Printf("[Rewards] %s counted load failed: %v", c.metric, err)
			} else {
				c.counted = done
			}
		}
	}
	seen := make(map[string]bool, len(entries))
	var ready []trackedEntry
	for _, e := range entries {
		seen[e.trackKey] = true
		if _, ok := c.since[e.trackKey]; !ok {
			c.since[e.trackKey] = now
		}
		if !c.emitted[e.trackKey] && !c.counted[e.durableKey] && now.Sub(c.since[e.trackKey]) >= min {
			c.emitted[e.trackKey] = true
			ready = append(ready, e)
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
	sort.Slice(ready, func(i, j int) bool {
		return ready[i].durableKey < ready[j].durableKey
	})
	for _, e := range ready {
		baas := baasOf(e.uid)
		if baas == "" {
			delete(c.emitted, e.trackKey)
			continue
		}
		rw.Event(emit.Event{
			ID:     fmt.Sprintf("%s:%s:%s", c.metric, e.distinct, baas),
			Metric: c.metric,
			Player: &emit.Identity{Namespace: "switch", Subject: baas},
			Keys:   []string{e.distinct},
		})
		c.counted[e.durableKey] = true
		if store != nil {
			if err := store.Mark(c.metric, e.durableKey); err != nil {
				log.Printf("[Rewards] %s counted mark failed: %v", c.metric, err)
			}
		}
	}
}

type rewardsTracker struct {
	mu      sync.Mutex
	baasOf  func(string) string
	hosted  *metricClock
	full    *metricClock
	visited *metricClock
}

func newRewardsTracker() *rewardsTracker {
	return &rewardsTracker{
		baasOf:  npln.BaasOf,
		hosted:  newMetricClock(MetricIslandsHosted),
		full:    newMetricClock(MetricFullIslandParty),
		visited: newMetricClock(MetricIslandsVisited),
	}
}

func (r *rewardsTracker) tick(now time.Time, rooms []npln.SessionRewardRoom, rw *emit.Client, store counted.Store, min time.Duration) {
	if rw == nil || !rw.Enabled() {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	var hostedEntries, fullEntries, visitedEntries []trackedEntry
	for _, room := range rooms {
		n := len(room.Members)
		if n < 2 {
			continue
		}
		if room.HostUID != "" {
			k := room.ID + "/" + room.HostUID
			hostedEntries = append(hostedEntries, trackedEntry{
				trackKey:   k,
				durableKey: k,
				uid:        room.HostUID,
				distinct:   room.ID,
			})
			if hostBaas := r.baasOf(room.HostUID); hostBaas != "" {
				for _, uid := range room.Members {
					if uid == room.HostUID {
						continue
					}
					visitedEntries = append(visitedEntries, trackedEntry{
						trackKey:   room.ID + "/" + hostBaas + "/" + uid,
						durableKey: hostBaas + "/" + uid,
						uid:        uid,
						distinct:   hostBaas,
					})
				}
			}
		}
		if n >= 4 {
			for _, uid := range room.Members {
				k := room.ID + "/" + uid
				fullEntries = append(fullEntries, trackedEntry{
					trackKey:   k,
					durableKey: k,
					uid:        uid,
					distinct:   room.ID,
				})
			}
		}
	}

	r.hosted.step(now, min, hostedEntries, rw, store, r.baasOf)
	r.full.step(now, min, fullEntries, rw, store, r.baasOf)
	r.visited.step(now, min, visitedEntries, rw, store, r.baasOf)
}
