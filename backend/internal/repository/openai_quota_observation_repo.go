package repository

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/shopspring/decimal"
)

const openAIConsumptionMemberLockPrefix = "openai-consumption:"

const openAIQuotaWindowMatchSQL = `candidate.reading->>'window_seconds' = anchor.reading->>'window_seconds'
	AND candidate.reading->>'plan' = anchor.reading->>'plan'
	AND candidate.reading->>'present' = anchor.reading->>'present'`

// openAIQuotaIdleSlidingSQL 与 service.IsOpenAIQuotaObservationIdleSliding 共用同一空闲滑窗判定。
func openAIQuotaIdleSlidingSQL(prefix, windowSecondsExpr, slackParam string) string {
	return fmt.Sprintf(`(COALESCE((%sreading->>'present')::boolean,FALSE)
		AND COALESCE((%sreading->>'used_percent')::float8,-1)=0
		AND %s>0
		AND EXTRACT(EPOCH FROM (%sreset_at-%squery_ended)) BETWEEN (%s-%s::float8) AND (%s+%s::float8))`,
		prefix, prefix, windowSecondsExpr, prefix, prefix, windowSecondsExpr, slackParam, windowSecondsExpr, slackParam)
}

// Keep the storage predicate aligned with quotaObservationSegmentEqual. Legacy
// markers encode the start time, so compare their boundaries and redemption.
const openAIQuotaPeriodMatchSQL = `
	ABS(EXTRACT(EPOCH FROM (candidate.reset_at-anchor.reset_at))) <= $5
	AND ` + openAIQuotaWindowMatchSQL + `
	AND split_part(COALESCE(candidate.reading->>'reset_marker',''),'/',1) = split_part(COALESCE(anchor.reading->>'reset_marker',''),'/',1)
	AND CASE WHEN split_part(COALESCE(candidate.reading->>'reset_marker',''),'/',2) ~ '^(5h|7d):reset:'
		OR split_part(COALESCE(anchor.reading->>'reset_marker',''),'/',2) ~ '^(5h|7d):reset:'
	THEN COALESCE(candidate.reading->>'reset_marker','') = COALESCE(anchor.reading->>'reset_marker','')
	WHEN split_part(COALESCE(anchor.reading->>'reset_marker',''),'/',2) <> ''
		AND COALESCE(candidate.reading->>'reset_marker','') = COALESCE(anchor.reading->>'reset_marker','')
	THEN TRUE
	ELSE ABS(EXTRACT(EPOCH FROM (candidate.period_start-anchor.period_start))) <= $5 END`

// 消耗与观测使用同一成员锁，保证初始累计与迟到结算不会漏加或重复相加。
// 调用方还会获取其他成员锁或账号行锁时，须在事务入口统一锁序。
func lockOpenAIConsumptionMember(ctx context.Context, exec sqlExecutor, member string) error {
	_, err := exec.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, openAIConsumptionMemberLockPrefix+member)
	return err
}

