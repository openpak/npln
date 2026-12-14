package npln

// events — operator-managed Splatoon 3 Big Run, Eggstra Work (CoopTeamContest),
// and Challenge (LeagueSchedule) definitions backed by Postgres npln.blobs
// (kind "events", key "all") or events.json next to NPLN_ROTATION.

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/openpak/npln/internal/blob"
	"github.com/openpak/npln/redact"
)

// ErrBadEvent marks invalid operator-supplied Splatoon 3 Big Run, Eggstra Work, or Challenge definitions.
var ErrBadEvent = errors.New("invalid splatoon 3 event definition")

const (
	EventKindBigRun      = "big_run"
	EventKindEggstraWork = "eggstra_work"
	EventKindChallenge   = "challenge"
)

var validBigRunStages = map[int32]bool{100: true, 102: true, 103: true, 104: true, 105: true, 106: true, 107: true}
var validCoopStages = map[int32]bool{1: true, 2: true, 4: true, 6: true, 7: true, 8: true, 9: true}
var validCoopBosses = map[string]bool{
	"SakelienGiant": true,
	"SakeRope":      true,
	"SakeJaw":       true,
	"Triple":        true,
	"Random":        true,
}
var validRewardTypes = map[string]bool{"Head": true, "Clothes": true, "Shoes": true}

// BigRunDef defines one Splatoon 3 Big Run schedule.
type BigRunDef struct {
	ID           string    `json:"id"`
	Title        string    `json:"title,omitempty"`
	Stage        int32     `json:"stage"`
	Boss         string    `json:"boss,omitempty"`
	MainWeapons  []int64   `json:"main_weapons,omitempty"`
	KumaWeapon   int32     `json:"kuma_weapon,omitempty"`
	KumaWeapons  []int64   `json:"kuma_weapons,omitempty"`
	RewardType   string    `json:"reward_type,omitempty"`
	RewardGearID int32     `json:"reward_gear_id,omitempty"`
	Rewards      []int64   `json:"rewards,omitempty"`
	GoldBorder   int64     `json:"gold_border,omitempty"`
	SilverBorder int64     `json:"silver_border,omitempty"`
	BronzeBorder int64     `json:"bronze_border,omitempty"`
	IsSpecial    bool      `json:"is_special,omitempty"`
	Start        time.Time `json:"start"`
	End          time.Time `json:"end"`
}

// EggstraWorkDef defines one Splatoon 3 Eggstra Work (TeamContest) schedule.
type EggstraWorkDef struct {
	ID          string    `json:"id"`
	Title       string    `json:"title,omitempty"`
	Stage       int32     `json:"stage"`
	Boss        string    `json:"boss,omitempty"`
	MainWeapons []int64   `json:"main_weapons,omitempty"`
	KumaWeapon  int32     `json:"kuma_weapon,omitempty"`
	KumaWeapons []int64   `json:"kuma_weapons,omitempty"`
	Rewards     []int64   `json:"rewards,omitempty"`
	SpecialAry  []int64   `json:"special_ary"`
	RandomAry   []int64   `json:"random_ary"`
	WaveAry     []int64   `json:"wave_ary"`
	Start       time.Time `json:"start"`
	End         time.Time `json:"end"`
}

// ChallengeSlot defines one 2-hour play window inside a Challenge event.
type ChallengeSlot struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

// ChallengeDef defines one Splatoon 3 Challenge (LeagueSchedule) event.
type ChallengeDef struct {
	ID          string          `json:"id"`
	Title       string          `json:"title,omitempty"`
	EventTypeID string          `json:"event_type_id"`
	Rule        int32           `json:"rule"`
	Stages      []int32         `json:"stages"`
	URL         string          `json:"url,omitempty"`
	URLForQR    string          `json:"url_for_qr,omitempty"`
	Start       time.Time       `json:"start"`
	End         time.Time       `json:"end"`
	Slots       []ChallengeSlot `json:"slots"`
}

