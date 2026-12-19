package shankpit_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"iduna/internal/shankpit"
	"iduna/internal/store"

	_ "modernc.org/sqlite"
)

// migratedStore is a LevelStore on a fresh database built by the real migrations (the live schema).
func migratedStore(t *testing.T) *shankpit.LevelStore {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	if err := store.RunSQLiteMigrations(db, "../../migrations/truestore"); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	mats := &shankpit.MaterialStore{DB: db}
	return &shankpit.LevelStore{DB: db, Materials: mats, Widgets: &shankpit.WidgetStore{DB: db}}
}

func levelByName(t *testing.T, s *shankpit.LevelStore, name string) *shankpit.Level {
	t.Helper()
	var id int64
	if err := s.DB.QueryRow(`SELECT id FROM shankpit_levels WHERE name = ?`, name).Scan(&id); err != nil {
		t.Fatalf("level %q not in the registry: %v", name, err)
	}
	l, err := s.GetLevel(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func mustExport(t *testing.T, s *shankpit.LevelStore, id int64) *shankpit.ExportDoc {
	t.Helper()
	doc, err := s.Export(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

func exportMap(t *testing.T, s *shankpit.LevelStore, id int64) map[string]json.RawMessage {
	t.Helper()
	doc, err := s.Export(context.Background(), id)
	if err != nil {
		t.Fatalf("export %d: %v", id, err)
	}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// The fresh live registry (two levels) gets every bundled level back, flags and links intact, once.
func TestRestoreEmbeddedBundle(t *testing.T) {
	ctx := context.Background()
	s := migratedStore(t)
	if _, err := s.CreateLevel(ctx, "newu", 100, 50, 100, true, 2, nil, nil, nil, nil, nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	b, _, err := shankpit.EmbeddedRestoreBundle()
	if err != nil {
		t.Fatal(err)
	}
	rep, ran, err := s.RestoreEmbeddedOnce(ctx, time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC))
	if err != nil || !ran {
		t.Fatalf("restore: ran=%v err=%v", ran, err)
	}
	for n, why := range rep.Failed {
		t.Errorf("level %s failed: %s", n, why)
	}
	if len(rep.Created) != len(b.Levels) {
		t.Errorf("created %d of %d bundled levels", len(rep.Created), len(b.Levels))
	}
	t.Logf("restored %d levels, flags %v, materials %v", len(rep.Created), rep.Flags, rep.Materials)

	nextown := levelByName(t, s, "nextown")
	lab := levelByName(t, s, "LAB")
	zn := levelByName(t, s, "nextown_ZOMBIES")
	if nextown.Collection != "levels" || lab.Collection != "levels" {
		t.Errorf("nextown/LAB should be main-registry levels: %q %q", nextown.Collection, lab.Collection)
	}
	if zn.Collection != "zombies" || !zn.IsZombieDefault {
		t.Errorf("nextown_ZOMBIES should be the ZOMBIES default: collection %q default %v", zn.Collection, zn.IsZombieDefault)
	}
	if !levelByName(t, s, "bridge").IsStoryStart || !levelByName(t, s, "TRAINING_GROUND").IsDefaultQueue {
		t.Error("story start (bridge) and queue default (TRAINING_GROUND) should come back")
	}
	if lab.NextLevelID == nil || *lab.NextLevelID != nextown.ID {
		t.Errorf("LAB's next level should be the restored nextown (%d), got %v", nextown.ID, lab.NextLevelID)
	}
	if levelByName(t, s, "loft_a").Objects == nil {
		t.Error("a composed level keeps its placed objects")
	}

	// nextown_ZOMBIES exports what the checked-in file had, including what NOCK does not model
	file, err := os.ReadFile("../../../SHANKPIT/var/zombie/nextown_zombies.json")
	if err != nil {
		t.Skipf("no sibling SHANKPIT checkout to compare against: %v", err)
	}
	var want map[string]json.RawMessage
	if err := json.Unmarshal(file, &want); err != nil {
		t.Fatal(err)
	}
	got := exportMap(t, s, zn.ID)
	for _, k := range []string{"chests", "resource_nodes", "claim_cells", "loft_city", "characters", "vehicle_spawns"} {
		if _, ok := want[k]; !ok {
			continue
		}
		var a, b any
		_ = json.Unmarshal(want[k], &a)
		_ = json.Unmarshal(got[k], &b)
		ab, _ := json.Marshal(a)
		bb, _ := json.Marshal(b)
		if string(ab) != string(bb) {
			t.Errorf("export key %q differs from the checked-in file", k)
		}
	}
	// horse_spawns are derived from the horse_spawn walls, as for every NOCK level (y = the pad's top, the file had its
	// centre): only the count is compared
	var hs []json.RawMessage
	_ = json.Unmarshal(got["horse_spawns"], &hs)
	if len(hs) != 6 {
		t.Errorf("nextown_ZOMBIES exports %d horse spawns, want 6", len(hs))
	}
	// the client finds a key by its first occurrence: the level's own fields come before any extra
	raw, _ := json.Marshal(mustExport(t, s, zn.ID))
	if i, j := strings.Index(string(raw), `"name"`), strings.Index(string(raw), `"loft_city"`); i < 0 || j < 0 || i > j {
		t.Errorf("the export must start with the level's own fields (name at %d, loft_city at %d)", i, j)
	}
	if p := os.Getenv("SHANKPIT_EXPORT_DUMP"); p != "" { // feed the real client parser (SHANKPIT level_boxes.h)
		_ = os.WriteFile(p, raw, 0o644)
	}
	if !strings.HasPrefix(string(raw), `{"version":1,"name":"nextown_ZOMBIES"`) {
		t.Errorf("export starts %.60s", raw)
	}
	var walls []json.RawMessage
	_ = json.Unmarshal(got["walls"], &walls)
	if len(walls) != 2024 {
		t.Errorf("nextown_ZOMBIES exports %d walls, want 2024", len(walls))
	}

	// once: the same bundle does not run again on the next boot, and a forced re-run creates nothing
	if _, ran, err := s.RestoreEmbeddedOnce(ctx, time.Now()); err != nil || ran {
		t.Errorf("second boot should not restore again: ran=%v err=%v", ran, err)
	}
	again, err := s.RestoreEmbedded(ctx, time.Now())
	if err != nil || len(again.Created) != 0 || len(again.Skipped) != len(b.Levels) {
		t.Errorf("a forced re-run should only skip: created %d skipped %d err %v", len(again.Created), len(again.Skipped), err)
	}
	if last, err := s.LastRestore(ctx); err != nil || last == nil || last.BundleSHA == "" {
		t.Errorf("the restore should be recorded: %v %v", last, err)
	}
}

// Extras round-trip through clone (a snapshot keeps them) and never override a field NOCK models.
func TestLevelExtrasRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := migratedStore(t)
	doc := []byte(`{"name":"x","width":10,"height":10,"depth":10,"ground_plane_enabled":true,"ground_plane_squares":4,
		"walls":[{"x":0,"y":1,"z":0,"sx":2,"sy":2,"sz":2,"r":1,"g":1,"b":1,"friction":0.5}],
		"chests":[{"tier":1,"x":1,"y":0,"z":1}],"spawners":[{"x":1,"y":1,"z":1,"yaw":0}]}`)
	l, err := s.ImportExport(ctx, doc, shankpit.ImportOptions{Name: "EXTRAS_DEMO", Owner: "sub-1"})
	if err != nil {
		t.Fatal(err)
	}
	m := exportMap(t, s, l.ID)
	if string(m["chests"]) != `[{"tier":1,"x":1,"y":0,"z":1}]` || len(l.Spawners) != 1 {
		t.Errorf("chests should come back out, spawners go into the row: %s %d", m["chests"], len(l.Spawners))
	}
	if _, owner, _ := s.LevelExtras(ctx, l.ID); owner != "sub-1" {
		t.Errorf("owner %q", owner)
	}
	c, err := s.CloneLevel(ctx, l.ID, "EXTRAS_DEMO_COPY")
	if err != nil {
		t.Fatal(err)
	}
	if string(exportMap(t, s, c.ID)["chests"]) == "" {
		t.Error("a clone keeps the extras")
	}
	if err := s.DeleteLevel(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	if e, _, _ := s.LevelExtras(ctx, c.ID); e != nil {
		t.Error("deleting a level deletes its extras")
	}
}

// An extra fills a key the export carries empty, in place (the client reads a key's first occurrence), and is
// appended only when the export lacks the key; a non-empty export value always wins.
func TestExportExtrasFillInPlace(t *testing.T) {
	d := shankpit.ExportDoc{Version: 1, Name: "x", Extra: map[string]json.RawMessage{
		"characters": json.RawMessage(`[{"name":"c"}]`), "name": json.RawMessage(`"shadow"`), "zz_extra": json.RawMessage(`1`)}}
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if strings.Count(s, `"characters"`) > 1 || strings.Contains(s, "shadow") || !strings.Contains(s, `"name":"x"`) {
		t.Errorf("duplicate or overwritten keys: %s", s)
	}
	if !strings.HasSuffix(s, `"zz_extra":1}`) || !strings.HasPrefix(s, `{"version":1,"name":"x"`) {
		t.Errorf("order: %s", s)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil || string(m["characters"]) != `[{"name":"c"}]` {
		t.Errorf("characters not filled: %s (%v)", m["characters"], err)
	}
}