func insertOpenAIQuotaObservations(ctx context.Context, exec sqlExecutor, identity *service.Account, updates map[string]any) error {
	observations := service.BuildOpenAIQuotaObservations(identity, updates)
	if len(observations) == 0 {
		return nil
	}
	if err := lockOpenAIConsumptionMember(ctx, exec, observations[0].MemberIdentity); err != nil {
		return err
	}
	for _, observation := range observations {
		// JSON 中也使用统一时区与 PostgreSQL TIMESTAMPTZ 微秒精度（generation 保留纳秒主键），
		// 避免纳秒尾数经列往返舍入后制造假同代冲突。
		observation.QueryStarted, observation.QueryEnded = observation.QueryStarted.UTC(), observation.QueryEnded.UTC()
		observation.PeriodStart = observation.PeriodStart.UTC().Truncate(time.Microsecond)
		observation.ResetAt = observation.ResetAt.UTC().Truncate(time.Microsecond)
		if observation.ObservedResetAt != nil {
			observedResetAt := observation.ObservedResetAt.UTC().Truncate(time.Microsecond)
			observation.ObservedResetAt = &observedResetAt
		}
		generation := observation.QueryEnded.UTC().Format(time.RFC3339Nano)
		// 连续空闲滑窗（已验证 0% 且 reset_at 随墙钟前移）在 10 分钟内跳过重复落表：
		// 既避免高频刷屏与不修改既有 generation 主键（保留同代冲突证据），
		// 又保证常规 10～15 分钟空闲轮询节奏下始终落新行，防止误报 observation_stale 或 window_expired。
		// 仅与严格更早（query_ended < $6）的同态空闲滑窗样本比较，确保同代重复提交仍进入 ON CONFLICT 校验，
		// 重置标记变更或区间内存在真实消耗时绝不跳过。
		if observation.Verified && service.IsOpenAIQuotaObservationIdleSliding(observation) {
			var skipIdle bool
			err := scanSingleRow(ctx, exec, `SELECT COALESCE((
				SELECT `+openAIQuotaIdleSlidingSQL("", "$9::float8", "$12")+`
					AND COALESCE((reading->>'verified')::boolean, FALSE)
					AND reading->>'plan' = $4
					AND reading->>'window_seconds' = $5
					AND COALESCE(reading->>'reset_marker', '') = $11
					AND query_ended >= $6::timestamptz - interval '10 minutes'
					AND cost_usd = 0 AND requests = 0
					AND NOT EXISTS (
						SELECT 1 FROM openai_quota_observations same
						WHERE same.member_identity = $1 AND same.pool = $2
							AND same.window_kind = $3 AND same.generation = $10
					)
					AND NOT EXISTS (
						SELECT 1 FROM openai_consumption c
						WHERE c.member_identity = $1 AND c.pool = $2
							AND c.completed_at >= LEAST($7::timestamptz, period_start) AND c.completed_at <= $8
					)
				FROM openai_quota_observations
				WHERE member_identity=$1 AND pool=$2 AND window_kind=$3 AND query_ended < $6
				ORDER BY query_ended DESC, generation DESC LIMIT 1
			), FALSE)`, []any{observation.MemberIdentity, observation.Pool, observation.Window,
				observation.Plan, fmt.Sprint(observation.WindowSeconds), observation.QueryEnded,
				observation.PeriodStart, observation.QueryStarted, observation.WindowSeconds,
				generation, observation.ResetMarker, service.OpenAIIdleWindowSlackSeconds}, &skipIdle)
			if err != nil && err != sql.ErrNoRows {
				return err
			}
			if skipIdle {
				continue
			}
		}
		floor := service.OpenAIQuotaObservationPeriodFloor(updates, observation.Window)
		savedEnd := parseOpenAIQuotaSavedEnd(updates, observation.Window)
		if err := anchorOpenAIQuotaObservation(ctx, exec, &observation, generation, floor, savedEnd); err != nil {
			return err
		}
		data, err := json.Marshal(observation)
		if err != nil {
			return err
		}
		// 同成员的重复账号可以重复提交同一代观测；若重置段或席位等内容冲突，
		// 将该代标为不可验证，不能让先写入的账号替另一份证据作决定。
		_, err = exec.ExecContext(ctx, `INSERT INTO openai_quota_observations AS o(member_identity,pool,window_kind,generation,query_started,query_ended,period_start,reset_at,reading,cost_usd,requests,incomplete,workloads)
		SELECT $1,$2,$3,$4,$5,$6,$7,$8,$9,
		 COALESCE(SUM(c.cost_usd),0),COUNT(*),COUNT(*) FILTER(WHERE c.status<>'complete'),
		 COALESCE((SELECT jsonb_object_agg(key,cost) FROM (
		  SELECT concat_ws(':',part->>'model',part->>'service_tier',part->>'price_version',part->>'source') AS key,SUM((part->>'cost_usd')::numeric) AS cost
		  FROM openai_consumption d CROSS JOIN LATERAL jsonb_array_elements(d.detail->'parts') part
		  WHERE d.member_identity=$1 AND d.pool=$2 AND d.completed_at >= $7 AND d.completed_at <= $5 GROUP BY 1
		 ) mix),'{}'::jsonb)
		FROM openai_consumption c WHERE c.member_identity=$1 AND c.pool=$2 AND c.completed_at >= $7 AND c.completed_at <= $5
		ON CONFLICT(member_identity,pool,window_kind,generation) DO UPDATE
		SET reading=jsonb_set(o.reading,'{verified}','false'::jsonb)
		WHERE (o.reading-'boundary'-'boundary_cost_usd'-'boundary_cost_unknown'-'pending'-'verified') IS DISTINCT FROM (EXCLUDED.reading-'boundary'-'boundary_cost_usd'-'boundary_cost_unknown'-'pending'-'verified')
		 OR NOT COALESCE((EXCLUDED.reading->>'verified')::boolean,FALSE)`, observation.MemberIdentity, observation.Pool, observation.Window, generation, observation.QueryStarted, observation.QueryEnded, observation.PeriodStart, observation.ResetAt, string(data))
		if err != nil {
			return err
		}
	}
	return nil
}

func parseOpenAIQuotaSavedEnd(updates map[string]any, window string) *time.Time {
	key := service.OpenAIWeeklyPeriodEndKey
	if window == "5h" {
		key = service.OpenAIFiveHourPeriodEndKey
	}
	value, _ := updates[key].(string)
	end, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(value))
	if err != nil {
		return nil
	}
	return &end
}