// EventEnvelope is the payload accepted by validate/upsert endpoints.
type EventEnvelope struct {
	Kind        string          `json:"kind"`
	BigRun      *BigRunDef      `json:"big_run,omitempty"`
	EggstraWork *EggstraWorkDef `json:"eggstra_work,omitempty"`
	Challenge   *ChallengeDef   `json:"challenge,omitempty"`
}

type eventFileData struct {
	BigRuns      []BigRunDef      `json:"big_runs"`
	EggstraWorks []EggstraWorkDef `json:"eggstra_works"`
	Challenges   []ChallengeDef   `json:"challenges"`
}

// Validate checks BigRunDef against binary-verified Splatoon 3 client constraints.
func (d *BigRunDef) Validate() error {
	if d == nil {
		return fmt.Errorf("%w: big_run payload is required", ErrBadEvent)
	}
	d.ID = strings.TrimSpace(d.ID)
	d.Title = strings.TrimSpace(d.Title)
	d.Boss = strings.TrimSpace(d.Boss)
	d.RewardType = strings.TrimSpace(d.RewardType)
	if d.ID == "" || strings.Contains(d.ID, "/") {
		return fmt.Errorf("%w: bad big_run id %q", ErrBadEvent, d.ID)
	}
	if !validBigRunStages[d.Stage] {
		return fmt.Errorf("%w: big_run stage %d must be one of 100, 102..107", ErrBadEvent, d.Stage)
	}
	if d.Boss == "" {
		d.Boss = "SakelienGiant"
	}
	if !validCoopBosses[d.Boss] {
		return fmt.Errorf("%w: unknown coop boss %q", ErrBadEvent, d.Boss)
	}
	if len(d.MainWeapons) == 0 {
		d.MainWeapons = []int64{-1, -1, -1, -1}
	}
	if len(d.MainWeapons) != 4 {
		return fmt.Errorf("%w: big_run main_weapons must have 4 entries", ErrBadEvent)
	}
	if d.KumaWeapon == 0 {
		d.KumaWeapon = -1
	}
	if d.KumaWeapon < -1 {
		return fmt.Errorf("%w: invalid kuma_weapon %d", ErrBadEvent, d.KumaWeapon)
	}
	if d.RewardType == "" {
		d.RewardType = "Head"
	}
	if !validRewardTypes[d.RewardType] {
		return fmt.Errorf("%w: reward_type %q must be Head, Clothes, or Shoes", ErrBadEvent, d.RewardType)
	}
	if d.RewardGearID == 0 {
		d.RewardGearID = 21010
	}
	if d.RewardGearID < 21000 || d.RewardGearID > 21999 {
		return fmt.Errorf("%w: reward_gear_id %d must be in 21000..21999", ErrBadEvent, d.RewardGearID)
	}
	if len(d.Rewards) > 4 {
		return fmt.Errorf("%w: big_run rewards accepts at most 4 items", ErrBadEvent)
	}
	if d.GoldBorder == 0 && d.SilverBorder == 0 && d.BronzeBorder == 0 {
		d.GoldBorder, d.SilverBorder, d.BronzeBorder = 135, 110, 85
	}
	if d.BronzeBorder < 1 || d.SilverBorder < d.BronzeBorder || d.GoldBorder < d.SilverBorder {
		return fmt.Errorf("%w: big_run reward borders must satisfy gold >= silver >= bronze >= 1", ErrBadEvent)
	}
	if d.Start.IsZero() || d.End.IsZero() || !d.End.After(d.Start) {
		return fmt.Errorf("%w: big_run requires start < end", ErrBadEvent)
	}
	d.Start = d.Start.UTC()
	d.End = d.End.UTC()
	return nil
}

// Phase reports scheduled|live|results|closed for Big Run (results stay visible 2 hours).
func (d BigRunDef) Phase(now time.Time) string {
	switch {
	case now.Before(d.Start):
		return "scheduled"
	case now.Before(d.End):
		return "live"
	case now.Before(d.End.Add(2 * time.Hour)):
		return "results"
	default:
		return "closed"
	}
}

