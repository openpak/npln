package npln

// gesotown — Splatoon 3 GesoTown (Murch / Spyke) gear order UGC document helpers.
//
// In Splatoon 3 v11.3.0 (main NSO 0x32ad3c8..0x32ad878, 0x32b2714, 0x32b2ae4), the game reads
// the player's pending SplatNet / GesoTown gear order from UGC document:
//
//   users/<uid>/orders/order
//
// Document fields:
//   - "HeadGear" | "ClothesGear" | "ShoesGear": map { "GearId": int, "MainSkill": int }
//   - "Price": int (top-level; the client requires Price > 0 to treat an order as present)
//
// When the player picks up or cancels the order at Murch/Spyke, the client deletes the document
// via CommitDocuments(DeleteDocument) with Precondition.UpdateTime matching the document's
// UpdateTime.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	commonpb "github.com/openpak/npln/proto/common"
	ugcpb "github.com/openpak/npln/proto/ugcstore/v1"
)

// ErrBadGesoTownOrder indicates invalid gear order input.
var ErrBadGesoTownOrder = errors.New("invalid gesotown gear order")

// ErrGesoTownIdentity indicates the Switch PID could not be resolved to an NPLN user id.
var ErrGesoTownIdentity = errors.New("could not resolve switch identity")

// GesoTownOrder is a pending Splatoon 3 GesoTown gear order stored in UGC for Murch/Spyke pickup.
type GesoTownOrder struct {
	GearKind  int32  `json:"gear_kind"` // 0=HeadGear, 1=ClothesGear, 2=ShoesGear
	GearID    int32  `json:"gear_id"`
	MainSkill int32  `json:"main_skill"`
	Price     int32  `json:"price"` // must be >= 1 (Splatoon 3 checks Price > 0)
	Source    string `json:"source,omitempty"`
	Label     string `json:"label,omitempty"`
	ItemID    string `json:"item_id,omitempty"`
	GameRef   string `json:"game_ref,omitempty"`
	OrderedAt int64  `json:"ordered_at,omitempty"`
}

// GesoTownStatus is the HTTP JSON payload returned by /internal/v1/s3/gesotown/{pid}.
type GesoTownStatus struct {
	PID   uint64          `json:"pid"`
	UID   string          `json:"uid"`
	Order *GesoTownOrder  `json:"order"`
	Queue []GesoTownOrder `json:"queue,omitempty"`
}

// validS3MainSkills lists the 26 playable MainSkill integers accepted by Splatoon 3's
// order parser lookup table (main NSO 0x14e1630..0x14e16b8).
var validS3MainSkills = map[int32]bool{
	0: true, 1: true, 2: true, 3: true, 4: true, 5: true, 6: true, 7: true,
	8: true, 9: true, 10: true, 11: true, 12: true, 13: true,
	100: true, 101: true, 102: true, 103: true, 104: true, 105: true,
	106: true, 107: true, 108: true, 109: true, 110: true, 111: true,
}

func gesoTownFieldForKind(kind int32) (string, bool) {
	switch kind {
	case 0:
		return "HeadGear", true
	case 1:
		return "ClothesGear", true
	case 2:
		return "ShoesGear", true
	default:
		return "", false
	}
}

func gesoTownOrderPath(uid string) string {
	return "users/" + uid + "/orders/order"
}

func isGesoTownOrderPath(path string) (uid string, ok bool) {
	if !strings.HasPrefix(path, "users/") || !strings.HasSuffix(path, "/orders/order") {
		return "", false
	}
	u := strings.TrimSuffix(strings.TrimPrefix(path, "users/"), "/orders/order")
	if u == "" || strings.Contains(u, "/") {
		return "", false
	}
	return u, true
}

