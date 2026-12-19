package humanfallflat

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"sync"
	"time"

	emit "github.com/openpak/rewards-emit"

	"github.com/openpak/npln/internal/counted"
	commonpb "github.com/openpak/npln/proto/common"
	"github.com/openpak/npln/titles/stardew-valley/npln"
)

const (
	// MetricSessionsHosted counts distinct online co-op sessions hosted by the player (2+ players for sessionMin).
	MetricSessionsHosted = "human_fall_flat_sessions_hosted"
	// MetricPartySessions counts distinct online sessions with 4+ players simultaneously for sessionMin.
	MetricPartySessions = "human_fall_flat_party_sessions"
	// MetricFullHouse counts distinct full 8-player online sessions held for sessionMin.
	MetricFullHouse = "human_fall_flat_full_house"
	// MetricLevelsPlayed counts distinct (levelType:levelID) levels played online in-game with 2+ players for sessionMin.
	MetricLevelsPlayed = "human_fall_flat_levels_played"

	// lobbyFlagInGame is bit 3 of AppData.lf byte 0, set by NetTransportSteam.SetLobbyStatus(true)
	// via BuildLobbyFlagsFromOptions when the host is actively playing a level (not in lobby).
	lobbyFlagInGame = 0x08

	// maxKnownLevelID caps accepted level indices to keep malformed/spoofed payloads out of distinct keys.
	// Covers Switch 1 built-in/extra levels (0..12) plus Switch 2 exclusive extra levels (13+).
	maxKnownLevelID = 63
)

// appData holds the fields we read from Human: Fall Flat's UTF-8 AppData JSON embedded inside
// Pia's _Pia_SystemData session property bytes (SWPiaUnity.MakeApplicationData):
//
//	{"v":"<version>","na":"<host>","id":"<station>","n":<netcode>,"lf":<uint32>,"lt":<uint8>}
type appData struct {
	InGame    bool
	LevelID   uint8
	LevelType uint8
}

type rawAppData struct {
	V  string  `json:"v"`
	N  *int    `json:"n"`
	LF *uint32 `json:"lf"`
	LT *uint8  `json:"lt"`
}

// parseAppData extracts Human: Fall Flat's embedded AppData JSON from _Pia_SystemData.
func parseAppData(props *commonpb.MapValue) (appData, bool) {
	if props == nil {
		return appData{}, false
	}
	raw := props.GetFields()["_Pia_SystemData"].GetBytesValue()
	if len(raw) == 0 {
		return appData{}, false
	}
	return parseAppDataBytes(raw)
}

func parseAppDataBytes(raw []byte) (appData, bool) {
	end := bytes.LastIndexByte(raw, '}')
	if end < 0 {
		return appData{}, false
	}
	// Scan backwards for the matching '{' of the trailing JSON object.
	depth := 0
	inStr := false
	esc := false
	start := -1
	for i := end; i >= 0; i-- {
		c := raw[i]
		if inStr {
			if c == '"' {
				// Count preceding backslashes to distinguish escaped quotes.
				bs := 0
				for j := i - 1; j >= 0 && raw[j] == '\\'; j-- {
					bs++
				}
				if bs%2 == 0 {
					inStr = false
				}
			}
			continue
		}
		_ = esc
		switch c {
		case '"':
			inStr = true
		case '}':
			depth++
		case '{':
			depth--
			if depth == 0 {
				start = i
			}
		}
		if start >= 0 {
			break
		}
	}
	if start < 0 {
		return appData{}, false
	}
	var decoded rawAppData
	if err := json.Unmarshal(raw[start:end+1], &decoded); err != nil {
		return appData{}, false
	}
	if decoded.LF == nil || decoded.LT == nil || decoded.N == nil {
		return appData{}, false
	}
	lt := *decoded.LT
	li := uint8((*decoded.LF >> 8) & 0xFF)
	if lt > 1 || li > maxKnownLevelID {
		return appData{}, false
	}
	return appData{
		InGame:    (*decoded.LF & lobbyFlagInGame) != 0,
		LevelID:   li,
		LevelType: lt,
	}, true
}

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
	party   *metricClock
	full    *metricClock
	levels  *metricClock
}

func newRewardsTracker() *rewardsTracker {
	return &rewardsTracker{
		baasOf: npln.BaasOf,
		hosted: newMetricClock(MetricSessionsHosted),
		party:  newMetricClock(MetricPartySessions),
		full:   newMetricClock(MetricFullHouse),
		levels: newMetricClock(MetricLevelsPlayed),
	}
}

func (r *rewardsTracker) tick(now time.Time, rooms []npln.SessionRewardRoom, rw *emit.Client, store counted.Store, min time.Duration) {
	if rw == nil || !rw.Enabled() {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	var hostedEntries, partyEntries, fullEntries, levelEntries []trackedEntry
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
		}
		if n >= 4 {
			for _, uid := range room.Members {
				k := room.ID + "/" + uid
				partyEntries = append(partyEntries, trackedEntry{
					trackKey:   k,
					durableKey: k,
					uid:        uid,
					distinct:   room.ID,
				})
			}
		}
		if n >= 8 {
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
		if ad, ok := parseAppData(room.Properties); ok && ad.InGame {
			levelKey := fmt.Sprintf("%d:%d", ad.LevelType, ad.LevelID)
			for _, uid := range room.Members {
				levelEntries = append(levelEntries, trackedEntry{
					trackKey:   room.ID + "/" + levelKey + "/" + uid,
					durableKey: levelKey + "/" + uid,
					uid:        uid,
					distinct:   levelKey,
				})
			}
		}
	}

	r.hosted.step(now, min, hostedEntries, rw, store, r.baasOf)
	r.party.step(now, min, partyEntries, rw, store, r.baasOf)
	r.full.step(now, min, fullEntries, rw, store, r.baasOf)
	r.levels.step(now, min, levelEntries, rw, store, r.baasOf)
}