// ShiftID returns the Nintendo-style YYYYMMDDhhmmss shift identifier.
func (d BigRunDef) ShiftID() string { return d.Start.UTC().Format("20060102150405") }

// Validate checks EggstraWorkDef against binary-verified Splatoon 3 client constraints.
func (d *EggstraWorkDef) Validate() error {
	if d == nil {
		return fmt.Errorf("%w: eggstra_work payload is required", ErrBadEvent)
	}
	d.ID = strings.TrimSpace(d.ID)
	d.Title = strings.TrimSpace(d.Title)
	d.Boss = strings.TrimSpace(d.Boss)
	if d.ID == "" || strings.Contains(d.ID, "/") {
		return fmt.Errorf("%w: bad eggstra_work id %q", ErrBadEvent, d.ID)
	}
	if !validCoopStages[d.Stage] {
		return fmt.Errorf("%w: eggstra_work stage %d must be one of 1, 2, 4, 6, 7, 8, 9", ErrBadEvent, d.Stage)
	}
	if d.Boss == "" {
		d.Boss = "SakelienGiant"
	}
	if !validCoopBosses[d.Boss] {
		return fmt.Errorf("%w: unknown coop boss %q", ErrBadEvent, d.Boss)
	}
	if len(d.MainWeapons) == 0 {
		d.MainWeapons = []int64{-1, -1, -1, -1}
	}
	if len(d.MainWeapons) != 4 {
		return fmt.Errorf("%w: eggstra_work main_weapons must have 4 entries", ErrBadEvent)
	}
	if d.KumaWeapon == 0 {
		d.KumaWeapon = -1
	}
	if d.KumaWeapon < -1 {
		return fmt.Errorf("%w: invalid kuma_weapon %d", ErrBadEvent, d.KumaWeapon)
	}
	if len(d.Rewards) > 4 {
		return fmt.Errorf("%w: eggstra_work rewards accepts at most 4 items", ErrBadEvent)
	}
	if len(d.SpecialAry) != 4 {
		return fmt.Errorf("%w: contest special_ary must have 4 entries", ErrBadEvent)
	}
	if len(d.RandomAry) != 4 {
		return fmt.Errorf("%w: contest random_ary must have 4 entries", ErrBadEvent)
	}
	if len(d.WaveAry) != 5 {
		return fmt.Errorf("%w: contest wave_ary must have 5 entries", ErrBadEvent)
	}
	for i, w := range d.WaveAry {
		if w < -1 || w > 18 {
			return fmt.Errorf("%w: contest wave_ary[%d]=%d must be in -1..18", ErrBadEvent, i, w)
		}
	}
	if d.Start.IsZero() || d.End.IsZero() || !d.End.After(d.Start) {
		return fmt.Errorf("%w: eggstra_work requires start < end", ErrBadEvent)
	}
	d.Start = d.Start.UTC()
	d.End = d.End.UTC()
	return nil
}

// Phase reports scheduled|live|results|closed for Eggstra Work (results stay visible 31 days).
func (d EggstraWorkDef) Phase(now time.Time) string {
	switch {
	case now.Before(d.Start):
		return "scheduled"
	case now.Before(d.End):
		return "live"
	case now.Before(d.End.Add(31 * 24 * time.Hour)):
		return "results"
	default:
		return "closed"
	}
}

// ShiftID returns the Nintendo-style YYYYMMDDhhmmss shift identifier.
func (d EggstraWorkDef) ShiftID() string { return d.Start.UTC().Format("20060102150405") }

