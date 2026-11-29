-- D2 training pipeline (DEADWEIGHT_2/training): the game-scoped checkpoint registry for d2 (/api/v1/game-checkpoints/d2)
-- and its own uploader identity D2-RL, mirroring DEADWEIGHT-RL (202609181810_deadweight_agents_and_stats.sql).
-- Agent -> permission grants come from config/agents.json via cmd/bootstrap.
INSERT IGNORE INTO permissions (id, name, description) VALUES
  ('00000002-0000-4000-8000-000000000067', 'd2.checkpoints.write',
   'Upload D2 ship-packing policy checkpoints to the game-scoped checkpoint registry');

INSERT IGNORE INTO role_permissions (role_id, permission_id) VALUES
  ('00000001-0000-4000-8000-000000000001', '00000002-0000-4000-8000-000000000067');

INSERT IGNORE INTO agents (id, owner_user_id, name, type, status, created_at, updated_at) VALUES
  ('00000003-0000-4000-8000-000000000020', '00000000-0000-4000-8000-000000000001',
   'D2-RL', 'game_bot_agent', 'ACTIVE', CURRENT_TIMESTAMP(6), CURRENT_TIMESTAMP(6));