func validateGesoTownOrder(ord GesoTownOrder) (GesoTownOrder, error) {
	if _, ok := gesoTownFieldForKind(ord.GearKind); !ok {
		return ord, fmt.Errorf("%w: gear_kind must be 0 (head), 1 (clothes), or 2 (shoes)", ErrBadGesoTownOrder)
	}
	if ord.GearID <= 0 || ord.GearID > 100000 {
		return ord, fmt.Errorf("%w: gear_id out of range", ErrBadGesoTownOrder)
	}
	if !validS3MainSkills[ord.MainSkill] {
		return ord, fmt.Errorf("%w: invalid main_skill %d", ErrBadGesoTownOrder, ord.MainSkill)
	}
	if ord.Price < 1 || ord.Price > 999999 {
		return ord, fmt.Errorf("%w: price must be between 1 and 999999", ErrBadGesoTownOrder)
	}
	ord.Source = strings.TrimSpace(ord.Source)
	if len(ord.Source) > 32 {
		ord.Source = ord.Source[:32]
	}
	ord.Label = strings.TrimSpace(ord.Label)
	if len(ord.Label) > 120 {
		ord.Label = ord.Label[:120]
	}
	ord.ItemID = strings.TrimSpace(ord.ItemID)
	if len(ord.ItemID) > 96 {
		ord.ItemID = ord.ItemID[:96]
	}
	ord.GameRef = strings.TrimSpace(ord.GameRef)
	if len(ord.GameRef) > 64 {
		ord.GameRef = ord.GameRef[:64]
	}
	return ord, nil
}

func encodeGesoTownDoc(path string, ord GesoTownOrder, now time.Time) *ugcpb.Document {
	fieldName, _ := gesoTownFieldForKind(ord.GearKind)
	ts := timestamppb.New(now.UTC())
	fields := map[string]*commonpb.Value{
		fieldName: {
			ValueType: &commonpb.Value_MapValue{
				MapValue: &commonpb.MapValue{
					Fields: map[string]*commonpb.Value{
						"GearId":    iv(int64(ord.GearID)),
						"MainSkill": iv(int64(ord.MainSkill)),
					},
				},
			},
		},
		"Price": iv(int64(ord.Price)),
	}
	if ord.Source != "" {
		fields["OpenPakSource"] = sv(ord.Source)
	}
	if ord.Label != "" {
		fields["OpenPakLabel"] = sv(ord.Label)
	}
	if ord.ItemID != "" {
		fields["OpenPakItemId"] = sv(ord.ItemID)
	}
	if ord.GameRef != "" {
		fields["OpenPakGameRef"] = sv(ord.GameRef)
	}
	return &ugcpb.Document{
		Name:       path,
		Fields:     &commonpb.MapValue{Fields: fields},
		CreateTime: ts,
		UpdateTime: ts,
	}
}

func decodeGesoTownDoc(d *ugcpb.Document) *GesoTownOrder {
	if d == nil {
		return nil
	}
	fields := d.GetFields().GetFields()
	if fields == nil {
		return nil
	}
	var kind int32 = -1
	var gearMap map[string]*commonpb.Value
	for k, name := range []string{"HeadGear", "ClothesGear", "ShoesGear"} {
		if v, ok := fields[name]; ok && v.GetMapValue() != nil {
			kind = int32(k)
			gearMap = v.GetMapValue().GetFields()
			break
		}
	}
	if kind < 0 || gearMap == nil {
		return nil
	}
	price := int32(fields["Price"].GetIntegerValue())
	if price <= 0 {
		return nil
	}
	var orderedAt int64
	if ut := d.GetUpdateTime(); ut != nil && ut.IsValid() {
		orderedAt = ut.AsTime().Unix()
	} else if ct := d.GetCreateTime(); ct != nil && ct.IsValid() {
		orderedAt = ct.AsTime().Unix()
	}
	return &GesoTownOrder{
		GearKind:  kind,
		GearID:    int32(gearMap["GearId"].GetIntegerValue()),
		MainSkill: int32(gearMap["MainSkill"].GetIntegerValue()),
		Price:     price,
		Source:    fields["OpenPakSource"].GetStringValue(),
		Label:     fields["OpenPakLabel"].GetStringValue(),
		ItemID:    fields["OpenPakItemId"].GetStringValue(),
		GameRef:   fields["OpenPakGameRef"].GetStringValue(),
		OrderedAt: orderedAt,
	}
}

func activeUGCStore() *ugcStore {
	ugcStores.Lock()
	var store *ugcStore
	if n := len(ugcStores.list); n > 0 {
		store = ugcStores.list[n-1]
	}
	ugcStores.Unlock()
	if store != nil {
		return store
	}
	store = newUGCStore(ugcFile())
	ugcStores.Lock()
	ugcStores.list = append(ugcStores.list, store)
	ugcStores.Unlock()
	return store
}

