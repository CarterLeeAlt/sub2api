CREATE INDEX CONCURRENTLY IF NOT EXISTS ops_delivery_active_requests
    ON ops_delivery_requests(started_at, id)
    WHERE outcome = 'active' AND ended_at IS NULL;
