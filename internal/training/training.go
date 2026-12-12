// Package training is the AI training job queue and the training token (SHANKPIT Dec 9 plan, section 13).
//
// Training runs are requested from the back end (the NOCK training tab, or an agent holding
// training.jobs.admin) and worked by a Colab cell. Colab cannot accept connections, so the worker pulls:
// it claims the oldest queued job for a game it can run, reports heartbeat, generation and metrics while
// the game's trainer runs, and finishes the job. At most one job per game runs at a time, because two
// leagues pushing to one registry interleave their generations. A running job whose heartbeat goes
// stale is failed, so a dead Colab session never holds a game's slot.
//
// The worker's one secret is a training token: a 48-hour JWT minted with one button in NOCK, covering
// every game in Games. Its audience is jwt.TrainingAudience, which jwt.Verify refuses, so it cannot reach
// the admin back office, the IAM or player data; it is accepted only by the checkpoint-push routes and the
// worker routes, and each request it makes is checked against its row here, so revoke is immediate.
// Every checkpoint it pushes is logged against it and linked to the job it was running.
package training

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"iduna/internal/auth/jwt"
)

// Game is one game a training token covers and the worker can train.
type Game struct {
	Slug string `json:"slug"`
	// CheckpointsWritePerm is the registry push permission a training token carries for this game.
	CheckpointsWritePerm string `json:"checkpoints_write_perm"`
}

// Games are the games one training token covers: no per-game permissions to manage (decided 2026-12-11).
var Games = []Game{
	{Slug: "brawlpit", CheckpointsWritePerm: "brawlpit.checkpoints.write"},
	{Slug: "shankpit", CheckpointsWritePerm: "shankpit.checkpoints.write"},
	{Slug: "d2", CheckpointsWritePerm: "d2.checkpoints.write"},
	{Slug: "gfd", CheckpointsWritePerm: "gfd.checkpoints.write"},
}

const (
	// TokenTTL is how long a training token lasts.
	TokenTTL = 48 * time.Hour
	// WorkPerm is carried only by training tokens: claim / heartbeat / finish.
	WorkPerm = "training.jobs.work"
	// AdminPerm lets an agent request, list and cancel jobs over the API.
	AdminPerm = "training.jobs.admin"
	// DefaultHeartbeatTimeout fails a running job whose worker has gone quiet this long.
	DefaultHeartbeatTimeout = 15 * time.Minute
)

// Job statuses.
const (
	StatusQueued    = "queued"
	StatusRunning   = "running"
	StatusSucceeded = "succeeded"
	StatusFailed    = "failed"
	StatusCancelled = "cancelled"
)

var (
	ErrNotFound     = errors.New("training: not found")
	ErrUnknownGame  = errors.New("training: unknown game")
	ErrNotYourJob   = errors.New("training: job is not running under this token")
	ErrTokenRevoked = errors.New("training: token revoked")
	ErrTokenExpired = errors.New("training: token expired")
	ErrBadRequest   = errors.New("training: bad request")
)

// GameBySlug returns the training game for slug.
func GameBySlug(slug string) (Game, bool) {
	for _, g := range Games {
		if g.Slug == slug {
			return g, true
		}
	}
	return Game{}, false
}

// Store keeps tokens, jobs and pushes in IDUNA's database (migration 202612120001_training_jobs.sql).
type Store struct {
	DB *sql.DB
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// HeartbeatTimeout; zero means DefaultHeartbeatTimeout.
	HeartbeatTimeout time.Duration
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Store) timeout() time.Duration {
	if s.HeartbeatTimeout > 0 {
		return s.HeartbeatTimeout
	}
	return DefaultHeartbeatTimeout
}

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func parseTS(ns sql.NullString) *time.Time {
	if !ns.Valid || ns.String == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, ns.String)
	if err != nil {
		return nil
	}
	return &t
}

// --- tokens ---

