package repository

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

type durableImageUsageRepository struct{ db *sql.DB }

func NewDurableImageUsageRepository(db *sql.DB) service.DurableImageUsageRepository {
	return &durableImageUsageRepository{db: db}
}

// Image quota events are needed only by the daily, weekly and rolling 30-day
// windows. Billing dedup/receipts have their own retention and remain untouched.
func (r *durableImageUsageRepository) PruneImageUsage(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := pruneOpenAIConsumption(ctx, r.db); err != nil {
		return err
	}
	for range 16 {
		result, err := r.db.ExecContext(ctx, `WITH expired AS (
			SELECT request_id,api_key_id FROM image_task_platform_quota_usage
			WHERE created_at<now()-interval '720 hours' ORDER BY created_at,request_id,api_key_id
			LIMIT 1000 FOR UPDATE SKIP LOCKED
		) DELETE FROM image_task_platform_quota_usage i USING expired e
		WHERE i.request_id=e.request_id AND i.api_key_id=e.api_key_id`)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count < 1000 {
			return nil
		}
	}
	return nil
}

func (r *durableImageUsageRepository) ApplyImageUsage(ctx context.Context, usage *service.ImageTaskUsage) (*service.UsageBillingApplyResult, error) {
	if usage == nil || usage.Command == nil || usage.Log == nil || usage.Cost == nil {
		return nil, errors.New("incomplete durable image usage")
	}
	cmd, receipt := *usage.Command, *usage.Log
	cmd.Normalize()
	if cmd.RequestID == "" || receipt.RequestID != cmd.RequestID || receipt.APIKeyID != cmd.APIKeyID || receipt.UserID != cmd.UserID || receipt.AccountID != cmd.AccountID {
		return nil, errors.New("durable image command and receipt identities differ")
	}
	if usage.Platform != "" && !domain.IsConcretePlatform(usage.Platform) {
		return nil, errors.New("invalid durable image quota platform")
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	billing := usageBillingRepository{db: r.db}
	if err := lockOpenAIConsumptionCommands(ctx, tx, &cmd); err != nil {
		return nil, err
	}
	applied, err := billing.claimUsageBillingKey(ctx, tx, &cmd)
	if err != nil {
		return nil, err
	}
	result := &service.UsageBillingApplyResult{Applied: applied}
	if applied && usage.SimpleMode {
		if err := recordOpenAIConsumption(ctx, tx, &cmd); err != nil {
			return nil, err
		}
	}
	if applied && !usage.SimpleMode {
		if err := billing.applyUsageBillingEffects(ctx, tx, &cmd, result); err != nil {
			return nil, err
		}
	}
	receipt.BillingSettled = !usage.SimpleMode
	logs := usageLogRepository{}
	inserted, err := logs.createSingle(ctx, tx, &receipt)
	if err != nil {
		return nil, err
	}
	if !inserted && receipt.BillingSettled && receipt.ActualCost > 0 {
		if _, err := tx.ExecContext(ctx, settleUsageLogSQL, prepareUsageLogInsert(&receipt).args...); err != nil {
			return nil, err
		}
	}
	if applied && !usage.SimpleMode && !usage.SimpleModeKeyRateLimitOnly && !usage.SubscriptionBilling && cmd.BalanceCost > 0 && usage.Platform != "" {
		now := time.Now().UTC()
		if err := ensureImageQuotaWindows(ctx, tx, cmd.UserID, usage.Platform, now, nil); err != nil {
			return nil, err
		}
		// A separate component cannot be overwritten by an ordinary Redis snapshot.
		// The event and the monetary dedup claim commit in the same transaction.
		_, err = tx.ExecContext(ctx, `INSERT INTO image_task_platform_quota_usage(request_id,api_key_id,quota_id,amount,created_at)
			SELECT $1,$2,id,$3,$4 FROM user_platform_quotas
			WHERE user_id=$5 AND platform=$6 AND deleted_at IS NULL
			AND (daily_limit_usd IS NOT NULL OR weekly_limit_usd IS NOT NULL OR monthly_limit_usd IS NOT NULL)
			ON CONFLICT(request_id,api_key_id) DO NOTHING`, cmd.RequestID, cmd.APIKeyID, cmd.BalanceCost, now, cmd.UserID, usage.Platform)
		if err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return result, nil
}

// Only initial adoption uses a live Redis window. Afterwards PG windows are
// authoritative, and window_version fences flusher snapshots and cache resets.
func ensureImageQuotaWindows(ctx context.Context, q sqlExecutor, userID int64, platform string, now time.Time, hint *service.UserPlatformQuotaCacheEntry) error {
	day, week, month := timezone.StartOfDay(now), timezone.StartOfWeek(now), now.UTC().Truncate(time.Second)
	var hintDay, hintWeek, hintMonth *time.Time
	if hint != nil && hint.SchemaVersion == service.UserPlatformQuotaCacheSchemaV1 {
		if hint.DailyWindowStart != nil && !hint.DailyWindowStart.Before(day) {
			hintDay = hint.DailyWindowStart
		}
		if hint.WeeklyWindowStart != nil && !hint.WeeklyWindowStart.Before(week) {
			hintWeek = hint.WeeklyWindowStart
		}
		if hint.MonthlyWindowStart != nil && now.Sub(*hint.MonthlyWindowStart) < 30*24*time.Hour {
			hintMonth = hint.MonthlyWindowStart
		}
	}
	_, err := q.ExecContext(ctx, `UPDATE user_platform_quotas SET
		daily_usage_usd=CASE WHEN daily_window_start IS NULL OR daily_window_start<$3 THEN 0 ELSE daily_usage_usd END,
		weekly_usage_usd=CASE WHEN weekly_window_start IS NULL OR weekly_window_start<$4 THEN 0 ELSE weekly_usage_usd END,
		monthly_usage_usd=CASE WHEN monthly_window_start IS NULL OR monthly_window_start+interval '720 hours'<=$5 THEN 0 ELSE monthly_usage_usd END,
		daily_window_start=CASE WHEN window_version=0 AND $6::timestamptz IS NOT NULL THEN $6
		 WHEN daily_window_start IS NULL OR daily_window_start<$3 THEN $3 ELSE daily_window_start END,
		weekly_window_start=CASE WHEN window_version=0 AND $7::timestamptz IS NOT NULL THEN $7
		 WHEN weekly_window_start IS NULL OR weekly_window_start<$4 THEN $4 ELSE weekly_window_start END,
		monthly_window_start=CASE WHEN window_version=0 AND $8::timestamptz IS NOT NULL THEN $8
		 WHEN monthly_window_start IS NULL OR monthly_window_start+interval '720 hours'<=$5 THEN $5 ELSE monthly_window_start END,
		window_version=nextval('user_platform_quota_window_version_seq')
		WHERE user_id=$1 AND platform=$2 AND deleted_at IS NULL
		AND (window_version=0 OR daily_window_start IS NULL OR daily_window_start<$3
		 OR weekly_window_start IS NULL OR weekly_window_start<$4
		 OR monthly_window_start IS NULL OR monthly_window_start+interval '720 hours'<=$5)`,
		userID, platform, day, week, month, hintDay, hintWeek, hintMonth)
	return err
}

const imageQuotaSums = `COALESCE(SUM(i.amount) FILTER(WHERE i.created_at>=q.daily_window_start),0),
	COALESCE(SUM(i.amount) FILTER(WHERE i.created_at>=q.weekly_window_start),0),
	COALESCE(SUM(i.amount) FILTER(WHERE i.created_at>=q.monthly_window_start),0)`

func (r *durableImageUsageRepository) LoadImagePlatformQuota(ctx context.Context, userID int64, platform string, now time.Time, hint *service.UserPlatformQuotaCacheEntry) (*service.ImagePlatformQuota, error) {
	state, err := readImagePlatformQuota(ctx, r.db, userID, platform)
	if err != nil || state == nil {
		return state, err
	}
	base := state.Base
	if base.WindowVersion > 0 && base.DailyWindowStart != nil && !base.DailyWindowStart.Before(timezone.StartOfDay(now)) &&
		base.WeeklyWindowStart != nil && !base.WeeklyWindowStart.Before(timezone.StartOfWeek(now)) &&
		base.MonthlyWindowStart != nil && now.Sub(*base.MonthlyWindowStart) < 30*24*time.Hour {
		return state, nil
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := ensureImageQuotaWindows(ctx, tx, userID, platform, now, hint); err != nil {
		return nil, err
	}
	state, err = readImagePlatformQuota(ctx, tx, userID, platform)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return state, nil
}

func readImagePlatformQuota(ctx context.Context, q sqlExecutor, userID int64, platform string) (*service.ImagePlatformQuota, error) {
	base := &service.UserPlatformQuotaCacheEntry{SchemaVersion: service.UserPlatformQuotaCacheSchemaV1}
	state := &service.ImagePlatformQuota{Base: base}
	err := scanSingleRow(ctx, q, `SELECT q.id,q.daily_limit_usd,q.weekly_limit_usd,q.monthly_limit_usd,
		q.daily_usage_usd,q.weekly_usage_usd,q.monthly_usage_usd,
		q.daily_window_start,q.weekly_window_start,q.monthly_window_start,q.window_version, `+imageQuotaSums+`
		FROM user_platform_quotas q LEFT JOIN image_task_platform_quota_usage i ON i.quota_id=q.id
		AND i.created_at>=LEAST(q.daily_window_start,q.weekly_window_start,q.monthly_window_start)
		WHERE q.user_id=$1 AND q.platform=$2 AND q.deleted_at IS NULL GROUP BY q.id`, []any{userID, platform},
		&base.QuotaID, &base.DailyLimitUSD, &base.WeeklyLimitUSD, &base.MonthlyLimitUSD,
		&base.DailyUsageUSD, &base.WeeklyUsageUSD, &base.MonthlyUsageUSD,
		&base.DailyWindowStart, &base.WeeklyWindowStart, &base.MonthlyWindowStart, &base.WindowVersion,
		&state.DailyUsage, &state.WeeklyUsage, &state.MonthlyUsage)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return state, nil
}
