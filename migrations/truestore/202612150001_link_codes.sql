-- Copy-paste sign-in codes (founder real-time 2026-12-15: "for the games on wotan we want to make them work on itch.io ... update to
-- iduna to work for copy paste codes for login so the iam works for itch"). A game embedded on another site (an itch.io iframe) cannot
-- take part in the redirect SSO flow, so the player signs in on IDUNA's own page (/api/v1/auth/link), which mints a short one-time code
-- for that signed-in identity, and pastes the code into the game, which trades it for a session (internal/http/handlers/link_codes.go).
-- Only a hash of the code is stored. A code lives ten minutes and works once.
CREATE TABLE IF NOT EXISTS link_codes (
    code_hash  TEXT PRIMARY KEY,
    player_id  TEXT NOT NULL,
    created_at TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    used_at    TEXT
);
CREATE INDEX IF NOT EXISTS idx_link_codes_player ON link_codes(player_id);
