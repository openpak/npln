package npln

// gesotown_queue — Persistent per-player Splatoon 3 GesoTown delivery queue and automatic
// OpenPak Rewards inventory synchronization.
//
// Splatoon 3 only reads a single pending GesoTown order document at users/<uid>/orders/order.
// To let players redeem multiple items in OpenPak Rewards (on the website, app, or OpenSplat)
// without manually pushing them one by one, this store:
//
//   1. Polls Rewards' GET /internal/v1/adapter/inventory?namespace=switch&subject=<baas>&game=splatoon-3
//      using ETag revalidation whenever a player reads users/<uid>/orders/order or opens OpenSplat.
//   2. Appends newly owned Splatoon 3 Rewards items (sorted by acquired_at ASC, item ASC) into a
//      persisted per-player queue and records their item_id as seen/delivered so pickups or
//      cancellations never re-queue in an infinite loop.
//   3. Automatically materializes the head of the queue into users/<uid>/orders/order when empty
//      and immediately promotes the next queued item whenever Murch/Spyke deletes the active order.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/openpak/npln/internal/blob"
	"github.com/openpak/npln/redact"
)

const (
	gesoTownBlobKind        = "gesotown_queue"
	gesoTownMaxQueue        = 200
	gesoTownSyncThrottle    = 2 * time.Second
	gesoTownCatalogCacheTTL = 30 * time.Minute
	gesoTownHTTPTimeout     = 3 * time.Second
)

// ErrBadGesoTownQueueIndex indicates an out-of-range queue index.
var ErrBadGesoTownQueueIndex = errors.New("invalid gesotown queue index")

type gesoTownUserQueue struct {
	Queue     []GesoTownOrder  `json:"queue,omitempty"`
	Delivered map[string]int64 `json:"delivered,omitempty"`
}

type gesoTownSyncCacheEntry struct {
	etag      string
	checkedAt time.Time
}

type gesoTownQueueStore struct {
	mu       sync.Mutex
	file     string
	db       *blob.Store // optional test override; nil uses blob.Default()
	loaded   bool
	users    map[string]*gesoTownUserQueue // file-mode & in-memory cache
	syncHTTP *http.Client

	syncMu    sync.Mutex
	syncCache map[string]gesoTownSyncCacheEntry // baas -> ETag + last check time

	catMu      sync.Mutex
	catLabels  map[string]string // item_id -> human-readable name
	catFetched time.Time
	catBaseURL string
}

var gesoTownQueues = &gesoTownQueueStore{
	users:     map[string]*gesoTownUserQueue{},
	syncCache: map[string]gesoTownSyncCacheEntry{},
	catLabels: map[string]string{},
	syncHTTP: &http.Client{
		Timeout:       gesoTownHTTPTimeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	},
}

func (q *gesoTownQueueStore) blobStore() *blob.Store {
	if q.db != nil {
		return q.db
	}
	return blob.Default()
}

func (q *gesoTownQueueStore) queueFilePath() string {
	if q.file != "" {
		return q.file
	}
	return filepath.Join(filepath.Dir(ugcFile()), "gesotown_queue.json")
}

// resetForTest clears cached queue and Rewards sync state (used by unit tests).
func (q *gesoTownQueueStore) resetForTest(file string) {
	q.mu.Lock()
	q.file = file
	q.db = nil
	q.loaded = false
	q.users = map[string]*gesoTownUserQueue{}
	q.mu.Unlock()

	q.syncMu.Lock()
	q.syncCache = map[string]gesoTownSyncCacheEntry{}
	q.syncMu.Unlock()

	q.catMu.Lock()
	q.catLabels = map[string]string{}
	q.catFetched = time.Time{}
	q.catBaseURL = ""
	q.catMu.Unlock()
}

func (q *gesoTownQueueStore) loadFileLocked() {
	if q.loaded {
		return
	}
	q.loaded = true
	b, err := os.ReadFile(q.queueFilePath())
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("[GesoTown] queue file read: %s", redact.Err(err))
		}
		return
	}
	var m map[string]*gesoTownUserQueue
	if err := json.Unmarshal(b, &m); err != nil {
		log.Printf("[GesoTown] queue file parse: %s", redact.Err(err))
		return
	}
	if m != nil {
		q.users = m
	}
}