// anchorOpenAIQuotaObservation 在成员锁内按紧邻观测判定活跃窗排期，再由调用方累计费用。
func anchorOpenAIQuotaObservation(ctx context.Context, exec sqlExecutor, observation *service.OpenAIQuotaObservation, generation string, floor, savedEnd *time.Time) error {
	rawReset := observation.ResetAt
	if observation.ObservedResetAt != nil {
		rawReset = *observation.ObservedResetAt
	}
	rawReading := *observation
	rawReading.ResetAt = rawReset
	active := observation.Verified && rawReset.After(observation.QueryEnded) && !service.IsOpenAIQuotaObservationIdleSliding(rawReading)
	if _, periodID, _ := strings.Cut(observation.ResetMarker, "/"); !active || periodID == "" {
		return matchOpenAIQuotaAnchor(ctx, exec, observation, generation, floor, rawReset, active, false)
	}

	// 缺窗和未验证观测也必须参与排序。同代重放不构成另一轮排期证据。
	var previous service.OpenAIQuotaObservation
	var previousObservedReset sql.NullTime
	err := scanSingleRow(ctx, exec, `SELECT period_start,reset_at,COALESCE(reading->>'reset_marker',''),
	 COALESCE((reading->>'verified')::boolean,FALSE),COALESCE((reading->>'present')::boolean,FALSE),
	 COALESCE((reading->>'window_seconds')::integer,0),COALESCE(reading->>'plan',''),
	 COALESCE((reading->>'schedule_drift')::boolean,FALSE),(reading->>'observed_reset_at')::timestamptz
	 FROM openai_quota_observations
	 WHERE member_identity=$1 AND pool=$2 AND window_kind=$3 AND query_ended < $4
	 ORDER BY query_ended DESC,generation DESC LIMIT 1`, []any{observation.MemberIdentity, observation.Pool, observation.Window,
		observation.QueryEnded}, &previous.PeriodStart, &previous.ResetAt, &previous.ResetMarker, &previous.Verified,
		&previous.Present, &previous.WindowSeconds, &previous.Plan, &previous.ScheduleDrift, &previousObservedReset)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	sameActivePeriod := err == nil && previous.Verified && previous.Present == observation.Present &&
		previous.WindowSeconds == observation.WindowSeconds && previous.Plan == observation.Plan &&
		previous.ResetMarker == observation.ResetMarker && previous.ResetAt.After(observation.QueryEnded)
	if !sameActivePeriod {
		sameGenerationOnly := observation.ScheduleDrift || (err == nil && (!previous.Verified || !previous.Present))
		return matchOpenAIQuotaAnchor(ctx, exec, observation, generation, floor, rawReset, active, sameGenerationOnly)
	}

	jitter := service.OpenAIQuotaObservationResetJitter
	switch {
	case previous.ResetAt.Sub(rawReset).Abs() <= jitter:
		observation.ScheduleDrift, observation.ObservedResetAt = false, nil
		observation.ResetAt, observation.ResetMarker = previous.ResetAt.UTC(), previous.ResetMarker
		if previous.PeriodStart.Before(observation.PeriodStart) && (floor == nil || !previous.PeriodStart.Before(*floor)) {
			observation.PeriodStart = previous.PeriodStart.UTC()
		}
		return matchOpenAIQuotaAnchor(ctx, exec, observation, generation, floor, rawReset, active, true)
	case !observation.ScheduleDrift && savedEnd != nil && savedEnd.Sub(previous.ResetAt).Abs() > jitter:
		// 状态机可以保留周期 ID 并确认新终点（含前一条为漂移观测时）。只与同代记录统一边界。
		observation.ResetAt = rawReset
		observation.ScheduleDrift, observation.ObservedResetAt = false, nil
		return matchOpenAIQuotaAnchor(ctx, exec, observation, generation, floor, rawReset, active, true)
	case previous.ScheduleDrift && previousObservedReset.Valid && previousObservedReset.Time.Sub(rawReset).Abs() <= jitter:
		observation.ScheduleDrift, observation.ObservedResetAt = false, nil
		observation.ResetAt = rawReset
		rawStart := rawReset.Add(-time.Duration(observation.WindowSeconds) * time.Second)
		for _, start := range []time.Time{previous.PeriodStart, rawStart} {
			if start.After(observation.PeriodStart) {
				observation.PeriodStart = start
			}
		}
		if observation.PeriodStart.After(observation.QueryStarted) {
			observation.PeriodStart = observation.QueryStarted
		}
	default:
		observation.ScheduleDrift, observation.ObservedResetAt = true, &rawReset
		observation.ResetAt, observation.ResetMarker = previous.ResetAt.UTC(), previous.ResetMarker
		observation.PeriodStart = previous.PeriodStart
	}
	if floor != nil && floor.After(observation.PeriodStart) {
		observation.PeriodStart = *floor
	}
	observation.PeriodStart = observation.PeriodStart.UTC().Truncate(time.Microsecond)
	if observation.ScheduleDrift {
		return nil
	}
	return matchOpenAIQuotaAnchor(ctx, exec, observation, generation, floor, rawReset, active, true)
}

func matchOpenAIQuotaAnchor(ctx context.Context, exec sqlExecutor, observation *service.OpenAIQuotaObservation, generation string, floor *time.Time, rawReset time.Time, active, sameGenerationOnly bool) error {
	lookupReset := observation.ResetAt
	if active {
		lookupReset = rawReset
	}
	data, err := json.Marshal(observation)
	if err != nil {
		return err
	}

	var periodStart, resetAt time.Time
	var anchorGeneration, resetMarker string
	err = scanSingleRow(ctx, exec, `SELECT candidate.generation,candidate.period_start,candidate.reset_at,COALESCE(candidate.reading->>'reset_marker','') FROM openai_quota_observations candidate
	 CROSS JOIN (SELECT $4::timestamptz AS reset_at,$6::timestamptz AS period_start,$7::jsonb AS reading) anchor
	 WHERE member_identity=$1 AND pool=$2 AND window_kind=$3
	 AND candidate.reset_at BETWEEN $4::timestamptz-$5*interval '1 second' AND $4::timestamptz+$5*interval '1 second'
	 AND (candidate.reading->>'verified')::boolean
	 AND (candidate.generation=$10 OR (NOT $11::boolean AND candidate.query_ended < $8))
	 AND NOT COALESCE((candidate.reading->>'schedule_drift')::boolean,FALSE)
	 AND ($9::timestamptz IS NULL OR candidate.period_start >= $9::timestamptz)
	 AND `+openAIQuotaPeriodMatchSQL+`
	 ORDER BY (candidate.generation=$10) DESC,query_ended DESC,generation DESC LIMIT 1`, []any{observation.MemberIdentity, observation.Pool, observation.Window,
		lookupReset, service.OpenAIQuotaObservationResetJitter.Seconds(), observation.PeriodStart, string(data),
		observation.QueryEnded, floor, generation, sameGenerationOnly}, &anchorGeneration, &periodStart, &resetAt, &resetMarker)
	if err == nil {
		if anchorGeneration == generation || periodStart.Before(observation.PeriodStart) {
			observation.PeriodStart = periodStart.UTC()
		}
		observation.ResetAt = resetAt.UTC()
		if observation.Verified && resetMarker != "" {
			observation.ResetMarker = resetMarker
		}
		if active {
			observation.ScheduleDrift, observation.ObservedResetAt = false, nil
		}
		return nil
	}
	if err == sql.ErrNoRows {
		return nil
	}
	return err
}