// Validate checks ChallengeDef against binary-verified Splatoon 3 client constraints.
func (d *ChallengeDef) Validate() error {
	if d == nil {
		return fmt.Errorf("%w: challenge payload is required", ErrBadEvent)
	}
	d.ID = strings.TrimSpace(d.ID)
	d.Title = strings.TrimSpace(d.Title)
	d.EventTypeID = strings.TrimSpace(d.EventTypeID)
	d.URL = strings.TrimSpace(d.URL)
	d.URLForQR = strings.TrimSpace(d.URLForQR)
	if d.ID == "" || strings.Contains(d.ID, "/") {
		return fmt.Errorf("%w: bad challenge id %q", ErrBadEvent, d.ID)
	}
	if d.EventTypeID == "" || len(d.EventTypeID) > 64 {
		return fmt.Errorf("%w: event_type_id must be 1..64 bytes", ErrBadEvent)
	}
	if d.Rule < 0 || d.Rule > 5 {
		return fmt.Errorf("%w: challenge rule %d must be in 0..5", ErrBadEvent, d.Rule)
	}
	if len(d.Stages) != 2 || d.Stages[0] == d.Stages[1] ||
		d.Stages[0] < 1 || d.Stages[0] > 26 || d.Stages[1] < 1 || d.Stages[1] > 26 {
		return fmt.Errorf("%w: challenge stages must be 2 distinct stage ids in 1..26", ErrBadEvent)
	}
	if len(d.URL) > 256 || len(d.URLForQR) > 256 {
		return fmt.Errorf("%w: url and url_for_qr must be <= 256 bytes", ErrBadEvent)
	}
	if d.Start.IsZero() || d.End.IsZero() || !d.End.After(d.Start) {
		return fmt.Errorf("%w: challenge requires start < end", ErrBadEvent)
	}
	d.Start = d.Start.UTC()
	d.End = d.End.UTC()
	if len(d.Slots) < 1 || len(d.Slots) > 6 {
		return fmt.Errorf("%w: challenge requires 1..6 slots", ErrBadEvent)
	}
	slots := make([]ChallengeSlot, len(d.Slots))
	for i, s := range d.Slots {
		if s.Start.IsZero() || s.End.IsZero() || !s.End.After(s.Start) {
			return fmt.Errorf("%w: slot %d requires start < end", ErrBadEvent, i)
		}
		su, eu := s.Start.UTC(), s.End.UTC()
		if su.Before(d.Start) || eu.After(d.End) {
			return fmt.Errorf("%w: slot %d must lie inside [start, end]", ErrBadEvent, i)
		}
		slots[i] = ChallengeSlot{Start: su, End: eu}
	}
	sort.Slice(slots, func(i, j int) bool { return slots[i].Start.Before(slots[j].Start) })
	for i := 1; i < len(slots); i++ {
		if slots[i].Start.Before(slots[i-1].End) {
			return fmt.Errorf("%w: challenge slots %d and %d overlap", ErrBadEvent, i-1, i)
		}
	}
	d.Slots = slots
	return nil
}

// Phase reports scheduled|live|closed for Challenge events.
func (d ChallengeDef) Phase(now time.Time) string {
	switch {
	case now.Before(d.Start):
		return "scheduled"
	case now.Before(d.End):
		return "live"
	default:
		return "closed"
	}
}

// Validate normalizes and validates an EventEnvelope.
func (e *EventEnvelope) Validate() error {
	if e == nil {
		return fmt.Errorf("%w: payload is required", ErrBadEvent)
	}
	e.Kind = strings.ToLower(strings.TrimSpace(e.Kind))
	switch e.Kind {
	case EventKindBigRun:
		return e.BigRun.Validate()
	case EventKindEggstraWork:
		return e.EggstraWork.Validate()
	case EventKindChallenge:
		return e.Challenge.Validate()
	default:
		return fmt.Errorf("%w: unknown event kind %q", ErrBadEvent, e.Kind)
	}
}

type eventStore struct {
	mu        sync.Mutex
	path      string
	tallyFile string
	mtime     time.Time
	data      eventFileData
	tallies   map[string]*eventTallyRec
	loaded    bool
	dbBacked  bool
	store     *blob.Store
}

// Events is the process-wide store for Splatoon 3 Big Runs, Eggstra Work, and Challenges.
var Events = &eventStore{}

