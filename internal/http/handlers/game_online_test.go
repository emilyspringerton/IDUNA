package handlers_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	authjwt "iduna/internal/auth/jwt"
	"iduna/internal/brawlpit"
	"iduna/internal/games"
	"iduna/internal/http/handlers"
	"iduna/internal/http/middleware"
	"iduna/internal/store"
	"iduna/internal/userlog"
)

// Uses the REAL migrations (through the real mysql->sqlite translation), so this also proves
// 202609181800/202609181810 apply cleanly.
func newGameDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := store.RunSQLiteMigrations(db, "../../../migrations/truestore"); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	return db
}

func testGames() map[string]games.Config {
	m := map[string]games.Config{}
	for k, v := range games.Registry {
		m[k] = v
	}
	// A second game purely to prove cross-game refusal + "a fourth game is a config row".
	m["othergame"] = games.Config{Slug: "othergame", PlayPerm: "othergame.play", BotPerm: "othergame.bot.play",
		MatchWritePerm: "othergame.match.write", CheckpointsWritePerm: "othergame.checkpoints.write"}
	return m
}

type gameEnv struct {
	h        *handlers.GameOnlineHandler
	keys     *authjwt.Keys
	db       *sql.DB
	eventLog userlog.EventLog
}

func newGameEnv(t *testing.T) *gameEnv {
	t.Helper()
	keys, err := authjwt.GenerateKeys()
	if err != nil {
		t.Fatal(err)
	}
	db := newGameDB(t)
	el, err := userlog.NewFileEventLog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = el.Close() })
	return &gameEnv{h: &handlers.GameOnlineHandler{DB: db, Keys: keys, Games: testGames(), EventLog: el}, keys: keys, db: db, eventLog: el}
}

