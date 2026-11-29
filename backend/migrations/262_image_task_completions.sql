-- Final image results and their priced settlements share one durable commit.
CREATE TABLE image_task_completions (
    task_id text PRIMARY KEY,
    task jsonb NOT NULL,
    usage jsonb,
    next_attempt_at timestamptz NOT NULL DEFAULT now(),
    settled_at timestamptz,
    last_error text,
    expires_at timestamptz NOT NULL,
    CHECK (task->>'status' IN ('completed', 'failed')),
    CHECK (task->>'id' = task_id)
);
CREATE INDEX image_task_completions_pending_idx ON image_task_completions(next_attempt_at)
    WHERE usage IS NOT NULL AND settled_at IS NULL;
CREATE INDEX image_task_completions_expiry_idx ON image_task_completions(expires_at)
    WHERE usage IS NULL OR settled_at IS NOT NULL;