func resolveIdentityForPID(pid uint64) (uid, baas string, err error) {
	if pid == 0 {
		return "", "", fmt.Errorf("%w: missing pid", ErrGesoTownIdentity)
	}
	baasHex := fmt.Sprintf("%016x", pid)
	userDir.Lock()
	if u := userDir.byPID[pid]; u != "" {
		uid = u
		baas = userDir.byUID[u].BaasUserID
	} else if u := userDir.byBaas[baasHex]; u != "" {
		uid = u
		baas = userDir.byUID[u].BaasUserID
	}
	userDir.Unlock()
	if uid != "" && baas != "" {
		return uid, baas, nil
	}
	acc, err := lookupAccount(pid)
	if err != nil || acc == nil || acc.UserID() == "" {
		// OpenPak SSO / OpenSplat passes the Switch NEX principal id (the 16-hex baas_user_id
		// parsed as uint64), whereas nx-baas's minted PID is in the 18xxxxxxxx range.
		if acc2, err2 := lookupAccountByBaas(baasHex); err2 == nil && acc2 != nil && acc2.UserID() != "" {
			acc, err = acc2, nil
		}
	}
	if err != nil || acc == nil || acc.UserID() == "" {
		if uid != "" {
			return uid, baas, nil
		}
		return "", "", fmt.Errorf("%w: %v", ErrGesoTownIdentity, err)
	}
	uid = acc.UserID()
	baas = acc.BaasUserID
	rememberUserIdentity(acc.PID, uid, baas)
	return uid, baas, nil
}

func copyGesoTownQueue(src []GesoTownOrder) []GesoTownOrder {
	if len(src) == 0 {
		return nil
	}
	out := make([]GesoTownOrder, len(src))
	copy(out, src)
	return out
}

// GetGesoTownOrder syncs newly redeemed Splatoon 3 Rewards items, promotes the queue if the
// active slot is empty, and returns the pending order and waiting queue for the given Switch PID.
func GetGesoTownOrder(pid uint64) (*GesoTownStatus, error) {
	uid, baas, err := resolveIdentityForPID(pid)
	if err != nil {
		return nil, err
	}
	store := activeUGCStore()
	gesoTownQueues.syncRewards(context.Background(), uid, baas, store, true)

	gesoTownQueues.mu.Lock()
	defer gesoTownQueues.mu.Unlock()
	order, err := gesoTownQueues.promoteLocked(uid, store)
	if err != nil {
		return nil, err
	}
	u := gesoTownQueues.getUserLocked(uid)
	return &GesoTownStatus{
		PID:   pid,
		UID:   uid,
		Order: order,
		Queue: copyGesoTownQueue(u.Queue),
	}, nil
}

// PutGesoTownOrder writes the order directly into users/<uid>/orders/order when no order is
// pending, or appends it to the player's delivery queue when an order is already waiting at
// Murch/Spyke.
func PutGesoTownOrder(pid uint64, ord GesoTownOrder) (*GesoTownStatus, error) {
	ord, err := validateGesoTownOrder(ord)
	if err != nil {
		return nil, err
	}
	uid, _, err := resolveIdentityForPID(pid)
	if err != nil {
		return nil, err
	}
	store := activeUGCStore()
	path := gesoTownOrderPath(uid)
	now := time.Now().UTC()

	gesoTownQueues.mu.Lock()
	defer gesoTownQueues.mu.Unlock()
	u := gesoTownQueues.getUserLocked(uid)
	queueDirty := false
	if ord.ItemID != "" {
		if _, seen := u.Delivered[ord.ItemID]; !seen {
			u.Delivered[ord.ItemID] = now.Unix()
			queueDirty = true
		}
	}

	store.mu.Lock()
	active := decodeGesoTownDoc(store.docs[path])
	if active == nil {
		doc := encodeGesoTownDoc(path, ord, now)
		store.docs[path] = doc
		if err := store.persist(); err != nil {
			delete(store.docs, path)
			store.mu.Unlock()
			return nil, err
		}
		active = decodeGesoTownDoc(doc)
		store.mu.Unlock()
		if queueDirty {
			if err := gesoTownQueues.saveUserLocked(uid); err != nil {
				return nil, err
			}
		}
		return &GesoTownStatus{
			PID:   pid,
			UID:   uid,
			Order: active,
			Queue: copyGesoTownQueue(u.Queue),
		}, nil
	}
	store.mu.Unlock()

	// An order is already active at Murch/Spyke: enqueue unless an identical order is already pending or queued.
	if !sameGesoTownOrder(*active, ord) {
		dup := false
		for _, existing := range u.Queue {
			if sameGesoTownOrder(existing, ord) {
				dup = true
				break
			}
		}
		if !dup && len(u.Queue) < gesoTownMaxQueue {
			ord.OrderedAt = now.Unix()
			u.Queue = append(u.Queue, ord)
			queueDirty = true
		}
	}
	if queueDirty {
		if err := gesoTownQueues.saveUserLocked(uid); err != nil {
			return nil, err
		}
	}
	return &GesoTownStatus{
		PID:   pid,
		UID:   uid,
		Order: active,
		Queue: copyGesoTownQueue(u.Queue),
	}, nil
}

