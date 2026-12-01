package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"iduna/internal/hwlive"
)

type hwliveFake struct {
	verbs []string
	stdin []string
	live  bool
	audio string
}

func (f *hwliveFake) Run(_ context.Context, verb string, stdin []byte) ([]byte, error) {
	f.verbs = append(f.verbs, verb)
	f.stdin = append(f.stdin, string(stdin))
	switch verb {
	case "start":
		f.live = true
	case "stop":
		f.live = false
	case "audio game":
		f.audio = "game"
	case "audio mixforge":
		f.audio = "mixforge"
	}
	st := "inactive"
	if f.live {
		st = "active"
	}
	return []byte(`{"stream":"` + st + `","gui":"active","display":"active","relay":"inactive","key_set":true,"key_hint":"…DEFg","since":"Tue","audio":"` + f.audio + `"}`), nil
}

func hwliveAdmin(f *hwliveFake) *AdminHandler {
	h := &AdminHandler{}
	if f != nil {
		h.HWLive = &hwlive.Client{R: f}
	}
	h.Init()
	return h
}

func TestHWLivePageNotConfigured(t *testing.T) {
	rec := httptest.NewRecorder()
	hwliveAdmin(nil).ServeHTTP(rec, httptest.NewRequest("GET", "/admin/hwlive", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Not configured") {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	hwliveAdmin(nil).ServeHTTP(rec, httptest.NewRequest("POST", "/admin/hwlive/start", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("start unconfigured: %d", rec.Code)
	}
}

func TestHWLiveKeyStartStop(t *testing.T) {
	f := &hwliveFake{}
	h := hwliveAdmin(f)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/admin/hwlive", nil))
	body := rec.Body.String()
	if !strings.Contains(body, "OFFLINE") || !strings.Contains(body, "…DEFg") || !strings.Contains(body, "Stream on") {
		t.Fatalf("page: %s", body)
	}
	if !strings.Contains(body, `href="/admin/hwlive"`) {
		t.Fatal("no menu link")
	}

	req := httptest.NewRequest("POST", "/admin/hwlive/key", strings.NewReader(url.Values{"key": {"live_123456_abcDEFg"}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || f.stdin[len(f.stdin)-1] != "live_123456_abcDEFg\n" {
		t.Fatalf("key: %d %v", rec.Code, f.stdin)
	}
	if strings.Contains(rec.Header().Get("Location"), "live_123456") {
		t.Fatal("the key leaked into the redirect")
	}

	for _, a := range []string{"start", "stop"} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", "/admin/hwlive/"+a, nil))
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("%s: %d", a, rec.Code)
		}
	}
	if f.live {
		t.Fatal("still live after stop")
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/admin/hwlive/reboot", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown action: %d", rec.Code)
	}
}

func TestHWLiveAudioToggle(t *testing.T) {
	f := &hwliveFake{}
	h := hwliveAdmin(f)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/admin/hwlive", nil))
	if b := rec.Body.String(); !strings.Contains(b, "Stream audio") || !strings.Contains(b, "MIXFORGE overrides the game") {
		t.Fatalf("page: %s", b)
	}
	post := func(mode string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/admin/hwlive/audio", strings.NewReader(url.Values{"mode": {mode}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := post("mixforge"); rec.Code != http.StatusSeeOther || f.verbs[len(f.verbs)-1] != "audio mixforge" || !strings.Contains(rec.Header().Get("Location"), "msg=") {
		t.Fatalf("mixforge: %d %v %s", rec.Code, f.verbs, rec.Header().Get("Location"))
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/admin/hwlive", nil))
	if b := rec.Body.String(); !strings.Contains(b, "Game audio back on") {
		t.Fatalf("after mixforge, the page offers the game back: %s", b)
	}
	n := len(f.verbs)
	if rec := post("reboot"); rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "err=") || len(f.verbs) != n {
		t.Fatalf("a bad mode reaches no box: %d %v", rec.Code, f.verbs)
	}
	if rec := post("game"); f.verbs[len(f.verbs)-1] != "audio game" {
		t.Fatalf("game: %d %v", rec.Code, f.verbs)
	}
}