// 迟到结算在同一事务内修订所有受影响的截止点，归属仍使用上游完成时间。
func updateOpenAIQuotaConsumption(ctx context.Context, tx *sql.Tx, entry service.OpenAIConsumption) error {
	mix := map[string]float64{}
	for _, part := range entry.Parts {
		key := fmt.Sprintf("%s:%s:%s:%s", part.Model, part.ServiceTier, part.PriceVersion, part.Source)
		mix[key] += part.CostUSD
	}
	body, err := json.Marshal(mix)
	if err != nil {
		return err
	}
	incomplete := 0
	if entry.Status != "complete" {
		incomplete = 1
	}
	_, err = tx.ExecContext(ctx, `UPDATE openai_quota_observations o SET cost_usd=o.cost_usd+$4,requests=o.requests+1,incomplete=o.incomplete+$5,
	 workloads=o.workloads || COALESCE((SELECT jsonb_object_agg(key,COALESCE((o.workloads->>key)::numeric,0)+value::numeric) FROM jsonb_each_text($6::jsonb)),'{}'::jsonb)
	 WHERE member_identity=$1 AND pool=$2 AND query_started >= $3 AND period_start <= $3`, entry.MemberIdentity, entry.Pool, entry.CompletedAt, entry.CostUSD, incomplete, string(body))
	if err != nil {
		return err
	}
	if entry.InvocationID != "" {
		_, err = tx.ExecContext(ctx, `UPDATE openai_consumption_invocations SET status='settled',pool=$2,finished_at=$3,started_at=$4 WHERE id=$1`, entry.InvocationID, entry.Pool, entry.CompletedAt, entry.PricingAt)
	}
	return err
}

func (r *usageLogRepository) BeginOpenAIConsumption(ctx context.Context, id string, accountID int64, member, pool string, started time.Time) error {
	_, err := r.sql.ExecContext(ctx, `INSERT INTO openai_consumption_invocations(id,account_id,member_identity,pool,started_at,status) VALUES($1,$2,$3,$4,$5,'pending')`, id, accountID, member, pool, started)
	return err
}

func (r *usageLogRepository) FinishOpenAIConsumption(ctx context.Context, id, pool, status string, finished time.Time, consumption *service.OpenAIConsumption) error {
	r.consumptionOwners.mu.Lock()
	owner := r.consumptionOwners.calls[id]
	r.consumptionOwners.mu.Unlock()
	if owner != nil {
		owner.mu.Lock()
		terminal, exists := owner.terminals[id]
		if !exists {
			var frozen *service.OpenAIConsumption
			if consumption != nil {
				data, err := json.Marshal(consumption)
				if err != nil {
					owner.mu.Unlock()
					return err
				}
				frozen = &service.OpenAIConsumption{}
				if err := json.Unmarshal(data, frozen); err != nil {
					owner.mu.Unlock()
					return err
				}
			}
			terminal = openAIConsumptionTerminal{id: id, pool: pool, status: status, finished: finished, consumption: frozen}
			owner.terminals[id] = terminal
		}
		pool, status, finished, consumption = terminal.pool, terminal.status, terminal.finished, terminal.consumption
		owner.mu.Unlock()
	}
	err := r.finishOpenAIConsumption(ctx, id, pool, status, finished, consumption)
	if err == nil && owner != nil {
		owner.mu.Lock()
		delete(owner.terminals, id)
		owner.mu.Unlock()
		r.consumptionOwners.mu.Lock()
		delete(r.consumptionOwners.calls, id)
		r.consumptionOwners.mu.Unlock()
	}
	return err
}

