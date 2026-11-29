CREATE TABLE IF NOT EXISTS openai_consumption_invocations (
    id TEXT PRIMARY KEY,
    account_id BIGINT NOT NULL,
    member_identity TEXT NOT NULL,
    pool TEXT NOT NULL,
    started_at TIMESTAMPTZ NOT NULL,
    finished_at TIMESTAMPTZ,
    consumption JSONB,
    status TEXT NOT NULL CHECK(status IN ('pending','awaiting','settled','unmetered','ignored'))
);
CREATE INDEX IF NOT EXISTS openai_consumption_invocations_member
    ON openai_consumption_invocations(member_identity,pool,started_at);
ALTER TABLE openai_consumption ADD COLUMN IF NOT EXISTS invocation_id TEXT;
CREATE UNIQUE INDEX IF NOT EXISTS openai_consumption_invocation ON openai_consumption(invocation_id);

CREATE TABLE IF NOT EXISTS openai_quota_observations (
    member_identity TEXT NOT NULL,
    pool TEXT NOT NULL,
    window_kind TEXT NOT NULL CHECK(window_kind IN ('5h','7d')),
    generation TEXT NOT NULL,
    query_started TIMESTAMPTZ NOT NULL,
    query_ended TIMESTAMPTZ NOT NULL,
    period_start TIMESTAMPTZ NOT NULL,
    reset_at TIMESTAMPTZ NOT NULL,
    reading JSONB NOT NULL,
    cost_usd NUMERIC(24,8) NOT NULL DEFAULT 0,
    requests BIGINT NOT NULL DEFAULT 0,
    incomplete BIGINT NOT NULL DEFAULT 0,
    workloads JSONB NOT NULL DEFAULT '{}',
    PRIMARY KEY(member_identity,pool,window_kind,generation)
);
CREATE INDEX IF NOT EXISTS openai_quota_observations_history
    ON openai_quota_observations(member_identity,pool,window_kind,query_ended DESC);
CREATE INDEX IF NOT EXISTS openai_quota_observations_period
    ON openai_quota_observations(member_identity,pool,window_kind,period_start,reset_at,query_ended);

-- A permanent identity claim also protects statistical imports after detail pruning.
CREATE TABLE IF NOT EXISTS openai_consumption_claims (
    request_id TEXT NOT NULL,
    api_key_id BIGINT NOT NULL,
    invocation_id TEXT UNIQUE,
    PRIMARY KEY(request_id,api_key_id)
);
INSERT INTO openai_consumption_claims(request_id,api_key_id,invocation_id)
    SELECT request_id,api_key_id,invocation_id FROM openai_consumption ON CONFLICT DO NOTHING;