// Reset clears cached state so the store re-reads configuration and storage on next use.
func (s *eventStore) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loaded = false
	s.dbBacked = false
	s.mtime = time.Time{}
	s.data = eventFileData{}
	s.tallies = nil
}

func (s *eventStore) blob() *blob.Store {
	if s.store != nil {
		return s.store
	}
	return blob.Default()
}

func (s *eventStore) parseDefs(b []byte, source string) error {
	var raw eventFileData
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	out := eventFileData{}
	for _, d := range raw.BigRuns {
		if err := d.Validate(); err != nil {
			log.Printf("[Events] %s: big_run %q skipped: %v", source, d.ID, err)
			continue
		}
		out.BigRuns = append(out.BigRuns, d)
	}
	for _, d := range raw.EggstraWorks {
		if err := d.Validate(); err != nil {
			log.Printf("[Events] %s: eggstra_work %q skipped: %v", source, d.ID, err)
			continue
		}
		out.EggstraWorks = append(out.EggstraWorks, d)
	}
	for _, d := range raw.Challenges {
		if err := d.Validate(); err != nil {
			log.Printf("[Events] %s: challenge %q skipped: %v", source, d.ID, err)
			continue
		}
		out.Challenges = append(out.Challenges, d)
	}
	s.data = out
	return nil
}

func (s *eventStore) init() {
	if s.loaded {
		return
	}
	s.loaded = true
	rot := envOr("NPLN_ROTATION", "rotation.json")
	s.path = envOr("NPLN_EVENTS_FILE", filepath.Join(filepath.Dir(rot), "events.json"))
	s.tallyFile = envOr("NPLN_EVENT_TALLIES", filepath.Join(filepath.Dir(s.path), "eventtallies.json"))
	s.tallies = map[string]*eventTallyRec{}

	var tb []byte
	var terr error
	if db := s.blob(); db != nil {
		s.dbBacked = true
		var tok bool
		if tb, tok, terr = db.Get("eventtallies", "all"); terr == nil && !tok {
			if tb, terr = os.ReadFile(s.tallyFile); terr == nil {
				_, terr = db.Import("eventtallies", "all", tb)
			}
		}
		if fb, fok, ferr := db.Get("events", "all"); ferr == nil && fok {
			if perr := s.parseDefs(fb, "postgres"); perr != nil {
				log.Printf("[Events] postgres defs: %s", redact.Err(perr))
			}
		} else if ferr == nil && !fok {
			if fb, rerr := os.ReadFile(s.path); rerr == nil {
				if _, ierr := db.Import("events", "all", fb); ierr != nil {
					log.Printf("[Events] import %s: %s", s.path, redact.Err(ierr))
				}
				if perr := s.parseDefs(fb, s.path); perr != nil {
					log.Printf("[Events] %s: %s", s.path, redact.Err(perr))
				}
			}
		}
	} else {
		tb, terr = os.ReadFile(s.tallyFile)
		if fb, ferr := os.ReadFile(s.path); ferr == nil {
			if st, serr := os.Stat(s.path); serr == nil {
				s.mtime = st.ModTime()
			}
			_ = s.parseDefs(fb, s.path)
		}
	}
	if terr == nil {
		if err := json.Unmarshal(tb, &s.tallies); err != nil {
			log.Printf("[Events] tallies: %s", redact.Err(err))
		}
		for _, t := range s.tallies {
			if t != nil {
				t.ensureMaps()
			}
		}
	}
}

func (s *eventStore) refresh() {
	s.init()
	if s.dbBacked {
		return
	}
	st, err := os.Stat(s.path)
	if err != nil {
		s.data, s.mtime = eventFileData{}, time.Time{}
		return
	}
	if st.ModTime().Equal(s.mtime) {
		return
	}
	s.mtime = st.ModTime()
	s.data = eventFileData{}
	if b, rerr := os.ReadFile(s.path); rerr == nil {
		_ = s.parseDefs(b, s.path)
	}
}