// Token is a training token's row. The JWT itself is never stored.
type Token struct {
	ID         string     `json:"id"`
	Label      string     `json:"label"`
	MintedBy   string     `json:"minted_by"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  time.Time  `json:"expires_at"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
	RevokedBy  string     `json:"revoked_by,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	Pushes     int        `json:"pushes"`
	Active     bool       `json:"active"`
}

func newID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Permissions returns what a training token carries: each game's checkpoint push, and the worker routes.
func Permissions() []string {
	out := make([]string, 0, len(Games)+1)
	for _, g := range Games {
		out = append(out, g.CheckpointsWritePerm)
	}
	return append(out, WorkPerm)
}

// MintToken records a new training token and signs it. The returned string is shown once.
func (s *Store) MintToken(ctx context.Context, keys *jwt.Keys, issuer, mintedBy, label string) (*Token, string, error) {
	now := s.now()
	t := &Token{ID: newID(), Label: strings.TrimSpace(label), MintedBy: mintedBy, CreatedAt: now, ExpiresAt: now.Add(TokenTTL), Active: true}
	if len(t.Label) > 120 {
		t.Label = t.Label[:120]
	}
	if _, err := s.DB.ExecContext(ctx,
		`INSERT INTO training_tokens (id, label, minted_by, created_at, expires_at) VALUES (?, ?, ?, ?, ?)`,
		t.ID, t.Label, t.MintedBy, ts(t.CreatedAt), ts(t.ExpiresAt)); err != nil {
		return nil, "", err
	}
	games := make([]string, 0, len(Games))
	for _, g := range Games {
		games = append(games, g.Slug)
	}
	if issuer == "" {
		issuer = "iduna"
	}
	signed, err := jwt.Sign(keys, map[string]any{
		"sub":            "training:" + t.ID,
		"jti":            t.ID,
		"aud":            jwt.TrainingAudience,
		"iss":            issuer,
		"iat":            now.Unix(),
		"exp":            t.ExpiresAt.Unix(),
		"training_token": t.ID,
		"agent_name":     "training-token",
		"games":          games,
		"permissions":    Permissions(),
	})
	if err != nil {
		return nil, "", err
	}
	return t, signed, nil
}

// TokenIDFromClaims returns the token id a training token's claims name.
func TokenIDFromClaims(claims map[string]any) string {
	id, _ := claims["training_token"].(string)
	return id
}

// CheckTrainingToken implements middleware.TrainingTokenChecker: the row must exist, be unexpired and
// not revoked. It also stamps last_used_at.
func (s *Store) CheckTrainingToken(ctx context.Context, claims map[string]any) error {
	id := TokenIDFromClaims(claims)
	if id == "" {
		return ErrNotFound
	}
	var expires string
	var revoked sql.NullString
	err := s.DB.QueryRowContext(ctx, `SELECT expires_at, revoked_at FROM training_tokens WHERE id = ?`, id).Scan(&expires, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if revoked.Valid && revoked.String != "" {
		return ErrTokenRevoked
	}
	exp, err := time.Parse(time.RFC3339Nano, expires)
	if err != nil || !s.now().Before(exp) {
		return ErrTokenExpired
	}
	_, _ = s.DB.ExecContext(ctx, `UPDATE training_tokens SET last_used_at = ? WHERE id = ?`, ts(s.now()), id)
	return nil
}

// RevokeToken revokes a token at once and fails any job it is running.
func (s *Store) RevokeToken(ctx context.Context, id, by string) error {
	now := ts(s.now())
	res, err := s.DB.ExecContext(ctx, `UPDATE training_tokens SET revoked_at = ?, revoked_by = ? WHERE id = ? AND revoked_at IS NULL`, now, by, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var exists int
		if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM training_tokens WHERE id = ?`, id).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			return ErrNotFound
		}
		return nil // already revoked
	}
	_, err = s.DB.ExecContext(ctx,
		`UPDATE training_jobs SET status = ?, error = ?, finished_at = ? WHERE status = ? AND token_id = ?`,
		StatusFailed, "training token revoked", now, StatusRunning, id)
	return err
}

