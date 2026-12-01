-- Hammer World Live (PARENA ops/hammer_world_live): the stream's shared hero is a real, persistent GFD character. The relay on the
-- game box signs in as its own agent (HWLIVE-HERO, POST /api/v1/auth/agent) and opens the MUD's browser door with that token, which
-- binds the agent's account to one character. An agent is only ACTIVE once it holds a permission, and nothing fit: this is that
-- permission, and it grants nothing else -- no route in IDUNA checks it. Created on prod 2026-12-01 by the same INSERT OR IGNORE.
INSERT OR IGNORE INTO permissions(id, name, description) VALUES
    ('00000002-0000-4000-8000-000000000118', 'hwlive.hero', 'Hammer World Live: the stream hero''s agent identity (signs in to the GFD browser door); grants no IDUNA routes');
