package npln

// festfile — the operator's Splatfest definition and the stored team choices.
//
// fests.json (NPLN_FEST_FILE, default next to the rotation; re-read when it changes when
// running without Postgres):
//
//	{"fests":[{
//	  "id": "JUEA-00201",                  // the fest id; resource names use it
//	  "regions": ["us","eu","jp","ap"],    // empty = every region
//	  "game_data": "juea-ability",         // FestResourceID of the BCAT pack
//	  "game_data_revision": "204e19c6...", // FestResourceRevision
//	  "teams": ["alpha","bravo","charlie"],// accepted team ids (empty = accept anything)
//	  "open":  "2026-11-07T00:00:00Z",     // served from here (announcement)
//	  "start": "2026-11-08T00:00:00Z",
//	  "mid":   "2026-11-08T12:00:00Z",
//	  "end":   "2026-11-09T00:00:00Z",
//	  "close": "2026-11-09T06:00:00Z"      // entries refused and schedule dropped after this
//	}]}
//
// When NPLN_DATABASE_URL is configured, definitions (kind "fests", key "all") and entries (kind
// "festentries", key "all") are kept in Postgres npln.blobs; any pre-existing fests.json or
// festentries.json is imported once on first start. Otherwise definitions are read from
// fests.json and entries are kept in festentries.json beside it (one team per player and fest,
// first choice wins), rewritten atomically. A definition whose times are not strictly ordered
// open < start < mid < end < close is skipped with a log line, never served.

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/openpak/npln/internal/blob"
	toyohrpb "github.com/openpak/npln/proto/toyohr/v1"
	"github.com/openpak/npln/redact"
)

type festState string

const (
	festScheduled   festState = "scheduled" // before open: not served
	festAnnounced   festState = "announced" // open..start
	festLive        festState = "live"      // start..end
	festFinal       festState = "final"     // end..close
	festClosed      festState = "closed"
	festUnavailable festState = "unavailable"
)

// ErrBadFest marks invalid operator-supplied Splatfest definitions.
var ErrBadFest = errors.New("invalid splatfest definition")

// FestKeys carries optional operator-supplied BCAT pack decryption keys for one Splatfest.
type FestKeys struct {
	NoticeKey            string `json:"notice_key,omitempty"`
	StartKey             string `json:"start_key,omitempty"`
	ResultWinningTeamKey string `json:"result_winning_team_key,omitempty"`
	TeamAlphaKey         string `json:"team_alpha_key,omitempty"`
	TeamBravoKey         string `json:"team_bravo_key,omitempty"`
	TeamCharlieKey       string `json:"team_charlie_key,omitempty"`
}

// FestDef defines one Splatoon 3 Splatfest.
type FestDef struct {
	ID               string    `json:"id"`
	Regions          []string  `json:"regions"`
	GameData         string    `json:"game_data"`
	GameDataRevision string    `json:"game_data_revision"`
	Teams            []string  `json:"teams"`
	Keys             *FestKeys `json:"keys,omitempty"`
	Open             time.Time `json:"open"`
	Start            time.Time `json:"start"`
	Mid              time.Time `json:"mid"`
	End              time.Time `json:"end"`
	Close            time.Time `json:"close"`
}

type festDef = FestDef

func (d *FestDef) valid() error {
	if d.ID == "" || strings.Contains(d.ID, "/") {
		return fmt.Errorf("%w: bad id %q", ErrBadFest, d.ID)
	}
	t := []time.Time{d.Open, d.Start, d.Mid, d.End, d.Close}
	for i := 1; i < len(t); i++ {
		if t[i-1].IsZero() || !t[i].After(t[i-1]) {
			return fmt.Errorf("%w: times must be strictly ordered open < start < mid < end < close", ErrBadFest)
		}
	}
	return nil
}

