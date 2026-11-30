package repository

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"sort"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

// All settlement entry points acquire member locks and insert immutable prices
// in a common order before dedup and monetary rows, including the entire batch.
func lockOpenAIConsumptionCommands(ctx context.Context, exec sqlExecutor, commands ...*service.UsageBillingCommand) error {
	members := map[string]bool{}
	for _, command := range commands {
		if command != nil && command.OpenAIConsumption != nil && command.OpenAIConsumption.MemberIdentity != "" {
			members[command.OpenAIConsumption.MemberIdentity] = true
		}
	}
	keys := make([]string, 0, len(members))
	for member := range members {
		keys = append(keys, member)
	}
	sort.Strings(keys)
	for _, member := range keys {
		if err := lockOpenAIConsumptionMember(ctx, exec, member); err != nil {
			return err
		}
	}
	return storeOpenAIConsumptionPrices(ctx, exec, commands...)
}

func storeOpenAIConsumptionPrices(ctx context.Context, exec sqlExecutor, commands ...*service.UsageBillingCommand) error {
	type priceRow struct{ version, model, body string }
	rows := map[string]priceRow{}
	for _, command := range commands {
		if command == nil || command.OpenAIConsumption == nil {
			continue
		}
		for _, part := range command.OpenAIConsumption.Parts {
			if part.Price == nil || part.Price.Version == "" {
				continue
			}
			body, err := json.Marshal(canonicalOpenAIConsumptionPrice(part.Price))
			if err != nil {
				return err
			}
			key := part.Price.Version + "\x00" + part.Model
			if existing, ok := rows[key]; ok && existing.body != string(body) {
				return fmt.Errorf("conflicting frozen OpenAI price %s/%s", part.Price.Version, part.Model)
			}
			rows[key] = priceRow{part.Price.Version, part.Model, string(body)}
		}
	}
	keys := make([]string, 0, len(rows))
	for key := range rows {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		row := rows[key]
		if _, err := exec.ExecContext(ctx, `INSERT INTO openai_consumption_prices(version,model,price) VALUES($1,$2,$3) ON CONFLICT DO NOTHING`, row.version, row.model, row.body); err != nil {
			return err
		}
	}
	return nil
}

// A fallback reason belongs to a lookup attempt; the same immutable built-in
// price version can be used with different official-catalog availability.
func canonicalOpenAIConsumptionPrice(price *service.PlatformModelPrice) *service.PlatformModelPrice {
	if price == nil {
		return nil
	}
	copy := *price
	copy.FallbackReason = ""
	return &copy
}

