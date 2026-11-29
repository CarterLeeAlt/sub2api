//go:build unit

package service

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/migrations"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func newOpsCleanupTestDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("OPS_CLEANUP_TEST_DSN")
	if dsn == "" {
		t.Skip("requires isolated OPS_CLEANUP_TEST_DSN")
	}
	base, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	schema := fmt.Sprintf("ops_cleanup_%d", time.Now().UnixNano())
	_, err = base.Exec("CREATE SCHEMA " + schema)
	require.NoError(t, err)
	parsed, err := url.Parse(dsn)
	require.NoError(t, err)
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	db, err := sql.Open("postgres", parsed.String())
	require.NoError(t, err)
	db.SetMaxOpenConns(6)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
		_, err := base.Exec("DROP SCHEMA " + schema + " CASCADE")
		require.NoError(t, err)
		require.NoError(t, base.Close())
	})
	for _, name := range []string{"257_ops_delivery.sql", "259_ops_delivery_body_batches.sql", "260_ops_delivery_timing.sql"} {
		ddl, err := migrations.FS.ReadFile(name)
		require.NoError(t, err)
		_, err = db.Exec(string(ddl))
		require.NoError(t, err)
	}
	return db
}

func seedOpsCleanupRows(t *testing.T, db *sql.DB, count int, cutoff time.Time) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO ops_delivery_requests
		(id,started_at,ended_at,request_id,platform,group_id,model,outcome,chars,tokens,unknown_chars,first_chars,first_tokens,attempts,upstream_errors,limited_attempts,incomplete_measurement,stream,body_batches,timing)
		SELECT ('00000000-0000-0000-0000-'||lpad(i::text,12,'0'))::uuid,
		$2::timestamptz-interval '4 days'+(i%86400)*interval '1 second',
		$2::timestamptz-interval '4 days'+(i%86400)*interval '1 second'+interval '8 seconds',
		i::text,'openai',1,'ops-cleanup','completed',4000,1000,0,100,25,1,0,0,false,true,2,
		'{"ended_ms":8000,"first_content_ms":100,"attempts":[{"status":200}],"kinds":{"text":true}}'::jsonb
		FROM generate_series(1,$1) i`, count, cutoff)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO ops_delivery_buckets SELECT id,started_at,2000,500,0 FROM ops_delivery_requests`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO ops_delivery_coverage SELECT DISTINCT bucket FROM ops_delivery_buckets`)
	require.NoError(t, err)
}

func opsCleanupRowCounts(t *testing.T, db *sql.DB) (coverage, buckets, requests int) {
	t.Helper()
	require.NoError(t, db.QueryRow(`SELECT
		(SELECT count(*) FROM ops_delivery_coverage),
		(SELECT count(*) FROM ops_delivery_buckets),
		(SELECT count(*) FROM ops_delivery_requests)`).Scan(&coverage, &buckets, &requests))
	return
}

func TestOpsDeliveryCleanupPostgresBoundaries(t *testing.T) {
	db := newOpsCleanupTestDB(t)
	cutoff := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
	seedOpsCleanupRows(t, db, 6, cutoff)
	for _, query := range []string{`UPDATE ops_delivery_requests SET
		started_at=CASE request_id WHEN '4' THEN $1::timestamptz-interval '1 day 1 microsecond'
		WHEN '5' THEN $1::timestamptz-interval '1 day' WHEN '6' THEN $1::timestamptz ELSE started_at END,
		ended_at=CASE request_id WHEN '1' THEN $1::timestamptz-interval '1 microsecond'
		WHEN '2' THEN $1::timestamptz WHEN '3' THEN $1::timestamptz+interval '1 microsecond' ELSE NULL END`,
		`INSERT INTO ops_delivery_buckets SELECT id,$1::timestamptz,2000,500,0 FROM ops_delivery_requests`,
		`INSERT INTO ops_delivery_coverage VALUES ($1::timestamptz),($1::timestamptz+interval '5 seconds')`,
	} {
		_, err := db.Exec(query, cutoff)
		require.NoError(t, err)
	}
	require.NoError(t, deleteOldDeliveryRows(t.Context(), db, cutoff))
	coverage, buckets, requests := opsCleanupRowCounts(t, db)
	require.Equal(t, 2, coverage)
	require.Equal(t, 4, buckets) // Children of expired requests retain ON DELETE CASCADE semantics.
	require.Equal(t, 4, requests)
	var ids string
	require.NoError(t, db.QueryRow(`SELECT string_agg(request_id,',' ORDER BY request_id) FROM ops_delivery_requests`).Scan(&ids))
	require.Equal(t, "2,3,5,6", ids)
	require.NoError(t, deleteOldDeliveryRows(t.Context(), db, cutoff))
	coverage, buckets, requests = opsCleanupRowCounts(t, db)
	require.Equal(t, []int{2, 4, 4}, []int{coverage, buckets, requests})
}

func TestOpsDeliveryCleanupPostgresInterruptedBatches(t *testing.T) {
	for _, phase := range []string{"coverage", "buckets", "requests"} {
		for _, stop := range []string{"timeout", "cancel"} {
			t.Run(phase+"/"+stop, func(t *testing.T) {
				db := newOpsCleanupTestDB(t)
				cutoff := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
				seedOpsCleanupRows(t, db, 6000, cutoff)
				blocker, err := db.BeginTx(t.Context(), nil)
				require.NoError(t, err)
				defer func() { _ = blocker.Rollback() }()
				var pid int
				require.NoError(t, blocker.QueryRow("SELECT pg_backend_pid()").Scan(&pid))
				lock := map[string]string{
					"coverage": `SELECT bucket FROM ops_delivery_coverage ORDER BY bucket DESC LIMIT 1 FOR UPDATE`,
					"buckets":  `SELECT bucket FROM ops_delivery_buckets ORDER BY bucket DESC,id DESC LIMIT 1 FOR UPDATE`,
					"requests": `SELECT started_at FROM ops_delivery_requests ORDER BY id DESC LIMIT 1 FOR UPDATE`,
				}[phase]
				var lockedAt time.Time
				require.NoError(t, blocker.QueryRow(lock).Scan(&lockedAt))
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				started := time.Now()
				go func() { done <- deleteOldDeliveryRows(ctx, db, cutoff) }()
				require.Eventually(t, func() bool {
					var blocked bool
					err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&blocked)
					return err == nil && blocked
				}, 3*time.Second, 10*time.Millisecond)
				if stop == "cancel" {
					cancel()
				}
				err = <-done
				require.ErrorContains(t, err, "clean ops delivery "+phase)
				require.Less(t, time.Since(started), opsCleanupBatchTimeout+3*time.Second)
				coverage, buckets, requests := opsCleanupRowCounts(t, db)
				want := map[string][]int{"coverage": {1000, 6000, 6000}, "buckets": {0, 1000, 6000}, "requests": {0, 0, 1000}}[phase]
				require.Equal(t, want, []int{coverage, buckets, requests}, "completed batches remain committed; later phases do not run")
				t.Logf("phase=%s stop=%s elapsed=%s retained=%v", phase, stop, time.Since(started), want)
				require.NoError(t, blocker.Rollback())
				require.NoError(t, deleteOldDeliveryRows(t.Context(), db, cutoff))
				coverage, buckets, requests = opsCleanupRowCounts(t, db)
				require.Equal(t, []int{0, 0, 0}, []int{coverage, buckets, requests}, "next run includes the formerly locked row")
			})
		}
	}
}

func TestOpsDeliveryCleanupPostgresConcurrentCompletion(t *testing.T) {
	db := newOpsCleanupTestDB(t)
	cutoff := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
	seedOpsCleanupRows(t, db, 1, cutoff)
	_, err := db.Exec(`UPDATE ops_delivery_requests SET ended_at=NULL`)
	require.NoError(t, err)
	blocker, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = blocker.Rollback() }()
	var pid int
	require.NoError(t, blocker.QueryRow(`SELECT pg_backend_pid()`).Scan(&pid))
	_, err = blocker.Exec(`UPDATE ops_delivery_requests SET ended_at=$1`, cutoff)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- deleteOldDeliveryRows(t.Context(), db, cutoff) }()
	require.Eventually(t, func() bool {
		var blocked bool
		err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&blocked)
		return err == nil && blocked
	}, 3*time.Second, 10*time.Millisecond)
	require.NoError(t, blocker.Commit())
	require.NoError(t, <-done)
	_, _, requests := opsCleanupRowCounts(t, db)
	require.Equal(t, 1, requests, "the DELETE must recheck retention after waiting for a newly completed request")
}
