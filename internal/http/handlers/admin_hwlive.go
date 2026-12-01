package handlers

// Hammer World Live, step 3: stream on / stream off / the Twitch stream key, in the Back Office.
//
//	GET  /admin/hwlive             status (live/offline, the GUI and display units, the key's last four characters)
//	POST /admin/hwlive/start       start the stream (refused by the box with no key)
//	POST /admin/hwlive/stop        stop it
//	POST /admin/hwlive/key         form field "key": set the stream key (sent to the box on stdin, never stored here)
//	POST /admin/hwlive/clear-key   remove the key (stops the stream)
//
// Everything goes through internal/hwlive (SSH to the game box's forced command hwlive-ctl). With HWLIVE_SSH_* unset the
// page says so and offers nothing. Each action is written to the unified log with the operator, never the key.

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	"iduna/internal/http/middleware"
	"iduna/internal/hwlive"
)

func (h *AdminHandler) hwliveCtx(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), 30*time.Second)
}

func (h *AdminHandler) hwlivePage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.NotFound(w, r)
		return
	}
	data := map[string]any{
		"Title":      "Hammer World Live",
		"Configured": h.HWLive != nil,
		"Msg":        r.URL.Query().Get("msg"),
		"Err":        r.URL.Query().Get("err"),
	}
	if h.HWLive != nil {
		ctx, cancel := h.hwliveCtx(r)
		defer cancel()
		st, err := h.HWLive.Status(ctx)
		if err != nil {
			data["BoxErr"] = err.Error()
		} else {
			data["S"] = st
		}
	}
	renderHTML(w, adminHWLiveTmpl, data)
}

func (h *AdminHandler) hwliveAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	if h.HWLive == nil {
		http.Error(w, "Hammer World Live control is not configured (HWLIVE_SSH_TARGET / _KEY_FILE / _HOST_KEY)", http.StatusServiceUnavailable)
		return
	}
	action := strings.Trim(strings.TrimPrefix(r.URL.Path, "/admin/hwlive/"), "/")
	ctx, cancel := h.hwliveCtx(r)
	defer cancel()
	var (
		st  hwlive.Status
		err error
		msg string
	)
	switch action {
	case "start":
		st, err = h.HWLive.Start(ctx)
		msg = "Stream started."
	case "stop":
		st, err = h.HWLive.Stop(ctx)
		msg = "Stream stopped."
	case "key":
		st, err = h.HWLive.SetKey(ctx, r.FormValue("key"))
		msg = "Stream key saved on the box."
	case "clear-key":
		st, err = h.HWLive.ClearKey(ctx)
		msg = "Stream key removed; the stream is off."
	case "audio":
		st, err = h.HWLive.SetAudio(ctx, r.FormValue("mode"))
		if st.AudioMode() == hwlive.AudioMixforge {
			msg = "Stream audio: MIXFORGE. While a DJ is on air the stream plays the DJ's mix; with no DJ on air the game is heard."
		} else {
			msg = "Stream audio: the game's music and songs."
		}
	default:
		http.NotFound(w, r)
		return
	}
	detail := map[string]any{"action": action, "operator_id": middleware.SubjectFromContext(r.Context()), "ok": err == nil}
	if err == nil {
		detail["stream"] = st.Stream
		detail["key_hint"] = st.KeyHint
		detail["audio"] = st.AudioMode()
	} else {
		detail["error"] = err.Error()
	}
	emitAuthEvent(r.Context(), h.EventLog, "iduna:admin.hwlive."+action, "iduna-admin", detail)
	if err != nil {
		http.Redirect(w, r, "/admin/hwlive?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	if action == "key" && st.Live() {
		msg += " The running stream keeps the old key until you stop and start it."
	}
	http.Redirect(w, r, "/admin/hwlive?msg="+url.QueryEscape(msg), http.StatusSeeOther)
}

