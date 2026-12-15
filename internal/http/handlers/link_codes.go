package handlers

// link_codes.go -- copy-paste sign-in codes, for games that cannot take part in the redirect SSO flow (founder real-time 2026-12-15:
// "for the games on wotan we want to make them work on itch.io ... update to iduna to work for copy paste codes for login so the iam
// works for itch").
//
// A WOTAN game signs in by sending the browser to IDUNA's login page and reading the token off the URL fragment on the way back
// (sso_login.go). A game on itch.io runs in an iframe on itch's own domain: it cannot be redirected away and back, and its origin is not
// one IDUNA would redirect a token to. So the player signs in on IDUNA itself, in a tab of their own, and carries a short code across:
//
//   GET  /api/v1/auth/link                the page: signs the player in (IDUNA's own login page, or the session this browser already
//                                         has on IDUNA's origin), then shows a one-time code to copy, e.g. "K7QM-2XWD"
//   POST /api/v1/auth/link-codes          bearer = the player's IDUNA token -> {code, expires_in}: mint a code for that identity
//   POST /api/v1/auth/link-codes/redeem   {code} -> {token, player_id, display_name}: the game trades the code for the same
//                                         generic SSO token the redirect flow hands back, so everything downstream is unchanged
//
// A code is 8 characters from the claim-code alphabet (no 0/O/1/I), works once, for ten minutes; only its SHA-256 is stored. Redeeming
// is rate-limited per IP (the code space is 32^8, about 10^12, and a code lives ten minutes). An agent token cannot mint one, and a
// disabled account cannot redeem one.

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"html/template"
	"net/http"
	"strings"
	"time"

	authjwt "iduna/internal/auth/jwt"
	"iduna/internal/util"
)

// LinkCodeTTL is how long a code can be redeemed for.
const LinkCodeTTL = 10 * time.Minute

type LinkCodeHandler struct {
	DB      *sql.DB
	Keys    *authjwt.Keys
	Email   *PlayerEmailAuthHandler // issues the token, exactly as an email login does
	Redeem  *util.WindowRateLimiter // per IP; nil = no limit (tests)
	MintLim *util.WindowRateLimiter // per player; nil = no limit
	Now     func() time.Time
}

func (h *LinkCodeHandler) now() time.Time {
	if h.Now != nil {
		return h.Now().UTC()
	}
	return time.Now().UTC()
}

func (h *LinkCodeHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/api/v1/auth/link" && r.Method == http.MethodGet:
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Frame-Options", "DENY") // a sign-in page is never framed
		_ = linkPageTemplate.Execute(w, nil)
	case r.URL.Path == "/api/v1/auth/link-codes" && r.Method == http.MethodPost:
		h.mint(w, r)
	case r.URL.Path == "/api/v1/auth/link-codes/redeem" && r.Method == http.MethodPost:
		h.redeem(w, r)
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	}
}

// NormalizeLinkCode upper-cases a pasted code and drops everything that is not a code character (spaces, the dash, a stray quote).
func NormalizeLinkCode(s string) string {
	var b strings.Builder
	for _, c := range strings.ToUpper(s) {
		if strings.ContainsRune(claimCodeAlphabet, c) {
			b.WriteRune(c)
		}
	}
	return b.String()
}

func linkCodeHash(norm string) string {
	sum := sha256.Sum256([]byte("iduna-link-code:" + norm))
	return hex.EncodeToString(sum[:])
}

func newLinkCode() (display, norm string, err error) {
	buf := make([]byte, 8)
	if _, err = rand.Read(buf); err != nil {
		return "", "", err
	}
	var b strings.Builder
	for _, v := range buf {
		b.WriteByte(claimCodeAlphabet[int(v)%len(claimCodeAlphabet)]) // 256 = 8 x 32: no bias
	}
	norm = b.String()
	return norm[:4] + "-" + norm[4:], norm, nil
}

