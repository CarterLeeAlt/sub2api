-- Independent of request logs and customer charges; survives their cleanup.
CREATE TABLE IF NOT EXISTS openai_consumption_prices (
    version TEXT NOT NULL,
    model TEXT NOT NULL,
    price JSONB NOT NULL,
    PRIMARY KEY (version, model)
);

CREATE TABLE IF NOT EXISTS openai_consumption (
    request_id TEXT NOT NULL,
    api_key_id BIGINT NOT NULL,
    account_id BIGINT NOT NULL,
    member_identity TEXT NOT NULL,
    pool TEXT NOT NULL,
    completed_at TIMESTAMPTZ NOT NULL,
    recorded_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    status TEXT NOT NULL,
    cost_usd NUMERIC(24,8) NOT NULL CHECK(cost_usd >= 0),
    detail JSONB NOT NULL,
    PRIMARY KEY (request_id, api_key_id)
);
CREATE INDEX IF NOT EXISTS openai_consumption_account_time ON openai_consumption(account_id,completed_at);
CREATE INDEX IF NOT EXISTS openai_consumption_member_time ON openai_consumption(member_identity,pool,completed_at);
CREATE INDEX IF NOT EXISTS openai_consumption_retention ON openai_consumption(recorded_at);

CREATE TABLE IF NOT EXISTS openai_consumption_daily (
    account_id BIGINT NOT NULL,
    member_identity TEXT NOT NULL,
    pool TEXT NOT NULL,
    day DATE NOT NULL,
    valuation_hash TEXT NOT NULL,
    valuation JSONB NOT NULL,
    requests BIGINT NOT NULL,
    incomplete_requests BIGINT NOT NULL,
    cost_usd NUMERIC(24,8) NOT NULL CHECK(cost_usd >= 0),
    first_completed_at TIMESTAMPTZ NOT NULL,
    last_completed_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY(account_id,member_identity,pool,day,valuation_hash)
);
CREATE INDEX IF NOT EXISTS openai_consumption_daily_member ON openai_consumption_daily(member_identity,pool,day);