func (s *eventStore) saveDefsLocked() error {
	payload := s.data
	if payload.BigRuns == nil {
		payload.BigRuns = []BigRunDef{}
	}
	if payload.EggstraWorks == nil {
		payload.EggstraWorks = []EggstraWorkDef{}
	}
	if payload.Challenges == nil {
		payload.Challenges = []ChallengeDef{}
	}
	b, err := json.MarshalIndent(payload, "", " ")
	if err != nil {
		return err
	}
	if db := s.blob(); db != nil {
		return db.Put("events", "all", b)
	}
	return writeAtomicFile(s.path, b, ".events-*.tmp", &s.mtime)
}

func writeAtomicFile(target string, data []byte, pattern string, mtime *time.Time) error {
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return err
	}
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr != nil {
		os.Remove(tmp.Name())
		return werr
	}
	if cerr != nil {
		os.Remove(tmp.Name())
		return cerr
	}
	if err := os.Rename(tmp.Name(), target); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if mtime != nil {
		if st, err := os.Stat(target); err == nil {
			*mtime = st.ModTime()
		}
	}
	return nil
}

func windowsOverlap(aStart, aEnd, bStart, bEnd time.Time) bool {
	return aStart.Before(bEnd) && bStart.Before(aEnd)
}

// ValidateEnvelope validates payload shape and checks non-overlap against stored events of the same kind.
func (s *eventStore) ValidateEnvelope(env EventEnvelope) error {
	if err := env.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh()
	return s.checkOverlapLocked(env)
}

func (s *eventStore) checkOverlapLocked(env EventEnvelope) error {
	switch env.Kind {
	case EventKindBigRun:
		for _, other := range s.data.BigRuns {
			if other.ID != env.BigRun.ID && windowsOverlap(other.Start, other.End, env.BigRun.Start, env.BigRun.End) {
				return fmt.Errorf("%w: big_run overlaps existing %q", ErrBadEvent, other.ID)
			}
		}
	case EventKindEggstraWork:
		for _, other := range s.data.EggstraWorks {
			if other.ID != env.EggstraWork.ID && windowsOverlap(other.Start, other.End, env.EggstraWork.Start, env.EggstraWork.End) {
				return fmt.Errorf("%w: eggstra_work overlaps existing %q", ErrBadEvent, other.ID)
			}
		}
	case EventKindChallenge:
		for _, other := range s.data.Challenges {
			if other.ID != env.Challenge.ID && windowsOverlap(other.Start, other.End, env.Challenge.Start, env.Challenge.End) {
				return fmt.Errorf("%w: challenge overlaps existing %q", ErrBadEvent, other.ID)
			}
		}
	}
	return nil
}