func (q *gesoTownQueueStore) getUserLocked(uid string) *gesoTownUserQueue {
	if u, ok := q.users[uid]; ok && u != nil {
		if u.Delivered == nil {
			u.Delivered = map[string]int64{}
		}
		return u
	}
	if db := q.blobStore(); db != nil {
		if data, ok, err := db.Get(gesoTownBlobKind, uid); err == nil && ok {
			var u gesoTownUserQueue
			if json.Unmarshal(data, &u) == nil {
				if u.Delivered == nil {
					u.Delivered = map[string]int64{}
				}
				q.users[uid] = &u
				return &u
			}
		} else if err != nil {
			log.Printf("[GesoTown] blob get: %s", redact.Err(err))
		}
		u := &gesoTownUserQueue{Delivered: map[string]int64{}}
		q.users[uid] = u
		return u
	}
	q.loadFileLocked()
	if u, ok := q.users[uid]; ok && u != nil {
		if u.Delivered == nil {
			u.Delivered = map[string]int64{}
		}
		return u
	}
	u := &gesoTownUserQueue{Delivered: map[string]int64{}}
	q.users[uid] = u
	return u
}

func (q *gesoTownQueueStore) saveUserLocked(uid string) error {
	u := q.users[uid]
	if db := q.blobStore(); db != nil {
		if u == nil || (len(u.Queue) == 0 && len(u.Delivered) == 0) {
			_, err := db.DeleteKeys(gesoTownBlobKind, []string{uid})
			return err
		}
		b, err := json.Marshal(u)
		if err != nil {
			return err
		}
		return db.Put(gesoTownBlobKind, uid, b)
	}
	q.loadFileLocked()
	b, err := json.Marshal(q.users)
	if err != nil {
		return err
	}
	path := q.queueFilePath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (q *gesoTownQueueStore) eraseUsers(set map[string]bool, baasIDs []string) (int, error) {
	if len(baasIDs) > 0 {
		q.syncMu.Lock()
		for _, b := range baasIDs {
			delete(q.syncCache, b)
		}
		q.syncMu.Unlock()
	}
	if len(set) == 0 {
		return 0, nil
	}
	uids := make([]string, 0, len(set))
	for u := range set {
		uids = append(uids, u)
	}

	q.mu.Lock()
	n := 0
	if db := q.blobStore(); db != nil {
		c, err := db.DeleteKeys(gesoTownBlobKind, uids)
		n += c
		for _, u := range uids {
			delete(q.users, u)
		}
		q.mu.Unlock()
		return n, err
	}
	q.loadFileLocked()
	changed := false
	for _, u := range uids {
		if _, ok := q.users[u]; ok {
			delete(q.users, u)
			n++
			changed = true
		}
	}
	var err error
	if changed {
		err = q.saveUserLocked("")
	}
	q.mu.Unlock()
	return n, err
}

func sameGesoTownOrder(a, b GesoTownOrder) bool {
	if a.ItemID != "" && b.ItemID != "" {
		return a.ItemID == b.ItemID
	}
	return a.GearKind == b.GearKind && a.GearID == b.GearID && a.MainSkill == b.MainSkill && a.Source == b.Source
}

func rewardsConfigForS3() (baseURL, key string) {
	baseURL = strings.TrimRight(strings.TrimSpace(os.Getenv("REWARDS_URL")), "/")
	if baseURL == "" {
		baseURL = strings.TrimRight(strings.TrimSpace(os.Getenv("REWARDS_EVENTS_URL")), "/")
	}
	key = strings.TrimSpace(os.Getenv("REWARDS_KEY"))
	if key == "" {
		if f := strings.TrimSpace(os.Getenv("REWARDS_KEY_FILE")); f != "" {
			if b, err := os.ReadFile(f); err == nil {
				key = strings.TrimSpace(string(b))
			}
		}
	}
	if key == "" {
		key = strings.TrimSpace(os.Getenv("REWARDS_EVENTS_KEY"))
	}
	if key == "" {
		if f := strings.TrimSpace(os.Getenv("REWARDS_EVENTS_KEY_FILE")); f != "" {
			if b, err := os.ReadFile(f); err == nil {
				key = strings.TrimSpace(string(b))
			}
		}
	}
	return baseURL, key
}

// parseS3GameRef parses "<gear_kind>:<gear_id>:<main_skill>:<in_game_price>" from Rewards.
func parseS3GameRef(ref string) (GesoTownOrder, bool) {
	parts := strings.Split(strings.TrimSpace(ref), ":")
	if len(parts) != 4 {
		return GesoTownOrder{}, false
	}
	var vals [4]int32
	for i, p := range parts {
		n, err := strconv.ParseInt(p, 10, 32)
		if err != nil || n < 0 {
			return GesoTownOrder{}, false
		}
		vals[i] = int32(n)
	}
	ord, err := validateGesoTownOrder(GesoTownOrder{
		GearKind:  vals[0],
		GearID:    vals[1],
		MainSkill: vals[2],
		Price:     vals[3],
		Source:    "rewards",
		GameRef:   strings.TrimSpace(ref),
	})
	if err != nil {
		return GesoTownOrder{}, false
	}
	return ord, true
}

func fallbackLabelForRewardsItem(itemID string, gearID int32) string {
	s := strings.TrimSpace(itemID)
	for _, prefix := range []string{
		"splatoon-3-head-",
		"splatoon-3-clothes-",
		"splatoon-3-shoes-",
		"splatoon-3-",
	} {
		if strings.HasPrefix(s, prefix) {
			s = strings.TrimPrefix(s, prefix)
			break
		}
	}
	// Avoid turning numeric-only slugs ("0-24016-8-1") into ugly labels.
	hasLetter := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			hasLetter = true
			break
		}
	}
	if !hasLetter {
		return fmt.Sprintf("Gear #%d", gearID)
	}
	words := strings.Fields(strings.ReplaceAll(s, "-", " "))
	for i, w := range words {
		if len(w) > 0 {
			words[i] = strings.ToUpper(w[:1]) + w[1:]
		}
	}
	return strings.Join(words, " ")
}

