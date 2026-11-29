package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

type imageTaskCompletionRepository struct{ db *sql.DB }

func NewImageTaskCompletionRepository(db *sql.DB) service.ImageTaskCompletionRepository {
	return &imageTaskCompletionRepository{db: db}
}

func (r *imageTaskCompletionRepository) Get(ctx context.Context, id string) (*service.ImageTaskRecord, error) {
	var data []byte
	err := r.db.QueryRowContext(ctx, `SELECT task FROM image_task_completions WHERE task_id=$1 AND expires_at>now()`, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var task service.ImageTaskRecord
	if err := json.Unmarshal(data, &task); err != nil {
		return nil, err
	}
	return &task, nil
}

func (r *imageTaskCompletionRepository) Commit(ctx context.Context, completion, failed *service.ImageTaskCompletion) (*service.ImageTaskRecord, error) {
	task, err := json.Marshal(completion.Task)
	if err != nil {
		return nil, err
	}
	timeout, err := json.Marshal(failed.Task)
	if err != nil {
		return nil, err
	}
	encodeUsage := func(usage *service.ImageTaskUsage) (any, error) {
		if usage == nil {
			return nil, nil
		}
		data, err := json.Marshal(usage)
		return data, err
	}
	usage, err := encodeUsage(completion.Usage)
	if err != nil {
		return nil, err
	}
	failedUsage, err := encodeUsage(failed.Usage)
	if err != nil {
		return nil, err
	}
	var winner []byte
	err = r.db.QueryRowContext(ctx, `
		WITH deadline AS MATERIALIZED (SELECT clock_timestamp()>=to_timestamp($6::double precision/1000) AS expired)
		INSERT INTO image_task_completions(task_id,task,usage,expires_at)
		SELECT $1,
		 CASE WHEN $2::jsonb->>'status'='completed' AND deadline.expired THEN $3::jsonb ELSE $2::jsonb END,
		 CASE WHEN $2::jsonb->>'status'='completed' AND deadline.expired THEN $5::jsonb ELSE $4::jsonb END,
		 to_timestamp($7) FROM deadline
		ON CONFLICT(task_id) DO UPDATE SET
		 usage=COALESCE(image_task_completions.usage,
		   CASE WHEN image_task_completions.task->>'status'='failed' THEN $5::jsonb ELSE EXCLUDED.usage END),
		 next_attempt_at=CASE WHEN image_task_completions.usage IS NULL THEN now() ELSE image_task_completions.next_attempt_at END
		RETURNING task`, completion.Task.ID, task, timeout, usage, failedUsage, completion.Task.DeadlineMS, completion.Task.ExpiresAt).Scan(&winner)
	if err != nil {
		return nil, err
	}
	var result service.ImageTaskRecord
	if err := json.Unmarshal(winner, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

func (r *imageTaskCompletionRepository) Claim(ctx context.Context, id string, limit int) ([]service.ImageTaskCompletion, error) {
	rows, err := r.db.QueryContext(ctx, `
		WITH pending AS (
		 SELECT task_id FROM image_task_completions
		 WHERE usage IS NOT NULL AND settled_at IS NULL AND next_attempt_at<=now() AND ($1='' OR task_id=$1)
		 ORDER BY next_attempt_at,task_id LIMIT $2 FOR UPDATE SKIP LOCKED
		)
		UPDATE image_task_completions c SET next_attempt_at=now()+interval '5 minutes'
		FROM pending p WHERE c.task_id=p.task_id RETURNING c.task,c.usage`, id, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var items []service.ImageTaskCompletion
	for rows.Next() {
		var task, usage []byte
		if err := rows.Scan(&task, &usage); err != nil {
			return nil, err
		}
		var item service.ImageTaskCompletion
		if err := json.Unmarshal(task, &item.Task); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(usage, &item.Usage); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (r *imageTaskCompletionRepository) Acknowledge(ctx context.Context, id string) error {
	_, err := r.db.ExecContext(ctx, `UPDATE image_task_completions SET settled_at=now(),last_error=NULL WHERE task_id=$1`, id)
	return err
}

func (r *imageTaskCompletionRepository) Retry(ctx context.Context, id, message string) error {
	_, err := r.db.ExecContext(ctx, `UPDATE image_task_completions SET next_attempt_at=now()+interval '10 seconds',last_error=$2 WHERE task_id=$1 AND settled_at IS NULL`, id, strings.TrimSpace(message))
	return err
}

func (r *imageTaskCompletionRepository) Settled(ctx context.Context, id string) (bool, error) {
	var settled bool
	err := r.db.QueryRowContext(ctx, `SELECT usage IS NULL OR settled_at IS NOT NULL FROM image_task_completions WHERE task_id=$1`, id).Scan(&settled)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return settled, err
}

func (r *imageTaskCompletionRepository) Prune(ctx context.Context) error {
	_, err := r.db.ExecContext(ctx, `DELETE FROM image_task_completions WHERE expires_at<now() AND (usage IS NULL OR settled_at IS NOT NULL) AND task_id IN (
		SELECT task_id FROM image_task_completions WHERE expires_at<now() AND (usage IS NULL OR settled_at IS NOT NULL)
		ORDER BY expires_at LIMIT 1000)`)
	return err
}