func (e *gameEnv) agentToken(t *testing.T, perms ...string) string {
	t.Helper()
	tok, err := authjwt.Sign(e.keys, map[string]any{"sub": "agent-x", "agent_name": "X", "permissions": perms,
		"aud": "farthq-ecosystem", "exp": time.Now().Add(time.Hour).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func (e *gameEnv) do(method, path, token string, body any) (int, map[string]any, []byte) {
	var rdr *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rdr)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	return rec.Code, m, rec.Body.Bytes()
}

func (e *gameEnv) register(t *testing.T, game, name string) (pid, secret, token string) {
	t.Helper()
	code, m, raw := e.do("POST", "/api/v1/games/"+game+"/guest-register", "", map[string]string{"display_name": name})
	if code != 201 {
		t.Fatalf("register %s: %d %s", name, code, raw)
	}
	return m["player_id"].(string), m["guest_secret"].(string), m["token"].(string)
}

func TestGuestFlow_RegisterLoginVerifyMatchStats(t *testing.T) {
	e := newGameEnv(t)
	pid, secret, tok := e.register(t, "deadweight", "Ada")
	if len(secret) != 64 {
		t.Errorf("secret len %d", len(secret))
	}

	// the secret must not be stored in the clear
	var hash string
	if err := e.db.QueryRow(`SELECT secret_hash FROM game_guest_credentials WHERE player_id=?`, pid).Scan(&hash); err != nil || hash == secret || len(hash) != 64 {
		t.Errorf("secret not hashed: %q %v", hash, err)
	}
	var game, provider string
	_ = e.db.QueryRow(`SELECT game, provider FROM players WHERE player_id=?`, pid).Scan(&game, &provider)
	if game != "deadweight" || provider != "guest" {
		t.Errorf("player row scope wrong: %s %s", game, provider)
	}

	// login: right secret ok, wrong secret and unknown player identical 401
	code, m, _ := e.do("POST", "/api/v1/games/deadweight/guest-login", "", map[string]string{"player_id": pid, "guest_secret": secret})
	if code != 200 || m["token"] == "" || m["display_name"] != "Ada" {
		t.Fatalf("login: %d %v", code, m)
	}
	c1, b1, _ := e.do("POST", "/api/v1/games/deadweight/guest-login", "", map[string]string{"player_id": pid, "guest_secret": strings.Repeat("0", 64)})
	c2, b2, _ := e.do("POST", "/api/v1/games/deadweight/guest-login", "", map[string]string{"player_id": "no-such", "guest_secret": secret})
	if c1 != 401 || c2 != 401 || b1["error"] != b2["error"] {
		t.Errorf("bad login not uniform: %d/%d %v %v", c1, c2, b1, b2)
	}

	// verify (human)
	code, m, _ = e.do("POST", "/api/v1/games/deadweight/verify", tok, nil)
	if code != 200 || m["kind"] != "human" || m["player_id"] != pid || m["game"] != "deadweight" {
		t.Fatalf("verify: %d %v", code, m)
	}
	// verify rejects garbage / missing
	if c, _, _ := e.do("POST", "/api/v1/games/deadweight/verify", "not.a.jwt", nil); c != 401 {
		t.Errorf("garbage token: %d", c)
	}
	if c, _, _ := e.do("POST", "/api/v1/games/deadweight/verify", "", nil); c != 401 {
		t.Errorf("missing token: %d", c)
	}

	// bot verify: needs name, yields stable player_id
	botTok := e.agentToken(t, "deadweight.bot.play")
	if c, _, _ := e.do("POST", "/api/v1/games/deadweight/verify", botTok, nil); c != 400 {
		t.Errorf("bot without name should 400, got %d", c)
	}
	_, b, _ := e.do("POST", "/api/v1/games/deadweight/verify", botTok, map[string]string{"name": "Ripper"})
	_, b2x, _ := e.do("POST", "/api/v1/games/deadweight/verify", botTok, map[string]string{"name": "Ripper"})
	if b["kind"] != "bot" || b["player_id"] == "" || b["player_id"] != b2x["player_id"] {
		t.Fatalf("bot identity not stable: %v %v", b, b2x)
	}
	botPID := b["player_id"].(string)
	if c, _, _ := e.do("POST", "/api/v1/games/deadweight/verify", botTok, map[string]string{"name": "bad name!"}); c != 400 {
		t.Errorf("bad bot name: %d", c)
	}

	// match-result: guests and bots may not write; the server agent may
	res := map[string]any{"match_id": 7, "seed": 99, "seat0_player_id": pid, "seat1_player_id": botPID, "winner": 0, "rounds": 5, "reason": "hull", "mode": 0}
	if c, _, _ := e.do("POST", "/api/v1/games/deadweight/match-result", tok, res); c != 403 {
		t.Errorf("guest must not report results: %d", c)
	}
	if c, _, _ := e.do("POST", "/api/v1/games/deadweight/match-result", botTok, res); c != 403 {
		t.Errorf("bot must not report results: %d", c)
	}
	srv := e.agentToken(t, "deadweight.match.write")
	code, m, raw := e.do("POST", "/api/v1/games/deadweight/match-result", srv, res)
	if code != 200 || m["duplicate"] != false {
		t.Fatalf("match-result: %d %s", code, raw)
	}
	s0 := m["seat0"].(map[string]any)
	s1 := m["seat1"].(map[string]any)
	if math.Abs(s0["rating"].(float64)-1516) > 1e-9 || math.Abs(s1["rating"].(float64)-1484) > 1e-9 ||
		s0["wins"].(float64) != 1 || s1["losses"].(float64) != 1 {
		t.Errorf("elo/stats wrong: %v %v", s0, s1)
	}
	// idempotent replay
	_, m, _ = e.do("POST", "/api/v1/games/deadweight/match-result", srv, res)
	if m["duplicate"] != true || m["seat0"].(map[string]any)["matches"].(float64) != 1 {
		t.Errorf("replay changed state: %v", m)
	}
	// draw between same pair with new id
	res["match_id"], res["winner"] = 8, 2
	_, m, _ = e.do("POST", "/api/v1/games/deadweight/match-result", srv, res)
	if m["seat0"].(map[string]any)["draws"].(float64) != 1 {
		t.Errorf("draw not recorded: %v", m)
	}
	// unknown player / same seat rejected
	bad := map[string]any{"match_id": 9, "seed": 1, "seat0_player_id": pid, "seat1_player_id": "ghost", "winner": 0, "rounds": 1, "reason": "hull"}
	if c, _, _ := e.do("POST", "/api/v1/games/deadweight/match-result", srv, bad); c != 400 {
		t.Errorf("unknown player: %d", c)
	}

	// stats read-back + leaderboard
	code, m, _ = e.do("GET", "/api/v1/games/deadweight/players/"+pid+"/stats", "", nil)
	if code != 200 || m["kind"] != "human" || m["matches"].(float64) != 2 || m["wins"].(float64) != 1 {
		t.Errorf("stats: %d %v", code, m)
	}
	_, _, raw = e.do("GET", "/api/v1/games/deadweight/leaderboard?limit=5", "", nil)
	var lb []map[string]any
	if err := json.Unmarshal(raw, &lb); err != nil || len(lb) != 2 || lb[0]["kind"] == nil {
		t.Errorf("leaderboard: %s", raw)
	}
	// a never-played guest reads as default rating, not 404
	pid2, _, _ := e.register(t, "deadweight", "Bo")
	_, m, _ = e.do("GET", "/api/v1/games/deadweight/players/"+pid2+"/stats", "", nil)
	if m["rating"].(float64) != 1500 || m["matches"].(float64) != 0 {
		t.Errorf("fresh stats: %v", m)
	}
}

// TestGuest_EmptyNameAutoGeneratesLoreName -- S512: "Do not ask the player to choose a username
// on boot... automatically assign them a lore-friendly display name (e.g., Runner-A7B2 or
// Asset-99X)." Real 25-ticket grant checked in the same pass since both land on the same fresh-
// guest response. Only 3 iterations -- comfortably under the per-IP signup cap
// (game_signup_log, maxSignupsPerIPPerDay/24h) so a real 429 never gets in this test's way.
func TestGuest_EmptyNameAutoGeneratesLoreName(t *testing.T) {
	inGrandfatherWindow(t)
	e := newGameEnv(t)
	seen := map[string]bool{}
	for i := 0; i < 3; i++ {
		code, m, raw := e.do("POST", "/api/v1/games/deadweight/guest-register", "", map[string]string{})
		if code != 201 {
			t.Fatalf("empty display_name should auto-generate, not error: %d %s", code, raw)
		}
		name, _ := m["display_name"].(string)
		if name == "" || !strings.Contains(name, "-") {
			t.Fatalf("expected an auto-generated lore name like Runner-A7B2, got %q", name)
		}
		if seen[name] {
			t.Fatalf("auto-generated name %q collided across %d calls", name, i+1)
		}
		seen[name] = true
		if m["tickets"].(float64) != 25 {
			t.Fatalf("auto-named guest should still get the real 25-ticket grant, got %v", m)
		}
	}
}

func TestGuest_GameScopeIsolation(t *testing.T) {
	e := newGameEnv(t)
	_, secretO, tokO := e.register(t, "othergame", "Zed")
	pidD, _, tokD := e.register(t, "deadweight", "Ada")

	// a token minted for game A is refused by game B, both directions
	if c, _, _ := e.do("POST", "/api/v1/games/deadweight/verify", tokO, nil); c != 403 {
		t.Errorf("othergame token accepted by deadweight: %d", c)
	}
	if c, _, _ := e.do("POST", "/api/v1/games/othergame/verify", tokD, nil); c != 403 {
		t.Errorf("deadweight token accepted by othergame: %d", c)
	}
	// credentials for game A do not log in on game B
	var pidO string
	_ = e.db.QueryRow(`SELECT player_id FROM players WHERE display_name='Zed'`).Scan(&pidO)
	if c, _, _ := e.do("POST", "/api/v1/games/deadweight/guest-login", "", map[string]string{"player_id": pidO, "guest_secret": secretO}); c != 401 {
		t.Errorf("cross-game login: %d", c)
	}
	// stats of another game's player are invisible
	if c, _, _ := e.do("GET", "/api/v1/games/othergame/players/"+pidD+"/stats", "", nil); c != 404 {
		t.Errorf("cross-game stats: %d", c)
	}
	// a non-game token (google/local user, other agent) is refused
	local, _ := authjwt.Sign(e.keys, map[string]any{"sub": "local:1", "permissions": []string{"iduna.me.read"}, "exp": time.Now().Add(time.Hour).Unix()})
	if c, _, _ := e.do("POST", "/api/v1/games/deadweight/verify", local, nil); c != 403 {
		t.Errorf("local token: %d", c)
	}
	// an expired guest token is refused
	old, _ := authjwt.Sign(e.keys, map[string]any{"player_id": pidD, "game": "deadweight", "permissions": []string{"deadweight.play"}, "exp": time.Now().Add(-time.Minute).Unix()})
	if c, _, _ := e.do("POST", "/api/v1/games/deadweight/verify", old, nil); c != 401 {
		t.Errorf("expired token: %d", c)
	}
	// unknown game
	if c, _, _ := e.do("POST", "/api/v1/games/nope/guest-register", "", map[string]string{"display_name": "x"}); c != 404 {
		t.Errorf("unknown game: %d", c)
	}
	// guest token carries exactly one permission
	claims, _ := authjwt.Verify(e.keys, tokD)
	perms := claims["permissions"].([]any)
	if len(perms) != 1 || perms[0] != "deadweight.play" {
		t.Errorf("guest permissions: %v", perms)
	}
}

func TestGuest_NameValidationAndRateLimit(t *testing.T) {
	e := newGameEnv(t)
	// S512: an empty (or whitespace-only, which trims to empty) display_name is no longer a 400
	// -- it's the real, expected zero-friction path now that the release client doesn't collect
	// one at all. See TestGuest_EmptyNameAutoGeneratesLoreName below for that behavior.
	for _, bad := range []string{strings.Repeat("x", 17), "a\x00b"} {
		if c, _, _ := e.do("POST", "/api/v1/games/deadweight/guest-register", "", map[string]string{"display_name": bad}); c != 400 {
			t.Errorf("name %q: %d", bad, c)
		}
	}
	e.h.Limiter = middleware.NewIPRateLimiter(3)
	got429 := false
	for i := 0; i < 6; i++ {
		req := httptest.NewRequest("POST", "/api/v1/games/deadweight/guest-register", strings.NewReader(`{"display_name":"r`+strconv.Itoa(i)+`"}`))
		req.RemoteAddr = "10.0.0.9:1234"
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, req)
		if rec.Code == 429 {
			got429 = true
		}
	}
	if !got429 {
		t.Error("rate limit never tripped")
	}
}

// ---- game-scoped checkpoint registry ----

func TestGameCheckpoints_ScopedRegistryAndBrawlpitUnchanged(t *testing.T) {
	keys, _ := authjwt.GenerateKeys()
	db := newGameDB(t)
	dwDir, bpDir := t.TempDir(), t.TempDir()
	cfgs := testGames()
	dw := cfgs["deadweight"]
	dw.CheckpointBlobDir = dwDir
	cfgs["deadweight"] = dw
	router := &handlers.GameCheckpointsRouter{DB: db, Keys: keys, Games: cfgs}
	bp := &handlers.BrawlpitCheckpointsHandler{Store: &brawlpit.CheckpointStore{DB: db, BlobDir: bpDir}}

	agent := func(perm string) string {
		tk, _ := authjwt.Sign(keys, map[string]any{"sub": "a", "permissions": []string{perm}, "exp": time.Now().Add(time.Hour).Unix()})
		return tk
	}
	up := func(h http.Handler, path, token, role string) (int, map[string]any) {
		body, ct := multipartUploadBody(t, role, "1", "1500", "box", "c.zip", []byte("ckpt-bytes-"+role))
		req := httptest.NewRequest("POST", path, body)
		req.Header.Set("Content-Type", ct)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var m map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		return rec.Code, m
	}
	get := func(h http.Handler, path string) (int, []byte) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		return rec.Code, rec.Body.Bytes()
	}

	// writes need the game's permission
	if c, _ := up(router, "/api/v1/game-checkpoints/deadweight", "", "main"); c != 401 {
		t.Errorf("anon upload: %d", c)
	}
	if c, _ := up(router, "/api/v1/game-checkpoints/deadweight", agent("brawlpit.checkpoints.write"), "main"); c != 403 {
		t.Errorf("wrong-game permission upload: %d", c)
	}
	code, cp := up(router, "/api/v1/game-checkpoints/deadweight", agent("deadweight.checkpoints.write"), "main_exploiter")
	if code != 201 || cp["role"] != "main_exploiter" {
		t.Fatalf("deadweight upload: %d %v", code, cp)
	}
	dwID := strconv.Itoa(int(cp["id"].(float64)))

	// public read: list/download work, scoped
	c, raw := get(router, "/api/v1/game-checkpoints/deadweight?role=main_exploiter")
	var list []map[string]any
	_ = json.Unmarshal(raw, &list)
	if c != 200 || len(list) != 1 {
		t.Fatalf("deadweight list: %d %s", c, raw)
	}
	if c, raw = get(router, "/api/v1/game-checkpoints/deadweight/"+dwID+"/download"); c != 200 || string(raw) != "ckpt-bytes-main_exploiter" {
		t.Errorf("download: %d %q", c, raw)
	}

	// brawlpit route (historic, unchanged): upload works with its own permission model upstream; here the
	// handler directly. Must not see deadweight rows and vice-versa.
	code, bcp := up(bp, "/api/v1/brawlpit-checkpoints", "", "main")
	if code != 201 {
		t.Fatalf("brawlpit upload regression: %d %v", code, bcp)
	}
	bpID := strconv.Itoa(int(bcp["id"].(float64)))
	c, raw = get(bp, "/api/v1/brawlpit-checkpoints")
	list = nil
	_ = json.Unmarshal(raw, &list)
	if c != 200 || len(list) != 1 || list[0]["role"] != "main" {
		t.Errorf("brawlpit list leaked or lost rows: %s", raw)
	}
	if c, _ = get(bp, "/api/v1/brawlpit-checkpoints/"+dwID+"/download"); c != 404 {
		t.Errorf("brawlpit can read a deadweight checkpoint: %d", c)
	}
	if c, _ = get(router, "/api/v1/game-checkpoints/deadweight/"+bpID+"/download"); c != 404 {
		t.Errorf("deadweight can read a brawlpit checkpoint: %d", c)
	}
	var g string
	_ = db.QueryRow(`SELECT game FROM brawlpit_rl_checkpoints WHERE id=?`, bpID).Scan(&g)
	if g != "brawlpit" {
		t.Errorf("brawlpit row game = %q", g)
	}

	// match-result on the game registry needs the write permission and is game-scoped
	_, cp2 := up(router, "/api/v1/game-checkpoints/deadweight", agent("deadweight.checkpoints.write"), "main")
	id2 := int64(cp2["id"].(float64))
	mr := func(token string, a, b int64) int {
		bd, _ := json.Marshal(map[string]any{"a_id": a, "b_id": b, "score_a": 1.0})
		req := httptest.NewRequest("POST", "/api/v1/game-checkpoints/deadweight/match-result", bytes.NewReader(bd))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec.Code
	}
	dwInt, _ := strconv.ParseInt(dwID, 10, 64)
	bpInt, _ := strconv.ParseInt(bpID, 10, 64)
	if c := mr("", dwInt, id2); c != 401 {
		t.Errorf("anon match-result: %d", c)
	}
	if c := mr(agent("deadweight.checkpoints.write"), dwInt, id2); c != 200 {
		t.Errorf("match-result: %d", c)
	}
	if c := mr(agent("deadweight.checkpoints.write"), dwInt, bpInt); c != 400 {
		t.Errorf("cross-game match-result should be refused: %d", c)
	}
	// unknown game
	if c, _ := get(router, "/api/v1/game-checkpoints/nope"); c != 404 {
		t.Errorf("unknown game registry: %d", c)
	}
}

