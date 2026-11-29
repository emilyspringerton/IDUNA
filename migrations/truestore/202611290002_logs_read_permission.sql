-- logs.read gates the unified log search (GET /services/search/jobs, /portal/logs). It was only ever minted straight
-- into local-account JWTs, never a row in permissions, so no agent could be granted it. Seeding it lets an agent
-- (EMILY-PRIME) read client.log crash reports from native apps automatically (POST /api/v1/client-logs).
INSERT OR IGNORE INTO permissions(id, name, description) VALUES
    ('00000002-0000-4000-8000-000000000117', 'logs.read', 'Search the unified log (GET /services/search/jobs, /portal/logs)');
