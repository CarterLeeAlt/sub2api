package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

func (r *opsRepository) ListRequestDetails(ctx context.Context, filter *service.OpsRequestDetailFilter) ([]*service.OpsRequestDetail, int64, error) {
	if r == nil || r.db == nil {
		return nil, 0, fmt.Errorf("nil ops repository")
	}

	page, pageSize, startTime, endTime := filter.Normalize()
	offset := (page - 1) * pageSize

	conditions := make([]string, 0, 16)
	args := make([]any, 0, 24)

	order := "created_at DESC"
	var measuredTTFT bool
	if filter != nil {
		switch filter.Metric {
		case "":
		case "ttft":
			measuredTTFT = true
		default:
			return nil, 0, fmt.Errorf("invalid metric")
		}
		switch strings.TrimSpace(strings.ToLower(filter.Sort)) {
		case "", "created_at_desc":
		case "created_at_asc":
			order = "created_at ASC"
		case "duration_desc":
			order = "duration_ms DESC NULLS LAST, created_at DESC"
		case "duration_asc":
			order = "duration_ms ASC NULLS LAST, created_at DESC"
		case "ttft_desc":
			order = "first_token_ms DESC NULLS LAST, created_at DESC"
			measuredTTFT = true
		case "ttft_asc":
			order = "first_token_ms ASC NULLS LAST, created_at DESC"
			measuredTTFT = true
		default:
			return nil, 0, fmt.Errorf("invalid sort")
		}
	}
	if measuredTTFT {
		startTime, endTime = opsDeliveryTimeBounds(startTime, endTime, false)
	}
	args = append(args, startTime.UTC(), endTime.UTC(), measuredTTFT)

	addCondition := func(condition string, values ...any) {
		conditions = append(conditions, condition)
		args = append(args, values...)
	}

	if filter != nil {
		if kind := strings.TrimSpace(strings.ToLower(filter.Kind)); kind != "" && kind != "all" {
			if kind != string(service.OpsRequestKindSuccess) && kind != string(service.OpsRequestKindError) {
				return nil, 0, fmt.Errorf("invalid kind")
			}
			addCondition(fmt.Sprintf("kind = $%d", len(args)+1), kind)
		}

		if platform := strings.TrimSpace(strings.ToLower(filter.Platform)); platform != "" {
			addCondition(fmt.Sprintf("platform = $%d", len(args)+1), platform)
		}
		if filter.GroupID != nil && *filter.GroupID > 0 {
			addCondition(fmt.Sprintf("group_id = $%d", len(args)+1), *filter.GroupID)
		}

		if filter.UserID != nil && *filter.UserID > 0 {
			addCondition(fmt.Sprintf("user_id = $%d", len(args)+1), *filter.UserID)
		}
		if filter.APIKeyID != nil && *filter.APIKeyID > 0 {
			addCondition(fmt.Sprintf("api_key_id = $%d", len(args)+1), *filter.APIKeyID)
		}
		if filter.AccountID != nil && *filter.AccountID > 0 {
			addCondition(fmt.Sprintf("account_id = $%d", len(args)+1), *filter.AccountID)
		}

		if model := strings.TrimSpace(filter.Model); model != "" {
			addCondition(fmt.Sprintf("model = $%d", len(args)+1), model)
		}
		if requestID := strings.TrimSpace(filter.RequestID); requestID != "" {
			addCondition(fmt.Sprintf("request_id = $%d", len(args)+1), requestID)
		}
		if q := strings.TrimSpace(filter.Query); q != "" {
			like := "%" + strings.ToLower(q) + "%"
			startIdx := len(args) + 1
			addCondition(
				fmt.Sprintf("(LOWER(COALESCE(request_id,'')) LIKE $%d OR LOWER(COALESCE(model,'')) LIKE $%d OR LOWER(COALESCE(message,'')) LIKE $%d)",
					startIdx, startIdx+1, startIdx+2,
				),
				like, like, like,
			)
		}

		if filter.MinDurationMs != nil {
			addCondition(fmt.Sprintf("duration_ms >= $%d", len(args)+1), *filter.MinDurationMs)
		}
		if filter.MaxDurationMs != nil {
			addCondition(fmt.Sprintf("duration_ms <= $%d", len(args)+1), *filter.MaxDurationMs)
		}
	}

	where := ""
	if len(conditions) > 0 {
		where = "WHERE " + strings.Join(conditions, " AND ")
	}

	cte := `
WITH combined AS (
  SELECT
    'success'::TEXT AS kind,
    ul.created_at AS created_at,
    ul.request_id AS request_id,
    COALESCE(NULLIF(g.platform, ''), NULLIF(a.platform, ''), '') AS platform,
    ul.model AS model,
    ul.duration_ms AS duration_ms,
    ul.first_token_ms AS first_token_ms,
    NULL::INT AS status_code,
    NULL::BIGINT AS error_id,
    NULL::TEXT AS phase,
    NULL::TEXT AS severity,
    NULL::TEXT AS message,
    ul.user_id AS user_id,
    ul.api_key_id AS api_key_id,
    ul.account_id AS account_id,
    ul.group_id AS group_id,
    ul.stream AS stream,
    ul.id::text AS row_id,
    NULL::jsonb AS timing, NULL::float8 AS first_body_ms, NULL::timestamptz AS started_at
  FROM usage_logs ul
  LEFT JOIN groups g ON g.id = ul.group_id
  LEFT JOIN accounts a ON a.id = ul.account_id
  WHERE ul.created_at >= $1 AND ul.created_at < $2
    AND NOT $3::boolean

  UNION ALL

  SELECT
    'error'::TEXT AS kind,
    o.created_at AS created_at,
    COALESCE(NULLIF(o.request_id,''), NULLIF(o.client_request_id,''), '') AS request_id,
     COALESCE(o.platform, '') AS platform,
    o.model AS model,
    o.duration_ms AS duration_ms,
    o.time_to_first_token_ms AS first_token_ms,
    o.status_code AS status_code,
    o.id AS error_id,
    o.error_phase AS phase,
    o.severity AS severity,
    o.error_message AS message,
    o.user_id AS user_id,
    o.api_key_id AS api_key_id,
    o.account_id AS account_id,
    o.group_id AS group_id,
    o.stream AS stream,
    o.id::text AS row_id,
    NULL::jsonb AS timing, NULL::float8 AS first_body_ms, NULL::timestamptz AS started_at
  FROM ops_error_logs o
  WHERE o.created_at >= $1 AND o.created_at < $2
    AND COALESCE(o.status_code, 0) >= 400
    AND o.is_count_tokens = FALSE
    AND NOT $3::boolean

  UNION ALL
  SELECT CASE outcome WHEN 'completed' THEN 'success' WHEN 'failed' THEN 'error' ELSE outcome END,
     r.ended_at,r.request_id,r.platform,r.model,round(` + deliveryDurationValue + `)::bigint,
      round(` + deliveryTTFTValue + `)::bigint,
     logged.status_code,logged.id,logged.error_phase,logged.severity,logged.error_message,r.user_id,r.api_key_id,r.account_id,nullif(r.group_id,0),r.stream,r.id::text,r.timing,r.first_ms,r.started_at
   FROM ops_delivery_requests r
   JOIN ops_delivery_coverage c ON c.bucket=date_bin('5 seconds',r.ended_at,timestamptz 'epoch')
  LEFT JOIN LATERAL (
    SELECT o.id,o.status_code,o.error_phase,o.severity,o.error_message
    FROM ops_error_logs o
    WHERE r.outcome='failed' AND r.request_id<>'' AND o.client_request_id=r.request_id
      AND o.created_at >= r.started_at AND o.created_at <= r.ended_at + interval '1 second'
      AND coalesce(o.status_code,0)>=400
    ORDER BY o.created_at DESC LIMIT 1
  ) logged ON true
   WHERE $3::boolean AND r.ended_at >= $1 AND r.ended_at < $2
       AND ` + deliveryTTFTSample + `
)
`

	countQuery := fmt.Sprintf(`%s SELECT COUNT(1) FROM combined %s`, cte, where)
	var total int64
	if err := r.db.QueryRowContext(ctx, countQuery, args...).Scan(&total); err != nil {
		if err == sql.ErrNoRows {
			total = 0
		} else {
			return nil, 0, err
		}
	}

	listQuery := fmt.Sprintf(`
%s
SELECT
  kind,
  created_at,
  request_id,
  platform,
  model,
  duration_ms,
  first_token_ms,
  status_code,
  error_id,
  phase,
  severity,
  message,
  user_id,
  api_key_id,
  account_id,
  group_id,
  stream, timing, first_body_ms, started_at
FROM combined
%s
ORDER BY %s, kind, row_id
LIMIT $%d OFFSET $%d
`, cte, where, order, len(args)+1, len(args)+2)

	listArgs := append(append([]any{}, args...), pageSize, offset)
	rows, err := r.db.QueryContext(ctx, listQuery, listArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	toIntPtr := func(v sql.NullInt64) *int {
		if !v.Valid {
			return nil
		}
		i := int(v.Int64)
		return &i
	}
	toInt64Ptr := func(v sql.NullInt64) *int64 {
		if !v.Valid {
			return nil
		}
		i := v.Int64
		return &i
	}

	out := make([]*service.OpsRequestDetail, 0, pageSize)
	for rows.Next() {
		var (
			kind      string
			createdAt time.Time
			requestID sql.NullString
			platform  sql.NullString
			model     sql.NullString

			durationMs   sql.NullInt64
			firstTokenMs sql.NullInt64
			statusCode   sql.NullInt64
			errorID      sql.NullInt64

			phase    sql.NullString
			severity sql.NullString
			message  sql.NullString

			userID    sql.NullInt64
			apiKeyID  sql.NullInt64
			accountID sql.NullInt64
			groupID   sql.NullInt64

			stream      bool
			timing      []byte
			firstBodyMs *float64
			startedAt   *time.Time
		)

		if err := rows.Scan(
			&kind,
			&createdAt,
			&requestID,
			&platform,
			&model,
			&durationMs,
			&firstTokenMs,
			&statusCode,
			&errorID,
			&phase,
			&severity,
			&message,
			&userID,
			&apiKeyID,
			&accountID,
			&groupID,
			&stream,
			&timing,
			&firstBodyMs,
			&startedAt,
		); err != nil {
			return nil, 0, err
		}

		item := &service.OpsRequestDetail{
			Kind:      service.OpsRequestKind(kind),
			CreatedAt: createdAt,
			RequestID: strings.TrimSpace(requestID.String),
			Platform:  strings.TrimSpace(platform.String),
			Model:     strings.TrimSpace(model.String),

			DurationMs:   toIntPtr(durationMs),
			FirstTokenMs: toIntPtr(firstTokenMs),
			StatusCode:   toIntPtr(statusCode),
			ErrorID:      toInt64Ptr(errorID),
			Phase:        phase.String,
			Severity:     severity.String,
			Message:      message.String,

			UserID:    toInt64Ptr(userID),
			APIKeyID:  toInt64Ptr(apiKeyID),
			AccountID: toInt64Ptr(accountID),
			GroupID:   toInt64Ptr(groupID),

			Stream: stream, FirstBodyMs: firstBodyMs, StartedAt: startedAt,
		}
		if len(timing) > 0 {
			if err := json.Unmarshal(timing, &item.Timing); err != nil {
				return nil, 0, err
			}
		}

		if item.Platform == "" {
			item.Platform = "unknown"
		}

		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	return out, total, nil
}