// ValidateAdmin normalizes and validates a fest submitted through the internal admin API.
func (d *FestDef) ValidateAdmin() error {
	d.ID = strings.TrimSpace(d.ID)
	d.GameData = strings.TrimSpace(d.GameData)
	d.GameDataRevision = strings.TrimSpace(d.GameDataRevision)
	if err := d.valid(); err != nil {
		return err
	}
	if d.GameData == "" {
		return fmt.Errorf("%w: game_data is required", ErrBadFest)
	}
	if d.GameDataRevision == "" {
		return fmt.Errorf("%w: game_data_revision is required", ErrBadFest)
	}
	if len(d.Teams) < 2 || len(d.Teams) > 3 {
		return fmt.Errorf("%w: teams must have 2 or 3 entries", ErrBadFest)
	}
	seenTeam := map[string]bool{}
	teams := make([]string, 0, len(d.Teams))
	for _, raw := range d.Teams {
		t := strings.TrimSpace(raw)
		if t == "" || strings.Contains(t, "/") {
			return fmt.Errorf("%w: invalid team %q", ErrBadFest, raw)
		}
		low := strings.ToLower(t)
		if seenTeam[low] {
			return fmt.Errorf("%w: duplicate team %q", ErrBadFest, t)
		}
		seenTeam[low] = true
		teams = append(teams, t)
	}
	d.Teams = teams

	seenReg := map[string]bool{}
	var regs []string
	for _, raw := range d.Regions {
		r := strings.ToLower(strings.TrimSpace(raw))
		if r == "" {
			continue
		}
		if strings.Contains(r, "/") {
			return fmt.Errorf("%w: invalid region %q", ErrBadFest, raw)
		}
		if !seenReg[r] {
			seenReg[r] = true
			regs = append(regs, r)
		}
	}
	d.Regions = regs
	if d.Keys != nil {
		d.Keys.NoticeKey = strings.TrimSpace(d.Keys.NoticeKey)
		d.Keys.StartKey = strings.TrimSpace(d.Keys.StartKey)
		d.Keys.ResultWinningTeamKey = strings.TrimSpace(d.Keys.ResultWinningTeamKey)
		d.Keys.TeamAlphaKey = strings.TrimSpace(d.Keys.TeamAlphaKey)
		d.Keys.TeamBravoKey = strings.TrimSpace(d.Keys.TeamBravoKey)
		d.Keys.TeamCharlieKey = strings.TrimSpace(d.Keys.TeamCharlieKey)
	}
	return nil
}

func (d *FestDef) state(now time.Time) festState {
	switch {
	case now.Before(d.Open):
		return festScheduled
	case now.Before(d.Start):
		return festAnnounced
	case now.Before(d.End):
		return festLive
	case now.Before(d.Close):
		return festFinal
	}
	return festClosed
}

func (d *FestDef) hasTeam(t string) bool {
	if len(d.Teams) == 0 {
		return t != ""
	}
	for _, x := range d.Teams {
		if x == t {
			return true
		}
	}
	return false
}

func (d *FestDef) inRegion(r string) bool {
	r = strings.ToLower(lastSeg(r))
	if len(d.Regions) == 0 || r == "" {
		return true
	}
	for _, x := range d.Regions {
		if strings.ToLower(x) == r {
			return true
		}
	}
	return false
}

func (d *FestDef) schedule(tenant, target string) *toyohrpb.FestSchedule {
	pub := map[string]*toyohrpb.FestPublishment{}
	regions := d.Regions
	for _, r := range regions {
		pub[r] = &toyohrpb.FestPublishment{StartTime: timestamppb.New(d.Open), EndTime: timestamppb.New(d.Close)}
	}
	return &toyohrpb.FestSchedule{
		Name:                 tenant + "/festSchedules/" + d.ID,
		Fest:                 tenant + "/fests/" + d.ID,
		FestRegions:          regions,
		Target:               target,
		FestGameData:         d.GameData,
		FestGameDataRevision: d.GameDataRevision,
		Timetable: &toyohrpb.FestTimetable{OpenTime: timestamppb.New(d.Open), StartTime: timestamppb.New(d.Start),
			MidTime: timestamppb.New(d.Mid), EndTime: timestamppb.New(d.End), CloseTime: timestamppb.New(d.Close)},
		FestPublishments: pub,
	}
}