type s3RewardsOwnedItem struct {
	GameRef    string `json:"game_ref"`
	Slot       string `json:"slot"`
	ItemID     string `json:"item"`
	Source     string `json:"source"`
	AcquiredAt string `json:"acquired_at"`
}

type s3RewardsInventoryResp struct {
	Frozen bool                 `json:"frozen"`
	Owned  []s3RewardsOwnedItem `json:"owned"`
}

func (q *gesoTownQueueStore) lookupRewardsLabel(ctx context.Context, baseURL, itemID string, gearID int32) string {
	q.catMu.Lock()
	fresh := q.catBaseURL == baseURL && time.Since(q.catFetched) < gesoTownCatalogCacheTTL && len(q.catLabels) > 0
	if fresh {
		if name := q.catLabels[itemID]; name != "" {
			q.catMu.Unlock()
			return name
		}
		q.catMu.Unlock()
		return fallbackLabelForRewardsItem(itemID, gearID)
	}
	// Avoid hammering on failed catalog fetches.
	recentAttempt := q.catBaseURL == baseURL && time.Since(q.catFetched) < time.Minute
	q.catMu.Unlock()

	if !recentAttempt {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/v1/catalog?kind=game_cosmetic", nil)
		if err == nil {
			resp, err := q.syncHTTP.Do(req)
			now := time.Now()
			if err == nil {
				defer resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					var cat struct {
						Items []struct {
							ID   string `json:"id"`
							Name string `json:"name"`
							Game *struct {
								GameID string `json:"game_id"`
							} `json:"game"`
						} `json:"items"`
					}
					if json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&cat) == nil {
						labels := make(map[string]string)
						for _, it := range cat.Items {
							if it.Game != nil && it.Game.GameID == "splatoon-3" && it.ID != "" && it.Name != "" {
								labels[it.ID] = it.Name
							}
						}
						q.catMu.Lock()
						q.catLabels = labels
						q.catFetched = now
						q.catBaseURL = baseURL
						name := labels[itemID]
						q.catMu.Unlock()
						if name != "" {
							return name
						}
						return fallbackLabelForRewardsItem(itemID, gearID)
					}
				}
			}
			q.catMu.Lock()
			q.catFetched = now
			q.catBaseURL = baseURL
			q.catMu.Unlock()
		}
	}
	return fallbackLabelForRewardsItem(itemID, gearID)
}

