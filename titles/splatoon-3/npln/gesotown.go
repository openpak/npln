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
	OrderedAt int64  `json:"ordered_at,omitempty"`
}

// GesoTownStatus is the HTTP JSON payload returned by /internal/v1/s3/gesotown/{pid}.
type GesoTownStatus struct {
	PID   uint64         `json:"pid"`
	UID   string         `json:"uid"`
	Order *GesoTownOrder `json:"order"`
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

func resolveUIDForPID(pid uint64) (string, error) {
	if pid == 0 {
		return "", fmt.Errorf("%w: missing pid", ErrGesoTownIdentity)
	}
	userDir.Lock()
	uid := userDir.byPID[pid]
	userDir.Unlock()
	if uid != "" {
		return uid, nil
	}
	acc, err := lookupAccount(pid)
	if err != nil || acc == nil || acc.UserID() == "" {
		return "", fmt.Errorf("%w: %v", ErrGesoTownIdentity, err)
	}
	uid = acc.UserID()
	rememberUserIdentity(pid, uid, acc.BaasUserID)
	return uid, nil
}

// GetGesoTownOrder returns the pending GesoTown order for the given Switch PID, if any.
func GetGesoTownOrder(pid uint64) (*GesoTownStatus, error) {
	uid, err := resolveUIDForPID(pid)
	if err != nil {
		return nil, err
	}
	store := activeUGCStore()
	path := gesoTownOrderPath(uid)
	store.mu.Lock()
	doc := store.docs[path]
	store.mu.Unlock()
	return &GesoTownStatus{
		PID:   pid,
		UID:   uid,
		Order: decodeGesoTownDoc(doc),
	}, nil
}

// PutGesoTownOrder writes or replaces the player's pending GesoTown gear order in UGC storage.
func PutGesoTownOrder(pid uint64, ord GesoTownOrder) (*GesoTownStatus, error) {
	ord, err := validateGesoTownOrder(ord)
	if err != nil {
		return nil, err
	}
	uid, err := resolveUIDForPID(pid)
	if err != nil {
		return nil, err
	}
	store := activeUGCStore()
	path := gesoTownOrderPath(uid)
	now := time.Now().UTC()
	doc := encodeGesoTownDoc(path, ord, now)
	store.mu.Lock()
	old := store.docs[path]
	store.docs[path] = doc
	if err := store.persist(); err != nil {
		if old != nil {
			store.docs[path] = old
		} else {
			delete(store.docs, path)
		}
		store.mu.Unlock()
		return nil, err
	}
	store.mu.Unlock()
	return &GesoTownStatus{
		PID:   pid,
		UID:   uid,
		Order: decodeGesoTownDoc(doc),
	}, nil
}

// DeleteGesoTownOrder clears any pending GesoTown gear order for the given Switch PID.
func DeleteGesoTownOrder(pid uint64) (*GesoTownStatus, error) {
	uid, err := resolveUIDForPID(pid)
	if err != nil {
		return nil, err
	}
	store := activeUGCStore()
	path := gesoTownOrderPath(uid)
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
	return &GesoTownStatus{
		PID:   pid,
		UID:   uid,
		Order: nil,
	}, nil
}