// ListTokens lists tokens, newest first, with their push counts.
func (s *Store) ListTokens(ctx context.Context, limit int) ([]Token, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.DB.QueryContext(ctx, `
		SELECT t.id, t.label, t.minted_by, t.created_at, t.expires_at, t.revoked_at, t.revoked_by, t.last_used_at,
		       (SELECT COUNT(*) FROM training_pushes p WHERE p.token_id = t.id)
		FROM training_tokens t ORDER BY t.created_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := s.now()
	out := []Token{}
	for rows.Next() {
		var t Token
		var created, expires string
		var revoked, lastUsed sql.NullString
		if err := rows.Scan(&t.ID, &t.Label, &t.MintedBy, &created, &expires, &revoked, &t.RevokedBy, &lastUsed, &t.Pushes); err != nil {
			return nil, err
		}
		t.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
		t.ExpiresAt, _ = time.Parse(time.RFC3339Nano, expires)
		t.RevokedAt = parseTS(revoked)
		t.LastUsedAt = parseTS(lastUsed)
		t.Active = t.RevokedAt == nil && now.Before(t.ExpiresAt)
		out = append(out, t)
	}
	return out, rows.Err()
}

// --- jobs ---

// Job is one training run.
type Job struct {
	ID              int64           `json:"id"`
	Game            string          `json:"game"`
	Config          json.RawMessage `json:"config"`
	Seed            int64           `json:"seed"`
	MaxMinutes      int             `json:"max_minutes"`
	Status          string          `json:"status"`
	RequestedBy     string          `json:"requested_by"`
	TokenID         string          `json:"token_id,omitempty"`
	Worker          string          `json:"worker,omitempty"`
	Generation      int             `json:"generation"`
	Metrics         json.RawMessage `json:"metrics"`
	Error           string          `json:"error,omitempty"`
	CancelRequested bool            `json:"cancel_requested"`
	CreatedAt       time.Time       `json:"created_at"`
	ClaimedAt       *time.Time      `json:"claimed_at,omitempty"`
	HeartbeatAt     *time.Time      `json:"heartbeat_at,omitempty"`
	FinishedAt      *time.Time      `json:"finished_at,omitempty"`
	Pushes          []Push          `json:"pushes,omitempty"`
}

// Push is one checkpoint upload made with a training token.
type Push struct {
	ID           int64     `json:"id"`
	TokenID      string    `json:"token_id"`
	JobID        int64     `json:"job_id"`
	Game         string    `json:"game"`
	CheckpointID int64     `json:"checkpoint_id"`
	CreatedAt    time.Time `json:"created_at"`
}

// JobRequest is what an admin asks for.
type JobRequest struct {
	Game       string          `json:"game"`
	Config     json.RawMessage `json:"config"`
	Seed       int64           `json:"seed"`
	MaxMinutes int             `json:"max_minutes"`
}

const jobCols = `id, game, config, seed, max_minutes, status, requested_by, token_id, worker, generation, metrics, error,
	cancel_requested, created_at, claimed_at, heartbeat_at, finished_at`

type scanner interface{ Scan(...any) error }

func scanJob(r scanner) (*Job, error) {
	var j Job
	var config, metrics, created string
	var cancel int
	var claimed, hb, finished sql.NullString
	if err := r.Scan(&j.ID, &j.Game, &config, &j.Seed, &j.MaxMinutes, &j.Status, &j.RequestedBy, &j.TokenID, &j.Worker,
		&j.Generation, &metrics, &j.Error, &cancel, &created, &claimed, &hb, &finished); err != nil {
		return nil, err
	}
	j.Config = json.RawMessage(config)
	j.Metrics = json.RawMessage(metrics)
	j.CancelRequested = cancel != 0
	j.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
	j.ClaimedAt, j.HeartbeatAt, j.FinishedAt = parseTS(claimed), parseTS(hb), parseTS(finished)
	return &j, nil
}

// jsonObject returns raw as compact JSON if it is a JSON object (empty means {}).
func jsonObject(raw json.RawMessage, max int) (string, error) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return "{}", nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return "", fmt.Errorf("%w: must be a JSON object", ErrBadRequest)
	}
	b, _ := json.Marshal(m)
	if len(b) > max {
		return "", fmt.Errorf("%w: too large (%d bytes, max %d)", ErrBadRequest, len(b), max)
	}
	return string(b), nil
}

// RequestJob queues a run.
func (s *Store) RequestJob(ctx context.Context, req JobRequest, requestedBy string) (*Job, error) {
	if _, ok := GameBySlug(req.Game); !ok {
		return nil, ErrUnknownGame
	}
	config, err := jsonObject(req.Config, 8<<10)
	if err != nil {
		return nil, fmt.Errorf("config %w", err)
	}
	if req.MaxMinutes < 0 || req.MaxMinutes > 7*24*60 {
		return nil, fmt.Errorf("%w: max_minutes must be 0..10080", ErrBadRequest)
	}
	res, err := s.DB.ExecContext(ctx,
		`INSERT INTO training_jobs (game, config, seed, max_minutes, status, requested_by, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		req.Game, config, req.Seed, req.MaxMinutes, StatusQueued, requestedBy, ts(s.now()))
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	return s.GetJob(ctx, id)
}

// GetJob returns a job with its pushes.
func (s *Store) GetJob(ctx context.Context, id int64) (*Job, error) {
	if err := s.Sweep(ctx); err != nil {
		return nil, err
	}
	j, err := scanJob(s.DB.QueryRowContext(ctx, `SELECT `+jobCols+` FROM training_jobs WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	pushes, err := s.listPushes(ctx, `job_id = ?`, id)
	if err != nil {
		return nil, err
	}
	j.Pushes = pushes
	return j, nil
}

// ListJobs lists jobs, newest first; game and status filter when non-empty.
func (s *Store) ListJobs(ctx context.Context, game, status string, limit int) ([]Job, error) {
	if err := s.Sweep(ctx); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q := `SELECT ` + jobCols + ` FROM training_jobs WHERE 1=1`
	args := []any{}
	if game != "" {
		q += ` AND game = ?`
		args = append(args, game)
	}
	if status != "" {
		q += ` AND status = ?`
		args = append(args, status)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Job{}
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *j)
	}
	return out, rows.Err()
}

// CancelJob cancels a queued job at once; a running one is flagged, and its worker is told to stop on
// its next heartbeat. Finished jobs are left alone.
func (s *Store) CancelJob(ctx context.Context, id int64) (*Job, error) {
	now := ts(s.now())
	if _, err := s.DB.ExecContext(ctx,
		`UPDATE training_jobs SET status = ?, finished_at = ?, cancel_requested = 1 WHERE id = ? AND status = ?`,
		StatusCancelled, now, id, StatusQueued); err != nil {
		return nil, err
	}
	if _, err := s.DB.ExecContext(ctx,
		`UPDATE training_jobs SET cancel_requested = 1 WHERE id = ? AND status = ?`, id, StatusRunning); err != nil {
		return nil, err
	}
	return s.GetJob(ctx, id)
}

// Sweep fails running jobs whose heartbeat is older than the timeout, or which ran past their runtime cap
// by more than the timeout (the worker is told to stop at the cap; this catches one that did not).
func (s *Store) Sweep(ctx context.Context) error {
	now := s.now()
	rows, err := s.DB.QueryContext(ctx, `SELECT id, max_minutes, claimed_at, heartbeat_at FROM training_jobs WHERE status = ?`, StatusRunning)
	if err != nil {
		return err
	}
	type stale struct {
		id     int64
		reason string
	}
	var dead []stale
	for rows.Next() {
		var id int64
		var maxMin int
		var claimed, hb sql.NullString
		if err := rows.Scan(&id, &maxMin, &claimed, &hb); err != nil {
			rows.Close()
			return err
		}
		last := parseTS(hb)
		if last == nil {
			last = parseTS(claimed)
		}
		switch {
		case last == nil || now.Sub(*last) > s.timeout():
			dead = append(dead, stale{id, fmt.Sprintf("no heartbeat for %s; worker presumed dead", s.timeout())})
		case maxMin > 0 && parseTS(claimed) != nil && now.Sub(*parseTS(claimed)) > time.Duration(maxMin)*time.Minute+s.timeout():
			dead = append(dead, stale{id, fmt.Sprintf("ran past its %d minute cap", maxMin)})
		}
	}
	rows.Close()
	for _, d := range dead {
		if _, err := s.DB.ExecContext(ctx,
			`UPDATE training_jobs SET status = ?, error = ?, finished_at = ? WHERE id = ? AND status = ?`,
			StatusFailed, d.reason, ts(now), d.id, StatusRunning); err != nil {
			return err
		}
	}
	return nil
}

// Claim gives the worker the oldest queued job for one of games (all training games when empty) whose
// game has no running job, and marks it running under tokenID. It returns (nil, nil) when there is none.
func (s *Store) Claim(ctx context.Context, tokenID, worker string, games []string) (*Job, error) {
	if err := s.Sweep(ctx); err != nil {
		return nil, err
	}
	allowed := map[string]bool{}
	for _, g := range games {
		if _, ok := GameBySlug(g); !ok {
			return nil, fmt.Errorf("%w: %q", ErrUnknownGame, g)
		}
		allowed[g] = true
	}
	if len(allowed) == 0 {
		for _, g := range Games {
			allowed[g.Slug] = true
		}
	}
	if len(worker) > 120 {
		worker = worker[:120]
	}
	rows, err := s.DB.QueryContext(ctx, `
		SELECT id, game FROM training_jobs q WHERE q.status = ?
		  AND NOT EXISTS (SELECT 1 FROM training_jobs r WHERE r.status = ? AND r.game = q.game)
		ORDER BY q.id`, StatusQueued, StatusRunning)
	if err != nil {
		return nil, err
	}
	var candidates []int64
	for rows.Next() {
		var id int64
		var game string
		if err := rows.Scan(&id, &game); err != nil {
			rows.Close()
			return nil, err
		}
		if allowed[game] {
			candidates = append(candidates, id)
		}
	}
	rows.Close()
	now := ts(s.now())
	for _, id := range candidates {
		// The NOT EXISTS is repeated in the UPDATE so two workers racing for one game cannot both win.
		res, err := s.DB.ExecContext(ctx, `
			UPDATE training_jobs SET status = ?, token_id = ?, worker = ?, claimed_at = ?, heartbeat_at = ?
			WHERE id = ? AND status = ?
			  AND NOT EXISTS (SELECT 1 FROM training_jobs r WHERE r.status = ? AND r.game = training_jobs.game)`,
			StatusRunning, tokenID, worker, now, now, id, StatusQueued, StatusRunning)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			return s.GetJob(ctx, id)
		}
	}
	return nil, nil
}

// HeartbeatReply tells the worker whether to keep going.
type HeartbeatReply struct {
	Stop   bool   `json:"stop"`
	Reason string `json:"reason,omitempty"`
	Job    *Job   `json:"job"`
}

// Heartbeat records progress on a running job held by tokenID. Generation never goes backwards; metrics
// replace the last ones. The reply says stop when the job was cancelled or hit its runtime cap.
func (s *Store) Heartbeat(ctx context.Context, id int64, tokenID string, generation int, metrics json.RawMessage) (*HeartbeatReply, error) {
	if err := s.Sweep(ctx); err != nil {
		return nil, err
	}
	m, err := jsonObject(metrics, 16<<10)
	if err != nil {
		return nil, fmt.Errorf("metrics %w", err)
	}
	if m == "{}" {
		m = ""
	}
	res, err := s.DB.ExecContext(ctx, `
		UPDATE training_jobs SET heartbeat_at = ?, generation = MAX(generation, ?),
		       metrics = CASE WHEN ? = '' THEN metrics ELSE ? END
		WHERE id = ? AND status = ? AND token_id = ?`,
		ts(s.now()), generation, m, m, id, StatusRunning, tokenID)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, s.notYours(ctx, id)
	}
	j, err := s.GetJob(ctx, id)
	if err != nil {
		return nil, err
	}
	reply := &HeartbeatReply{Job: j}
	switch {
	case j.CancelRequested:
		reply.Stop, reply.Reason = true, "cancelled"
	case j.MaxMinutes > 0 && j.ClaimedAt != nil && s.now().Sub(*j.ClaimedAt) >= time.Duration(j.MaxMinutes)*time.Minute:
		reply.Stop, reply.Reason = true, fmt.Sprintf("runtime cap of %d minutes reached", j.MaxMinutes)
	}
	return reply, nil
}

// Finish ends a running job held by tokenID. status is succeeded or failed; a job whose cancel was
// requested ends cancelled whatever the worker says.
func (s *Store) Finish(ctx context.Context, id int64, tokenID, status, errMsg string, generation int, metrics json.RawMessage) (*Job, error) {
	if status != StatusSucceeded && status != StatusFailed {
		return nil, fmt.Errorf("%w: status must be succeeded or failed", ErrBadRequest)
	}
	m, err := jsonObject(metrics, 16<<10)
	if err != nil {
		return nil, fmt.Errorf("metrics %w", err)
	}
	if m == "{}" {
		m = ""
	}
	if len(errMsg) > 2000 {
		errMsg = errMsg[:2000]
	}
	res, err := s.DB.ExecContext(ctx, `
		UPDATE training_jobs SET status = CASE WHEN cancel_requested = 1 THEN ? ELSE ? END, error = ?, finished_at = ?,
		       generation = MAX(generation, ?), metrics = CASE WHEN ? = '' THEN metrics ELSE ? END
		WHERE id = ? AND status = ? AND token_id = ?`,
		StatusCancelled, status, errMsg, ts(s.now()), generation, m, m, id, StatusRunning, tokenID)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, s.notYours(ctx, id)
	}
	return s.GetJob(ctx, id)
}

func (s *Store) notYours(ctx context.Context, id int64) error {
	var n int
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM training_jobs WHERE id = ?`, id).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return ErrNotYourJob
}

// --- pushes ---

// RecordPush logs a checkpoint upload made with a training token and links it to the job that token is
// running for the game, if any. It returns the push.
func (s *Store) RecordPush(ctx context.Context, tokenID, game string, checkpointID int64) (*Push, error) {
	var jobID int64
	err := s.DB.QueryRowContext(ctx,
		`SELECT id FROM training_jobs WHERE status = ? AND game = ? AND token_id = ? ORDER BY id DESC LIMIT 1`,
		StatusRunning, game, tokenID).Scan(&jobID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	now := s.now()
	res, err := s.DB.ExecContext(ctx,
		`INSERT INTO training_pushes (token_id, job_id, game, checkpoint_id, created_at) VALUES (?, ?, ?, ?, ?)`,
		tokenID, jobID, game, checkpointID, ts(now))
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	return &Push{ID: id, TokenID: tokenID, JobID: jobID, Game: game, CheckpointID: checkpointID, CreatedAt: now}, nil
}

// ListPushes lists pushes made by one token, newest first.
func (s *Store) ListPushes(ctx context.Context, tokenID string) ([]Push, error) {
	return s.listPushes(ctx, `token_id = ?`, tokenID)
}

func (s *Store) listPushes(ctx context.Context, where string, arg any) ([]Push, error) {
	rows, err := s.DB.QueryContext(ctx,
		`SELECT id, token_id, job_id, game, checkpoint_id, created_at FROM training_pushes WHERE `+where+` ORDER BY id DESC LIMIT 500`, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Push{}
	for rows.Next() {
		var p Push
		var created string
		if err := rows.Scan(&p.ID, &p.TokenID, &p.JobID, &p.Game, &p.CheckpointID, &created); err != nil {
			return nil, err
		}
		p.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
		out = append(out, p)
	}
	return out, rows.Err()
}
