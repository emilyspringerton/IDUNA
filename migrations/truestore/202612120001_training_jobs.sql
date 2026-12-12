-- AI training launched from the back end (SHANKPIT Dec 9 plan, section 13, founder 2026-12-11). Three tables and two permissions:
--
-- training_tokens: the one-button, 48-hour training token (NOCK training tab). The JWT itself is never stored; a row records who minted
--   it, when it expires and whether it was revoked, and every request a token makes is checked against its row, so revoke is immediate.
-- training_jobs: the queue. An admin requests a run for a game (config, seed, runtime cap); a Colab worker holding a training token
--   claims it, reports heartbeat / generation / metrics, and finishes it. At most one job per game is running at a time, because two
--   leagues pushing to one registry interleave their generations. A running job whose heartbeat goes stale is failed.
-- training_pushes: every checkpoint upload made with a training token, logged against the token and linked to the job it belongs to.
CREATE TABLE IF NOT EXISTS training_tokens (
    id           TEXT PRIMARY KEY,
    label        TEXT NOT NULL DEFAULT '',
    minted_by    TEXT NOT NULL DEFAULT '',
    created_at   TEXT NOT NULL,
    expires_at   TEXT NOT NULL,
    revoked_at   TEXT,
    revoked_by   TEXT NOT NULL DEFAULT '',
    last_used_at TEXT
);

CREATE TABLE IF NOT EXISTS training_jobs (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    game             TEXT    NOT NULL,
    config           TEXT    NOT NULL DEFAULT '{}',   -- JSON object; the worker's per-game adapter maps it onto the trainer's flags
    seed             INTEGER NOT NULL DEFAULT 0,
    max_minutes      INTEGER NOT NULL DEFAULT 0,      -- runtime cap; 0 = no cap
    status           TEXT    NOT NULL DEFAULT 'queued', -- queued | running | succeeded | failed | cancelled
    requested_by     TEXT    NOT NULL DEFAULT '',
    token_id         TEXT    NOT NULL DEFAULT '',     -- the training token that claimed it
    worker           TEXT    NOT NULL DEFAULT '',     -- free-form worker name the claim gave ("colab", a hostname)
    generation       INTEGER NOT NULL DEFAULT 0,
    metrics          TEXT    NOT NULL DEFAULT '{}',   -- JSON object, the last heartbeat's
    error            TEXT    NOT NULL DEFAULT '',
    cancel_requested INTEGER NOT NULL DEFAULT 0,
    created_at       TEXT    NOT NULL,
    claimed_at       TEXT,
    heartbeat_at     TEXT,
    finished_at      TEXT
);
CREATE INDEX IF NOT EXISTS idx_training_jobs_status ON training_jobs (status, game, id);

CREATE TABLE IF NOT EXISTS training_pushes (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    token_id      TEXT    NOT NULL,
    job_id        INTEGER NOT NULL DEFAULT 0,          -- 0 = the token had no running job for this game
    game          TEXT    NOT NULL,
    checkpoint_id INTEGER NOT NULL DEFAULT 0,
    created_at    TEXT    NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_training_pushes_job ON training_pushes (job_id, id);
CREATE INDEX IF NOT EXISTS idx_training_pushes_token ON training_pushes (token_id, id);

-- training.jobs.admin: request, list and cancel jobs over the API (an agent; humans use the NOCK tab under iduna.admin).
-- training.jobs.work: carried only by training tokens; claim / heartbeat / finish. No agent is meant to hold it.
INSERT OR IGNORE INTO permissions(id, name, description) VALUES
    ('00000002-0000-4000-8000-000000000119', 'training.jobs.admin', 'Request, list and cancel AI training jobs'),
    ('00000002-0000-4000-8000-000000000120', 'training.jobs.work', 'Claim and report on AI training jobs (training tokens only)');
INSERT OR IGNORE INTO role_permissions (role_id, permission_id) VALUES
    ('00000001-0000-4000-8000-000000000001', '00000002-0000-4000-8000-000000000119');
