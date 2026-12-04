package service

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/lib/pq"
)

const (
	opsCleanupDefaultSchedule  = "0 2 * * *"
	opsCleanupBatchSize        = 5000
	opsCleanupBatchTimeout     = 5 * time.Second
	opsCleanupCronStopTimeout  = 3 * time.Second
	opsCleanupRunTimeout       = 30 * time.Minute
	opsCleanupHeartbeatTimeout = 2 * time.Second
	opsDeliveryOrphanAge       = 30 * time.Minute
	opsDeliveryIdleThreshold   = 5 * time.Minute
)

type opsCleanupTarget struct {
	retentionDays int
	table         string
	timeCol       string
	castDate      bool
	counter       *int64
}

type opsCleanupDeletedCounts struct {
	errorLogs      int64
	ingressRejects int64
	alertEvents    int64
	systemLogs     int64
	logAudits      int64
	systemMetrics  int64
	hourlyPreagg   int64
	dailyPreagg    int64
}

func (c opsCleanupDeletedCounts) String() string {
	return fmt.Sprintf(
		"error_logs=%d ingress_rejects=%d alert_events=%d system_logs=%d log_audits=%d system_metrics=%d hourly_preagg=%d daily_preagg=%d",
		c.errorLogs,
		c.ingressRejects,
		c.alertEvents,
		c.systemLogs,
		c.logAudits,
		c.systemMetrics,
		c.hourlyPreagg,
		c.dailyPreagg,
	)
}

// opsCleanupPlan 把"保留天数"翻译成具体的清理动作。
//   - days < 0  → 跳过该项清理（ok=false），保留兼容老数据
//   - days == 0 → TRUNCATE TABLE（O(1) 全清），truncate=true
//   - days > 0  → 批量 DELETE 早于 now-N天 的行，cutoff = now - N 天
func opsCleanupPlan(now time.Time, days int) (cutoff time.Time, truncate, ok bool) {
	if days < 0 {
		return time.Time{}, false, false
	}
	if days == 0 {
		return time.Time{}, true, true
	}
	return now.AddDate(0, 0, -days), false, true
}

func opsCleanupRunOne(
	ctx context.Context,
	db *sql.DB,
	truncate bool,
	cutoff time.Time,
	table, timeCol string,
	castDate bool,
	batchSize int,
) (int64, error) {
	if truncate {
		return truncateOpsTable(ctx, db, table)
	}
	return deleteOldRowsByID(ctx, db, table, timeCol, cutoff, batchSize, castDate)
}

func deleteOldRowsByID(
	ctx context.Context,
	db *sql.DB,
	table string,
	timeColumn string,
	cutoff time.Time,
	batchSize int,
	castCutoffToDate bool,
) (int64, error) {
	if db == nil {
		return 0, nil
	}
	if batchSize <= 0 {
		batchSize = opsCleanupBatchSize
	}

	where := fmt.Sprintf("%s < $1", timeColumn)
	if castCutoffToDate {
		where = fmt.Sprintf("%s < $1::date", timeColumn)
	}

	q := fmt.Sprintf(`
WITH batch AS (
  SELECT id FROM %s
  WHERE %s
  ORDER BY id
  LIMIT $2
)
DELETE FROM %s
WHERE id IN (SELECT id FROM batch)
`, table, where, table)
	total, err := deleteOpsRowsInBatches(ctx, db, q, cutoff, batchSize)
	if isMissingRelationError(err) {
		return total, nil
	}
	return total, err
}

// Each statement commits independently. A blocked batch is cancelled; the next
// scheduled run selects the remaining rows using the same retention predicate.
func deleteOpsRowsInBatches(ctx context.Context, db *sql.DB, query string, cutoff time.Time, batchSize int) (int64, error) {
	var total int64
	for {
		batchCtx, cancel := context.WithTimeout(ctx, opsCleanupBatchTimeout)
		res, err := db.ExecContext(batchCtx, query, cutoff, batchSize)
		cancel()
		if err != nil {
			return total, err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return total, err
		}
		total += affected
		if affected == 0 {
			break
		}
	}
	return total, nil
}

