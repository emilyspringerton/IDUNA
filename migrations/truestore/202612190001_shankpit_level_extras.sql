-- SHANKPIT levels: fields the registry does not model, and the record of registry restores (BIG_O quests 35 "Bring the
-- Maps Home" and 36 "F1 Saves to NOCK", 2026-12-19).
--
-- shankpit_level_extras keeps every export field a level brought with it that shankpit_levels has no column for (the
-- checked-in nextown's chests, resource nodes, claim cells and loft city; a list over its NOCK cap, like nextown's 69
-- characters) so it comes back out of GET .../export unchanged. owner is who saved the level from the game (an IDUNA
-- SSO subject or game player id), empty for NOCK-made and restored levels. internal/shankpit/level_extras.go.
CREATE TABLE IF NOT EXISTS shankpit_level_extras (
    level_id   INTEGER PRIMARY KEY,
    extra_json TEXT NOT NULL DEFAULT '{}',
    owner      TEXT NOT NULL DEFAULT ''
);

-- One row per restore bundle applied (internal/shankpit/restore.go): the bundle's sha256, when, and what it did.
CREATE TABLE IF NOT EXISTS shankpit_registry_restores (
    bundle_sha  TEXT PRIMARY KEY,
    ran_at      TEXT NOT NULL,
    created     INTEGER NOT NULL DEFAULT 0,
    skipped     INTEGER NOT NULL DEFAULT 0,
    failed      INTEGER NOT NULL DEFAULT 0,
    report_json TEXT NOT NULL DEFAULT '{}'
);
