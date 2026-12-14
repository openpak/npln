package npln

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	commonpb "github.com/openpak/npln/proto/common"
	toyohrpb "github.com/openpak/npln/proto/toyohr/v1"
	ugcpb "github.com/openpak/npln/proto/ugcstore/v1"
)

func TestEraseUsers(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NPLN_JWT_KEY", filepath.Join(dir, "k.key"))
	t.Setenv("NPLN_ROTATION", filepath.Join(dir, "rotation.json"))
	a, b := "u-aaaaaaaaaaaaaaaaaaaa", "u-bbbbbbbbbbbbbbbbbbbb"

	oldSaves, oldFests, oldEvents := saves, Fests, Events
	ugcStores.Lock()
	oldUG := append([]*ugcStore(nil), ugcStores.list...)
	ugcStores.list = nil
	ugcStores.Unlock()
	gameRecords.Lock()
	oldGR := append([]*gameRecord(nil), gameRecords.list...)
	gameRecords.list = nil
	gameRecords.Unlock()
	coopScenarios.Lock()
	oldCS := append([]*coopScenarioServer(nil), coopScenarios.list...)
	coopScenarios.list = nil
	coopScenarios.Unlock()
	defer func() {
		saves, Fests, Events = oldSaves, oldFests, oldEvents
		ugcStores.Lock()
		ugcStores.list = oldUG
		ugcStores.Unlock()
		gameRecords.Lock()
		gameRecords.list = oldGR
		gameRecords.Unlock()
		coopScenarios.Lock()
		coopScenarios.list = oldCS
		coopScenarios.Unlock()
	}()
	saves = &saveStore{dir: filepath.Join(dir, "saves")}
	Fests = &festStore{}
	Events = &eventStore{}
	start := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := Events.Upsert(EventEnvelope{
		Kind: EventKindBigRun,
		BigRun: &BigRunDef{
			ID: "BR-ERASE", Stage: 100, Start: start, End: start.Add(48 * time.Hour),
		},
	}); err != nil {
		t.Fatal(err)
	}
	Events.RecordVerdict("req-erase-br", &commonpb.MapValue{Fields: map[string]*commonpb.Value{
		"coop_mode":        sv("BigRun"),
		"shift_id":         sv(start.Format("20060102150405")),
		"golden_ikura_num": iv(99),
		"users":            arrVal(sv(a)),
	}}, nil, nil)
	for _, u := range []string{a, b} {
		if err := saves.store(u, &toyohrpb.SaveRecord{}); err != nil {
			t.Fatal(err)
		}
		if _, err := Fests.enter("F1", u, "alpha", "us"); err != nil {
			t.Fatal(err)
		}
	}
	ug := newUGCStore(filepath.Join(dir, "ugc.pb"))
	ug.docs["services/Hammer/users/"+a+"/UserAttribute/Data"] = &ugcpb.Document{Name: "x"}
	ug.docs["services/Hammer/users/"+b+"/UserAttribute/Data"] = &ugcpb.Document{Name: "y"}
	ugcStores.Lock()
	ugcStores.list = append(ugcStores.list, ug)
	ugcStores.Unlock()
	gr := newGameRecord(ug)
	if _, err := gr.InitializeTag(bearerCtx(1, a), &toyohrpb.InitializeTagRequest{
		Tenant: Tenant, Users: []string{Tenant + "/users/" + a}, LeagueSchedule: Tenant + "/targets/default/leagueSchedules/CH-1", GameRule: 1,
	}); err != nil {
		t.Fatal(err)
	}
	gameRecords.Lock()
	gameRecords.list = append(gameRecords.list, gr)
	gameRecords.Unlock()
	scDoc := "services/CoopScenario/users/" + a + "/Scenario/01"
	ug.docs[scDoc] = &ugcpb.Document{Name: scDoc}
	cs := newCoopScenarioServer(ug)
	if _, err := cs.RegisterDocument(bearerCtx(1, a), &toyohrpb.CoopScenarioRegisterDocumentRequest{Name: Tenant + "/documents/" + scDoc}); err != nil {
		t.Fatal(err)
	}
	coopScenarios.Lock()
	coopScenarios.list = append(coopScenarios.list, cs)
	coopScenarios.Unlock()
	goOnline(a)
	goOnline(b)

	n, err := eraseUsers(t.Context(), []string{a})
	if err != nil || n != 8 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if len(cs.codes) != 0 {
		t.Fatalf("coop scenario codes survived: %v", cs.codes)
	}
	if len(gr.tags) != 0 {
		t.Fatalf("league tags survived: %v", gr.tags)
	}
	if _, err := os.Stat(filepath.Join(dir, "saves", a+".pb")); err == nil {
		t.Fatal("A's save file survived")
	}
	if _, err := os.Stat(filepath.Join(dir, "saves", b+".pb")); err != nil {
		t.Fatal("B's save file gone")
	}
	if _, ok := Fests.entry("F1", a); ok {
		t.Fatal("A's fest entry survived")
	}
	if _, ok := Fests.entry("F1", b); !ok {
		t.Fatal("B's fest entry gone")
	}
	// The entries file on disk no longer holds A.
	fresh := &festStore{}
	fresh.init()
	if _, ok := fresh.ent["F1"][a]; ok || len(fresh.ent["F1"]) != 1 {
		t.Fatalf("persisted entries: %v", fresh.ent)
	}
	if len(ug.docs) != 1 {
		t.Fatalf("docs: %d", len(ug.docs))
	}
	if st, _ := stateOf(a); st == 1 {
		t.Fatal("A still online")
	}
	if n, err := eraseUsers(t.Context(), []string{a}); err != nil || n != 0 {
		t.Fatalf("second run n=%d err=%v", n, err)
	}
}
