-- GFD training league (GoblinFoxDragon/training, SHANKPIT Dec 9 plan section 14): the game-scoped checkpoint registry for gfd
-- (/api/v1/game-checkpoints/gfd) and its uploader identity GFD-RL, mirroring D2-RL (202611290001_d2_rl_checkpoints.sql).
-- Agent -> permission grants come from config/agents.json via cmd/bootstrap. Training tokens carry gfd.checkpoints.write through
-- internal/training's Games list.
INSERT OR IGNORE INTO permissions(id, name, description) VALUES
    ('00000002-0000-4000-8000-000000000121', 'gfd.checkpoints.write',
     'Upload GoblinFoxDragon bot-league policy checkpoints to the game-scoped checkpoint registry');

INSERT OR IGNORE INTO role_permissions (role_id, permission_id) VALUES
    ('00000001-0000-4000-8000-000000000001', '00000002-0000-4000-8000-000000000121');

INSERT OR IGNORE INTO agents (id, owner_user_id, name, type, status, created_at, updated_at) VALUES
    ('00000003-0000-4000-8000-000000000021', '00000000-0000-4000-8000-000000000001',
     'GFD-RL', 'game_bot_agent', 'ACTIVE', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP);