// DeleteGesoTownOrder cancels the active GesoTown order for the given Switch PID and immediately
// promotes the next queued order (if any) into users/<uid>/orders/order.
func DeleteGesoTownOrder(pid uint64) (*GesoTownStatus, error) {
	uid, _, err := resolveIdentityForPID(pid)
	if err != nil {
		return nil, err
	}
	store := activeUGCStore()
	path := gesoTownOrderPath(uid)

	gesoTownQueues.mu.Lock()
	defer gesoTownQueues.mu.Unlock()

	store.mu.Lock()
	old, existed := store.docs[path]
	if existed {
		delete(store.docs, path)
		if err := store.persist(); err != nil {
			store.docs[path] = old
			store.mu.Unlock()
			return nil, err
		}
	}
	store.mu.Unlock()

	order, err := gesoTownQueues.promoteLocked(uid, store)
	if err != nil {
		return nil, err
	}
	u := gesoTownQueues.getUserLocked(uid)
	return &GesoTownStatus{
		PID:   pid,
		UID:   uid,
		Order: order,
		Queue: copyGesoTownQueue(u.Queue),
	}, nil
}

// DeleteGesoTownQueueItem removes one waiting item from the player's delivery queue by 0-based index.
func DeleteGesoTownQueueItem(pid uint64, index int) (*GesoTownStatus, error) {
	uid, _, err := resolveIdentityForPID(pid)
	if err != nil {
		return nil, err
	}
	store := activeUGCStore()
	path := gesoTownOrderPath(uid)

	gesoTownQueues.mu.Lock()
	defer gesoTownQueues.mu.Unlock()
	u := gesoTownQueues.getUserLocked(uid)
	if index < 0 || index >= len(u.Queue) {
		return nil, fmt.Errorf("%w: %d", ErrBadGesoTownQueueIndex, index)
	}
	next := make([]GesoTownOrder, 0, len(u.Queue)-1)
	next = append(next, u.Queue[:index]...)
	next = append(next, u.Queue[index+1:]...)
	u.Queue = next
	if err := gesoTownQueues.saveUserLocked(uid); err != nil {
		return nil, err
	}

	store.mu.Lock()
	active := decodeGesoTownDoc(store.docs[path])
	store.mu.Unlock()
	return &GesoTownStatus{
		PID:   pid,
		UID:   uid,
		Order: active,
		Queue: copyGesoTownQueue(u.Queue),
	}, nil
}

// ClearGesoTownOrders clears all waiting queued items, and optionally also clears the active order
// without promoting anything.
func ClearGesoTownOrders(pid uint64, includeActive bool) (*GesoTownStatus, error) {
	uid, _, err := resolveIdentityForPID(pid)
	if err != nil {
		return nil, err
	}
	store := activeUGCStore()
	path := gesoTownOrderPath(uid)

	gesoTownQueues.mu.Lock()
	defer gesoTownQueues.mu.Unlock()
	u := gesoTownQueues.getUserLocked(uid)
	if len(u.Queue) > 0 {
		u.Queue = nil
		if err := gesoTownQueues.saveUserLocked(uid); err != nil {
			return nil, err
		}
	}

	store.mu.Lock()
	if includeActive {
		if old, existed := store.docs[path]; existed {
			delete(store.docs, path)
			if err := store.persist(); err != nil {
				store.docs[path] = old
				store.mu.Unlock()
				return nil, err
			}
		}
	}
	active := decodeGesoTownDoc(store.docs[path])
	store.mu.Unlock()

	return &GesoTownStatus{
		PID:   pid,
		UID:   uid,
		Order: active,
		Queue: nil,
	}, nil
}
