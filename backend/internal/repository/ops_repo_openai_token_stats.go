package repository

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// deliveryNonBlankModelPredicate 与 Go strings.TrimSpace（Unicode White_Space）同口径且与数据库排序规则无关，
// 仅用于模型输出聚合，排除空串或纯空白模型名。
const (
	deliveryNonBlankModelPredicate = `octet_length(btrim(COALESCE(r.model, ''), E'\u0009\u000a\u000b\u000c\u000d\u0020\u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000')) > 0`
	deliveryModelScope             = deliveryScope + " AND " + deliveryNonBlankModelPredicate + " "
)

func (r *opsRepository) GetOpenAITokenStats(ctx context.Context, filter *service.OpsOpenAITokenStatsFilter) (*service.OpsOpenAITokenStatsResponse, error) {
	if r == nil || r.db == nil {
		return nil, fmt.Errorf("nil ops repository")
	}
	if filter == nil {
		return nil, fmt.Errorf("nil filter")
	}
	if filter.StartTime.IsZero() || filter.EndTime.IsZero() {
		return nil, fmt.Errorf("start_time/end_time required")
	}
	// 允许 start_time == end_time（结果为空），与 service 层校验口径保持一致。
	if filter.StartTime.After(filter.EndTime) {
		return nil, fmt.Errorf("start_time must be <= end_time")
	}

	dashboardFilter := &service.OpsDashboardFilter{
		StartTime: filter.StartTime.UTC(),
		EndTime:   filter.EndTime.UTC(),
		Platform:  strings.TrimSpace(strings.ToLower(filter.Platform)),
		GroupID:   filter.GroupID,
	}

	start, end := opsDeliveryTimeBounds(dashboardFilter.StartTime, dashboardFilter.EndTime, false)
	baseArgs := []any{start, end, dashboardFilter.Platform, dashboardFilter.GroupID}
	next := 5

	baseCTE := `
WITH covered AS (SELECT bucket FROM ops_delivery_coverage WHERE bucket >= $1 AND bucket < $2), events AS (
 SELECT r.model,1 n,0 chars,0 tokens,0 unknown,NULL::float8 first_ms,NULL::float8 duration,NULL::float8 char_rate,NULL::float8 token_rate
 FROM ops_delivery_requests r JOIN covered ON bucket=date_bin('5 seconds',started_at,timestamptz 'epoch') WHERE started_at >= $1 AND started_at < $2 ` + deliveryModelScope + `
 UNION ALL
 SELECT r.model,0,b.chars,b.tokens,b.unknown_chars,NULL,NULL,NULL,NULL
 FROM ops_delivery_buckets b JOIN covered USING(bucket) JOIN ops_delivery_requests r ON r.id=b.id WHERE b.bucket >= $1 AND b.bucket < $2 ` + deliveryModelScope + `
 UNION ALL
 SELECT r.model,0,0,0,0,
  CASE WHEN ` + deliveryTTFTSample + ` THEN ` + deliveryTTFTValue + ` END,
  ` + deliveryDurationValue + `,
  CASE WHEN ` + deliverySpeedSample + ` THEN (chars-first_chars)*1000.0/span_ms END,
  CASE WHEN ` + deliverySpeedSample + ` AND unknown_chars=0 THEN (tokens-first_tokens)*1000.0/span_ms END
 FROM ops_delivery_requests r JOIN covered ON bucket=date_bin('5 seconds',ended_at,timestamptz 'epoch') WHERE ended_at >= $1 AND ended_at < $2 ` + deliveryModelScope + `
), stats AS (
 SELECT model,sum(n) request_count,percentile_cont(.5) within group(order by token_rate) token_p50,
  percentile_cont(.5) within group(order by char_rate) char_p50, count(token_rate)>0 AND count(token_rate)=count(char_rate) exact_speed,
  avg(first_ms) avg_first_token_ms,sum(tokens) output_tokens,
  sum(chars) output_chars,sum(unknown)=0 AND sum(chars)>0 exact_output,
 coalesce(round(avg(duration)),0)::bigint avg_duration_ms,count(first_ms) requests_with_first_token FROM events GROUP BY model)
`

	countSQL := baseCTE + `SELECT COUNT(*) FROM stats`
	var total int64
	if err := r.db.QueryRowContext(ctx, countSQL, baseArgs...).Scan(&total); err != nil {
		return nil, err
	}

	querySQL := baseCTE + `
SELECT
  model,
  request_count,
  CASE WHEN exact_speed THEN token_p50 ELSE char_p50 END,
  avg_first_token_ms,
  CASE WHEN exact_output THEN output_tokens ELSE output_chars END,
  avg_duration_ms,
  requests_with_first_token, exact_speed,exact_output
FROM stats
ORDER BY request_count DESC, model ASC`

	args := make([]any, 0, len(baseArgs)+2)
	args = append(args, baseArgs...)

	if filter.IsTopNMode() {
		querySQL += fmt.Sprintf("\nLIMIT $%d", next)
		args = append(args, filter.TopN)
	} else {
		offset := (filter.Page - 1) * filter.PageSize
		querySQL += fmt.Sprintf("\nLIMIT $%d OFFSET $%d", next, next+1)
		args = append(args, filter.PageSize, offset)
	}

	rows, err := r.db.QueryContext(ctx, querySQL, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]*service.OpsOpenAITokenStatsItem, 0, 32)
	for rows.Next() {
		item := &service.OpsOpenAITokenStatsItem{}
		var avgTPS sql.NullFloat64
		var avgFirstToken sql.NullFloat64
		var exactSpeed, exactOutput bool
		if err := rows.Scan(
			&item.Model,
			&item.RequestCount,
			&avgTPS,
			&avgFirstToken,
			&item.Output,
			&item.AvgDurationMs,
			&item.RequestsWithFirstToken,
			&exactSpeed, &exactOutput,
		); err != nil {
			return nil, err
		}
		if avgTPS.Valid {
			v := avgTPS.Float64
			item.P50 = &v
		}
		if avgFirstToken.Valid {
			v := avgFirstToken.Float64
			item.AvgFirstTokenMs = &v
		}
		items = append(items, item)
		item.SpeedUnit = "char"
		item.Unit = "char"
		if exactSpeed {
			item.SpeedUnit = "token"
		}
		if exactOutput {
			item.Unit = "token"
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	resp := &service.OpsOpenAITokenStatsResponse{
		TimeRange: strings.TrimSpace(filter.TimeRange),
		StartTime: dashboardFilter.StartTime,
		EndTime:   dashboardFilter.EndTime,
		Platform:  dashboardFilter.Platform,
		GroupID:   dashboardFilter.GroupID,
		Items:     items,
		Total:     total,
	}
	if filter.IsTopNMode() {
		topN := filter.TopN
		resp.TopN = &topN
	} else {
		resp.Page = filter.Page
		resp.PageSize = filter.PageSize
	}
	return resp, nil
}
