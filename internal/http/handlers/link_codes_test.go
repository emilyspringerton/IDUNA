package handlers_test

// Copy-paste sign-in codes (link_codes.go): a game on itch.io signs its player in with a code minted on IDUNA's own page.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	authjwt "iduna/internal/auth/jwt"
	"iduna/internal/http/handlers"
)

func linkEnv(t *testing.T) (*gameEnv, *handlers.LinkCodeHandler, *time.Time) {
	t.Helper()
	e := newGameEnv(t)
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	h := &handlers.LinkCodeHandler{DB: e.db, Keys: e.keys, Email: &handlers.PlayerEmailAuthHandler{DB: e.db, Keys: e.keys, Issuer: "test"},
		Now: func() time.Time { return now }}
	return e, h, &now
}

func linkDo(h http.Handler, path, token string, body any) (int, map[string]any) {
	var rdr *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(http.MethodPost, path, rdr)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	return rec.Code, m
}

func mintCode(t *testing.T, h http.Handler, token string) string {
	t.Helper()
	code, m := linkDo(h, "/api/v1/auth/link-codes", token, nil)
	if code != http.StatusOK {
		t.Fatalf("mint: %d %v", code, m)
	}
	c, _ := m["code"].(string)
	if len(c) != 9 || c[4] != '-' || m["expires_in"] != float64(600) {
		t.Fatalf("mint answer %v: want XXXX-XXXX for 600 s", m)
	}
	return c
}

// The whole round trip: signed in on IDUNA -> a code -> the game pastes it (sloppily) -> the same identity's SSO token, which the
// rest of IDUNA accepts exactly as it accepts one from the redirect flow.
func TestLinkCode_RoundTrip(t *testing.T) {
	e, h, _ := linkEnv(t)
	pid, sso := e.ssoIdentity(t, "itch@example.com")
	code := mintCode(t, h, sso)

	status, m := linkDo(h, "/api/v1/auth/link-codes/redeem", "", map[string]string{"code": "  " + strings.ToLower(strings.ReplaceAll(code, "-", " ")) + "\n"})
	if status != http.StatusOK || m["player_id"] != pid {
		t.Fatalf("redeem: %d %v", status, m)
	}
	claims, err := authjwt.Verify(e.keys, m["token"].(string))
	if err != nil || claims["sub"] != pid || claims["email"] != "itch@example.com" {
		t.Fatalf("the redeemed token is not the player's SSO token: %v %v", claims, err)
	}
	// the token works where an SSO token works: the account overview
	if st, ent, _ := e.doAccount(http.MethodGet, "/api/v1/me/entitlements", m["token"].(string), nil); st != http.StatusOK {
		t.Fatalf("the redeemed token is refused by /me/entitlements: %d %v", st, ent)
	}

	status, m = linkDo(h, "/api/v1/auth/link-codes/redeem", "", map[string]string{"code": code})
	if status != http.StatusUnauthorized || m["code"] != "code_unavailable" {
		t.Fatalf("a second redeem of the same code: %d %v", status, m)
	}
}

func TestLinkCode_ExpiresAfterTenMinutes(t *testing.T) {
	e, h, now := linkEnv(t)
	_, sso := e.ssoIdentity(t, "late@example.com")
	code := mintCode(t, h, sso)
	*now = now.Add(10*time.Minute + time.Second)
	if status, m := linkDo(h, "/api/v1/auth/link-codes/redeem", "", map[string]string{"code": code}); status != http.StatusUnauthorized || m["code"] != "code_unavailable" {
		t.Fatalf("an expired code: %d %v", status, m)
	}
}

func TestLinkCode_Refusals(t *testing.T) {
	e, h, _ := linkEnv(t)
	if status, m := linkDo(h, "/api/v1/auth/link-codes", "", nil); status != http.StatusUnauthorized || m["code"] != "no_token" {
		t.Fatalf("mint without a token: %d %v", status, m)
	}
	if status, m := linkDo(h, "/api/v1/auth/link-codes", "not-a-jwt", nil); status != http.StatusUnauthorized || m["code"] != "bad_token" {
		t.Fatalf("mint with junk: %d %v", status, m)
	}
	if status, m := linkDo(h, "/api/v1/auth/link-codes", e.agentToken(t, "iduna.admin"), nil); status != http.StatusForbidden || m["code"] != "agent_token" {
		t.Fatalf("mint with an agent token: %d %v", status, m)
	}
	if status, m := linkDo(h, "/api/v1/auth/link-codes/redeem", "", map[string]string{"code": "ABC"}); status != http.StatusBadRequest || m["code"] != "invalid_code_format" {
		t.Fatalf("a short code: %d %v", status, m)
	}
	if status, m := linkDo(h, "/api/v1/auth/link-codes/redeem", "", map[string]string{"code": "ZZZZ-ZZZZ"}); status != http.StatusUnauthorized || m["code"] != "code_unavailable" {
		t.Fatalf("a code that was never minted: %d %v", status, m)
	}
	// a disabled account's code does not sign anyone in
	pid, sso := e.ssoIdentity(t, "gone@example.com")
	code := mintCode(t, h, sso)
	if _, err := e.db.Exec(`UPDATE players SET disabled_at=CURRENT_TIMESTAMP WHERE player_id=?`, pid); err != nil {
		t.Fatal(err)
	}
	if status, m := linkDo(h, "/api/v1/auth/link-codes/redeem", "", map[string]string{"code": code}); status != http.StatusForbidden || m["token"] != nil {
		t.Fatalf("a disabled account's code: %d %v", status, m)
	}
}

// Two games racing on one code: exactly one gets the token.
func TestLinkCode_RacedRedeemWinsOnce(t *testing.T) {
	e, h, _ := linkEnv(t)
	_, sso := e.ssoIdentity(t, "race@example.com")
	code := mintCode(t, h, sso)
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if status, _ := linkDo(h, "/api/v1/auth/link-codes/redeem", "", map[string]string{"code": code}); status == http.StatusOK {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("%d redeems won, want 1", wins)
	}
}

// The page is IDUNA's, never framed, and calls the two routes.
func TestLinkCode_Page(t *testing.T) {
	_, h, _ := linkEnv(t)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/link", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || rec.Header().Get("X-Frame-Options") != "DENY" ||
		!strings.Contains(body, "/api/v1/auth/link-codes") || !strings.Contains(body, "/api/v1/auth/sso/login?redirect_uri=") {
		t.Fatalf("link page: %d %q", rec.Code, rec.Header())
	}
}

func TestNormalizeLinkCode(t *testing.T) {
	for in, want := range map[string]string{"k7qm-2xwd": "K7QM2XWD", " K7QM 2XWD ": "K7QM2XWD", "\"K7QM-2XWD\"": "K7QM2XWD", "O0I1": ""} {
		if got := handlers.NormalizeLinkCode(in); got != want {
			t.Errorf("NormalizeLinkCode(%q) = %q, want %q", in, got, want)
		}
	}
}
