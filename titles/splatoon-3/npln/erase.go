package npln

// Account erasure (openpak/prds#120): what Splatoon 3 keeps for a player, removed by NPLN user id.
// Registered with the host; the host resolves the user ids from the core's switch links.
// Idempotent.

import (
	"context"
	"os"
	"strings"
	"sync"

	host "github.com/openpak/npln"
	"github.com/openpak/npln/internal/blob"
)

var ugcStores struct {
	sync.Mutex
	list []*ugcStore
}

var gameRecords struct {
	sync.Mutex
	list []*gameRecord
}

var coopScenarios struct {
	sync.Mutex
	list []*coopScenarioServer
}

func pathHasUser(path string, set map[string]bool) bool {
	seg := strings.Split(path, "/")
	for i := 0; i+1 < len(seg); i++ {
		if seg[i] == "users" && set[seg[i+1]] {
			return true
		}
	}
	return false
}

func init() { host.RegisterEraser(eraseUsers) }

func eraseUsers(_ context.Context, uids []string) (int, error) {
	set := make(map[string]bool, len(uids))
	for _, u := range uids {
		set[u] = true
	}
	n := 0

	live.Lock()
	for u := range set {
		if _, ok := live.attrs[u]; ok {
			n++
		}
		delete(live.attrs, u)
	}
	live.Unlock()

	// Cloud save: the Postgres row and the legacy file (a file left behind would be imported again).
	if db := blob.Default(); db != nil {
		c, err := db.DeleteKeys("cloudsave", uids)
		n += c
		if err != nil {
			return n, err
		}
	}
	saves.mu.Lock()
	for _, u := range uids {
		if p, err := saves.path(u); err == nil {
			if err := os.Remove(p); err == nil {
				n++
			}
		}
	}
	saves.mu.Unlock()

	// Splatfest entries.
	c, err := Fests.eraseUsers(set)
	n += c
	if err != nil {
		return n, err
	}

	// Big Run, Eggstra Work, and Challenge tallies.
	ec, err := Events.eraseUsers(set)
	n += ec
	if err != nil {
		return n, err
	}

	gameRecords.Lock()
	grList := append([]*gameRecord(nil), gameRecords.list...)
	gameRecords.Unlock()
	for _, gr := range grList {
		tc, terr := gr.eraseUsers(set)
		n += tc
		if terr != nil {
			return n, terr
		}
	}

	coopScenarios.Lock()
	csList := append([]*coopScenarioServer(nil), coopScenarios.list...)
	coopScenarios.Unlock()
	for _, cs := range csList {
		sc, serr := cs.eraseUsers(set)
		n += sc
		if serr != nil {
			return n, serr
		}
	}

	// User documents (…/users/<uid>/…). The store has no owner field; the path is the owner.
	ugcStores.Lock()
	list := append([]*ugcStore(nil), ugcStores.list...)
	ugcStores.Unlock()
	for _, u := range list {
		n += u.eraseUsers(set)
	}
	return n, nil
}

func (s *festStore) eraseUsers(set map[string]bool) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.init()
	n := 0
	for fid, m := range s.ent {
		for u := range set {
			if _, ok := m[u]; ok {
				delete(m, u)
				n++
			}
			_ = fid
		}
	}
	talliesChanged := false
	for fid, t := range s.tallies {
		if t == nil {
			continue
		}
		for u := range set {
			if t.PlayerMatches[u] > 0 || t.PlayerTeam[u] != "" || t.PlayerBaas[u] != "" {
				if _, hadEnt := s.ent[fid][u]; !hadEnt {
					n++
				}
				delete(t.PlayerMatches, u)
				delete(t.PlayerTeam, u)
				delete(t.PlayerBaas, u)
				talliesChanged = true
			}
		}
	}
	if n == 0 && !talliesChanged {
		return 0, nil
	}
	if n > 0 {
		if err := s.saveLocked(); err != nil {
			return 0, err
		}
	}
	if talliesChanged {
		if err := s.saveTalliesLocked(); err != nil {
			return n, err
		}
	}
	return n, nil
}

func (u *ugcStore) eraseUsers(set map[string]bool) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	n := 0
	for key, upload := range u.uploads {
		if set[upload.owner] {
			delete(u.uploads, key)
		}
	}
	for key, d := range u.docs {
		if !strings.HasPrefix(key, pictureOwnerPrefix) || !set[pictureOwner(d)] {
			continue
		}
		path := strings.TrimPrefix(key, pictureOwnerPrefix)
		for _, k := range []string{key, path, attachmentPrefix + path} {
			if _, exists := u.docs[k]; exists {
				delete(u.docs, k)
				n++
			}
		}
	}
	for path := range u.docs {
		if pathHasUser(path, set) {
			delete(u.docs, path)
			n++
		}
	}
	if n > 0 {
		u.save()
	}
	return n
}