func recordOpenAIConsumption(ctx context.Context, tx *sql.Tx, cmd *service.UsageBillingCommand) error {
	if cmd.OpenAIConsumption == nil {
		return nil
	}
	entry := *cmd.OpenAIConsumption
	if entry.CompletedAt.IsZero() || entry.PricingAt.IsZero() || entry.CostUSD < 0 || math.IsNaN(entry.CostUSD) || math.IsInf(entry.CostUSD, 0) || len(entry.Parts) == 0 {
		return fmt.Errorf("invalid OpenAI consumption event")
	}
	entry.Parts = append([]service.OpenAIConsumptionPart(nil), entry.Parts...)
	if err := lockOpenAIConsumptionCommands(ctx, tx, cmd); err != nil {
		return err
	}
	var invocation any
	if entry.InvocationID != "" {
		invocation = entry.InvocationID
	}
	claim, err := tx.ExecContext(ctx, `INSERT INTO openai_consumption_claims(request_id,api_key_id,invocation_id) VALUES($1,$2,$3) ON CONFLICT DO NOTHING`, cmd.RequestID, cmd.APIKeyID, invocation)
	if err != nil {
		return err
	}
	claimed, err := claim.RowsAffected()
	if err != nil || claimed == 0 {
		return err
	}
	type valuationPart struct{ Model, Source, Tier, Version, Status string }
	valuation := make([]valuationPart, 0, len(entry.Parts))
	for i := range entry.Parts {
		part := &entry.Parts[i]
		valuation = append(valuation, valuationPart{part.Model, part.Source, part.ServiceTier, part.PriceVersion, part.Status})
		part.Price = nil
	}
	detail, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO openai_consumption(request_id,api_key_id,account_id,member_identity,pool,completed_at,status,cost_usd,detail,invocation_id)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) ON CONFLICT DO NOTHING`, cmd.RequestID, cmd.APIKeyID, cmd.AccountID, entry.MemberIdentity, entry.Pool, entry.CompletedAt, entry.Status, entry.CostUSD, string(detail), invocation)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil || count == 0 {
		return err
	}
	// A recovered placeholder counted one unknown invocation, not a second
	// request. Replace only that placeholder when genuine delayed usage arrives;
	// the arriving entry retains its own complete/incomplete status unchanged.
	if entry.InvocationID != "" {
		_, err = tx.ExecContext(ctx, `UPDATE openai_consumption_daily d SET requests=d.requests-1,incomplete_requests=d.incomplete_requests-1
		 FROM openai_consumption_invocations i WHERE i.id=$1 AND i.status='unmetered'
		 AND d.account_id=i.account_id AND d.member_identity=i.member_identity AND d.pool=i.pool
		 AND d.day=(i.finished_at AT TIME ZONE 'UTC')::date AND d.valuation=$2::jsonb`, entry.InvocationID, `{"status":"usage_missing","parts":[]}`)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM openai_consumption_daily d USING openai_consumption_invocations i
		 WHERE i.id=$1 AND i.status='unmetered' AND d.account_id=i.account_id AND d.member_identity=i.member_identity AND d.pool=i.pool
		 AND d.day=(i.finished_at AT TIME ZONE 'UTC')::date AND d.valuation=$2::jsonb AND d.requests=0 AND d.incomplete_requests=0 AND d.cost_usd=0`, entry.InvocationID, `{"status":"usage_missing","parts":[]}`)
		if err != nil {
			return err
		}
	}
	value, err := json.Marshal(struct {
		Status string          `json:"status"`
		Parts  []valuationPart `json:"parts"`
	}{entry.Status, valuation})
	if err != nil {
		return err
	}
	incomplete := 0
	if entry.Status != "complete" {
		incomplete = 1
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO openai_consumption_daily(account_id,member_identity,pool,day,valuation_hash,valuation,requests,incomplete_requests,cost_usd,first_completed_at,last_completed_at)
		VALUES($1,$2,$3,($4::timestamptz AT TIME ZONE 'UTC')::date,$5,$6,1,$7,$8,$4,$4)
		ON CONFLICT(account_id,member_identity,pool,day,valuation_hash) DO UPDATE SET
		requests=openai_consumption_daily.requests+1,incomplete_requests=openai_consumption_daily.incomplete_requests+EXCLUDED.incomplete_requests,
		cost_usd=openai_consumption_daily.cost_usd+EXCLUDED.cost_usd,
		first_completed_at=LEAST(openai_consumption_daily.first_completed_at,EXCLUDED.first_completed_at),
		last_completed_at=GREATEST(openai_consumption_daily.last_completed_at,EXCLUDED.last_completed_at)`, cmd.AccountID, entry.MemberIdentity, entry.Pool, entry.CompletedAt, fmt.Sprintf("%x", sha256.Sum256(value)), string(value), incomplete, entry.CostUSD)
	if err != nil {
		return err
	}
	return updateOpenAIQuotaConsumption(ctx, tx, entry)
}

func pruneOpenAIConsumption(ctx context.Context, db *sql.DB) error {
	if err := recoverOpenAIConsumption(ctx, db); err != nil {
		return err
	}
	// 每类最多清理 16 批，每批 1000 条；累计金额、价卡和幂等键长期保留。
	// 删除前将边界与缺失证据转入观测，冻结用量尚待恢复的调用不参与清理。
	for _, invocations := range []bool{false, true} {
		for range 16 {
			count, err := archiveOpenAIConsumptionBatch(ctx, db, invocations)
			if err != nil {
				return err
			}
			if count < 1000 {
				break
			}
		}
	}
	return nil
}

// 候选读取不取行锁；先按成员排序取得事务锁，再锁住并重验候选。
// invocation 与明细共用这一路径，避免与结算的成员→行锁顺序形成循环等待。
// 明细先归档时，账本金额转存至 invocation.consumption；调用先归档时，
// 边界证据已由 invocation 写入观测，关联明细（invocation_id 非空）不再重复计入边界。
func archiveOpenAIConsumptionBatch(ctx context.Context, db *sql.DB, invocations bool) (int64, error) {
	selectSQL := `SELECT request_id,api_key_id,member_identity FROM openai_consumption c
	 WHERE recorded_at < now()-interval '90 days' AND completed_at < now()-interval '90 days'
	 AND NOT EXISTS(SELECT 1 FROM openai_consumption_invocations i WHERE i.id=c.invocation_id AND i.status IN ('pending','awaiting','unmetered'))
	 ORDER BY recorded_at,request_id,api_key_id LIMIT 1000`
	if invocations {
		selectSQL = `SELECT id,0::bigint,member_identity FROM openai_consumption_invocations
		 WHERE started_at < now()-interval '90 days' AND (finished_at IS NULL OR finished_at < now()-interval '90 days')
		 AND status NOT IN ('pending','awaiting') AND NOT(status='unmetered' AND consumption IS NOT NULL)
		 ORDER BY started_at,id LIMIT 1000`
	}
	rows, err := db.QueryContext(ctx, selectSQL)
	if err != nil {
		return 0, err
	}
	var ids, members []string
	var apiKeys []int64
	memberSet := map[string]bool{}
	for rows.Next() {
		var id, member string
		var apiKey int64
		if err := rows.Scan(&id, &apiKey, &member); err != nil {
			_ = rows.Close()
			return 0, err
		}
		ids, apiKeys, members = append(ids, id), append(apiKeys, apiKey), append(members, member)
		memberSet[member] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	ordered := make([]string, 0, len(memberSet))
	for member := range memberSet {
		ordered = append(ordered, member)
	}
	sort.Strings(ordered)
	for _, member := range ordered {
		if err := lockOpenAIConsumptionMember(ctx, tx, member); err != nil {
			return 0, err
		}
	}
	archiveSQL := `WITH expired AS MATERIALIZED (
	 SELECT c.* FROM openai_consumption c JOIN unnest($1::text[],$2::bigint[],$3::text[]) AS wanted(id,api_key_id,member_identity)
	 ON c.request_id=wanted.id AND c.api_key_id=wanted.api_key_id AND c.member_identity=wanted.member_identity
	 WHERE c.recorded_at < now()-interval '90 days' AND c.completed_at < now()-interval '90 days'
	 AND NOT EXISTS(SELECT 1 FROM openai_consumption_invocations i WHERE i.id=c.invocation_id AND i.status IN ('pending','awaiting','unmetered'))
	 ORDER BY c.request_id,c.api_key_id FOR UPDATE OF c
	), transferred AS (
	 UPDATE openai_consumption_invocations i SET consumption=COALESCE(i.consumption,'{}'::jsonb) ||
	 jsonb_build_object('quota_boundary_cost_usd',c.cost_usd,'quota_boundary_cost_unknown',c.status<>'complete')
	 FROM expired c WHERE i.id=c.invocation_id AND i.member_identity=c.member_identity AND i.pool=c.pool AND i.status='settled'
	 RETURNING i.id
	), effects AS (
	 SELECT o.member_identity,o.pool,o.window_kind,o.generation,
	 COUNT(*) FILTER(WHERE (c.detail->>'pricing_at')::timestamptz <= o.query_ended AND c.completed_at >= o.query_started) AS boundary,
	 COALESCE(SUM(c.cost_usd) FILTER(WHERE (c.detail->>'pricing_at')::timestamptz <= o.query_ended AND c.completed_at >= o.query_started),0) AS boundary_cost_usd,
	 COALESCE(BOOL_OR(c.status<>'complete') FILTER(WHERE (c.detail->>'pricing_at')::timestamptz <= o.query_ended AND c.completed_at >= o.query_started),FALSE) AS boundary_cost_unknown,
	 BOOL_OR(c.detail->>'pricing_at' IS NULL OR (c.detail->>'pricing_at')::timestamptz > c.completed_at) AS unverified
	 FROM expired c JOIN openai_quota_observations o ON o.member_identity=c.member_identity AND o.pool=c.pool
	 WHERE c.invocation_id IS NULL
	 AND c.completed_at >= LEAST(o.period_start,o.query_started)
	 AND (c.detail->>'pricing_at' IS NULL OR (c.detail->>'pricing_at')::timestamptz <= o.query_ended)
	 GROUP BY o.member_identity,o.pool,o.window_kind,o.generation
	), preserved AS (
	 UPDATE openai_quota_observations o SET reading=o.reading || jsonb_build_object(
	 'boundary',COALESCE((o.reading->>'boundary')::bigint,0)+e.boundary,
	 'boundary_cost_usd',COALESCE((o.reading->>'boundary_cost_usd')::numeric,0)+e.boundary_cost_usd,
	 'boundary_cost_unknown',COALESCE((o.reading->>'boundary_cost_unknown')::boolean,FALSE) OR e.boundary_cost_unknown
	 OR (COALESCE((o.reading->>'boundary')::bigint,0)>0 AND o.reading->>'boundary_cost_usd' IS NULL),
	 'verified',CASE WHEN e.unverified THEN 'false'::jsonb ELSE o.reading->'verified' END)
	 FROM effects e WHERE (o.member_identity,o.pool,o.window_kind,o.generation)=(e.member_identity,e.pool,e.window_kind,e.generation)
	 RETURNING o.generation
	) DELETE FROM openai_consumption c USING expired e WHERE c.request_id=e.request_id AND c.api_key_id=e.api_key_id`
	if invocations {
		archiveSQL = `WITH expired AS MATERIALIZED (
		 SELECT i.*,
		 CASE WHEN c.request_id IS NOT NULL THEN c.cost_usd ELSE (i.consumption->>'quota_boundary_cost_usd')::numeric END AS boundary_cost_usd,
		 i.status<>'settled' OR CASE WHEN c.request_id IS NOT NULL THEN c.status<>'complete'
		 ELSE i.consumption->>'quota_boundary_cost_usd' IS NULL OR COALESCE((i.consumption->>'quota_boundary_cost_unknown')::boolean,TRUE) END AS boundary_cost_unknown
		 FROM openai_consumption_invocations i JOIN unnest($1::text[],$2::bigint[],$3::text[]) AS wanted(id,api_key_id,member_identity)
		 ON i.id=wanted.id AND i.member_identity=wanted.member_identity
		 LEFT JOIN openai_consumption c ON c.invocation_id=i.id AND c.member_identity=i.member_identity AND c.pool=i.pool
		 WHERE i.started_at < now()-interval '90 days' AND (i.finished_at IS NULL OR i.finished_at < now()-interval '90 days')
		 AND i.status NOT IN ('pending','awaiting') AND NOT(i.status='unmetered' AND i.consumption IS NOT NULL)
		 ORDER BY i.id FOR UPDATE OF i
		), effects AS (
		 SELECT o.member_identity,o.pool,o.window_kind,o.generation,
		 COUNT(*) FILTER(WHERE i.status IN ('settled','unmetered') AND i.finished_at >= o.query_started) AS boundary,
		 COALESCE(SUM(i.boundary_cost_usd) FILTER(WHERE i.status IN ('settled','unmetered') AND i.finished_at >= o.query_started),0) AS boundary_cost_usd,
		 COALESCE(BOOL_OR(i.boundary_cost_unknown) FILTER(WHERE i.status IN ('settled','unmetered') AND i.finished_at >= o.query_started),FALSE) AS boundary_cost_unknown,
		 COUNT(*) FILTER(WHERE i.status IN ('pending','awaiting')) AS pending,
		 COUNT(*) FILTER(WHERE i.status='unmetered' AND i.finished_at >= o.period_start AND i.finished_at <= o.query_started) AS incomplete,
		 BOOL_OR(i.status IN ('pending','awaiting') OR i.finished_at IS NULL OR i.finished_at < i.started_at) AS unverified
		 FROM expired i JOIN openai_quota_observations o ON o.member_identity=i.member_identity AND (i.pool=o.pool OR i.pool='all')
		 WHERE i.status<>'ignored' AND i.started_at <= o.query_ended
		 AND (i.finished_at IS NULL OR i.finished_at >= LEAST(o.period_start,o.query_started))
		 AND (i.status<>'settled' OR i.finished_at IS NULL OR i.finished_at >= o.query_started)
		 GROUP BY o.member_identity,o.pool,o.window_kind,o.generation
		), preserved AS (
		 UPDATE openai_quota_observations o SET incomplete=o.incomplete+e.incomplete,
		 reading=o.reading || jsonb_build_object(
		 'boundary',COALESCE((o.reading->>'boundary')::bigint,0)+e.boundary,
		 'boundary_cost_usd',COALESCE((o.reading->>'boundary_cost_usd')::numeric,0)+e.boundary_cost_usd,
		 'boundary_cost_unknown',COALESCE((o.reading->>'boundary_cost_unknown')::boolean,FALSE) OR e.boundary_cost_unknown
		 OR (COALESCE((o.reading->>'boundary')::bigint,0)>0 AND o.reading->>'boundary_cost_usd' IS NULL),
		 'pending',COALESCE((o.reading->>'pending')::bigint,0)+e.pending,
		 'verified',CASE WHEN e.unverified THEN 'false'::jsonb ELSE o.reading->'verified' END)
		 FROM effects e WHERE (o.member_identity,o.pool,o.window_kind,o.generation)=(e.member_identity,e.pool,e.window_kind,e.generation)
		 RETURNING o.generation
		) DELETE FROM openai_consumption_invocations i USING expired e WHERE i.id=e.id`
	}
	result, err := tx.ExecContext(ctx, archiveSQL, pq.Array(ids), pq.Array(apiKeys), pq.Array(members))
	if err != nil {
		return 0, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return count, nil
}

func (r *usageLogRepository) GetOpenAIConsumptionStats(ctx context.Context, accountID int64) (*service.OfficialConsumptionStats, error) {
	stats := &service.OfficialConsumptionStats{}
	err := scanSingleRow(ctx, r.sql, `SELECT COALESCE(SUM(cost_usd),0),COALESCE(SUM(requests),0),COALESCE(SUM(incomplete_requests),0),MIN(first_completed_at),MAX(last_completed_at)
		FROM openai_consumption_daily WHERE account_id=$1`, []any{accountID}, &stats.CostUSD, &stats.Requests, &stats.IncompleteRequests, &stats.FirstCompletedAt, &stats.LastCompletedAt)
	return stats, err
}