// --- Steam auth + ticket ledger (S507) ---------------------------------------------------

func steamGames() map[string]games.Config {
	m := testGames()
	dw := m["deadweight"]
	dw.SteamAppID = "480" // test app id, no real Steam credentials involved
	dw.TicketsWritePerm = "deadweight.tickets.write"
	m["deadweight"] = dw
	return m
}

func newSteamEnv(t *testing.T) *gameEnv {
	t.Helper()
	keys, err := authjwt.GenerateKeys()
	if err != nil {
		t.Fatal(err)
	}
	db := newGameDB(t)
	return &gameEnv{h: &handlers.GameOnlineHandler{DB: db, Keys: keys, Games: steamGames()}, keys: keys, db: db}
}

func TestSteamLogin_NotConfiguredWithoutAppID(t *testing.T) {
	e := newGameEnv(t) // testGames() leaves deadweight.SteamAppID empty
	code, _, _ := e.do("POST", "/api/v1/games/deadweight/steam-login", "", map[string]string{"ticket": "aabbcc"})
	if code != 404 {
		t.Fatalf("expected 404 with no SteamAppID configured, got %d", code)
	}
}

func TestSteamLogin_NotConfiguredWithoutAPIKey(t *testing.T) {
	t.Setenv("STEAM_WEB_API_KEY", "")
	e := newSteamEnv(t)
	code, _, _ := e.do("POST", "/api/v1/games/deadweight/steam-login", "", map[string]string{"ticket": "aabbcc"})
	if code != 501 {
		t.Fatalf("expected 501 with no STEAM_WEB_API_KEY, got %d", code)
	}
}

func TestSteamLogin_ShadowProvisionsAndGrantsOneTicket(t *testing.T) {
	t.Setenv("STEAM_WEB_API_KEY", "fake-test-key")
	e := newSteamEnv(t)

	orig := handlers.SteamAuthenticateFn
	t.Cleanup(func() { handlers.SteamAuthenticateFn = orig })
	handlers.SteamAuthenticateFn = func(apiKey, appID, ticketHex string) (*handlers.SteamAuthResult, error) {
		if apiKey != "fake-test-key" || appID != "480" {
			t.Errorf("unexpected steam call: key=%s appid=%s ticket=%s", apiKey, appID, ticketHex)
		}
		return &handlers.SteamAuthResult{SteamID: "76561198000000123"}, nil
	}

	code, m, raw := e.do("POST", "/api/v1/games/deadweight/steam-login", "", map[string]string{"ticket": "aabbcc"})
	if code != 200 {
		t.Fatalf("steam-login: %d %s", code, raw)
	}
	pid, _ := m["player_id"].(string)
	if pid == "" || m["token"] == "" || m["is_new"] != true {
		t.Fatalf("unexpected first-login response: %v", m)
	}
	if m["tickets"].(float64) != 1 {
		t.Errorf("expected 1 starter ticket, got %v", m["tickets"])
	}
	var provider, providerSub string
	_ = e.db.QueryRow(`SELECT provider, provider_sub FROM players WHERE player_id=?`, pid).Scan(&provider, &providerSub)
	if provider != "steam" || providerSub != "76561198000000123" {
		t.Errorf("shadow account not provisioned correctly: provider=%s sub=%s", provider, providerSub)
	}

	// Re-login with the same SteamID64 must NOT grant a second ticket and must return the same player_id.
	code2, m2, _ := e.do("POST", "/api/v1/games/deadweight/steam-login", "", map[string]string{"ticket": "ddeeff"})
	if code2 != 200 || m2["player_id"] != pid || m2["is_new"] != false || m2["tickets"].(float64) != 1 {
		t.Fatalf("re-login should reuse the shadow account with no extra ticket: %d %v", code2, m2)
	}
}

func TestSteamLogin_BannedAccountRejected(t *testing.T) {
	t.Setenv("STEAM_WEB_API_KEY", "fake-test-key")
	e := newSteamEnv(t)
	orig := handlers.SteamAuthenticateFn
	t.Cleanup(func() { handlers.SteamAuthenticateFn = orig })
	handlers.SteamAuthenticateFn = func(apiKey, appID, ticketHex string) (*handlers.SteamAuthResult, error) {
		return &handlers.SteamAuthResult{SteamID: "76561198000000999", VACBanned: true}, nil
	}
	code, _, _ := e.do("POST", "/api/v1/games/deadweight/steam-login", "", map[string]string{"ticket": "aabbcc"})
	if code != 403 {
		t.Fatalf("expected 403 for VAC banned account, got %d", code)
	}
}

func TestTicketsConsume_AtomicAndGated(t *testing.T) {
	t.Setenv("STEAM_WEB_API_KEY", "fake-test-key")
	e := newSteamEnv(t)
	orig := handlers.SteamAuthenticateFn
	t.Cleanup(func() { handlers.SteamAuthenticateFn = orig })
	handlers.SteamAuthenticateFn = func(apiKey, appID, ticketHex string) (*handlers.SteamAuthResult, error) {
		return &handlers.SteamAuthResult{SteamID: "76561198000000456"}, nil
	}
	_, m, _ := e.do("POST", "/api/v1/games/deadweight/steam-login", "", map[string]string{"ticket": "aabbcc"})
	pid := m["player_id"].(string)

	// unauthenticated / wrong permission both refused
	if c, _, _ := e.do("POST", "/api/v1/games/deadweight/tickets/consume", "", map[string]string{"player_id": pid}); c != 401 {
		t.Errorf("anon consume: %d", c)
	}
	if c, _, _ := e.do("POST", "/api/v1/games/deadweight/tickets/consume", e.agentToken(t, "deadweight.match.write"), map[string]string{"player_id": pid}); c != 403 {
		t.Errorf("wrong-perm consume: %d", c)
	}

	serverTok := e.agentToken(t, "deadweight.tickets.write")
	code, m2, _ := e.do("POST", "/api/v1/games/deadweight/tickets/consume", serverTok, map[string]string{"player_id": pid})
	if code != 200 || m2["tickets"].(float64) != 0 {
		t.Fatalf("first consume should succeed and leave 0: %d %v", code, m2)
	}
	code, m3, _ := e.do("POST", "/api/v1/games/deadweight/tickets/consume", serverTok, map[string]string{"player_id": pid})
	if code != http.StatusPaymentRequired {
		t.Fatalf("second consume with 0 tickets should 402, got %d %v", code, m3)
	}

	code, m4, _ := e.do("GET", "/api/v1/games/deadweight/players/"+pid+"/tickets", "", nil)
	if code != 200 || m4["tickets"].(float64) != 0 {
		t.Fatalf("tickets read: %d %v", code, m4)
	}
}

// --- Redeem codes + daily freebie (S508) --------------------------------------------------