func (h *LinkCodeHandler) mint(w http.ResponseWriter, r *http.Request) {
	ah := r.Header.Get("Authorization")
	if !strings.HasPrefix(ah, "Bearer ") {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "sign in first", "code": "no_token"})
		return
	}
	claims, err := authjwt.Verify(h.Keys, strings.TrimPrefix(ah, "Bearer "))
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "your sign-in has expired; sign in again", "code": "bad_token"})
		return
	}
	if name, _ := claims["agent_name"].(string); name != "" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "an agent cannot sign a game in", "code": "agent_token"})
		return
	}
	pid, _ := claims["player_id"].(string) // a game token
	if pid == "" {
		pid, _ = claims["sub"].(string) // the generic SSO token
	}
	var exists int
	if pid == "" || h.DB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM players WHERE player_id=?`, pid).Scan(&exists) != nil || exists == 0 {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "this sign-in is not a player account", "code": "no_player"})
		return
	}
	now := h.now()
	if h.MintLim != nil && !h.MintLim.Allow(pid, now) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many codes; wait a minute", "code": "rate_limited"})
		return
	}
	display, norm, err := newLinkCode()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not make a code"})
		return
	}
	if _, err := h.DB.ExecContext(r.Context(),
		`INSERT INTO link_codes (code_hash, player_id, created_at, expires_at) VALUES (?, ?, ?, ?)`,
		linkCodeHash(norm), pid, now.Format(time.RFC3339), now.Add(LinkCodeTTL).Format(time.RFC3339)); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not save the code"})
		return
	}
	_, _ = h.DB.ExecContext(r.Context(), `DELETE FROM link_codes WHERE expires_at < ?`, now.Add(-24*time.Hour).Format(time.RFC3339))
	writeJSON(w, http.StatusOK, map[string]any{"code": display, "expires_in": int(LinkCodeTTL.Seconds())})
}

func (h *LinkCodeHandler) redeem(w http.ResponseWriter, r *http.Request) {
	now := h.now()
	if h.Redeem != nil && !h.Redeem.Allow(clientIP(r), now) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many tries; wait a minute", "code": "rate_limited"})
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	norm := NormalizeLinkCode(req.Code)
	if len(norm) != 8 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a sign-in code is 8 letters and numbers", "code": "invalid_code_format"})
		return
	}
	hash := linkCodeHash(norm)
	// spend it first: one UPDATE, so two games racing on one code cannot both win
	res, err := h.DB.ExecContext(r.Context(),
		`UPDATE link_codes SET used_at=? WHERE code_hash=? AND used_at IS NULL AND expires_at > ?`,
		now.Format(time.RFC3339), hash, now.Format(time.RFC3339))
	if n, _ := res.RowsAffected(); err != nil || n != 1 {
		// unknown, used and expired are deliberately the same answer
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "that code has expired or was already used; get a new one", "code": "code_unavailable"})
		return
	}
	var pid, name string
	var email, game, disabled sql.NullString
	err = h.DB.QueryRowContext(r.Context(),
		`SELECT p.player_id, p.display_name, pc.email, p.game, p.disabled_at FROM link_codes lc
		 JOIN players p ON p.player_id = lc.player_id
		 LEFT JOIN player_credentials pc ON pc.player_id = p.player_id
		 WHERE lc.code_hash=?`, hash).Scan(&pid, &name, &email, &game, &disabled)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "that code has expired or was already used; get a new one", "code": "code_unavailable"})
		return
	}
	if disabled.Valid {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "this account has been disabled", "code": "disabled"})
		return
	}
	token, err := h.Email.issueJWT(pid, name, email.String, game.String)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "JWT signing failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"token": token, "player_id": pid, "display_name": name})
}

// The page. IDUNA's own look (cream, gold, Cormorant Garamond over Spectral, like the login page). Everything it does is in the script:
// with a token in hand (just back from the login page, or this browser's remembered IDUNA session) it mints a code and shows it;
// otherwise it offers to sign in, sending the login page back here.
var linkPageTemplate = template.Must(template.New("link").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Sign a game in - IDUNA</title>
<link rel="preconnect" href="https://fonts.googleapis.com">
<link href="https://fonts.googleapis.com/css2?family=Cormorant+Garamond:wght@500;600&family=Spectral:wght@400;500&display=swap" rel="stylesheet">
<style>
  :root { --paper:#f6f0e2; --ink:#2b2418; --muted:#7a6c55; --gold:#b08a3e; --line:#d9c79f; }
  * { box-sizing:border-box; }
  body { margin:0; min-height:100vh; display:flex; align-items:center; justify-content:center; background:var(--paper);
         color:var(--ink); font-family:Spectral, Georgia, serif; padding:24px; }
  .card { width:100%; max-width:460px; border:1px solid var(--line); background:#fffaf0; padding:36px 32px; text-align:center;
          box-shadow:0 1px 0 var(--line), 0 18px 40px rgba(60,45,20,.08); }
  .eyebrow { letter-spacing:.32em; text-transform:uppercase; font-size:11px; color:var(--gold); margin:0 0 10px; }
  h1 { font-family:"Cormorant Garamond", Georgia, serif; font-weight:600; font-size:32px; margin:0 0 12px; }
  p { color:var(--muted); line-height:1.55; margin:0 0 18px; }
  .code { font-family:ui-monospace, Menlo, Consolas, monospace; font-size:40px; letter-spacing:.14em; color:var(--ink);
          border:1px solid var(--gold); padding:16px 10px; margin:6px 0 16px; background:#fff; user-select:all; }
  button, a.btn { display:inline-block; font:inherit; font-size:15px; padding:11px 22px; border:1px solid var(--gold); background:var(--gold);
          color:#fff; cursor:pointer; text-decoration:none; margin:4px; }
  button.quiet { background:transparent; color:var(--gold); }
  .hidden { display:none; }
  .err { color:#9b3b2a; }
  .small { font-size:13px; }
</style></head><body>
<main class="card">
  <p class="eyebrow">IDUNA</p>
  <h1>Sign a game in</h1>
  <section id="signin" class="hidden">
    <p>Sign in to IDUNA here, then copy the code into the game.</p>
    <a class="btn" id="signin-link" href="#">Sign in</a>
  </section>
  <section id="working"><p>One moment...</p></section>
  <section id="shown" class="hidden">
    <p>Copy this code into the game. It works once, for ten minutes.</p>
    <div class="code" id="code"></div>
    <button id="copy">Copy</button><button class="quiet" id="again">New code</button>
    <p class="small" id="who"></p>
    <p class="small"><a href="#" id="switch">Not you? Use another account</a></p>
  </section>
  <p class="err hidden" id="err"></p>
</main>
<script>
(function () {
  var SESSION_KEY = 'iduna_sso_session'; // the login page's own remembered session on this origin (sso_login.go)
  var here = location.origin + location.pathname;
  function show(id) { ['signin', 'working', 'shown'].forEach(function (s) { document.getElementById(s).className = s === id ? '' : 'hidden'; }); }
  function fail(msg) { var e = document.getElementById('err'); e.textContent = msg; e.className = 'err'; }
  function loginURL(extra) { return location.origin + '/api/v1/auth/sso/login?redirect_uri=' + encodeURIComponent(here) + (extra || ''); }
  function remembered() {
    try {
      var s = JSON.parse(localStorage.getItem(SESSION_KEY) || 'null');
      if (!s || !s.token) return null;
      var p = JSON.parse(atob(s.token.split('.')[1].replace(/-/g, '+').replace(/_/g, '/')));
      return p.exp * 1000 > Date.now() + 60000 ? s : null;
    } catch (e) { return null; }
  }
  var frag = new URLSearchParams(location.hash.slice(1));
  var session = null;
  if (frag.get('sso_token')) {
    session = { token: frag.get('sso_token'), player_id: frag.get('player_id'), display_name: frag.get('display_name') || '' };
    history.replaceState(null, '', location.pathname + location.search);
  } else {
    session = remembered();
  }
  document.getElementById('signin-link').href = loginURL('');
  document.getElementById('switch').href = loginURL('&logout=1');
  function mint() {
    show('working');
    fetch('/api/v1/auth/link-codes', { method: 'POST', headers: { Authorization: 'Bearer ' + session.token } })
      .then(function (r) { return r.json().then(function (b) { return { ok: r.ok, b: b }; }); })
      .then(function (x) {
        if (!x.ok) {
          if (x.b.code === 'bad_token' || x.b.code === 'no_token') { show('signin'); return; }
          show('signin'); fail(x.b.error || 'Something went wrong.'); return;
        }
        document.getElementById('code').textContent = x.b.code;
        document.getElementById('who').textContent = session.display_name ? 'Signed in as ' + session.display_name + '.' : '';
        show('shown');
      })
      .catch(function () { show('signin'); fail('Could not reach IDUNA. Try again.'); });
  }
  document.getElementById('copy').addEventListener('click', function () {
    var c = document.getElementById('code').textContent, b = this;
    (navigator.clipboard ? navigator.clipboard.writeText(c) : Promise.reject())
      .then(function () { b.textContent = 'Copied'; setTimeout(function () { b.textContent = 'Copy'; }, 1600); })
      .catch(function () { var rg = document.createRange(); rg.selectNodeContents(document.getElementById('code'));
        var sel = getSelection(); sel.removeAllRanges(); sel.addRange(rg); });
  });
  document.getElementById('again').addEventListener('click', mint);
  if (session) mint(); else show('signin');
})();
</script>
</body></html>`))
