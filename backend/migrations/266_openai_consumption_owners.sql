CREATE TABLE IF NOT EXISTS openai_consumption_owners (
    id TEXT PRIMARY KEY,
    lease_until TIMESTAMPTZ NOT NULL
);
ALTER TABLE openai_consumption_invocations ADD COLUMN IF NOT EXISTS owner_id TEXT;
CREATE INDEX IF NOT EXISTS openai_consumption_invocations_pending_owner
    ON openai_consumption_invocations(owner_id) WHERE status='pending';
