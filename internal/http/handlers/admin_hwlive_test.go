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
}

func (f *hwliveFake) Run(_ context.Context, verb string, stdin []byte) ([]byte, error) {
	f.verbs = append(f.verbs, verb)
	f.stdin = append(f.stdin, string(stdin))
	switch verb {
	case "start":
		f.live = true
	case "stop":
		f.live = false
	}
	st := "inactive"
	if f.live {
		st = "active"
	}
	return []byte(`{"stream":"` + st + `","gui":"active","display":"active","relay":"inactive","key_set":true,"key_hint":"…DEFg","since":"Tue"}`), nil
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