// syncRewards fetches the player's owned Splatoon 3 Rewards items (ETag-cached) and appends any
// newly redeemed items to their delivery queue. Errors are non-fatal so Rewards outages never
// disrupt gameplay.
func (q *gesoTownQueueStore) syncRewards(ctx context.Context, uid, baas string, store *ugcStore, forceRevalidate bool) {
	if uid == "" || baas == "" {
		return
	}
	baseURL, key := rewardsConfigForS3()
	if baseURL == "" || key == "" {
		return
	}

	now := time.Now()
	q.syncMu.Lock()
	cached := q.syncCache[baas]
	q.syncMu.Unlock()
	if !forceRevalidate && !cached.checkedAt.IsZero() && now.Sub(cached.checkedAt) < gesoTownSyncThrottle {
		return
	}

	reqCtx, cancel := context.WithTimeout(ctx, gesoTownHTTPTimeout)
	defer cancel()
	vals := url.Values{}
	vals.Set("namespace", "switch")
	vals.Set("subject", baas)
	vals.Set("game", "splatoon-3")
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, baseURL+"/internal/v1/adapter/inventory?"+vals.Encode(), nil)
	if err != nil {
		return
	}
	req.Header.Set("X-Internal-Key", key)
	if cached.etag != "" {
		req.Header.Set("If-None-Match", cached.etag)
	}
	resp, err := q.syncHTTP.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		q.syncMu.Lock()
		q.syncCache[baas] = gesoTownSyncCacheEntry{etag: cached.etag, checkedAt: now}
		q.syncMu.Unlock()
		return
	}
	if resp.StatusCode != http.StatusOK {
		return
	}

	var inv s3RewardsInventoryResp
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&inv); err != nil {
		return
	}
	etag := resp.Header.Get("ETag")
	q.syncMu.Lock()
	q.syncCache[baas] = gesoTownSyncCacheEntry{etag: etag, checkedAt: now}
	q.syncMu.Unlock()

	if inv.Frozen || len(inv.Owned) == 0 {
		return
	}

	// Deliver in chronological redemption order (tie-broken by item ID).
	owned := append([]s3RewardsOwnedItem(nil), inv.Owned...)
	sort.Slice(owned, func(i, j int) bool {
		if owned[i].AcquiredAt != owned[j].AcquiredAt {
			return owned[i].AcquiredAt < owned[j].AcquiredAt
		}
		return owned[i].ItemID < owned[j].ItemID
	})

	// Resolve human-readable labels outside locks before mutating the queue.
	type candidate struct {
		order GesoTownOrder
	}
	var cands []candidate
	for _, it := range owned {
		if it.ItemID == "" {
			continue
		}
		ord, ok := parseS3GameRef(it.GameRef)
		if !ok {
			continue
		}
		ord.ItemID = it.ItemID
		ord.OrderedAt = now.UTC().Unix()
		cands = append(cands, candidate{order: ord})
	}
	if len(cands) == 0 {
		return
	}

	// Quick check under lock which candidates are actually new before doing optional catalog lookup.
	q.mu.Lock()
	u := q.getUserLocked(uid)
	var needLabels []int
	for i, c := range cands {
		if _, seen := u.Delivered[c.order.ItemID]; !seen {
			needLabels = append(needLabels, i)
		}
	}
	q.mu.Unlock()
	if len(needLabels) == 0 {
		return
	}

	for _, i := range needLabels {
		cands[i].order.Label = q.lookupRewardsLabel(reqCtx, baseURL, cands[i].order.ItemID, cands[i].order.GearID)
	}

	// Always acquire q.mu before store.mu to prevent lock inversion.
	q.mu.Lock()
	defer q.mu.Unlock()
	u = q.getUserLocked(uid)

	var active *GesoTownOrder
	if store != nil {
		store.mu.Lock()
		active = decodeGesoTownDoc(store.docs[gesoTownOrderPath(uid)])
		store.mu.Unlock()
	}

	changed := false
	ts := now.UTC().Unix()
	for _, i := range needLabels {
		ord := cands[i].order
		if _, seen := u.Delivered[ord.ItemID]; seen {
			continue
		}
		// Mark seen so a later pickup or cancel never auto-re-queues in a loop.
		u.Delivered[ord.ItemID] = ts
		changed = true

		if active != nil && sameGesoTownOrder(*active, ord) {
			continue
		}
		dup := false
		for _, existing := range u.Queue {
			if sameGesoTownOrder(existing, ord) {
				dup = true
				break
			}
		}
		if dup || len(u.Queue) >= gesoTownMaxQueue {
			continue
		}
		u.Queue = append(u.Queue, ord)
	}
	if changed {
		if err := q.saveUserLocked(uid); err != nil {
			log.Printf("[GesoTown] save queue after rewards sync: %s", redact.Err(err))
		}
	}
}

