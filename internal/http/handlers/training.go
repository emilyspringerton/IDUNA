package handlers

// training.go -- the AI training job queue and training tokens over HTTP (SHANKPIT Dec 9 plan, section 13;
// internal/training has the model). Three surfaces:
//
//   TrainingAdminHandler   /admin/nock/api/training/...  (NOCK tab, iduna.admin cookie): jobs + tokens
//                          /api/v1/training/...          (agents with training.jobs.admin): jobs only
//   TrainingWorkerHandler  /api/v1/training/worker/...   (training tokens only): claim, heartbeat, finish
//   TrainingPushLog        wraps each checkpoint-push route: a push made with a training token is logged
//                          against the token and linked to the job it is running.
//
// Minting stays on the NOCK surface: a training token cannot mint another, and neither can an agent.

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"iduna/internal/auth/jwt"
	"iduna/internal/http/middleware"
	"iduna/internal/training"
	"iduna/internal/userlog"
)

// TrainingAdminHandler serves job requests, listing and cancel, and (when AllowTokens) token mint/revoke.
type TrainingAdminHandler struct {
	Store  *training.Store
	Keys   *jwt.Keys
	Issuer string
	// Prefix is the mount point, e.g. "/admin/nock/api/training" or "/api/v1/training".
	Prefix string
	// AllowTokens enables the token routes; only the NOCK (iduna.admin cookie) mount sets it.
	AllowTokens bool
	EventLog    userlog.EventLog
}

func trainingErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, training.ErrNotFound):
		mmoWriteError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, training.ErrUnknownGame), errors.Is(err, training.ErrBadRequest):
		mmoWriteError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, training.ErrNotYourJob):
		mmoWriteError(w, http.StatusConflict, err.Error())
	default:
		mmoWriteError(w, http.StatusInternalServerError, err.Error())
	}
}

func trainingActor(r *http.Request) string {
	claims := middleware.ClaimsFromContext(r.Context())
	for _, k := range []string{"email", "agent_name", "sub"} {
		if v, _ := claims[k].(string); v != "" {
			return v
		}
	}
	return "unknown"
}