type festEntryRec struct {
	Team       string    `json:"team"`
	Region     string    `json:"region"`
	BaasUserID string    `json:"baas_user_id,omitempty"`
	Created    time.Time `json:"created"`
}

// festStore holds the definitions (reloaded on file change or backed by Postgres), entries, and tallies.
type festStore struct {
	mu        sync.Mutex
	path      string
	entries   string
	tallyFile string
	mtime     time.Time
	defs      []FestDef
	ent       map[string]map[string]festEntryRec // fest id -> user id -> entry
	tallies   map[string]*festTallyRec           // fest id -> tally
	loaded    bool
	dbBacked  bool
	store     *blob.Store // optional override for tests; nil uses blob.Default()
}

// Fests is the process-wide store; the HTTP view and admin API read/write it too.
var Fests = &festStore{}

// Reset clears cached state so the store re-reads configuration and storage on next use.
func (s *festStore) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loaded = false
	s.dbBacked = false
	s.mtime = time.Time{}
	s.defs = nil
	s.ent = nil
	s.tallies = nil
}

func (s *festStore) blob() *blob.Store {
	if s.store != nil {
		return s.store
	}
	return blob.Default()
}

func (s *festStore) parseDefs(b []byte, source string) error {
	var f struct {
		Fests []FestDef `json:"fests"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return err
	}
	var valid []FestDef
	for _, d := range f.Fests {
		if err := d.valid(); err != nil {
			log.Printf("[Fest] %s: fest %q skipped: %v", source, d.ID, err)
			continue
		}
		valid = append(valid, d)
	}
	s.defs = valid
	return nil
}

func (s *festStore) init() {
	if s.loaded {
		return
	}
	s.loaded = true
	rot := envOr("NPLN_ROTATION", "rotation.json")
	s.path = envOr("NPLN_FEST_FILE", filepath.Join(filepath.Dir(rot), "fests.json"))
	s.entries = envOr("NPLN_FEST_ENTRIES", filepath.Join(filepath.Dir(s.path), "festentries.json"))
	s.tallyFile = envOr("NPLN_FEST_TALLIES", filepath.Join(filepath.Dir(s.path), "festtallies.json"))
	s.ent = map[string]map[string]festEntryRec{}
	s.tallies = map[string]*festTallyRec{}
	var b []byte
	var tb []byte
	var err error
	var terr error
	if db := s.blob(); db != nil {
		var ok bool
		if b, ok, err = db.Get("festentries", "all"); err == nil && !ok {
			if b, err = os.ReadFile(s.entries); err == nil { // import the old file, kept in place
				_, err = db.Import("festentries", "all", b)
			}
		}
		var tok bool
		if tb, tok, terr = db.Get("festtallies", "all"); terr == nil && !tok {
			if tb, terr = os.ReadFile(s.tallyFile); terr == nil {
				_, terr = db.Import("festtallies", "all", tb)
			}
		}
		if fb, fok, ferr := db.Get("fests", "all"); ferr == nil && fok {
			s.dbBacked = true
			if perr := s.parseDefs(fb, "postgres"); perr != nil {
				log.Printf("[Fest] postgres defs: %s", redact.Err(perr))
			}
		} else if ferr == nil && !fok {
			s.dbBacked = true
			if fb, rerr := os.ReadFile(s.path); rerr == nil {
				if _, ierr := db.Import("fests", "all", fb); ierr != nil {
					log.Printf("[Fest] import %s: %s", s.path, redact.Err(ierr))
				}
				if perr := s.parseDefs(fb, s.path); perr != nil {
					log.Printf("[Fest] %s: %s", s.path, redact.Err(perr))
				}
			}
		}
	} else {
		b, err = os.ReadFile(s.entries)
		tb, terr = os.ReadFile(s.tallyFile)
	}
	if err == nil {
		if err := json.Unmarshal(b, &s.ent); err != nil {
			log.Printf("[Fest] entries: %s", redact.Err(err))
		}
	}
	if terr == nil {
		if err := json.Unmarshal(tb, &s.tallies); err != nil {
			log.Printf("[Fest] tallies: %s", redact.Err(err))
		}
		for _, t := range s.tallies {
			if t != nil {
				t.ensureMaps()
			}
		}
	}
}

// refresh re-reads the definition file when it changed. Caller holds the lock.
func (s *festStore) refresh() {
	s.init()
	if s.dbBacked {
		return
	}
	st, err := os.Stat(s.path)
	if err != nil {
		if s.defs != nil {
			log.Printf("[Fest] %s gone: no Splatfest defined", s.path)
		}
		s.defs, s.mtime = nil, time.Time{}
		return
	}
	if st.ModTime().Equal(s.mtime) {
		return
	}
	s.mtime = st.ModTime()
	s.defs = nil
	b, err := os.ReadFile(s.path)
	if err == nil {
		err = s.parseDefs(b, s.path)
	}
	if err != nil {
		log.Printf("[Fest] %s: %s", s.path, redact.Err(err))
		return
	}
	log.Printf("[Fest] %s: %d fest(s) defined", s.path, len(s.defs))
}

func (s *festStore) saveDefsLocked() error {
	payload := struct {
		Fests []FestDef `json:"fests"`
	}{Fests: s.defs}
	if payload.Fests == nil {
		payload.Fests = []FestDef{}
	}
	b, err := json.MarshalIndent(payload, "", " ")
	if err != nil {
		return err
	}
	if db := s.blob(); db != nil {
		return db.Put("fests", "all", b)
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".fests-*.tmp")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(b)
	cerr := tmp.Close()
	if werr != nil {
		os.Remove(tmp.Name())
		return werr
	}
	if cerr != nil {
		os.Remove(tmp.Name())
		return cerr
	}
	if err := os.Rename(tmp.Name(), s.path); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if st, err := os.Stat(s.path); err == nil {
		s.mtime = st.ModTime()
	}
	return nil
}

func (s *festStore) viewFor(d FestDef, now time.Time) FestView {
	v := FestView{
		ID:               d.ID,
		State:            d.state(now),
		Regions:          d.Regions,
		GameData:         d.GameData,
		GameDataRevision: d.GameDataRevision,
		Teams:            d.Teams,
		Entries:          map[string]int{},
		Times:            map[string]time.Time{"open": d.Open, "start": d.Start, "mid": d.Mid, "end": d.End, "close": d.Close},
		HasKeys:          d.Keys != nil && (d.Keys.NoticeKey != "" || d.Keys.StartKey != "" || d.Keys.ResultWinningTeamKey != ""),
	}
	if v.State != festClosed && v.State != festScheduled && !d.readyAt(now) {
		v.State = festUnavailable
	}
	for _, e := range s.ent[d.ID] {
		v.Entries[e.Team]++
	}
	if t := s.tallies[d.ID]; t != nil {
		v.Matches = int64(len(t.SeenMatches))
		if len(t.TeamMatches) > 0 {
			v.TeamMatches = make(map[string]int64, len(t.TeamMatches))
			for k, n := range t.TeamMatches {
				v.TeamMatches[k] = n
			}
		}
		if len(t.TeamWins) > 0 {
			v.TeamWins = make(map[string]int64, len(t.TeamWins))
			for k, n := range t.TeamWins {
				v.TeamWins[k] = n
			}
		}
	}
	v.Leader = s.computeLeaderLocked(d)
	return v
}

// A schedule tells the game to fetch the encrypted pack immediately. Old
// definitions can lack keys. Keep them available to operators for repair.
func (d FestDef) readyAt(now time.Time) bool {
	k := d.Keys
	if k == nil || strings.TrimSpace(k.NoticeKey) == "" {
		return false
	}
	if now.Before(d.Start) {
		return true
	}
	if strings.TrimSpace(k.StartKey) == "" || strings.TrimSpace(k.TeamAlphaKey) == "" ||
		strings.TrimSpace(k.TeamBravoKey) == "" || (len(d.Teams) != 2 && strings.TrimSpace(k.TeamCharlieKey) == "") {
		return false
	}
	return now.Before(d.End) || strings.TrimSpace(k.ResultWinningTeamKey) != ""
}

// Schedule publishers omit keys. Resolve only the exact pack under the
// store lock so a concurrent edit cannot change the revision under us.
func (s *festStore) prepareLocked(d *FestDef) error {
	if d.Keys != nil {
		keys := *d.Keys
		d.Keys = &keys
	}
	if err := d.ValidateAdmin(); err != nil {
		return err
	}
	if d.Keys == nil {
		for _, old := range s.defs {
			if old.ID == d.ID && old.GameData == d.GameData && old.GameDataRevision == d.GameDataRevision {
				d.Keys = old.Keys
				break
			}
		}
	}
	if !d.readyAt(d.End) {
		return fmt.Errorf("%w: configure notice, start, team and result keys for this BCAT pack revision before publishing", ErrBadFest)
	}
	return nil
}

// ValidatePublication applies the same checks as Upsert without saving or
// returning key material to the scheduling client.
func (s *festStore) ValidatePublication(d FestDef) (FestDef, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh()
	err := s.prepareLocked(&d)
	d.Keys = nil
	return d, err
}

// Upsert validates, stores, and persists a Splatfest definition by ID.
func (s *festStore) Upsert(d FestDef) (FestView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh()
	if err := s.prepareLocked(&d); err != nil {
		return FestView{}, err
	}

	prev := append([]FestDef(nil), s.defs...)
	replaced := false
	for i := range s.defs {
		if s.defs[i].ID == d.ID {
			s.defs[i] = d
			replaced = true
			break
		}
	}
	if !replaced {
		s.defs = append(s.defs, d)
	}
	if err := s.saveDefsLocked(); err != nil {
		s.defs = prev
		return FestView{}, err
	}
	log.Printf("[Fest] upserted fest %s (teams=%v)", d.ID, d.Teams)
	return s.viewFor(d, time.Now().UTC()), nil
}

// Delete removes a Splatfest definition by ID and reports whether one existed.
func (s *festStore) Delete(id string) (bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh()

	idx := -1
	for i := range s.defs {
		if s.defs[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false, nil
	}
	prev := append([]FestDef(nil), s.defs...)
	s.defs = append(s.defs[:idx], s.defs[idx+1:]...)
	if err := s.saveDefsLocked(); err != nil {
		s.defs = prev
		return false, err
	}
	log.Printf("[Fest] deleted fest %s", id)
	return true, nil
}

// active is the fest to announce at now for a region: the earliest-ending one that is open and
// not closed.
func (s *festStore) active(now time.Time, region string) *FestDef {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh()
	var best *FestDef
	for i := range s.defs {
		d := &s.defs[i]
		if st := d.state(now); st == festScheduled || st == festClosed || !d.inRegion(region) || !d.readyAt(now) {
			continue
		}
		if best == nil || d.End.Before(best.End) {
			candidate := *d
			best = &candidate
		}
	}
	return best
}

func (s *festStore) byID(id string) *FestDef {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh()
	for i := range s.defs {
		if s.defs[i].ID == id {
			d := s.defs[i]
			return &d
		}
	}
	return nil
}

func (s *festStore) entry(fest, uid string) (festEntryRec, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.init()
	e, ok := s.ent[fest][uid]
	return e, ok
}

// enter stores the player's team for a fest; a second call returns the first choice.
func (s *festStore) enter(fest, uid, team, region string) (festEntryRec, error) {
	return s.enterWithBaas(fest, uid, "", team, region)
}

func (s *festStore) enterWithBaas(fest, uid, baas, team, region string) (festEntryRec, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.init()
	if e, ok := s.ent[fest][uid]; ok {
		if e.BaasUserID == "" && baas != "" {
			e.BaasUserID = baas
			s.ent[fest][uid] = e
			_ = s.saveLocked()
		}
		return e, nil
	}
	e := festEntryRec{Team: team, Region: region, BaasUserID: baas, Created: time.Now().UTC()}
	if s.ent[fest] == nil {
		s.ent[fest] = map[string]festEntryRec{}
	}
	s.ent[fest][uid] = e
	err := s.saveLocked()
	if err != nil {
		delete(s.ent[fest], uid) // not durable: do not claim it
		return festEntryRec{}, err
	}
	return e, nil
}

// saveLocked writes every entry to Postgres or the entries file. Caller holds s.mu.
func (s *festStore) saveLocked() error {
	b, _ := json.MarshalIndent(s.ent, "", " ")
	var tmp *os.File
	var err error
	if db := s.blob(); db != nil {
		err = db.Put("festentries", "all", b)
	} else {
		tmp, err = os.CreateTemp(filepath.Dir(s.entries), ".festentries-*.tmp")
	}
	if tmp != nil && err == nil {
		_, err = tmp.Write(b)
		if cerr := tmp.Close(); err == nil {
			err = cerr
		}
		if err == nil {
			err = os.Rename(tmp.Name(), s.entries)
		} else {
			os.Remove(tmp.Name())
		}
	}
	return err
}

func entryMsg(tenant, fest, uid string, e festEntryRec) *toyohrpb.FestEntry {
	return &toyohrpb.FestEntry{Name: tenant + "/fests/" + fest + "/entries/" + uid, FestTeam: e.Team, FestRegion: e.Region}
}

// festOfEntryName pulls {f} out of "tenants/{t}/fests/{f}/entries/{e}".
func festOfEntryName(name string) string {
	p := strings.Split(name, "/")
	for i := 0; i+1 < len(p); i++ {
		if p[i] == "fests" {
			return p[i+1]
		}
	}
	return ""
}

// festOfResultName pulls {f} out of "tenants/{t}/festResults/{f}" (client parser shape)
// or "tenants/{t}/fests/{f}/result".
func festOfResultName(name string) string {
	p := strings.Split(name, "/")
	for i := 0; i+1 < len(p); i++ {
		if p[i] == "festResults" || p[i] == "fests" {
			return p[i+1]
		}
	}
	return ""
}

// ---- JSON view for the site ----

type FestView struct {
	ID               string               `json:"id"`
	State            festState            `json:"state"`
	Regions          []string             `json:"regions"`
	GameData         string               `json:"game_data"`
	GameDataRevision string               `json:"game_data_revision"`
	Teams            []string             `json:"teams"`
	Times            map[string]time.Time `json:"times"`
	Entries          map[string]int       `json:"entries_per_team"`
	Matches          int64                `json:"matches"`
	TeamMatches      map[string]int64     `json:"team_matches,omitempty"`
	TeamWins         map[string]int64     `json:"team_wins,omitempty"`
	Leader           string               `json:"leader,omitempty"`
	HasKeys          bool                 `json:"has_keys,omitempty"`
}

// View lists every defined fest with its state at now and the number of entries per team.
func (s *festStore) View(now time.Time) []FestView {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh()
	out := []FestView{}
	for _, d := range s.defs {
		out = append(out, s.viewFor(d, now))
	}
	return out
}