// promoteLocked pops the next queued item into users/<uid>/orders/order if no order is currently
// active. Caller MUST hold q.mu and MUST NOT hold store.mu.
func (q *gesoTownQueueStore) promoteLocked(uid string, store *ugcStore) (*GesoTownOrder, error) {
	if store == nil {
		return nil, nil
	}
	path := gesoTownOrderPath(uid)

	store.mu.Lock()
	if cur := decodeGesoTownDoc(store.docs[path]); cur != nil {
		store.mu.Unlock()
		return cur, nil
	}
	store.mu.Unlock()

	u := q.getUserLocked(uid)
	if len(u.Queue) == 0 {
		return nil, nil
	}

	next := u.Queue[0]
	now := time.Now().UTC()
	doc := encodeGesoTownDoc(path, next, now)

	store.mu.Lock()
	// Re-check under store.mu in case another goroutine filled it.
	if cur := decodeGesoTownDoc(store.docs[path]); cur != nil {
		store.mu.Unlock()
		return cur, nil
	}
	store.docs[path] = doc
	if err := store.persist(); err != nil {
		delete(store.docs, path)
		store.mu.Unlock()
		return nil, err
	}
	store.mu.Unlock()

	u.Queue = append([]GesoTownOrder(nil), u.Queue[1:]...)
	if err := q.saveUserLocked(uid); err != nil {
		log.Printf("[GesoTown] save queue after promote: %s", redact.Err(err))
	}
	return decodeGesoTownDoc(doc), nil
}

// ensureGesoTownOrder syncs Rewards inventory (throttled) and ensures the active GesoTown slot is
// populated from the queue if empty. Called when the console reads users/<uid>/orders/order.
func ensureGesoTownOrder(ctx context.Context, uid, baas string, store *ugcStore) {
	if uid == "" || store == nil {
		return
	}
	gesoTownQueues.syncRewards(ctx, uid, baas, store, false)
	gesoTownQueues.mu.Lock()
	defer gesoTownQueues.mu.Unlock()
	if _, err := gesoTownQueues.promoteLocked(uid, store); err != nil {
		log.Printf("[GesoTown] promote on read: %s", redact.Err(err))
	}
}

// promoteGesoTownQueue advances the next queued order into users/<uid>/orders/order after the
// console deletes the current order at Murch/Spyke.
func promoteGesoTownQueue(uid string, store *ugcStore) {
	if uid == "" || store == nil {
		return
	}
	gesoTownQueues.mu.Lock()
	defer gesoTownQueues.mu.Unlock()
	if _, err := gesoTownQueues.promoteLocked(uid, store); err != nil {
		log.Printf("[GesoTown] promote after pickup: %s", redact.Err(err))
	}
}