// Upsert validates and persists a Big Run, Eggstra Work, or Challenge definition.
func (s *eventStore) Upsert(env EventEnvelope) (any, error) {
	if err := env.Validate(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh()
	if err := s.checkOverlapLocked(env); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	prev := eventFileData{
		BigRuns:      append([]BigRunDef(nil), s.data.BigRuns...),
		EggstraWorks: append([]EggstraWorkDef(nil), s.data.EggstraWorks...),
		Challenges:   append([]ChallengeDef(nil), s.data.Challenges...),
	}
	switch env.Kind {
	case EventKindBigRun:
		d := *env.BigRun
		replaced := false
		for i := range s.data.BigRuns {
			if s.data.BigRuns[i].ID == d.ID {
				s.data.BigRuns[i] = d
				replaced = true
				break
			}
		}
		if !replaced {
			s.data.BigRuns = append(s.data.BigRuns, d)
		}
		sort.Slice(s.data.BigRuns, func(i, j int) bool { return s.data.BigRuns[i].Start.Before(s.data.BigRuns[j].Start) })
		if err := s.saveDefsLocked(); err != nil {
			s.data = prev
			return nil, err
		}
		return s.bigRunView(d, now), nil
	case EventKindEggstraWork:
		d := *env.EggstraWork
		replaced := false
		for i := range s.data.EggstraWorks {
			if s.data.EggstraWorks[i].ID == d.ID {
				s.data.EggstraWorks[i] = d
				replaced = true
				break
			}
		}
		if !replaced {
			s.data.EggstraWorks = append(s.data.EggstraWorks, d)
		}
		sort.Slice(s.data.EggstraWorks, func(i, j int) bool { return s.data.EggstraWorks[i].Start.Before(s.data.EggstraWorks[j].Start) })
		if err := s.saveDefsLocked(); err != nil {
			s.data = prev
			return nil, err
		}
		return s.eggstraWorkView(d, now), nil
	case EventKindChallenge:
		d := *env.Challenge
		replaced := false
		for i := range s.data.Challenges {
			if s.data.Challenges[i].ID == d.ID {
				s.data.Challenges[i] = d
				replaced = true
				break
			}
		}
		if !replaced {
			s.data.Challenges = append(s.data.Challenges, d)
		}
		sort.Slice(s.data.Challenges, func(i, j int) bool { return s.data.Challenges[i].Start.Before(s.data.Challenges[j].Start) })
		if err := s.saveDefsLocked(); err != nil {
			s.data = prev
			return nil, err
		}
		return s.challengeView(d, now), nil
	}
	return nil, fmt.Errorf("%w: unsupported kind %q", ErrBadEvent, env.Kind)
}

// Delete removes an event definition by kind and id.
func (s *eventStore) Delete(kind, id string) (bool, error) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	id = strings.TrimSpace(id)
	if id == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh()
	prev := eventFileData{
		BigRuns:      append([]BigRunDef(nil), s.data.BigRuns...),
		EggstraWorks: append([]EggstraWorkDef(nil), s.data.EggstraWorks...),
		Challenges:   append([]ChallengeDef(nil), s.data.Challenges...),
	}
	removed := false
	switch kind {
	case EventKindBigRun:
		for i := range s.data.BigRuns {
			if s.data.BigRuns[i].ID == id {
				s.data.BigRuns = append(s.data.BigRuns[:i], s.data.BigRuns[i+1:]...)
				removed = true
				break
			}
		}
	case EventKindEggstraWork:
		for i := range s.data.EggstraWorks {
			if s.data.EggstraWorks[i].ID == id {
				s.data.EggstraWorks = append(s.data.EggstraWorks[:i], s.data.EggstraWorks[i+1:]...)
				removed = true
				break
			}
		}
	case EventKindChallenge:
		for i := range s.data.Challenges {
			if s.data.Challenges[i].ID == id {
				s.data.Challenges = append(s.data.Challenges[:i], s.data.Challenges[i+1:]...)
				removed = true
				break
			}
		}
	default:
		return false, fmt.Errorf("%w: unknown event kind %q", ErrBadEvent, kind)
	}
	if !removed {
		return false, nil
	}
	if err := s.saveDefsLocked(); err != nil {
		s.data = prev
		return false, err
	}
	return true, nil
}

// ActiveBigRuns returns Big Runs visible inside [from, to] (or still in their 2h results window).
func (s *eventStore) ActiveBigRuns(from, to time.Time) []BigRunDef {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh()
	var out []BigRunDef
	for _, d := range s.data.BigRuns {
		if d.Start.Before(to) && d.End.Add(2*time.Hour).After(from) {
			out = append(out, d)
		}
	}
	return out
}

// ActiveEggstraWorks returns up to 5 Eggstra Work events visible from `from` (upcoming/live/31d results).
func (s *eventStore) ActiveEggstraWorks(from, to time.Time) []EggstraWorkDef {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh()
	var out []EggstraWorkDef
	for _, d := range s.data.EggstraWorks {
		if d.Start.Before(to) && d.End.Add(31*24*time.Hour).After(from) {
			out = append(out, d)
			if len(out) == 5 {
				break
			}
		}
	}
	return out
}

