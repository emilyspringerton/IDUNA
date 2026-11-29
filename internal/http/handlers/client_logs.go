// client_logs.go: POST /api/v1/client-logs -- crash and diagnostic reports from native clients
// (the SHANKPIT_OG Android app first) land in the unified log, with no human in the loop.
//
// Deliberately public and credential-free: an APK cannot keep a secret, so shipping the HEC token in
// one would hand it to everybody. Instead this endpoint is narrow: it only ever APPENDS an event of type
// "client.log", capped in size, rate limited per client address and globally, with the app name
// restricted to a safe charset. Everything in the body is untrusted text from the internet; it is stored
// as data and never interpreted. Read it back with the usual search (logs.read):
//   GET /services/search/jobs?search=type=client.log source=shankpit_og
package handlers

import (
	"encoding/json"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"iduna/internal/userlog"
)

const (
	clientLogMaxBody   = 128 << 10 // whole request
	clientLogMaxField  = 96 << 10  // the log text itself
	clientLogPerIP     = 12        // reports per window per client address
	clientLogGlobal    = 600       // reports per window overall
	clientLogWindow    = time.Hour
	clientLogEventType = "client.log"
)

var clientLogAppRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,39}$`)

// ClientLogsHandler serves the public client log intake.
type ClientLogsHandler struct {
	Store userlog.EventLog
	Now   func() time.Time // test seam; nil = time.Now

	mu     sync.Mutex
	perIP  map[string][]time.Time
	global []time.Time
}

type clientLogReport struct {
	App     string `json:"app"`
	Version string `json:"version"`
	Kind    string `json:"kind"`   // crash | startup_failure | diag
	Device  string `json:"device"` // model/OS, free text
	Log     string `json:"log"`    // logcat tail, backtrace, dlerror ...
}

func (h *ClientLogsHandler) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

func clientAddr(r *http.Request) string {
	if v := r.Header.Get("CF-Connecting-IP"); v != "" {
		return v
	}
	if v := r.Header.Get("X-Forwarded-For"); v != "" {
		return strings.TrimSpace(strings.Split(v, ",")[0])
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// allow records one report against both limits and says whether it fits.
func (h *ClientLogsHandler) allow(addr string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	cut := now.Add(-clientLogWindow)
	trim := func(in []time.Time) []time.Time {
		i := 0
		for i < len(in) && in[i].Before(cut) {
			i++
		}
		return in[i:]
	}
	if h.perIP == nil {
		h.perIP = map[string][]time.Time{}
	}
	h.global = trim(h.global)
	ip := trim(h.perIP[addr])
	if len(h.global) >= clientLogGlobal || len(ip) >= clientLogPerIP {
		h.perIP[addr] = ip
		return false
	}
	h.global = append(h.global, now)
	h.perIP[addr] = append(ip, now)
	if len(h.perIP) > 5000 { // bound memory: drop idle addresses
		for k, v := range h.perIP {
			if len(trim(v)) == 0 {
				delete(h.perIP, k)
			}
		}
	}
	return true
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// Handle implements POST /api/v1/client-logs.
func (h *ClientLogsHandler) Handle(w http.ResponseWriter, r *http.Request) {
	if !h.allow(clientAddr(r)) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"code": "RATE_LIMITED", "message": "too many reports"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, clientLogMaxBody)
	var rep clientLogReport
	if err := json.NewDecoder(r.Body).Decode(&rep); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": "BAD_REQUEST", "message": "invalid json or too large"})
		return
	}
	if !clientLogAppRE.MatchString(rep.App) || rep.Log == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": "BAD_REQUEST", "message": "app (a-z0-9_.-) and log required"})
		return
	}
	switch rep.Kind {
	case "crash", "startup_failure", "diag":
	default:
		rep.Kind = "diag"
	}
	data, _ := json.Marshal(map[string]any{
		"kind":    rep.Kind,
		"version": clip(rep.Version, 64),
		"device":  clip(rep.Device, 200),
		"log":     clip(rep.Log, clientLogMaxField),
	})
	if _, err := h.Store.Append(r.Context(), userlog.Event{
		ID:         uuid.NewString(),
		Type:       clientLogEventType,
		Source:     rep.App,
		OccurredAt: h.now().UTC(),
		IngestedAt: h.now().UTC(),
		Data:       data,
	}); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"code": "INTERNAL", "message": "could not store report"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