func (r *usageLogRepository) finishOpenAIConsumption(ctx context.Context, id, pool, status string, finished time.Time, consumption *service.OpenAIConsumption) error {
	if consumption != nil && (consumption.Pool != pool || !consumption.CompletedAt.Equal(finished)) {
		return fmt.Errorf("OpenAI 冻结消耗与调用额度池或完成时间不一致：%s", id)
	}
	if status == "unmetered" {
		pool = "all"
	}
	// 完整价卡按版本存一份；冻结金额与用量仍沿用 OpenAIConsumption，
	// 不修改调用方留给正常结算的结构，也不在恢复时重新计价。
	type priceRow struct {
		Version string                      `json:"version"`
		Model   string                      `json:"model"`
		Price   *service.PlatformModelPrice `json:"price"`
	}
	prices := make([]priceRow, 0)
	var frozen *service.OpenAIConsumption
	if consumption != nil {
		copy := *consumption
		copy.Parts = append([]service.OpenAIConsumptionPart(nil), consumption.Parts...)
		for i := range copy.Parts {
			part := &copy.Parts[i]
			if part.Price != nil {
				if part.PriceVersion != part.Price.Version {
					return fmt.Errorf("OpenAI 冻结消耗的价格版本不一致：%s", part.Model)
				}
				if part.PriceVersion != "" {
					prices = append(prices, priceRow{Version: part.PriceVersion, Model: part.Model, Price: canonicalOpenAIConsumptionPrice(part.Price)})
				}
				part.Price = nil
			}
		}
		frozen = &copy
	}
	data, err := json.Marshal(frozen)
	if err != nil {
		return err
	}
	priceData, err := json.Marshal(prices)
	if err != nil {
		return err
	}
	const missingUsageValuation = `{"status":"usage_missing","parts":[]}`
	// 先成员锁再调用行锁，和结算串行；价卡、冻结状态及无用量缺口原子提交。
	// 只有本次从 pending 转成 unmetered 的行进入累计，重复 finish 与 ignored 不计。
	// unmetered 的迟到冻结保留占位的池与日期，直至真实入账原子扣回占位计数。
	_, err = r.sql.ExecContext(ctx, `WITH member_lock AS MATERIALIZED (
	 SELECT pg_advisory_xact_lock(hashtextextended($7||member_identity,0))
	 FROM openai_consumption_invocations WHERE id=$1 AND (status='pending' OR (status='unmetered' AND consumption IS NULL AND $3='awaiting' AND $5::jsonb<>'null'::jsonb))
	), target AS MATERIALIZED (
	 SELECT i.id FROM openai_consumption_invocations i CROSS JOIN member_lock
	 WHERE i.id=$1 AND (i.status='pending' OR (i.status='unmetered' AND i.consumption IS NULL AND $3='awaiting' AND $5::jsonb<>'null'::jsonb)) FOR UPDATE OF i
	), prices AS (
	 INSERT INTO openai_consumption_prices(version,model,price)
	 SELECT p.version,p.model,p.price FROM jsonb_to_recordset($6::jsonb) AS p(version text,model text,price jsonb)
	 WHERE EXISTS(SELECT 1 FROM target) ORDER BY p.version,p.model ON CONFLICT DO NOTHING
	), transitioned AS (
	 UPDATE openai_consumption_invocations SET pool=CASE WHEN status='unmetered' THEN pool ELSE $2 END,
	 finished_at=CASE WHEN status='unmetered' THEN finished_at ELSE $4 END,
	 started_at=CASE WHEN status='unmetered' THEN started_at ELSE COALESCE(($5::jsonb->>'pricing_at')::timestamptz,started_at) END,
	 status=CASE WHEN status='unmetered' THEN status ELSE $3 END,consumption=NULLIF($5::jsonb,'null'::jsonb)
	 WHERE id IN(SELECT id FROM target)
	 RETURNING account_id,member_identity,pool,finished_at,status
	)
	 INSERT INTO openai_consumption_daily(account_id,member_identity,pool,day,valuation_hash,valuation,requests,incomplete_requests,cost_usd,first_completed_at,last_completed_at)
	 SELECT account_id,member_identity,pool,(finished_at AT TIME ZONE 'UTC')::date,$8,$9::jsonb,1,1,0,finished_at,finished_at
	 FROM transitioned WHERE status='unmetered' AND $3='unmetered'
	 ON CONFLICT(account_id,member_identity,pool,day,valuation_hash) DO UPDATE SET
	 requests=openai_consumption_daily.requests+1,incomplete_requests=openai_consumption_daily.incomplete_requests+1,
	 first_completed_at=LEAST(openai_consumption_daily.first_completed_at,EXCLUDED.first_completed_at),
	 last_completed_at=GREATEST(openai_consumption_daily.last_completed_at,EXCLUDED.last_completed_at)`, id, pool, status, finished, string(data), string(priceData), openAIConsumptionMemberLockPrefix, fmt.Sprintf("%x", sha256.Sum256([]byte(missingUsageValuation))), missingUsageValuation)
	return err
}

