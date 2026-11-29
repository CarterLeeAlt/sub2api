-- Durable image charges are additive to ordinary Redis quota snapshots.
-- The active quota row owns the window and reset lifecycle; reconfiguration
-- creates a new quota id, so old charges cannot consume a new allocation.
CREATE SEQUENCE user_platform_quota_window_version_seq;
ALTER TABLE user_platform_quotas ADD COLUMN window_version bigint NOT NULL DEFAULT 0;
ALTER TABLE user_platform_quotas ALTER COLUMN window_version
    SET DEFAULT nextval('user_platform_quota_window_version_seq');
CREATE TABLE image_task_platform_quota_usage (
    request_id text NOT NULL,
    api_key_id bigint NOT NULL,
    quota_id bigint NOT NULL REFERENCES user_platform_quotas(id) ON DELETE CASCADE,
    amount numeric(20,8) NOT NULL CHECK (amount > 0),
    created_at timestamptz NOT NULL,
    PRIMARY KEY (request_id, api_key_id)
);
CREATE INDEX image_task_platform_quota_window_idx
    ON image_task_platform_quota_usage(quota_id, created_at) INCLUDE (amount);
CREATE INDEX image_task_platform_quota_expiry_idx
    ON image_task_platform_quota_usage(created_at, request_id, api_key_id);
