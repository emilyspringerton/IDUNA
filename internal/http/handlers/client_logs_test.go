package handlers_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"iduna/internal/auth/jwt"
)

func postClientLog(mux *http.ServeMux, body, ip string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/client-logs", bytes.NewBufferString(body))
	req.Header.Set("CF-Connecting-IP", ip)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	return rr
}

func TestClientLogsStoresCrashWithoutCredentials(t *testing.T) {
	keys, _ := jwt.GenerateKeys()
	mux, store := newLogsMux(t, keys, "")
	rr := postClientLog(mux, `{"app":"shankpit_og","version":"1","kind":"crash","device":"Pixel","log":"SIGSEGV at 0x0"}`, "1.1.1.1")
	if rr.Code != 200 {
		t.Fatalf("want 200 got %d %s", rr.Code, rr.Body)
	}
	recs, _ := store.ReadFrom(t.Context(), 0, 10)
	if len(recs) != 1 || recs[0].Event.Type != "client.log" || recs[0].Event.Source != "shankpit_og" ||
		!strings.Contains(string(recs[0].Event.Data), "SIGSEGV") {
		t.Fatalf("unexpected store: %+v", recs)
	}
}

func TestClientLogsRejectsBadInput(t *testing.T) {
	keys, _ := jwt.GenerateKeys()
	mux, _ := newLogsMux(t, keys, "")
	for _, b := range []string{`{`, `{"app":"Bad App","log":"x"}`, `{"app":"ok","log":""}`,
		`{"app":"ok","log":"` + strings.Repeat("a", 200<<10) + `"}`} {
		if rr := postClientLog(mux, b, "2.2.2.2"); rr.Code != 400 {
			t.Errorf("body %.30q: want 400 got %d", b, rr.Code)
		}
	}
}

func TestClientLogsRateLimitsPerAddress(t *testing.T) {
	keys, _ := jwt.GenerateKeys()
	mux, _ := newLogsMux(t, keys, "")
	ok, limited := 0, 0
	for i := 0; i < 20; i++ {
		switch postClientLog(mux, `{"app":"x","log":"y"}`, "3.3.3.3").Code {
		case 200:
			ok++
		case 429:
			limited++
		}
	}
	if ok != 12 || limited != 8 {
		t.Fatalf("ok=%d limited=%d", ok, limited)
	}
	if rr := postClientLog(mux, `{"app":"x","log":"y"}`, "4.4.4.4"); rr.Code != 200 {
		t.Fatalf("other address must not be limited: %d", rr.Code)
	}
}