// ActiveChallenges returns at most 2 Challenges (and at most 1 currently covering `from`).
func (s *eventStore) ActiveChallenges(from time.Time) []ChallengeDef {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh()
	var out []ChallengeDef
	hasCurrent := false
	for _, d := range s.data.Challenges {
		if !d.End.After(from) {
			continue
		}
		isCurrent := !from.Before(d.Start) && from.Before(d.End)
		if isCurrent {
			if hasCurrent {
				continue
			}
			hasCurrent = true
		}
		out = append(out, d)
		if len(out) == 2 {
			break
		}
	}
	return out
}

// BigRunView is the JSON API view of a Big Run event.
type BigRunView struct {
	BigRunDef
	Phase        string `json:"phase"`
	ShiftID      string `json:"shift_id"`
	Shifts       int64  `json:"shifts"`
	Participants int    `json:"participants"`
	TopScore     int64  `json:"top_score,omitempty"`
}

// EggstraWorkView is the JSON API view of an Eggstra Work event.
type EggstraWorkView struct {
	EggstraWorkDef
	Phase        string `json:"phase"`
	ShiftID      string `json:"shift_id"`
	Shifts       int64  `json:"shifts"`
	Participants int    `json:"participants"`
	TopScore     int64  `json:"top_score,omitempty"`
}

// ChallengeView is the JSON API view of a Challenge event.
type ChallengeView struct {
	ChallengeDef
	Phase        string `json:"phase"`
	Matches      int64  `json:"matches"`
	Participants int    `json:"participants"`
	TopScore     int64  `json:"top_score,omitempty"`
}

// EventsView is the combined JSON status across all three Splatoon 3 event types.
type EventsView struct {
	Game         string            `json:"game"`
	BigRuns      []BigRunView      `json:"big_runs"`
	EggstraWorks []EggstraWorkView `json:"eggstra_works"`
	Challenges   []ChallengeView   `json:"challenges"`
}

func (s *eventStore) tallyStatsLocked(kind, id string) (int64, int, int64) {
	t := s.tallies[tallyKey(kind, id)]
	if t == nil {
		return 0, 0, 0
	}
	return int64(len(t.SeenMatches)), len(t.PlayerMatches), t.TopScore
}

func (s *eventStore) bigRunView(d BigRunDef, now time.Time) BigRunView {
	shifts, parts, top := s.tallyStatsLocked(EventKindBigRun, d.ID)
	return BigRunView{BigRunDef: d, Phase: d.Phase(now), ShiftID: d.ShiftID(), Shifts: shifts, Participants: parts, TopScore: top}
}

func (s *eventStore) eggstraWorkView(d EggstraWorkDef, now time.Time) EggstraWorkView {
	shifts, parts, top := s.tallyStatsLocked(EventKindEggstraWork, d.ID)
	return EggstraWorkView{EggstraWorkDef: d, Phase: d.Phase(now), ShiftID: d.ShiftID(), Shifts: shifts, Participants: parts, TopScore: top}
}

func (s *eventStore) challengeView(d ChallengeDef, now time.Time) ChallengeView {
	matches, parts, top := s.tallyStatsLocked(EventKindChallenge, d.ID)
	return ChallengeView{ChallengeDef: d, Phase: d.Phase(now), Matches: matches, Participants: parts, TopScore: top}
}

// View returns all defined Big Runs, Eggstra Work events, and Challenges with current phase and tallies.
func (s *eventStore) View(now time.Time) EventsView {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh()
	out := EventsView{
		Game:         "s3",
		BigRuns:      make([]BigRunView, 0, len(s.data.BigRuns)),
		EggstraWorks: make([]EggstraWorkView, 0, len(s.data.EggstraWorks)),
		Challenges:   make([]ChallengeView, 0, len(s.data.Challenges)),
	}
	for _, d := range s.data.BigRuns {
		out.BigRuns = append(out.BigRuns, s.bigRunView(d, now))
	}
	for _, d := range s.data.EggstraWorks {
		out.EggstraWorks = append(out.EggstraWorks, s.eggstraWorkView(d, now))
	}
	for _, d := range s.data.Challenges {
		out.Challenges = append(out.Challenges, s.challengeView(d, now))
	}
	return out
}