func deleteOldDeliveryRows(ctx context.Context, db *sql.DB, cutoff time.Time) error {
	// Removing coverage first keeps interrupted cleanup from presenting removed
	// measurements as observed idle time. All predicates retain their strict cutoff.
	for _, phase := range []struct{ name, query string }{
		{"coverage", `WITH batch AS (
			SELECT bucket FROM ops_delivery_coverage WHERE bucket < $1 ORDER BY bucket LIMIT $2
		) DELETE FROM ops_delivery_coverage c USING batch b WHERE c.bucket=b.bucket`},
		{"buckets", `WITH batch AS (
			SELECT id,bucket FROM ops_delivery_buckets WHERE bucket < $1 ORDER BY bucket,id LIMIT $2
		) DELETE FROM ops_delivery_buckets d USING batch b WHERE d.id=b.id AND d.bucket=b.bucket`},
		{"requests", `WITH batch AS (
			SELECT id FROM ops_delivery_requests
			WHERE ended_at < $1 OR (ended_at IS NULL AND started_at < $1 - interval '1 day')
			-- Recheck retention after waiting for a concurrent completion, then
			-- hold those selected rows until this batch commits.
			ORDER BY id LIMIT $2 FOR UPDATE
		) DELETE FROM ops_delivery_requests r USING batch b WHERE r.id=b.id`},
	} {
		if _, err := deleteOpsRowsInBatches(ctx, db, phase.query, cutoff, opsCleanupBatchSize); err != nil {
			return fmt.Errorf("clean ops delivery %s: %w", phase.name, err)
		}
	}
	return nil
}

func finishOrphanedDeliveryRows(ctx context.Context, db *sql.DB, now time.Time) error {
	const noRecentBucket = `NOT EXISTS (
		SELECT 1 FROM ops_delivery_buckets b WHERE b.id = r.id AND b.bucket >= $2
	)`
	const selectBatch = `SELECT ARRAY(
		SELECT r.id::text FROM ops_delivery_requests r
		WHERE r.outcome = 'active' AND r.ended_at IS NULL AND r.started_at < $1 AND ` + noRecentBucket + `
		ORDER BY r.started_at, r.id LIMIT $3 FOR UPDATE SKIP LOCKED
	)`
	const finishBatch = `UPDATE ops_delivery_requests r SET
		outcome = 'failed', incomplete_measurement = true,
		ended_at = GREATEST(r.started_at, COALESCE(
			(SELECT MAX(b.bucket) FROM ops_delivery_buckets b WHERE b.id = r.id), r.started_at))
		WHERE r.id = ANY($1::uuid[]) AND ` + noRecentBucket

	startedBefore := now.Add(-opsDeliveryOrphanAge)
	recentSince := now.Add(-opsDeliveryIdleThreshold)
	for {
		batchCtx, cancel := context.WithTimeout(ctx, opsCleanupBatchTimeout)
		n, err := func() (int, error) {
			tx, err := db.BeginTx(batchCtx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
			if err != nil {
				return 0, err
			}
			defer func() { _ = tx.Rollback() }()
			var ids pq.StringArray
			if err := tx.QueryRowContext(batchCtx, selectBatch, startedBefore, recentSince, opsCleanupBatchSize).Scan(&ids); err != nil {
				return 0, err
			}
			if len(ids) == 0 {
				return 0, nil
			}
			// The collector updates request rows before writing their buckets in one
			// transaction. Recheck activity with a fresh snapshot after locking.
			if _, err := tx.ExecContext(batchCtx, finishBatch, ids, recentSince); err != nil {
				return 0, err
			}
			return len(ids), tx.Commit()
		}()
		cancel()
		if err != nil {
			return fmt.Errorf("finish orphaned ops delivery requests: %w", err)
		}
		if n < opsCleanupBatchSize {
			return nil
		}
	}
}

// truncateOpsTable 用 TRUNCATE TABLE 清空指定表，先 SELECT COUNT(*) 取得清空前行数用于 heartbeat。
func truncateOpsTable(ctx context.Context, db *sql.DB, table string) (int64, error) {
	if db == nil {
		return 0, nil
	}
	var count int64
	if err := db.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM %s", table)).Scan(&count); err != nil {
		if isMissingRelationError(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("count %s: %w", table, err)
	}
	if count == 0 {
		return 0, nil
	}
	if _, err := db.ExecContext(ctx, fmt.Sprintf("TRUNCATE TABLE %s", table)); err != nil {
		if isMissingRelationError(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("truncate %s: %w", table, err)
	}
	return count, nil
}

func isMissingRelationError(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "does not exist") && strings.Contains(s, "relation")
}