func seedClaimCode(t *testing.T, db *sql.DB, code, game string, tickets, founder int) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO game_claim_codes (code, game, tickets, founder_flag) VALUES (?,?,?,?)`,
		code, game, tickets, founder); err != nil {
		t.Fatal(err)
	}
}

func TestRedeem_GrantsTicketsAndFounderFlagOnce(t *testing.T) {
	e := newGameEnv(t)
	pid, _, tok := e.register(t, "deadweight", "Ada")
	seedClaimCode(t, e.db, "FOUND-1ER1P-ACK00-1AAAA-ABBBB", "deadweight", 10, 1)

	code, m, raw := e.do("POST", "/api/v1/games/deadweight/redeem", tok, map[string]string{"code": "found-1er1p-ack00-1aaaa-abbbb"})
	if code != 200 {
		t.Fatalf("redeem: %d %s", code, raw)
	}
	// S516: a founder-flag code instantly bumps the balance to the Premium/founder daily cap
	// (9999, effectively unlimited) in the same response -- not just the code's own 10-ticket
	// grant added to whatever register() had already topped up (25, pre-cutoff/grandfathered).
	if m["tickets_granted"].(float64) != 10 || m["founder"] != true || m["tickets"].(float64) != 9999 {
		t.Fatalf("unexpected redeem response: %v", m)
	}
	var isFounder int
	_ = e.db.QueryRow(`SELECT is_founder FROM players WHERE player_id=?`, pid).Scan(&isFounder)
	if isFounder != 1 {
		t.Errorf("is_founder not set")
	}

	// Same code again must fail -- already used.
	code2, _, _ := e.do("POST", "/api/v1/games/deadweight/redeem", tok, map[string]string{"code": "FOUND-1ER1P-ACK00-1AAAA-ABBBB"})
	if code2 != 400 {
		t.Fatalf("re-redeem should 400, got %d", code2)
	}

	// Unknown code, no auth, wrong game -- all real refusals.
	if c, _, _ := e.do("POST", "/api/v1/games/deadweight/redeem", tok, map[string]string{"code": "NOSUC-HCODE-12XXX-XXXXX-XXXXX"}); c != 400 {
		t.Errorf("unknown code: %d", c)
	}
	if c, _, _ := e.do("POST", "/api/v1/games/deadweight/redeem", "", map[string]string{"code": "FOUND-1ER1P-ACK00-1AAAA-ABBBB"}); c != 401 {
		t.Errorf("anon redeem: %d", c)
	}
	botTok := e.agentToken(t, "deadweight.bot.play")
	if c, _, _ := e.do("POST", "/api/v1/games/deadweight/redeem", botTok, map[string]string{"code": "FOUND-1ER1P-ACK00-1AAAA-ABBBB"}); c != 403 {
		t.Errorf("agent-token redeem should be refused: %d", c)
	}
}

func TestRedeem_PasteTolerant_DashlessAndWhitespace(t *testing.T) {
	e := newGameEnv(t)
	_, _, tok := e.register(t, "deadweight", "Ada")
	seedClaimCode(t, e.db, "AAAAA-BBBBB-CCCCC-DDDDD-EEEEE", "deadweight", 3, 0)
	seedClaimCode(t, e.db, "FFFFF-GGGGG-HHHHH-JJJJJ-KKKKK", "deadweight", 4, 0)

	// Pasted without dashes -- re-grouped into the real 5x5 code, not rejected.
	if c, m, raw := e.do("POST", "/api/v1/games/deadweight/redeem", tok, map[string]string{"code": "aaaaabbbbbcccccdddddeeeee"}); c != 200 {
		t.Fatalf("dashless paste should be accepted: %d %s", c, raw)
	} else if m["tickets_granted"].(float64) != 3 {
		t.Fatalf("dashless paste: %v", m)
	}
	// Pasted with leading/trailing whitespace (the real, common paste artifact) -- still accepted.
	if c, m, raw := e.do("POST", "/api/v1/games/deadweight/redeem", tok, map[string]string{"code": "  FFFFF-GGGGG-HHHHH-JJJJJ-KKKKK\n"}); c != 200 {
		t.Fatalf("whitespace-wrapped paste should be accepted: %d %s", c, raw)
	} else if m["tickets_granted"].(float64) != 4 {
		t.Fatalf("whitespace paste: %v", m)
	}
	if c, _, _ := e.do("POST", "/api/v1/games/deadweight/redeem", tok, map[string]string{"code": "too-short"}); c != 400 {
		t.Errorf("malformed code should 400, got %d", c)
	}
}

func TestRedeem_RefillCodeAddsToExistingBalance(t *testing.T) {
	inGrandfatherWindow(t)
	e := newGameEnv(t)
	_, _, tok := e.register(t, "deadweight", "Ada")
	seedClaimCode(t, e.db, "START-10TIX-XXXXX-YYYYY-ZZZZZ", "deadweight", 10, 0)
	seedClaimCode(t, e.db, "REFIL-L5TIX-01XXX-XXXXW-WWWWW", "deadweight", 5, 0)

	// register() already tops tickets up to tier_alpha's cap (25) -- baseline is 25, not 0.
	_, m1, _ := e.do("POST", "/api/v1/games/deadweight/redeem", tok, map[string]string{"code": "START-10TIX-XXXXX-YYYYY-ZZZZZ"})
	if m1["tickets"].(float64) != 35 {
		t.Fatalf("first redeem: %v", m1)
	}
	_, m2, _ := e.do("POST", "/api/v1/games/deadweight/redeem", tok, map[string]string{"code": "REFIL-L5TIX-01XXX-XXXXW-WWWWW"})
	if m2["tickets"].(float64) != 40 || m2["founder"] != false {
		t.Fatalf("refill should stack onto existing balance: %v", m2)
	}
}

func TestDailyTopUp_GrantedOnRegisterToTierCapNotDoubledOnImmediateRelogin(t *testing.T) {
	e := newGameEnv(t)
	pid, secret, _ := e.register(t, "deadweight", "Ada")
	// Pin to a grandfathered (25/day) registration so the test does not depend on today's date vs
	// grandfatherCutoff (register() itself grants only the Late Free cap once the cutoff passed).
	e.db.Exec(`UPDATE players SET registered_at = '2020-01-01T00:00:00Z' WHERE player_id=?`, pid)
	e.db.Exec(`UPDATE game_player_tickets SET tickets = 25 WHERE player_id=?`, pid)

	var tickets int
	var tier string
	_ = e.db.QueryRow(`SELECT tickets, tier FROM game_player_tickets WHERE player_id=? AND game='deadweight'`, pid).Scan(&tickets, &tier)
	if tickets != 25 || tier != "tier_alpha" {
		t.Fatalf("expected tickets topped up to tier_alpha's cap (25) on first register, got tickets=%d tier=%s", tickets, tier)
	}

	// Logging back in moments later must NOT top up again (already at cap, nothing to raise).
	_, m, _ := e.do("POST", "/api/v1/games/deadweight/guest-login", "", map[string]string{"player_id": pid, "guest_secret": secret})
	if m["tickets"].(float64) != 25 {
		t.Fatalf("immediate re-login should not change the balance: %v", m)
	}

	// Spend some tickets, force the clock back 25h, confirm the next login tops back up to the
	// cap -- and NEVER above it, even though the GREATEST-not-overwrite semantics also mean a
	// balance already above the cap (e.g. from a claim code) is never reduced.
	if _, err := e.db.Exec(`UPDATE game_player_tickets SET tickets = 3, last_ticket_topup_at = datetime('now', '-25 hours') WHERE player_id=?`, pid); err != nil {
		t.Fatal(err)
	}
	_, m2, _ := e.do("POST", "/api/v1/games/deadweight/guest-login", "", map[string]string{"player_id": pid, "guest_secret": secret})
	// 2026-10-15: the daily grant STACKS (3 held + 25 new day's tickets), it no longer tops up to cap.
	if m2["tickets"].(float64) != 28 {
		t.Fatalf("expected the new day's grant to stack onto the 3 held tickets (28), got %v", m2)
	}
}

// TestDailyTopUp_FixedUTCMidnightNotRollingWindow -- S515, founder/exec real-time, reversing
// S512's own rolling-window version same day: "we need it to be tickets at utc midnight... You
// stick to a Fixed Daily Reset (e.g., Midnight UTC)... it checks the calendar day, not a strict
// 24-hour countdown." A rolling per-player window drifts a player's reset time later every day
// they log in late and skip a day; a fixed UTC calendar-day reset is the same real time for
// everyone and never drifts. Two deterministic checks (wall-clock-independent, unlike testing "23
// hours ago" which may or may not cross a real UTC midnight depending on when the suite runs):
// still-today never tops up no matter the balance, and any earlier calendar date always does.
func TestDailyTopUp_FixedUTCMidnightNotRollingWindow(t *testing.T) {
	e := newGameEnv(t)
	pid, secret, _ := e.register(t, "deadweight", "Ada")
	// Pin to a grandfathered (25/day) registration so the test does not depend on today's date vs
	// grandfatherCutoff (register() itself grants only the Late Free cap once the cutoff passed).
	e.db.Exec(`UPDATE players SET registered_at = '2020-01-01T00:00:00Z' WHERE player_id=?`, pid)
	e.db.Exec(`UPDATE game_player_tickets SET tickets = 25 WHERE player_id=?`, pid)

	// Still today (UTC) -- even "start of today" (the earliest timestamp that's still today's
	// date) must not grant again.
	if _, err := e.db.Exec(`UPDATE game_player_tickets SET tickets = 3, last_ticket_topup_at = datetime('now', 'start of day') WHERE player_id=?`, pid); err != nil {
		t.Fatal(err)
	}
	_, m, _ := e.do("POST", "/api/v1/games/deadweight/guest-login", "", map[string]string{"player_id": pid, "guest_secret": secret})
	if m["tickets"].(float64) != 3 {
		t.Fatalf("same UTC calendar day must NOT grant again: got %v", m)
	}

	// A prior calendar date (exactly 24h earlier is always the previous UTC date, regardless of
	// time of day) -- now it grants, on the calendar-day boundary alone.
	if _, err := e.db.Exec(`UPDATE game_player_tickets SET last_ticket_topup_at = datetime('now', '-1 day') WHERE player_id=?`, pid); err != nil {
		t.Fatal(err)
	}
	_, m2, _ := e.do("POST", "/api/v1/games/deadweight/guest-login", "", map[string]string{"player_id": pid, "guest_secret": secret})
	if m2["tickets"].(float64) != 28 {
		t.Fatalf("a prior UTC calendar date should grant the day's tickets on top of the 3 held: got %v", m2)
	}
}

// TestDailyTopUp_ThreeTierRule -- S516, founder real-time: "Premium ($15 Override Code =
// Unlimited), Protofounders (Grandfathered = 25 tickets/day), and Late Free (After cutoff = 1
// ticket/day)." Cap is computed from real player attributes (is_founder, registered_at), not a
// stored/manually-flipped tier column -- this test drives registered_at directly to exercise all
// three branches, including founder overriding a Late-Free registration date.
func TestDailyTopUp_ThreeTierRule(t *testing.T) {
	cases := []struct {
		name             string
		registeredBefore bool // true = before grandfatherCutoff, false = on/after
		founder          bool
		wantCap          int
	}{
		{"grandfathered", true, false, 25},
		{"late_free", false, false, 1},
		{"founder_overrides_late_free_date", false, true, 9999},
		{"founder_overrides_grandfathered_date_too", true, true, 9999},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newGameEnv(t)
			pid, secret, _ := e.register(t, "deadweight", "P")
			regAt := "2020-01-01T00:00:00Z" // real, before the 2026-09-30 cutoff
			if !c.registeredBefore {
				regAt = "2026-10-15T00:00:00Z" // real, on/after the cutoff
			}
			if _, err := e.db.Exec(`UPDATE players SET registered_at = ? WHERE player_id = ?`, regAt, pid); err != nil {
				t.Fatal(err)
			}
			if c.founder {
				if _, err := e.db.Exec(`UPDATE players SET is_founder = 1 WHERE player_id = ?`, pid); err != nil {
					t.Fatal(err)
				}
			}
			// Force the daily top-up to actually run (it already ran once inside register()
			// against the real registration date, before this test rewrote it).
			if _, err := e.db.Exec(`UPDATE game_player_tickets SET tickets = 0, last_ticket_topup_at = datetime('now', '-25 hours') WHERE player_id = ?`, pid); err != nil {
				t.Fatal(err)
			}
			_, m, _ := e.do("POST", "/api/v1/games/deadweight/guest-login", "", map[string]string{"player_id": pid, "guest_secret": secret})
			if got := int(m["tickets"].(float64)); got != c.wantCap {
				t.Fatalf("registeredBefore=%v founder=%v: got %d tickets, want %d", c.registeredBefore, c.founder, got, c.wantCap)
			}
		})
	}
}

func TestDailyTopUp_StacksOntoABalanceAboveTheCap(t *testing.T) {
	e := newGameEnv(t)
	pid, secret, _ := e.register(t, "deadweight", "Ada")
	seedClaimCode(t, e.db, "BIGWI-NFOUN-DXXXX-XVVVV-VVVVV", "deadweight", 50, 0)
	// Pin to a grandfathered (25/day) registration so the test does not depend on today's date vs
	// grandfatherCutoff (register() itself grants only the Late Free cap once the cutoff passed).
	e.db.Exec(`UPDATE players SET registered_at = '2020-01-01T00:00:00Z' WHERE player_id=?`, pid)
	e.db.Exec(`UPDATE game_player_tickets SET tickets = 25 WHERE player_id=?`, pid)
	_, mlog, _ := e.do("POST", "/api/v1/games/deadweight/guest-login", "", map[string]string{"player_id": pid, "guest_secret": secret})
	tok := mlog["token"].(string)
	_, mr, raw := e.do("POST", "/api/v1/games/deadweight/redeem", tok, map[string]string{"code": "BIGWI-NFOUN-DXXXX-XVVVV-VVVVV"})
	if mr["tickets"].(float64) != 75 {
		t.Fatalf("redeem: %v %s", mr, raw)
	}
	if _, err := e.db.Exec(`UPDATE game_player_tickets SET last_ticket_topup_at = datetime('now', '-25 hours') WHERE player_id=?`, pid); err != nil {
		t.Fatal(err)
	}
	_, m2, _ := e.do("POST", "/api/v1/games/deadweight/guest-login", "", map[string]string{"player_id": pid, "guest_secret": secret})
	if m2["tickets"].(float64) != 100 {
		t.Fatalf("daily grant must stack on top of a balance already above the tier cap (75+25), got %v", m2)
	}
}

// --- Guest -> email upgrade, uncapped draft runs (S508c) --------------------------------------

func TestAccountState_DerivedFromCredentialsNotAColumn(t *testing.T) {
	e := newGameEnv(t)
	_, _, tok := e.register(t, "deadweight", "Ada")

	// Fresh registration: Guest.
	_, mv, _ := e.do("POST", "/api/v1/games/deadweight/verify", tok, nil)
	if mv["account_state"] != "guest" {
		t.Fatalf("fresh guest account should report account_state=guest, got %v", mv)
	}

	// After linking email: Base -- derived live, no stored column to get out of sync.
	_, mu, _ := e.do("POST", "/api/v1/games/deadweight/guest-upgrade", tok,
		map[string]string{"email": "state@example.com", "password": "correcthorsebattery"})
	if mu["account_state"] != "base" {
		t.Fatalf("guest-upgrade response should report account_state=base, got %v", mu)
	}
	newTok := mu["token"].(string)
	_, mv2, _ := e.do("POST", "/api/v1/games/deadweight/verify", newTok, nil)
	if mv2["account_state"] != "base" {
		t.Fatalf("verify after upgrade should report account_state=base, got %v", mv2)
	}
}

func TestGuestUpgrade_SamePlayerIDCarriesOverTicketsAndStats(t *testing.T) {
	inGrandfatherWindow(t)
	e := newGameEnv(t)
	pid, _, tok := e.register(t, "deadweight", "Ada")
	var registeredAtBefore string
	if err := e.db.QueryRow(`SELECT registered_at FROM players WHERE player_id=?`, pid).Scan(&registeredAtBefore); err != nil {
		t.Fatal(err)
	}

	code, m, raw := e.do("POST", "/api/v1/games/deadweight/guest-upgrade", tok,
		map[string]string{"email": "ada@example.com", "password": "correcthorsebattery"})
	if code != 200 {
		t.Fatalf("guest-upgrade: %d %s", code, raw)
	}
	if m["player_id"] != pid {
		t.Fatalf("upgrade must keep the same player_id, got %v want %s", m["player_id"], pid)
	}
	newTok := m["token"].(string)

	// The new token still reads the SAME ticket balance (grandfathered cap = 25 from register(),
	// S516 -- registered_at is "now," well before the cutoff).
	code2, m2, _ := e.do("GET", "/api/v1/games/deadweight/players/"+pid+"/tickets", "", nil)
	if code2 != 200 || m2["tickets"].(float64) != 25 {
		t.Fatalf("tickets should carry over unchanged: %d %v", code2, m2)
	}
	// S516 "Claim Account" preservation: registered_at (account_created_date) must be untouched
	// by the upgrade -- it's the whole basis for grandfather status, and if it moved, an upgrade
	// could accidentally demote a grandfathered player to Late Free.
	var registeredAtAfter string
	if err := e.db.QueryRow(`SELECT registered_at FROM players WHERE player_id=?`, pid).Scan(&registeredAtAfter); err != nil {
		t.Fatal(err)
	}
	if registeredAtAfter != registeredAtBefore {
		t.Fatalf("registered_at must not change on guest-upgrade: before=%q after=%q", registeredAtBefore, registeredAtAfter)
	}

	// email-login now works and returns the same player_id + a usable token.
	code3, m3, _ := e.do("POST", "/api/v1/games/deadweight/email-login", "",
		map[string]string{"email": "ADA@EXAMPLE.COM", "password": "correcthorsebattery"})
	if code3 != 200 || m3["player_id"] != pid {
		t.Fatalf("email-login: %d %v", code3, m3)
	}
	loginTok := m3["token"].(string)
	if code4, mv, _ := e.do("POST", "/api/v1/games/deadweight/verify", loginTok, nil); code4 != 200 || mv["player_id"] != pid {
		t.Fatalf("email-login token should verify as the same player: %d %v", code4, mv)
	}

	// wrong password refused
	if c, _, _ := e.do("POST", "/api/v1/games/deadweight/email-login", "", map[string]string{"email": "ada@example.com", "password": "wrongwrongwrong"}); c != 401 {
		t.Errorf("wrong password: %d", c)
	}
	_ = newTok
}

// TestSSOExchange_GenericSSOTokenBecomesAUsableGamePlayerToken -- real, live-found gap
// (WOTAN's friends.html, founder ask "make it work for Friends and Duels"): the generic IDUNA
// SSO JWT (PlayerEmailAuthHandler's shape -- sub=player_id, no player_id/game/permissions
// claims) fails draftPlayerClaims outright, so friends.html can't just point at the SSO page and
// reuse its token directly the way store.html does. This proves the real, full path: a guest
// links an email via guest-upgrade (the DEADWEIGHT client's own real flow), logs in later
// through the *generic* cross-app SSO endpoint (not the game-scoped email-login), exchanges that
// generic token via sso-exchange for a real playerToken, and that exchanged token actually
// authenticates against a real game-scoped endpoint (friendsList) -- not just that sso-exchange
// returns 200.
func TestSSOExchange_GenericSSOTokenBecomesAUsableGamePlayerToken(t *testing.T) {
	e := newGameEnv(t)
	pid, _, guestTok := e.register(t, "deadweight", "Gary")
	if code, _, raw := e.do("POST", "/api/v1/games/deadweight/guest-upgrade", guestTok,
		map[string]string{"email": "gary@example.com", "password": "correcthorsebattery"}); code != 200 {
		t.Fatalf("guest-upgrade: %d %s", code, raw)
	}

	// The generic, game-agnostic SSO login WOTAN's iam.okemily.com page actually calls --
	// deliberately a different handler/route than /api/v1/games/deadweight/email-login above.
	emailAuth := &handlers.PlayerEmailAuthHandler{DB: e.db, Keys: e.keys, Issuer: "test"}
	ssoResp := doEmailAuth(emailAuth, "/api/v1/auth/email/login",
		`{"email":"gary@example.com","password":"correcthorsebattery"}`)
	if ssoResp.Code != http.StatusOK {
		t.Fatalf("generic SSO login: status=%d body=%s", ssoResp.Code, ssoResp.Body.String())
	}
	var ssoBody struct {
		Token    string `json:"token"`
		PlayerID string `json:"player_id"`
	}
	if err := json.Unmarshal(ssoResp.Body.Bytes(), &ssoBody); err != nil {
		t.Fatalf("decode SSO response: %v", err)
	}
	if ssoBody.PlayerID != pid {
		t.Fatalf("SSO login player_id = %q, want %q", ssoBody.PlayerID, pid)
	}

	// Sanity: the raw generic SSO token must NOT already work against a game-scoped endpoint --
	// otherwise sso-exchange would be solving a problem that doesn't exist.
	if code, _, _ := e.do("GET", "/api/v1/games/deadweight/friends", ssoBody.Token, nil); code == 200 {
		t.Fatalf("raw generic SSO token should NOT authenticate against a game-scoped endpoint directly")
	}

	code, m, raw := e.do("POST", "/api/v1/games/deadweight/sso-exchange", ssoBody.Token, nil)
	if code != 200 {
		t.Fatalf("sso-exchange: %d %s", code, raw)
	}
	if m["player_id"] != pid {
		t.Fatalf("sso-exchange player_id = %v, want %s", m["player_id"], pid)
	}
	exchangedTok, _ := m["token"].(string)
	if exchangedTok == "" {
		t.Fatalf("sso-exchange returned no token: %s", raw)
	}

	// The real proof: the exchanged token must actually authenticate against a real
	// friends/duels endpoint, matching what friends.html itself will call.
	if code, _, raw := e.do("GET", "/api/v1/games/deadweight/friends", exchangedTok, nil); code != 200 {
		t.Fatalf("exchanged token should authenticate against friendsList: %d %s", code, raw)
	}
}

// TestSSOExchange_UnscopedIdentityIsClaimedOnFirstUse -- real, live-found gap (founder
// real-time, 2026-09-25): an IDUNA identity registered generically (WOTAN's own SSO page, no
// game param) previously got a hard 404 on friends.html AND a dead-end "email already taken" on
// the DEADWEIGHT client's own claim-account flow, with no way to ever actually use it for a
// game. The real, safe fix -- see claimGamePlayer's own doc comment -- is that a players row
// that's NEVER been scoped to any game gets claimed for the first game that legitimately uses
// it, matching the SSO login page's own "One IDUNA account, every app" tagline. Once claimed,
// a SECOND, different game must NOT also be able to claim the same identity.
func TestSSOExchange_UnscopedIdentityIsClaimedOnFirstUse(t *testing.T) {
	e := newGameEnv(t)
	emailAuth := &handlers.PlayerEmailAuthHandler{DB: e.db, Keys: e.keys, Issuer: "test"}
	regResp := doEmailAuth(emailAuth, "/api/v1/auth/email/register",
		`{"email":"nogame@example.com","password":"correcthorsebattery"}`)
	if regResp.Code != http.StatusOK {
		t.Fatalf("generic SSO register: status=%d body=%s", regResp.Code, regResp.Body.String())
	}
	var regBody struct {
		Token    string `json:"token"`
		PlayerID string `json:"player_id"`
	}
	if err := json.Unmarshal(regResp.Body.Bytes(), &regBody); err != nil {
		t.Fatalf("decode register response: %v", err)
	}
	var gameBefore sql.NullString
	if err := e.db.QueryRow(`SELECT game FROM players WHERE player_id=?`, regBody.PlayerID).Scan(&gameBefore); err != nil {
		t.Fatal(err)
	}
	if gameBefore.Valid && gameBefore.String != "" {
		t.Fatalf("test setup: expected an unscoped row, got game=%q", gameBefore.String)
	}

	code, m, raw := e.do("POST", "/api/v1/games/deadweight/sso-exchange", regBody.Token, nil)
	if code != http.StatusOK {
		t.Fatalf("sso-exchange on an unscoped identity should claim it: %d %s", code, raw)
	}
	if m["player_id"] != regBody.PlayerID {
		t.Fatalf("player_id = %v, want %s", m["player_id"], regBody.PlayerID)
	}
	var gameAfter string
	if err := e.db.QueryRow(`SELECT game FROM players WHERE player_id=?`, regBody.PlayerID).Scan(&gameAfter); err != nil {
		t.Fatal(err)
	}
	if gameAfter != "deadweight" {
		t.Fatalf("players.game after claim = %q, want deadweight", gameAfter)
	}

	// A different game must NOT also be able to claim the now-scoped identity.
	code2, _, raw2 := e.do("POST", "/api/v1/games/othergame/sso-exchange", regBody.Token, nil)
	if code2 != http.StatusForbidden {
		t.Fatalf("a second game claiming an already-scoped identity should be refused: %d %s", code2, raw2)
	}
}

// TestSSOExchange_NoSuchPlayerIsARealNotFound -- a token whose subject matches no players row at
// all (garbage/forged, or a genuinely deleted account) still gets a real 404, not a claim.
func TestSSOExchange_NoSuchPlayerIsARealNotFound(t *testing.T) {
	e := newGameEnv(t)
	tok, err := authjwt.Sign(e.keys, map[string]any{"sub": "no-such-player-id", "aud": "shankpit", "exp": time.Now().Add(time.Hour).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	if code, _, raw := e.do("POST", "/api/v1/games/deadweight/sso-exchange", tok, nil); code != http.StatusNotFound {
		t.Fatalf("expected 404 for a nonexistent player_id, got %d %s", code, raw)
	}
}

// TestSetDisplayName_LetsAPlayerChooseTheirOwnUsername -- founder real-time (2026-09-29), same
// thread as the email-doxxing default-name fix: "when they go back to deadweight they can choose
// their username." Covers the real, previously-missing path steamLogin's own comment already
// named ("the player can rename later via whatever display-name-update path this game adds") --
// works for any player token (guest here; sso-exchange/email tokens carry the identical
// player_id+game+permissions shape), persists to the players row, and the freshly-issued token
// actually carries the new name (not just the HTTP response body).
func TestSetDisplayName_LetsAPlayerChooseTheirOwnUsername(t *testing.T) {
	e := newGameEnv(t)
	pid, _, tok := e.register(t, "deadweight", "Runner-A7B2")

	code, m, raw := e.do("POST", "/api/v1/games/deadweight/set-display-name", tok, map[string]string{"display_name": "Gary"})
	if code != http.StatusOK {
		t.Fatalf("set-display-name: %d %s", code, raw)
	}
	if m["player_id"] != pid {
		t.Fatalf("player_id = %v, want %s", m["player_id"], pid)
	}
	if m["display_name"] != "Gary" {
		t.Fatalf("display_name = %v, want Gary", m["display_name"])
	}
	newTok, _ := m["token"].(string)
	if newTok == "" {
		t.Fatalf("expected a freshly-issued token, got none: %s", raw)
	}
	claims, err := authjwt.Verify(e.keys, newTok)
	if err != nil {
		t.Fatalf("verify new token: %v", err)
	}
	if claims["display_name"] != "Gary" {
		t.Fatalf("new token display_name claim = %v, want Gary", claims["display_name"])
	}
	if claims["player_id"] != pid || claims["game"] != "deadweight" {
		t.Fatalf("new token lost its player identity/game scope: %v", claims)
	}

	var stored string
	if err := e.db.QueryRow(`SELECT display_name FROM players WHERE player_id=?`, pid).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != "Gary" {
		t.Fatalf("players.display_name = %q, want Gary", stored)
	}

	// Validation: same 1-16-printable-character rule every other display-name path enforces.
	if code, _, _ := e.do("POST", "/api/v1/games/deadweight/set-display-name", newTok, map[string]string{"display_name": ""}); code != http.StatusBadRequest {
		t.Errorf("empty display_name should be rejected: %d", code)
	}
	if code, _, _ := e.do("POST", "/api/v1/games/deadweight/set-display-name", newTok, map[string]string{"display_name": "waytoolongofadisplayname"}); code != http.StatusBadRequest {
		t.Errorf("overlong display_name should be rejected: %d", code)
	}

	// An agent token (no player_id claim) must never be able to rename a player.
	agentTok := e.agentToken(t, "deadweight.play")
	if code, _, _ := e.do("POST", "/api/v1/games/deadweight/set-display-name", agentTok, map[string]string{"display_name": "Hijack"}); code != http.StatusForbidden {
		t.Errorf("agent token should be forbidden from set-display-name: %d", code)
	}

	// A token scoped to a different game must not be able to rename this player.
	otherPid, _, otherTok := e.register(t, "othergame", "Someone")
	_ = otherPid
	if code, _, _ := e.do("POST", "/api/v1/games/deadweight/set-display-name", otherTok, map[string]string{"display_name": "Hijack"}); code != http.StatusForbidden {
		t.Errorf("cross-game token should be forbidden from renaming a deadweight player: %d", code)
	}
}

// TestGameOnlineHandler_EmitsAccountLifecycleEventsIntoUnifiedLog -- founder real-time
// (2026-09-29): "we need to be logging the username changes and stuff ... add it to the iduna
// unified logging we never started using that." Before this, GameOnlineHandler (every game's
// guest/steam/email/SSO account path) emitted nothing at all into the unified log, unlike
// GoogleAuthHandler/LocalAuthHandler/etc. Covers the real ask directly: a display-name change is
// logged with BOTH the old and new name (the whole point of an audit trail), and guest-register
// is logged too ("and stuff").
func TestGameOnlineHandler_EmitsAccountLifecycleEventsIntoUnifiedLog(t *testing.T) {
	e := newGameEnv(t)
	pid, _, tok := e.register(t, "deadweight", "Runner-A7B2")

	if code, _, raw := e.do("POST", "/api/v1/games/deadweight/set-display-name", tok, map[string]string{"display_name": "Gary"}); code != http.StatusOK {
		t.Fatalf("set-display-name: %d %s", code, raw)
	}

	recs, err := e.eventLog.ReadFrom(context.Background(), 0, 100)
	if err != nil {
		t.Fatal(err)
	}

	var sawRegister, sawRename bool
	for _, rec := range recs {
		switch rec.Event.Type {
		case "iduna:games.guest_register":
			sawRegister = true
			if !strings.Contains(string(rec.Event.Data), pid) {
				t.Errorf("guest_register event missing player_id %s: %s", pid, rec.Event.Data)
			}
		case "iduna:games.display_name_change":
			sawRename = true
			data := string(rec.Event.Data)
			if !strings.Contains(data, `"old_display_name":"Runner-A7B2"`) {
				t.Errorf("display_name_change event missing old name: %s", data)
			}
			if !strings.Contains(data, `"new_display_name":"Gary"`) {
				t.Errorf("display_name_change event missing new name: %s", data)
			}
		}
	}
	if !sawRegister {
		t.Errorf("expected an iduna:games.guest_register event, got: %+v", recs)
	}
	if !sawRename {
		t.Errorf("expected an iduna:games.display_name_change event, got: %+v", recs)
	}
}

// TestEmailLogin_ClaimsAnUnscopedAccountAndRefusesAnotherGamesAccount -- the exact real scenario
// the founder hit: register generically via IDUNA's SSO, then use the DEADWEIGHT client/web's own
// email-login with the same credentials -- it must now succeed (claiming the identity for
// deadweight), not the old "invalid email or password" (the row existed, it just wasn't scoped
// yet). A genuinely different-game-scoped account must still be refused, with a distinct message
// from a wrong password.
func TestEmailLogin_ClaimsAnUnscopedAccountAndRefusesAnotherGamesAccount(t *testing.T) {
	e := newGameEnv(t)
	emailAuth := &handlers.PlayerEmailAuthHandler{DB: e.db, Keys: e.keys, Issuer: "test"}
	regResp := doEmailAuth(emailAuth, "/api/v1/auth/email/register",
		`{"email":"claimviaemail@example.com","password":"correcthorsebattery"}`)
	if regResp.Code != http.StatusOK {
		t.Fatalf("generic SSO register: status=%d body=%s", regResp.Code, regResp.Body.String())
	}

	code, m, raw := e.do("POST", "/api/v1/games/deadweight/email-login", "",
		map[string]string{"email": "claimviaemail@example.com", "password": "correcthorsebattery"})
	if code != http.StatusOK {
		t.Fatalf("email-login on a previously-unscoped account should claim it and succeed: %d %s", code, raw)
	}
	tok, _ := m["token"].(string)
	if code2, _, raw2 := e.do("POST", "/api/v1/games/deadweight/verify", tok, nil); code2 != http.StatusOK {
		t.Fatalf("claimed account's token should verify: %d %s", code2, raw2)
	}

	// A different game's own email-login for the SAME (now deadweight-scoped) email must be
	// refused, with a message distinct from "invalid email or password".
	code3, m3, _ := e.do("POST", "/api/v1/games/othergame/email-login", "",
		map[string]string{"email": "claimviaemail@example.com", "password": "correcthorsebattery"})
	if code3 != http.StatusForbidden {
		t.Fatalf("expected 403 for a different game against an already-claimed account, got %d %v", code3, m3)
	}
}

func TestGuestUpgrade_RequiresPlayerTokenAndValidEmail(t *testing.T) {
	e := newGameEnv(t)
	_, _, tok := e.register(t, "deadweight", "Ada")

	if c, _, _ := e.do("POST", "/api/v1/games/deadweight/guest-upgrade", "", map[string]string{"email": "a@b.com", "password": "longenoughpass"}); c != 401 {
		t.Errorf("anon upgrade: %d", c)
	}
	botTok := e.agentToken(t, "deadweight.bot.play")
	if c, _, _ := e.do("POST", "/api/v1/games/deadweight/guest-upgrade", botTok, map[string]string{"email": "a@b.com", "password": "longenoughpass"}); c != 403 {
		t.Errorf("agent-token upgrade: %d", c)
	}
	if c, _, _ := e.do("POST", "/api/v1/games/deadweight/guest-upgrade", tok, map[string]string{"email": "not-an-email", "password": "longenoughpass"}); c != 400 {
		t.Errorf("invalid email: %d", c)
	}
	if c, _, _ := e.do("POST", "/api/v1/games/deadweight/guest-upgrade", tok, map[string]string{"email": "a@b.com", "password": "short"}); c != 400 {
		t.Errorf("short password: %d", c)
	}
}

// TestSignupRateLimit_TenPerIPPerDay -- cap relaxed 3 -> 10 (2026-09-29, founder real-time,
// DEADWEIGHT browser client: "too many accounts today can we relax that to like 10 a day for
// now"). Hardcodes 10 rather than importing game_online.go's own unexported
// maxSignupsPerIPPerDay (this file is package handlers_test) -- if that constant ever changes
// again, this test's own name and loop bound are the deliberate, visible tripwire.
func TestSignupRateLimit_TenPerIPPerDay(t *testing.T) {
	e := newGameEnv(t)
	for i := 0; i < 10; i++ {
		code, _, raw := e.do("POST", "/api/v1/games/deadweight/guest-register", "", map[string]string{"display_name": "P"})
		if code != 201 {
			t.Fatalf("signup %d should succeed: %d %s", i, code, raw)
		}
	}
	code, _, _ := e.do("POST", "/api/v1/games/deadweight/guest-register", "", map[string]string{"display_name": "P11"})
	if code != http.StatusTooManyRequests {
		t.Fatalf("11th signup from the same IP within 24h should be refused, got %d", code)
	}
}

// draftRunStartReq -- S510: draft-run/* now takes the PLAYER's own token (see draftRunStart's
// doc comment in game_online.go for why), not the DEADWEIGHT-SERVER agent token.
func draftRunStartReq(e *gameEnv, t *testing.T, tok string) (int, map[string]any) {
	t.Helper()
	code, m, _ := e.do("POST", "/api/v1/games/deadweight/draft-run/start", tok, nil)
	return code, m
}

func TestUncappedDraftRun_ConsumesOneTicketThenResumesFree(t *testing.T) {
	inGrandfatherWindow(t)
	e := newGameEnv(t)
	pid, _, tok := e.register(t, "deadweight", "Ada") // 25 tickets (tier_alpha)

	code, m := draftRunStartReq(e, t, tok)
	if code != 200 || m["resumed"] != false || m["ticket_spent"] != true {
		t.Fatalf("first draft-run/start should spend a ticket: %d %v", code, m)
	}
	var tickets int
	_ = e.db.QueryRow(`SELECT tickets FROM game_player_tickets WHERE player_id=?`, pid).Scan(&tickets)
	if tickets != 24 {
		t.Fatalf("expected 24 tickets after starting a run, got %d", tickets)
	}

	// Calling start again while the run is still active must NOT spend a second ticket.
	code2, m2 := draftRunStartReq(e, t, tok)
	if code2 != 200 || m2["resumed"] != true || m2["ticket_spent"] != false {
		t.Fatalf("resuming an active run should not spend a ticket: %d %v", code2, m2)
	}
	_ = e.db.QueryRow(`SELECT tickets FROM game_player_tickets WHERE player_id=?`, pid).Scan(&tickets)
	if tickets != 24 {
		t.Fatalf("resume must not change the ticket balance, got %d", tickets)
	}

	// An agent token (not a player token) must be refused -- same forgery-separation every other
	// player-self-service endpoint in this file enforces.
	botTok := e.agentToken(t, "deadweight.tickets.write")
	if c, _, _ := e.do("POST", "/api/v1/games/deadweight/draft-run/start", botTok, nil); c != 403 {
		t.Errorf("agent-token draft-run/start should be refused: %d", c)
	}
}

func TestUncappedDraftRun_InsufficientTicketsRefused(t *testing.T) {
	e := newGameEnv(t)
	pid, _, tok := e.register(t, "deadweight", "Ada")
	if _, err := e.db.Exec(`UPDATE game_player_tickets SET tickets = 0 WHERE player_id=?`, pid); err != nil {
		t.Fatal(err)
	}
	code, _ := draftRunStartReq(e, t, tok)
	if code != http.StatusPaymentRequired {
		t.Fatalf("expected 402 with 0 tickets, got %d", code)
	}
}

func TestUncappedDraftRun_NoWinCapEndsStrictlyAtThreeLosses(t *testing.T) {
	inGrandfatherWindow(t)
	e := newGameEnv(t)
	pid0, _, tok0 := e.register(t, "deadweight", "Ada")
	pid1, _, _ := e.register(t, "deadweight", "Bob")
	if code, _ := draftRunStartReq(e, t, tok0); code != 200 {
		t.Fatal("start run for pid0")
	}

	serverTok := e.agentToken(t, "deadweight.match.write")
	report := func(matchID int64, winner int) int {
		body := map[string]any{
			"match_id": matchID, "seed": matchID, "seat0_player_id": pid0, "seat1_player_id": pid1,
			"winner": winner, "rounds": 5, "reason": "hull", "mode": 2,
		}
		code, _, _ := e.do("POST", "/api/v1/games/deadweight/match-result", serverTok, body)
		return code
	}

	// pid0 racks up 12 wins (well past any Hearthstone-style 12-win cap) with no cap enforced.
	for i := int64(1); i <= 12; i++ {
		if c := report(i, 0); c != 200 {
			t.Fatalf("match %d report: %d", i, c)
		}
	}
	var wins, losses, active int
	_ = e.db.QueryRow(`SELECT wins, losses, active FROM game_draft_runs WHERE player_id=?`, pid0).Scan(&wins, &losses, &active)
	if wins != 12 || losses != 0 || active != 1 {
		t.Fatalf("expected 12 wins, 0 losses, still active: wins=%d losses=%d active=%d", wins, losses, active)
	}

	// 3 losses in a row end the run and post the final win count to the leaderboard.
	for i := int64(13); i <= 15; i++ {
		if c := report(i, 1); c != 200 { // seat1 (pid1) wins -> pid0 takes a loss
			t.Fatalf("match %d report: %d", i, c)
		}
	}
	_ = e.db.QueryRow(`SELECT wins, losses, active FROM game_draft_runs WHERE player_id=?`, pid0).Scan(&wins, &losses, &active)
	if wins != 0 || losses != 0 || active != 0 {
		t.Fatalf("run should be wiped after 3 losses: wins=%d losses=%d active=%d", wins, losses, active)
	}

	code, _, raw := e.do("GET", "/api/v1/games/deadweight/draft-runs/leaderboard", "", nil)
	if code != 200 {
		t.Fatalf("leaderboard: %d %s", code, raw)
	}
	arr := m2arr(t, raw)
	if len(arr) != 1 || arr[0]["wins"].(float64) != 12 || arr[0]["player_id"] != pid0 {
		t.Fatalf("expected one leaderboard entry with 12 wins for pid0: %v", arr)
	}

	// S510: the auto-end cash-out actually grants tickets now -- 12 wins is the 10-14 band
	// (+3 tickets). Started with 25 (tier_alpha), spent 1 to start, so 24 before cash-out.
	var tickets int
	_ = e.db.QueryRow(`SELECT tickets FROM game_player_tickets WHERE player_id=?`, pid0).Scan(&tickets)
	if tickets != 27 {
		t.Fatalf("expected 24+3=27 tickets after a 12-win cash-out, got %d", tickets)
	}

	// A fresh run needs a fresh ticket -- the row still exists (active=0) but that's not an
	// active run, so the next start spends a new ticket rather than resuming for free.
	code2, m2r := draftRunStartReq(e, t, tok0)
	if code2 != 200 || m2r["resumed"] != false || m2r["ticket_spent"] != true {
		t.Fatalf("starting a new run after the previous one ended should spend a fresh ticket: %d %v", code2, m2r)
	}
}

// TestDraftRunReward_MatchesFounderTable -- S510 "Cash-Out Logic": every explicit band the
// founder gave, plus the named 25+ scaling formula, checked end-to-end through the real abort
// endpoint (an external test package can't reach the unexported draftRunReward directly, and
// going through the real HTTP path is the stronger check anyway).
func TestDraftRunReward_MatchesFounderTable(t *testing.T) {
	inGrandfatherWindow(t)
	cases := []struct{ wins, want int }{
		{0, 0}, {5, 0}, {6, 1}, {9, 1}, {10, 3}, {14, 3}, {15, 8}, {19, 8}, {20, 13}, {24, 13}, {25, 18},
	}
	e := newGameEnv(t)
	serverTok := e.agentToken(t, "deadweight.match.write")
	pidBot, _, _ := e.register(t, "deadweight", "Bot")
	var matchID int64
	for _, c := range cases {
		// register()'s own anti-abuse cap (maxSignupsPerIPPerDay new accounts / IP / 24h, all real
		// requests in this test share httptest's blank RemoteAddr) would otherwise refuse this
		// table test's own 11 registrations -- clear the log between them since that's not what
		// this test covers.
		_, _ = e.db.Exec(`DELETE FROM game_signup_log`)
		seat0, _, tok := e.register(t, "deadweight", fmt.Sprintf("P%d", c.wins))
		if code, _ := draftRunStartReq(e, t, tok); code != 200 {
			t.Fatalf("wins=%d: start run", c.wins)
		}
		for i := 0; i < c.wins; i++ {
			matchID++
			body := map[string]any{"match_id": matchID, "seed": matchID, "seat0_player_id": seat0, "seat1_player_id": pidBot, "winner": 0, "rounds": 5, "reason": "hull", "mode": 2}
			if code, _, raw := e.do("POST", "/api/v1/games/deadweight/match-result", serverTok, body); code != 200 {
				t.Fatalf("wins=%d win %d: report %d %s", c.wins, i, code, raw)
			}
		}
		if c.wins == 0 {
			// A 0-win/0-loss abort is a never-played run and refunds the entry ticket (40a3d56);
			// the table's 0-win band means "played and lost without a win", so record one loss.
			matchID++
			body := map[string]any{"match_id": matchID, "seed": matchID, "seat0_player_id": seat0, "seat1_player_id": pidBot, "winner": 1, "rounds": 5, "reason": "hull", "mode": 2}
			if code, _, raw := e.do("POST", "/api/v1/games/deadweight/match-result", serverTok, body); code != 200 {
				t.Fatalf("wins=0 loss: report %d %s", code, raw)
			}
		}
		code, m, raw := e.do("POST", "/api/v1/games/deadweight/draft-run/abort", tok, nil)
		if code != 200 {
			t.Fatalf("wins=%d: abort %d %s", c.wins, code, raw)
		}
		if got := int(m["tickets_granted"].(float64)); got != c.want {
			t.Errorf("wins=%d: tickets_granted = %d, want %d", c.wins, got, c.want)
		}
	}
}

// TestDraftRun_SaveDeckStateAndAbort -- S510: the real Draft Hub path (draft finished -> deck
// saved -> boot-time resume reads it back -> voluntary Abort & Extract cashes out early, before
// the 3rd loss, at whatever win count the run holds).
func TestDraftRun_SaveDeckStateAndAbort(t *testing.T) {
	inGrandfatherWindow(t)
	e := newGameEnv(t)
	pid, _, tok := e.register(t, "deadweight", "Ada") // 25 tickets (tier_alpha)

	// No active run yet.
	code, m, raw := e.do("GET", "/api/v1/games/deadweight/draft-run", tok, nil)
	if code != 200 || m["active"] != false {
		t.Fatalf("expected inactive state pre-start: %d %s", code, raw)
	}

	if code, _ := draftRunStartReq(e, t, tok); code != 200 {
		t.Fatal("start run")
	}

	deck := []int{1, 2, 3, 4, 5}
	if code, _, raw := e.do("POST", "/api/v1/games/deadweight/draft-run/deck", tok, map[string]any{"deck": deck}); code != 200 {
		t.Fatalf("save deck: %d %s", code, raw)
	}

	code, m, raw = e.do("GET", "/api/v1/games/deadweight/draft-run", tok, nil)
	if code != 200 || m["active"] != true {
		t.Fatalf("expected active state after start: %d %s", code, raw)
	}
	gotDeck := m["deck"].([]any)
	if len(gotDeck) != len(deck) {
		t.Fatalf("expected saved deck to round-trip, got %v", m["deck"])
	}

	// Win 7 (lands in the 6-9 band, +1 ticket), then bail out voluntarily rather than risk the
	// 3rd loss.
	serverTok := e.agentToken(t, "deadweight.match.write")
	pid2, _, _ := e.register(t, "deadweight", "Bob")
	for i := int64(1); i <= 7; i++ {
		body := map[string]any{"match_id": i, "seed": i, "seat0_player_id": pid, "seat1_player_id": pid2, "winner": 0, "rounds": 5, "reason": "hull", "mode": 2}
		if c, _, _ := e.do("POST", "/api/v1/games/deadweight/match-result", serverTok, body); c != 200 {
			t.Fatalf("match %d report: %d", i, c)
		}
	}
	code, m, raw = e.do("POST", "/api/v1/games/deadweight/draft-run/abort", tok, nil)
	if code != 200 {
		t.Fatalf("abort: %d %s", code, raw)
	}
	if m["wins"].(float64) != 7 || m["tickets_granted"].(float64) != 1 {
		t.Fatalf("expected 7 wins / +1 ticket, got %v", m)
	}
	// Started with 25, spent 1 on the run (24), gained 1 back on abort (25).
	if m["tickets"].(float64) != 25 {
		t.Fatalf("expected balance back to 25, got %v", m)
	}

	// Run is gone -- a second abort must refuse, and state must read back inactive with no deck.
	if code, _, _ := e.do("POST", "/api/v1/games/deadweight/draft-run/abort", tok, nil); code != 400 {
		t.Fatalf("second abort should refuse: %d", code)
	}
	code, m, raw = e.do("GET", "/api/v1/games/deadweight/draft-run", tok, nil)
	if code != 200 || m["active"] != false || len(m["deck"].([]any)) != 0 {
		t.Fatalf("expected inactive/empty-deck state after abort: %d %s", code, raw)
	}

	// Agent token must be refused on every draft-run/* self-service route.
	botTok := e.agentToken(t, "deadweight.tickets.write")
	if c, _, _ := e.do("GET", "/api/v1/games/deadweight/draft-run", botTok, nil); c != 403 {
		t.Errorf("agent-token draft-run state should be refused: %d", c)
	}
	if c, _, _ := e.do("POST", "/api/v1/games/deadweight/draft-run/deck", botTok, map[string]any{"deck": deck}); c != 403 {
		t.Errorf("agent-token save-deck should be refused: %d", c)
	}
	if c, _, _ := e.do("POST", "/api/v1/games/deadweight/draft-run/abort", botTok, nil); c != 403 {
		t.Errorf("agent-token abort should be refused: %d", c)
	}
}

func m2arr(t *testing.T, raw []byte) []map[string]any {
	t.Helper()
	var arr []map[string]any
	if err := json.Unmarshal(raw, &arr); err != nil {
		t.Fatalf("expected a JSON array: %v (%s)", err, raw)
	}
	return arr
}

// A guest upgrades in place with an IDUNA SSO identity (guest-link-sso): same player_id kept, and
// a later sso-exchange with that identity resolves to the guest's account. An SSO identity that
// already owns a game account is refused (409, no merge).
func TestGuestLinkSSO_UpgradesGuestInPlace(t *testing.T) {
	e := newGameEnv(t)
	pid, _, guestTok := e.register(t, "deadweight", "Gary")
	emailAuth := &handlers.PlayerEmailAuthHandler{DB: e.db, Keys: e.keys, Issuer: "test"}
	regResp := doEmailAuth(emailAuth, "/api/v1/auth/email/register",
		`{"email":"linkme@example.com","password":"correcthorsebattery"}`)
	if regResp.Code != http.StatusOK {
		t.Fatalf("SSO register: %d %s", regResp.Code, regResp.Body.String())
	}
	var sso struct {
		Token    string `json:"token"`
		PlayerID string `json:"player_id"`
	}
	if err := json.Unmarshal(regResp.Body.Bytes(), &sso); err != nil {
		t.Fatal(err)
	}
	code, m, raw := e.do("POST", "/api/v1/games/deadweight/guest-link-sso", guestTok, map[string]string{"sso_token": sso.Token})
	if code != 200 || m["player_id"] != pid {
		t.Fatalf("guest-link-sso: %d %s (want player_id %s)", code, raw, pid)
	}
	code, m, raw = e.do("POST", "/api/v1/games/deadweight/sso-exchange", sso.Token, nil)
	if code != 200 || m["player_id"] != pid {
		t.Fatalf("sso-exchange after link: %d %s (want player_id %s)", code, raw, pid)
	}
	// A second guest cannot claim the same SSO identity.
	_, _, otherTok := e.register(t, "deadweight", "Other")
	if code, _, raw := e.do("POST", "/api/v1/games/deadweight/guest-link-sso", otherTok, map[string]string{"sso_token": sso.Token}); code != 409 {
		t.Fatalf("second link should be 409, got %d %s", code, raw)
	}
}

// inGrandfatherWindow moves grandfatherCutoff a year past now for one test, so register() still
// grants the Protofounder 25-ticket cap. These tests were written while every new account got 25;
// once the real cutoff (2026-09-30) passed they began failing on the date alone.
func inGrandfatherWindow(t *testing.T) {
	t.Helper()
	t.Cleanup(handlers.SetGrandfatherCutoffForTest(time.Now().AddDate(1, 0, 0)))
}

// A registry-only game (gfd: a checkpoint registry, no PlayPerm) has no player accounts: every player route is 404, so no
// guest token with an empty permission can ever be minted for it.
func TestGameOnline_RegistryOnlyGameHasNoPlayerRoutes(t *testing.T) {
	e := newGameEnv(t)
	if games.Registry["gfd"].PlayPerm != "" {
		t.Skip("gfd has player accounts now")
	}
	for _, path := range []string{"/api/v1/games/gfd/guest-register", "/api/v1/games/gfd/guest-login", "/api/v1/games/gfd/steam-login"} {
		if c, _, raw := e.do("POST", path, "", map[string]string{"display_name": "x"}); c != 404 {
			t.Errorf("%s: %d %s", path, c, raw)
		}
	}
}