func recoverOpenAIConsumption(ctx context.Context, db *sql.DB) error {
	if err := recoverUnownedOpenAIConsumption(ctx, db); err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, `SELECT id,account_id,member_identity,pool,
	 COALESCE((consumption->>'completed_at')::timestamptz=finished_at,FALSE),status,consumption
	 FROM openai_consumption_invocations WHERE status IN ('awaiting','unmetered') AND consumption IS NOT NULL
	 AND (consumption->>'completed_at')::timestamptz < now()-interval '1 minute' ORDER BY finished_at,id LIMIT 100`)
	if err != nil {
		return err
	}
	var commands []*service.UsageBillingCommand
	for rows.Next() {
		var id, member, pool, status string
		var accountID int64
		var completionMatches bool
		var data []byte
		if err := rows.Scan(&id, &accountID, &member, &pool, &completionMatches, &status, &data); err != nil {
			_ = rows.Close()
			return err
		}
		var entry service.OpenAIConsumption
		if err := json.Unmarshal(data, &entry); err != nil {
			_ = rows.Close()
			return err
		}
		if entry.InvocationID != id || entry.MemberIdentity != member ||
			(status == "awaiting" && (entry.Pool != pool || !completionMatches)) ||
			(status == "unmetered" && (pool != "all" || (entry.Pool != "main" && entry.Pool != "spark"))) {
			_ = rows.Close()
			return fmt.Errorf("OpenAI 冻结消耗与调用身份或完成时间不一致：%s", id)
		}
		commands = append(commands, &service.UsageBillingCommand{RequestID: "openai-call:" + id, AccountID: accountID, OpenAIConsumption: &entry})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, command := range commands {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if err := recordOpenAIConsumption(ctx, tx, command); err != nil {
			_ = tx.Rollback()
			return err
		}
		// 去重认领已存在时 record 不再累加金额；仍要收敛孤儿 awaiting 状态，
		// 避免它永久占住恢复批次并阻塞后续观测。这里只补官方统计，不执行扣款。
		if _, err := tx.ExecContext(ctx, `UPDATE openai_consumption_invocations i SET status='settled'
		 WHERE i.id=$1 AND i.status='awaiting' AND EXISTS(SELECT 1 FROM openai_consumption_claims c WHERE c.invocation_id=i.id)`, command.OpenAIConsumption.InvocationID); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	for range 16 {
		count, err := pruneOpenAIConsumptionOwnerBatch(ctx, db)
		if err != nil {
			return err
		}
		if count < 1000 {
			break
		}
	}
	return nil
}

func (r *usageLogRepository) GetOpenAIQuotaEstimates(ctx context.Context, member, pool string, now time.Time) (map[string]*service.OpenAIQuotaEstimate, error) {
	groups, err := r.getOpenAIQuotaObservations(ctx, member, pool, now)
	if err != nil {
		return nil, err
	}
	result := make(map[string]*service.OpenAIQuotaEstimate, len(groups))
	for window, readings := range groups {
		result[window] = service.EstimateOpenAIQuota(readings, now)
	}
	return result, nil
}

func (r *usageLogRepository) getOpenAIQuotaObservations(ctx context.Context, member, pool string, now time.Time) (map[string][]service.OpenAIQuotaObservation, error) {
	// 单条 SQL 使累计与调用状态共享 MVCC 快照；排序时间数组避免逐观测扫描全部请求。
	// 先按估算器的起止时间规则去重，再用紧邻观测判定当前周期和孤立偏移。
	rows, err := r.sql.QueryContext(ctx, `WITH candidates AS (
	 SELECT * FROM openai_quota_observations
	 WHERE member_identity=$1 AND pool=$2 AND window_kind IN ('5h','7d') AND query_ended BETWEEN $3 AND $4
	 UNION ALL
	 SELECT h.* FROM (VALUES('5h'),('7d')) AS w(window_kind)
	 CROSS JOIN LATERAL (
	  SELECT * FROM openai_quota_observations
	  WHERE member_identity=$1 AND pool=$2 AND window_kind=w.window_kind AND query_ended <= $4
	  ORDER BY query_ended DESC,generation DESC LIMIT 1
	 ) h
	 WHERE h.query_ended < $3
	), dedup_started AS (
	 SELECT * FROM (
	  SELECT *,row_number() OVER (PARTITION BY window_kind,query_started ORDER BY query_ended DESC,generation DESC) AS start_rank
	  FROM candidates
	 ) ranked_starts
	 WHERE start_rank=1
	), ordered AS MATERIALIZED (
	 SELECT * FROM (
	  SELECT *,MAX(query_ended) OVER (PARTITION BY window_kind ORDER BY query_started ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING) AS prev_max_ended
	  FROM dedup_started
	 ) ordered_ends
	 WHERE prev_max_ended IS NULL OR query_ended > prev_max_ended
	), latest_anchor AS (
	 SELECT DISTINCT ON (window_kind) window_kind,generation,reading,period_start,reset_at FROM ordered
	 ORDER BY window_kind,query_ended DESC,generation DESC
	), matched AS (
	 SELECT candidate.reading,candidate.cost_usd,candidate.requests,candidate.incomplete,candidate.workloads,
		candidate.period_start,candidate.query_started,candidate.query_ended,candidate.window_kind,candidate.generation,
		candidate.generation=anchor.generation OR COALESCE((`+openAIQuotaPeriodMatchSQL+`),FALSE) AS strict_match,
		COALESCE((candidate.reading->>'verified')::boolean,FALSE) AS verified,
		COALESCE((candidate.reading->>'schedule_drift')::boolean,FALSE) AS schedule_drift,
		(candidate.reading->>'used_percent')::float8 AS used_pct,
		NOT `+openAIQuotaIdleSlidingSQL("candidate.", "COALESCE((candidate.reading->>'window_seconds')::float8,0)", "$6")+` AS not_idle_sliding,
		`+openAIQuotaWindowMatchSQL+`
		AND split_part(COALESCE(candidate.reading->>'reset_marker',''),'/',2) <> ''
		AND candidate.reading->>'reset_marker' = anchor.reading->>'reset_marker' AS same_period_meta
	 FROM ordered candidate JOIN latest_anchor anchor USING (window_kind)
	), classified AS (
	 SELECT *,NOT strict_match AND verified AND NOT schedule_drift AND same_period_meta AND not_idle_sliding
		AND COALESCE(LAG(trusted_match) OVER window_order,FALSE)
		AND COALESCE(LEAD(trusted_match) OVER window_order,FALSE)
		AND COALESCE(LEAD(used_pct) OVER window_order <= used_pct,FALSE)
		AND COALESCE(used_pct <= LAG(used_pct) OVER window_order,FALSE) AS isolated_drift
	 FROM (SELECT *,strict_match AND verified AND NOT schedule_drift AS trusted_match FROM matched) trusted
	 WINDOW window_order AS (PARTITION BY window_kind ORDER BY query_started DESC,query_ended DESC,generation DESC)
	), ranked AS (
	 SELECT *,bool_and(strict_match OR COALESCE(isolated_drift,FALSE))
		OVER (PARTITION BY window_kind ORDER BY query_started DESC,query_ended DESC,generation DESC ROWS UNBOUNDED PRECEDING) AS current_period
	 FROM classified
	), observations AS MATERIALIZED (
	 SELECT * FROM ranked WHERE current_period
	), bounds AS (
	 SELECT MIN(LEAST(period_start,query_started)) AS started,MAX(query_ended) AS ended FROM observations
	)
	 SELECT 'observation',o.reading,o.cost_usd,o.requests,o.incomplete,o.workloads,o.period_start,o.query_started,o.query_ended FROM observations o
	 UNION ALL SELECT 'invocation',jsonb_build_object('started_at',i.started_at,'finished_at',i.finished_at,'status',i.status,
	 'cost_usd',CASE WHEN c.request_id IS NOT NULL THEN c.cost_usd ELSE (i.consumption->>'quota_boundary_cost_usd')::numeric END,
	 'cost_unknown',i.status<>'settled' OR CASE WHEN c.request_id IS NOT NULL THEN c.status<>'complete'
	 ELSE COALESCE((i.consumption->>'quota_boundary_cost_unknown')::boolean,TRUE) END),0,0,0,'{}'::jsonb,NULL::timestamptz,NULL::timestamptz,NULL::timestamptz
	 FROM openai_consumption_invocations i CROSS JOIN bounds b
	 LEFT JOIN openai_consumption c ON c.invocation_id=i.id AND c.member_identity=i.member_identity AND c.pool=i.pool
	 WHERE i.member_identity=$1 AND i.pool IN($2,'all') AND i.status<>'ignored' AND i.started_at <= b.ended AND (i.finished_at IS NULL OR i.finished_at >= b.started)
	 UNION ALL SELECT 'invocation',jsonb_build_object('started_at',(c.detail->>'pricing_at')::timestamptz,'finished_at',c.completed_at,'status','settled',
	 'cost_usd',c.cost_usd,'cost_unknown',c.status<>'complete'),0,0,0,'{}'::jsonb,NULL::timestamptz,NULL::timestamptz,NULL::timestamptz
	 FROM openai_consumption c CROSS JOIN bounds b
	 WHERE c.member_identity=$1 AND c.pool=$2 AND c.invocation_id IS NULL AND c.completed_at >= b.started AND (c.detail->>'pricing_at')::timestamptz <= b.ended`, member, pool, now.Add(-14*24*time.Hour), now, service.OpenAIQuotaObservationResetJitter.Seconds(), service.OpenAIIdleWindowSlackSeconds)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	type observationBounds struct {
		periodStart, queryStarted, queryEnded time.Time
		archivedBoundaryCost                  decimal.Decimal
	}
	groups := map[string][]service.OpenAIQuotaObservation{}
	groupBounds := map[string][]observationBounds{}
	var pending, pendingFinishes, unknown []time.Time
	type boundaryPoint struct {
		at      time.Time
		cost    decimal.Decimal
		unknown int64
	}
	var starts, finishes []boundaryPoint
	for rows.Next() {
		var data, mix []byte
		var kind string
		var reading service.OpenAIQuotaObservation
		var periodStart, queryStarted, queryEnded sql.NullTime
		if err := rows.Scan(&kind, &data, &reading.CostUSD, &reading.Requests, &reading.Incomplete, &mix, &periodStart, &queryStarted, &queryEnded); err != nil {
			return nil, err
		}
		if kind == "invocation" {
			var invocation struct {
				StartedAt   time.Time        `json:"started_at"`
				FinishedAt  *time.Time       `json:"finished_at"`
				Status      string           `json:"status"`
				CostUSD     *decimal.Decimal `json:"cost_usd"`
				CostUnknown bool             `json:"cost_unknown"`
			}
			if err := json.Unmarshal(data, &invocation); err != nil {
				return nil, err
			}
			if invocation.StartedAt.IsZero() || invocation.FinishedAt != nil && invocation.FinishedAt.Before(invocation.StartedAt) {
				return nil, fmt.Errorf("OpenAI 调用时间范围无效，无法核对额度观测边界")
			}
			if invocation.Status == "pending" || invocation.Status == "awaiting" {
				pending = append(pending, invocation.StartedAt)
				if invocation.FinishedAt != nil {
					pendingFinishes = append(pendingFinishes, *invocation.FinishedAt)
				}
			} else if invocation.FinishedAt != nil {
				point := boundaryPoint{at: invocation.StartedAt}
				if invocation.CostUSD != nil {
					point.cost = *invocation.CostUSD
				}
				if invocation.Status == "unmetered" || invocation.CostUSD == nil || invocation.CostUnknown {
					point.unknown = 1
				}
				starts = append(starts, point)
				point.at = *invocation.FinishedAt
				finishes = append(finishes, point)
				if invocation.Status == "unmetered" {
					unknown = append(unknown, *invocation.FinishedAt)
				}
			}
			continue
		}
		var persisted struct {
			service.OpenAIQuotaObservation
			BoundaryCostUSD *decimal.Decimal `json:"boundary_cost_usd"`
		}
		if err := json.Unmarshal(data, &persisted); err != nil {
			return nil, err
		}
		metadata := persisted.OpenAIQuotaObservation
		var archivedBoundaryCost decimal.Decimal
		if persisted.BoundaryCostUSD != nil {
			archivedBoundaryCost = *persisted.BoundaryCostUSD
		} else if metadata.Boundary > 0 {
			// 旧归档只保留次数时，不能将缺失金额解释为已知的零金额。
			metadata.BoundaryCostUnknown = true
		}
		metadata.CostUSD, metadata.Requests, metadata.Incomplete = reading.CostUSD, reading.Requests, reading.Incomplete
		if err := json.Unmarshal(mix, &metadata.Workloads); err != nil {
			return nil, err
		}
		groups[metadata.Window] = append(groups[metadata.Window], metadata)
		// 区间判定统一采用 PostgreSQL 列里的微秒时间，与归档 SQL 保持完全一致。
		bounds := observationBounds{
			periodStart:          metadata.PeriodStart,
			queryStarted:         metadata.QueryStarted,
			queryEnded:           metadata.QueryEnded,
			archivedBoundaryCost: archivedBoundaryCost,
		}
		if periodStart.Valid {
			bounds.periodStart = periodStart.Time.UTC()
		}
		if queryStarted.Valid {
			bounds.queryStarted = queryStarted.Time.UTC()
		}
		if queryEnded.Valid {
			bounds.queryEnded = queryEnded.Time.UTC()
		}
		groupBounds[metadata.Window] = append(groupBounds[metadata.Window], bounds)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, times := range [][]time.Time{pending, pendingFinishes, unknown} {
		sort.Slice(times, func(i, j int) bool { return times[i].Before(times[j]) })
	}
	// 起点与终点分别形成费用和未知次数的前缀和；每个观测只需二分查找。
	// 金额沿用账本十进制精度，避免两项大额前缀相减吞掉微小边界费用。
	for _, points := range [][]boundaryPoint{starts, finishes} {
		sort.Slice(points, func(i, j int) bool { return points[i].at.Before(points[j].at) })
		for i := 1; i < len(points); i++ {
			points[i].cost = points[i].cost.Add(points[i-1].cost)
			points[i].unknown += points[i-1].unknown
		}
	}
	before := func(times []time.Time, at time.Time) int {
		return sort.Search(len(times), func(i int) bool { return !times[i].Before(at) })
	}
	through := func(times []time.Time, at time.Time) int {
		return sort.Search(len(times), func(i int) bool { return times[i].After(at) })
	}
	prefix := func(points []boundaryPoint, n int) boundaryPoint {
		if n == 0 {
			return boundaryPoint{}
		}
		return points[n-1]
	}
	for window, readings := range groups {
		boundsList := groupBounds[window]
		for i := range readings {
			reading := &readings[i]
			bounds := boundsList[i]
			reading.Pending += int64(max(through(pending, bounds.queryEnded)-before(pendingFinishes, bounds.periodStart), 0))
			started := sort.Search(len(starts), func(i int) bool { return starts[i].at.After(bounds.queryEnded) })
			finished := sort.Search(len(finishes), func(i int) bool { return !finishes[i].at.Before(bounds.queryStarted) })
			startPrefix, finishPrefix := prefix(starts, started), prefix(finishes, finished)
			reading.Boundary += int64(max(started-finished, 0))
			reading.BoundaryCostUSD = bounds.archivedBoundaryCost.Add(startPrefix.cost.Sub(finishPrefix.cost)).InexactFloat64()
			reading.BoundaryCostUnknown = reading.BoundaryCostUnknown || startPrefix.unknown > finishPrefix.unknown
			reading.Incomplete += int64(max(through(unknown, bounds.queryStarted)-before(unknown, bounds.periodStart), 0))
		}
	}
	return groups, nil
}

func (r *accountRepository) HasRecentOpenAIConsumption(ctx context.Context, member string, since time.Time) (bool, error) {
	var active bool
	err := scanSingleRow(ctx, r.sql, `SELECT EXISTS(SELECT 1 FROM openai_consumption_invocations WHERE member_identity=$1 AND (started_at >= $2 OR (status='pending' AND started_at>= $2-interval '1 day')))
	 OR EXISTS(SELECT 1 FROM openai_consumption_daily WHERE member_identity=$1 AND last_completed_at >= $2)`, []any{member, since}, &active)
	return active, err
}