func (h *TrainingAdminHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, h.Prefix), "/")
	parts := strings.Split(rest, "/")
	ctx := r.Context()
	switch {
	case rest == "games" && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"games": training.Games, "token_ttl_hours": int(training.TokenTTL / time.Hour)})

	case rest == "jobs" && r.Method == http.MethodGet:
		q := r.URL.Query()
		limit, _ := strconv.Atoi(q.Get("limit"))
		jobs, err := h.Store.ListJobs(ctx, q.Get("game"), q.Get("status"), limit)
		if err != nil {
			trainingErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"jobs": jobs})

	case rest == "jobs" && r.Method == http.MethodPost:
		var req training.JobRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
			mmoWriteError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		j, err := h.Store.RequestJob(ctx, req, trainingActor(r))
		if err != nil {
			trainingErr(w, err)
			return
		}
		emitAuthEvent(ctx, h.EventLog, "iduna:training.job.request", "iduna-training", map[string]any{
			"job_id": j.ID, "game": j.Game, "by": j.RequestedBy,
		})
		writeJSON(w, http.StatusCreated, j)

	case len(parts) == 2 && parts[0] == "jobs" && r.Method == http.MethodGet:
		id, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		j, err := h.Store.GetJob(ctx, id)
		if err != nil {
			trainingErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, j)

	case len(parts) == 3 && parts[0] == "jobs" && parts[2] == "cancel" && r.Method == http.MethodPost:
		id, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		j, err := h.Store.CancelJob(ctx, id)
		if err != nil {
			trainingErr(w, err)
			return
		}
		emitAuthEvent(ctx, h.EventLog, "iduna:training.job.cancel", "iduna-training", map[string]any{
			"job_id": j.ID, "game": j.Game, "by": trainingActor(r), "status": j.Status,
		})
		writeJSON(w, http.StatusOK, j)

	case h.AllowTokens && rest == "tokens" && r.Method == http.MethodGet:
		toks, err := h.Store.ListTokens(ctx, 0)
		if err != nil {
			trainingErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"tokens": toks})

	case h.AllowTokens && rest == "tokens" && r.Method == http.MethodPost:
		var body struct {
			Label string `json:"label"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&body)
		tok, raw, err := h.Store.MintToken(ctx, h.Keys, h.Issuer, trainingActor(r), body.Label)
		if err != nil {
			trainingErr(w, err)
			return
		}
		// The event records who minted which token id, never the token itself.
		emitAuthEvent(ctx, h.EventLog, "iduna:training.token.mint", "iduna-training", map[string]any{
			"token_id": tok.ID, "by": tok.MintedBy, "expires_at": tok.ExpiresAt,
		})
		writeJSON(w, http.StatusCreated, map[string]any{"token": tok, "access_token": raw})

	case h.AllowTokens && len(parts) == 3 && parts[0] == "tokens" && parts[2] == "revoke" && r.Method == http.MethodPost:
		if err := h.Store.RevokeToken(ctx, parts[1], trainingActor(r)); err != nil {
			trainingErr(w, err)
			return
		}
		emitAuthEvent(ctx, h.EventLog, "iduna:training.token.revoke", "iduna-training", map[string]any{
			"token_id": parts[1], "by": trainingActor(r),
		})
		writeJSON(w, http.StatusOK, map[string]any{"revoked": parts[1]})

	case h.AllowTokens && len(parts) == 3 && parts[0] == "tokens" && parts[2] == "pushes" && r.Method == http.MethodGet:
		pushes, err := h.Store.ListPushes(ctx, parts[1])
		if err != nil {
			trainingErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"pushes": pushes})

	default:
		http.NotFound(w, r)
	}
}

// TrainingWorkerHandler serves the worker side; mount it behind middleware.RequireTrainingToken and
// RequirePermission(training.WorkPerm). Prefix is "/api/v1/training/worker".
type TrainingWorkerHandler struct {
	Store    *training.Store
	Prefix   string
	EventLog userlog.EventLog
}

func (h *TrainingWorkerHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	claims := middleware.ClaimsFromContext(r.Context())
	tokenID := training.TokenIDFromClaims(claims)
	if tokenID == "" {
		mmoWriteError(w, http.StatusUnauthorized, "training token required")
		return
	}
	ctx := r.Context()
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, h.Prefix), "/")
	parts := strings.Split(rest, "/")
	if r.Method != http.MethodPost && rest != "whoami" {
		http.NotFound(w, r)
		return
	}
	switch {
	case rest == "whoami" && r.Method == http.MethodGet:
		exp, _ := claims["exp"].(float64)
		writeJSON(w, http.StatusOK, map[string]any{
			"token_id": tokenID, "games": training.Games, "expires_at": time.Unix(int64(exp), 0).UTC(),
		})

	case rest == "claim":
		var body struct {
			Games  []string `json:"games"`
			Worker string   `json:"worker"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body); err != nil && err.Error() != "EOF" {
			mmoWriteError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		j, err := h.Store.Claim(ctx, tokenID, body.Worker, body.Games)
		if err != nil {
			trainingErr(w, err)
			return
		}
		if j == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		emitAuthEvent(ctx, h.EventLog, "iduna:training.job.claim", "iduna-training", map[string]any{
			"job_id": j.ID, "game": j.Game, "token_id": tokenID, "worker": j.Worker,
		})
		writeJSON(w, http.StatusOK, j)

	case len(parts) == 3 && parts[0] == "jobs" && (parts[2] == "heartbeat" || parts[2] == "finish"):
		id, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		var body struct {
			Generation int             `json:"generation"`
			Metrics    json.RawMessage `json:"metrics"`
			Status     string          `json:"status"`
			Error      string          `json:"error"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&body); err != nil {
			mmoWriteError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		if parts[2] == "heartbeat" {
			reply, err := h.Store.Heartbeat(ctx, id, tokenID, body.Generation, body.Metrics)
			if err != nil {
				trainingErr(w, err)
				return
			}
			writeJSON(w, http.StatusOK, reply)
			return
		}
		j, err := h.Store.Finish(ctx, id, tokenID, body.Status, body.Error, body.Generation, body.Metrics)
		if err != nil {
			trainingErr(w, err)
			return
		}
		emitAuthEvent(ctx, h.EventLog, "iduna:training.job.finish", "iduna-training", map[string]any{
			"job_id": j.ID, "game": j.Game, "token_id": tokenID, "status": j.Status, "generation": j.Generation,
		})
		writeJSON(w, http.StatusOK, j)

	default:
		http.NotFound(w, r)
	}
}

// TrainingPushLog wraps a checkpoint-push route for one game. When the caller is a training token and the
// route answers 201 Created with a checkpoint {"id": N}, the push is recorded against the token (and the
// job it is running for this game). Any other caller or response passes through untouched.
type TrainingPushLog struct {
	Store    *training.Store
	Game     string
	Next     http.Handler
	EventLog userlog.EventLog
}

type capturingWriter struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (c *capturingWriter) WriteHeader(code int) {
	c.status = code
	c.ResponseWriter.WriteHeader(code)
}

func (c *capturingWriter) Write(b []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	if c.body.Len() < 64<<10 {
		c.body.Write(b)
	}
	return c.ResponseWriter.Write(b)
}

func (h *TrainingPushLog) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	claims := middleware.ClaimsFromContext(r.Context())
	if h.Store == nil || !middleware.IsTrainingToken(claims) {
		h.Next.ServeHTTP(w, r)
		return
	}
	cw := &capturingWriter{ResponseWriter: w}
	h.Next.ServeHTTP(cw, r)
	if cw.status != http.StatusCreated {
		return
	}
	var created struct {
		ID int64 `json:"id"`
	}
	if json.Unmarshal(cw.body.Bytes(), &created) != nil || created.ID == 0 {
		return
	}
	tokenID := training.TokenIDFromClaims(claims)
	p, err := h.Store.RecordPush(r.Context(), tokenID, h.Game, created.ID)
	if err != nil {
		return // the upload itself succeeded; a logging failure must not turn it into an error
	}
	emitAuthEvent(r.Context(), h.EventLog, "iduna:training.push", "iduna-training", map[string]any{
		"token_id": tokenID, "game": h.Game, "checkpoint_id": created.ID, "job_id": p.JobID,
	})
}