var adminHWLiveTmpl = mustParseTmpl("hwlive", `
{{define "body"}}
<h1>Hammer World Live</h1>
<p class="meta" style="margin-bottom:12px">The Twitch Plays stream on the game box (play.okemily.com): Chrome on a virtual display, FFmpeg to Twitch. Step 3 of PARENA ops/hammer_world_live.</p>
{{if .Msg}}<div class="section-card" style="border-color:#8fbf9a">{{.Msg}}</div>{{end}}
{{if .Err}}<div class="section-card" style="border-color:#b85c5c;color:#7a1a1a">{{.Err}}</div>{{end}}
{{if not .Configured}}
<div class="section-card"><p class="empty">Not configured. Set HWLIVE_SSH_TARGET, HWLIVE_SSH_KEY_FILE and HWLIVE_SSH_HOST_KEY in IDUNA's environment; the key must be bound to /usr/local/sbin/hwlive-ctl on the box.</p></div>
{{else if .BoxErr}}
<div class="section-card" style="border-color:#b85c5c"><p>Could not reach the box: <span class="meta">{{.BoxErr}}</span></p></div>
{{else}}
<div class="section-card">
<h2 style="margin-top:0">Stream</h2>
<p style="font-size:18px;margin-bottom:8px">
{{if .S.Live}}<span class="badge badge-active">LIVE</span>{{else}}<span class="badge badge-decommissioned">OFFLINE</span>{{end}}
<span class="meta">hwlive-stream: {{.S.Stream}}{{if .S.Live}} since {{.S.Since}}{{end}}</span></p>
<table style="width:auto">
<tr><td>Game GUI (Chrome)</td><td class="meta">{{.S.GUI}}</td></tr>
<tr><td>Virtual display</td><td class="meta">{{.S.Display}}</td></tr>
<tr><td>Chat relay</td><td class="meta">{{.S.Relay}}</td></tr>
</table>
{{if .S.Live}}
<form method="POST" action="/admin/hwlive/stop" class="inline" onsubmit="return confirm('End the stream?')"><input type="submit" class="danger" value="Stream off"></form>
{{else if .S.KeySet}}
<form method="POST" action="/admin/hwlive/start" class="inline" onsubmit="return confirm('Go live on Twitch now?')"><input type="submit" value="Stream on"></form>
{{else}}
<p class="empty">Set the stream key below before going live.</p>
{{end}}
</div>
<div class="section-card">
<h2 style="margin-top:0">Stream audio</h2>
<p style="margin-bottom:10px">Now: {{if eq .S.AudioMode "mixforge"}}<b>MIXFORGE</b> <span class="meta">the DJ's on-air mix overrides the game while a DJ is on air; with no DJ on air the game is heard</span>{{else}}<b>Game</b> <span class="meta">the zone music and the bard's songs; a DJ is not heard</span>{{end}}</p>
{{if eq .S.AudioMode "mixforge"}}
<form method="POST" action="/admin/hwlive/audio" class="inline"><input type="hidden" name="mode" value="game"><input type="submit" value="Game audio back on"></form>
{{else}}
<form method="POST" action="/admin/hwlive/audio" class="inline"><input type="hidden" name="mode" value="mixforge"><input type="submit" value="MIXFORGE overrides the game"></form>
{{end}}
<p class="meta" style="margin-top:8px">DJs play from the SHANKPHONE's DJ tab (MIXFORGE's room on the game box): take a seat and press <i>Go on air</i>. The stream page listens to the room without taking a seat. Switching takes about two seconds.</p>
</div>
<div class="section-card">
<h2 style="margin-top:0">Twitch stream key</h2>
<p style="margin-bottom:10px">{{if .S.KeySet}}Set: <span class="meta">{{.S.KeyHint}}</span>{{else}}<span class="empty">Not set.</span>{{end}}</p>
<form method="POST" action="/admin/hwlive/key" autocomplete="off" style="display:flex;gap:8px;align-items:center">
<input type="password" name="key" placeholder="live_..." autocomplete="new-password" style="width:320px;font-size:13px;padding:4px 8px;border:1px solid #bbb">
<input type="submit" value="{{if .S.KeySet}}Replace key{{else}}Save key{{end}}">
</form>
<p class="meta" style="margin-top:8px">Twitch: Creator Dashboard → Settings → Stream → Primary Stream key. Written only to the box (/etc/hwlive/twitch.env); IDUNA keeps no copy and shows only the last four characters.</p>
{{if .S.KeySet}}<form method="POST" action="/admin/hwlive/clear-key" style="margin-top:8px" onsubmit="return confirm('Remove the key? This also stops the stream.')"><input type="submit" class="danger" value="Remove key"></form>{{end}}
</div>
{{end}}
{{end}}`)
