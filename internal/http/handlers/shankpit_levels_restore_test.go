package handlers_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"iduna/internal/http/handlers"
	"iduna/internal/shankpit"
	"iduna/internal/store"
)

func restoreTestServer(t *testing.T) (*handlers.ShankpitLevelsPublicHandler, *handlers.ShankpitLevelsHandler) {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	if err := store.RunSQLiteMigrations(db, "../../../migrations/truestore"); err != nil {
		t.Fatal(err)
	}
	st := &shankpit.LevelStore{DB: db, Materials: &shankpit.MaterialStore{DB: db}, Widgets: &shankpit.WidgetStore{DB: db}}
	return &handlers.ShankpitLevelsPublicHandler{Store: st, Keys: newTestKeys(t)}, &handlers.ShankpitLevelsHandler{Store: st}
}

func doReq(h http.Handler, method, path, bearer string, body []byte) (int, map[string]any) {
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	return rec.Code, m
}

// F1 saves (quest 36): signed-in players only, the whole level, always a new registry level.
func TestShankpitLevelSave(t *testing.T) {
	pub, _ := restoreTestServer(t)
	level := `{"name":"nextown","width":50,"height":20,"depth":50,"ground_plane_enabled":true,"ground_plane_squares":8,
		"walls":[{"x":0,"y":1,"z":0,"sx":2,"sy":2,"sz":2,"r":1,"g":0,"b":0,"friction":0.5,"name":"EDITED_IN_GAME"}],
		"brick_damage":[{"wall":0,"key":3,"hp":1}],"chests":[{"tier":2,"x":5,"y":0,"z":5}]}`
	body := []byte(`{"source_level_id":0,"collection":"zombies","level":` + level + `}`)

	if code, m := doReq(pub, "POST", "/api/v1/shankpit-levels/saves", "", body); code != http.StatusUnauthorized || !strings.Contains(m["error"].(string), "not signed in") {
		t.Errorf("no token: %d %v", code, m)
	}
	if code, _ := doReq(pub, "POST", "/api/v1/shankpit-levels/saves", "garbage", body); code != http.StatusUnauthorized {
		t.Errorf("bad token: %d", code)
	}
	if code, _ := doReq(pub, "POST", "/api/v1/shankpit-levels/saves", makeAgentTokenWithName(t, pub.Keys, "a1", "EMILY_PRIME"), body); code != http.StatusForbidden {
		t.Errorf("agent token: %d", code)
	}
	code, m := doReq(pub, "POST", "/api/v1/shankpit-levels/saves", makePlayerToken(t, pub.Keys, "player-7"), body)
	if code != http.StatusCreated {
		t.Fatalf("save: %d %v", code, m)
	}
	name, _ := m["name"].(string)
	if !strings.HasPrefix(name, "nextown_") || m["collection"] != "zombies" {
		t.Errorf("saved as %v", m)
	}
	id := int64(m["id"].(float64))
	ctx := context.Background()
	lvl, err := pub.Store.GetLevel(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if lvl.IsZombieDefault || len(lvl.Walls) != 1 || lvl.Walls[0].Name != "EDITED_IN_GAME" || len(lvl.BrickDamage) != 1 {
		t.Errorf("the whole level, not the zombies default: %+v", lvl)
	}
	// open it the way NOCK and the game do: the export carries the edit and the client-only fields
	code, exp := doReq(pub, "GET", "/api/v1/shankpit-levels/"+idStr(id)+"/export", "", nil)
	if code != 200 || exp["chests"] == nil {
		t.Errorf("export of the save: %d chests=%v", code, exp["chests"])
	}
	if _, owner, _ := pub.Store.LevelExtras(ctx, id); owner != "player-7" {
		t.Errorf("owner %q", owner)
	}
	if code, m := doReq(pub, "POST", "/api/v1/shankpit-levels/saves", makePlayerToken(t, pub.Keys, "player-7"), []byte(`{"level":null}`)); code != http.StatusBadRequest {
		t.Errorf("empty level: %d %v", code, m)
	}
}

func TestShankpitRegistryRestoreRoutes(t *testing.T) {
	pub, admin := restoreTestServer(t)
	if code, m := doReq(pub, "GET", "/api/v1/shankpit-levels/restore-status", "", nil); code != 200 || m["restored"] != false {
		t.Errorf("before: %d %v", code, m)
	}
	code, rep := doReq(admin, "POST", "/admin/nock/api/shankpit-levels/restore", "", nil)
	if code != 200 || len(rep["created"].([]any)) == 0 {
		t.Fatalf("restore: %d", code)
	}
	code, m := doReq(pub, "GET", "/api/v1/shankpit-levels/restore-status", "", nil)
	if code != 200 || m["restored"] != true {
		t.Errorf("after: %d %v", code, m)
	}
	code, zs := doReqList(pub, "/api/v1/shankpit-levels?collection=zombies")
	found := false
	for _, z := range zs {
		if z["name"] == "nextown_ZOMBIES" && z["is_zombie_default"] == true {
			found = true
		}
	}
	if code != 200 || !found {
		t.Errorf("the ZOMBIES list should name nextown_ZOMBIES as its default")
	}
}

func doReqList(h http.Handler, path string) (int, []map[string]any) {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	var l []map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &l)
	return rec.Code, l
}

func idStr(v int64) string { b, _ := json.Marshal(v); return string(b) }
