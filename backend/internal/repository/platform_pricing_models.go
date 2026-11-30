package repository

import (
	"context"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

// ListOpenAIUsedModels reads retained upstream model evidence, independently of
// request logs. Daily valuation parts use Go field names; detail parts use JSON
// tags. ViaModel preserves the invoking text model for image-tool price rows.
func (r *usageLogRepository) ListOpenAIUsedModels(ctx context.Context, accountIDs []int64) (map[int64][]service.OpenAIUsedModel, error) {
	result := make(map[int64][]service.OpenAIUsedModel)
	if len(accountIDs) == 0 {
		return result, nil
	}
	rows, err := r.sql.QueryContext(ctx, `
		SELECT DISTINCT account_id, model, via_model FROM (
			SELECT d.account_id, p->>'Model' AS model,
				CASE WHEN p->>'Source'='model' THEN p->>'Model'
				ELSE (SELECT m->>'Model' FROM jsonb_array_elements(d.valuation->'parts') m WHERE m->>'Source'='model' LIMIT 1) END AS via_model
			FROM openai_consumption_daily d CROSS JOIN LATERAL jsonb_array_elements(d.valuation->'parts') p
			WHERE d.account_id=ANY($1) AND d.requests>0
			UNION ALL
			SELECT c.account_id, p->>'model',
				CASE WHEN p->>'source'='model' THEN p->>'model'
				ELSE (SELECT m->>'model' FROM jsonb_array_elements(c.detail->'parts') m WHERE m->>'source'='model' LIMIT 1) END
			FROM openai_consumption c CROSS JOIN LATERAL jsonb_array_elements(c.detail->'parts') p
			WHERE c.account_id=ANY($1)
		) used WHERE COALESCE(model,'')<>'' AND COALESCE(via_model,'')<>''
		ORDER BY account_id, model, via_model`, pq.Array(accountIDs))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		var model service.OpenAIUsedModel
		if err := rows.Scan(&id, &model.Model, &model.ViaModel); err != nil {
			return nil, err
		}
		result[id] = append(result[id], model)
	}
	return result, rows.Err()
}
