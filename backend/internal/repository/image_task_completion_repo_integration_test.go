//go:build integration

package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/migrations"
	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func imageCompletionTestDB(t *testing.T) *sql.DB {
	t.Helper()
	schema := "image_completion_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err := integrationDB.ExecContext(context.Background(), "CREATE SCHEMA "+pq.QuoteIdentifier(schema))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := integrationDB.ExecContext(context.Background(), "DROP SCHEMA "+pq.QuoteIdentifier(schema)+" CASCADE")
		require.NoError(t, err)
	})
	// Reuse the integration harness's schema-scoped connection pool helper.
	db := openGroupUsageRollupSchemaDB(t, schema, "UTC")
	db.SetMaxOpenConns(32)
	migration, err := migrations.FS.ReadFile("262_image_task_completions.sql")
	require.NoError(t, err)
	_, err = db.ExecContext(context.Background(), string(migration))
	require.NoError(t, err, "run the real migration in an isolated schema")
	return db
}

func imageCompletionPair(id string) (*service.ImageTaskCompletion, *service.ImageTaskCompletion) {
	now := time.Now().UTC()
	completedAt := now.Unix()
	task := service.ImageTaskRecord{
		ID: id, UserID: 11, APIKeyID: 22, Status: service.ImageTaskStatusCompleted,
		HTTPStatus: 200, Result: json.RawMessage(`{"data":[{"url":"https://example.invalid/result.png"}]}`),
		CreatedAt: now.Add(-time.Minute).Unix(), DeadlineMS: now.Add(time.Hour).UnixMilli(),
		CompletedAt: &completedAt, ExpiresAt: now.Add(24 * time.Hour).Unix(),
	}
	timeout := task
	timeout.Status, timeout.HTTPStatus, timeout.Result = service.ImageTaskStatusFailed, 504, nil
	timeout.Error = json.RawMessage(`{"type":"timeout_error","message":"timed out"}`)
	usage := func(cost float64, images int, fingerprint string) *service.ImageTaskUsage {
		return &service.ImageTaskUsage{
			Log: &service.UsageLog{RequestID: "image_task:" + id, UserID: 11, APIKeyID: 22, AccountID: 33,
				Model: "gpt-image-test", InputTokens: 100, OutputTokens: 20, ImageCount: images,
				TotalCost: cost, ActualCost: cost, RateMultiplier: 1},
			Command: &service.UsageBillingCommand{RequestID: "image_task:" + id, RequestFingerprint: fingerprint,
				APIKeyID: 22, UserID: 11, AccountID: 33, AccountType: service.AccountTypeAPIKey,
				Model: "gpt-image-test", InputTokens: 100, OutputTokens: 20, ImageCount: images,
				BalanceCost: cost, APIKeyQuotaCost: cost, APIKeyRateLimitCost: cost},
			Cost:     &service.CostBreakdown{TotalCost: cost, ActualCost: cost, BillingMode: "image"},
			Platform: service.PlatformOpenAI,
		}
	}
	return &service.ImageTaskCompletion{Task: &task, Usage: usage(1.25, 1, "delivered-price")},
		&service.ImageTaskCompletion{Task: &timeout, Usage: usage(0.125, 0, "failed-price")}
}

func imageCompletionJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	require.NoError(t, err)
	return string(data)
}

func requireImageCompletionRow(t *testing.T, db *sql.DB, task *service.ImageTaskRecord, usage *service.ImageTaskUsage) {
	t.Helper()
	var storedTask, storedUsage []byte
	require.NoError(t, db.QueryRowContext(context.Background(),
		"SELECT task,usage FROM image_task_completions WHERE task_id=$1", task.ID).Scan(&storedTask, &storedUsage))
	require.JSONEq(t, imageCompletionJSON(t, task), string(storedTask))
	if usage == nil {
		require.Nil(t, storedUsage)
	} else {
		require.JSONEq(t, imageCompletionJSON(t, usage), string(storedUsage))
	}
}

func TestImageTaskCompletionRepositoryCommitAtomic(t *testing.T) {
	for _, expired := range []bool{false, true} {
		t.Run(fmt.Sprintf("expired=%t", expired), func(t *testing.T) {
			db := imageCompletionTestDB(t)
			repo := NewImageTaskCompletionRepository(db)
			completed, failed := imageCompletionPair(uuid.NewString())
			expected := completed
			if expired {
				completed.Task.DeadlineMS = time.Now().Add(-time.Minute).UnixMilli()
				failed.Task.DeadlineMS = completed.Task.DeadlineMS
				expected = failed
			}
			winner, err := repo.Commit(context.Background(), completed, failed)
			require.NoError(t, err)
			require.JSONEq(t, imageCompletionJSON(t, expected.Task), imageCompletionJSON(t, winner))
			requireImageCompletionRow(t, db, expected.Task, expected.Usage)
			got, err := repo.Get(context.Background(), winner.ID)
			require.NoError(t, err)
			require.JSONEq(t, imageCompletionJSON(t, winner), imageCompletionJSON(t, got))
			claimed, err := repo.Claim(context.Background(), winner.ID, 1)
			require.NoError(t, err)
			require.Len(t, claimed, 1)
			require.JSONEq(t, imageCompletionJSON(t, expected), imageCompletionJSON(t, &claimed[0]))
		})
	}

	t.Run("invalid terminal rolls back usage", func(t *testing.T) {
		db := imageCompletionTestDB(t)
		repo := NewImageTaskCompletionRepository(db)
		completed, failed := imageCompletionPair(uuid.NewString())
		completed.Task.Status = service.ImageTaskStatusProcessing
		_, err := repo.Commit(context.Background(), completed, failed)
		require.Error(t, err)
		var count int
		require.NoError(t, db.QueryRow("SELECT count(*) FROM image_task_completions").Scan(&count))
		require.Zero(t, count)
	})

	t.Run("unserializable usage publishes neither terminal nor usage", func(t *testing.T) {
		db := imageCompletionTestDB(t)
		repo := NewImageTaskCompletionRepository(db)
		completed, failed := imageCompletionPair(uuid.NewString())
		completed.Usage.Cost.ActualCost = math.NaN()
		_, err := repo.Commit(context.Background(), completed, failed)
		require.Error(t, err)
		got, err := repo.Get(context.Background(), completed.Task.ID)
		require.NoError(t, err)
		require.Nil(t, got)
		pending, err := repo.Claim(context.Background(), "", 10)
		require.NoError(t, err)
		require.Empty(t, pending)
	})
}

func TestImageTaskCompletionRepositoryTerminalAndBillAreImmutable(t *testing.T) {
	db := imageCompletionTestDB(t)
	repo := NewImageTaskCompletionRepository(db)
	ctx := context.Background()
	completed, failed := imageCompletionPair(uuid.NewString())
	_, err := repo.Commit(ctx, completed, failed)
	require.NoError(t, err)
	interrupted := *failed
	interrupted.Usage = nil
	winner, err := repo.Commit(ctx, &interrupted, &interrupted)
	require.NoError(t, err)
	require.Equal(t, service.ImageTaskStatusCompleted, winner.Status)
	requireImageCompletionRow(t, db, completed.Task, completed.Usage)

	duplicate, duplicateFailed := imageCompletionPair(completed.Task.ID)
	duplicate.Task.Result = json.RawMessage(`{"data":[{"url":"https://example.invalid/replaced.png"}]}`)
	duplicate.Usage.Command.BalanceCost = 999
	duplicate.Usage.Command.RequestFingerprint = "new-price-must-not-replace"
	_, err = repo.Commit(ctx, duplicate, duplicateFailed)
	require.NoError(t, err)
	requireImageCompletionRow(t, db, completed.Task, completed.Usage)
	require.NoError(t, repo.Acknowledge(ctx, completed.Task.ID))
	_, err = repo.Commit(ctx, duplicate, duplicateFailed)
	require.NoError(t, err)
	claims, err := repo.Claim(ctx, completed.Task.ID, 1)
	require.NoError(t, err)
	require.Empty(t, claims, "duplicate commit cannot reopen an acknowledged bill")
	requireImageCompletionRow(t, db, completed.Task, completed.Usage)
}

func TestImageTaskCompletionRepositoryInterruptedWinnerGetsOnlyFailedUsage(t *testing.T) {
	db := imageCompletionTestDB(t)
	repo := NewImageTaskCompletionRepository(db)
	ctx := context.Background()
	completed, failed := imageCompletionPair(uuid.NewString())
	interruptedTask := *failed.Task
	interruptedTask.HTTPStatus = 503
	interruptedTask.Error = json.RawMessage(`{"type":"interrupted_error","message":"shutdown"}`)
	interrupted := &service.ImageTaskCompletion{Task: &interruptedTask}
	_, err := repo.Commit(ctx, interrupted, interrupted)
	require.NoError(t, err)
	requireImageCompletionRow(t, db, interrupted.Task, nil)
	claims, err := repo.Claim(ctx, completed.Task.ID, 1)
	require.NoError(t, err)
	require.Empty(t, claims)
	winner, err := repo.Commit(ctx, completed, failed)
	require.NoError(t, err)
	require.JSONEq(t, imageCompletionJSON(t, interrupted.Task), imageCompletionJSON(t, winner))
	requireImageCompletionRow(t, db, interrupted.Task, failed.Usage)
	claims, err = repo.Claim(ctx, completed.Task.ID, 1)
	require.NoError(t, err)
	require.Len(t, claims, 1)
	require.Zero(t, claims[0].Usage.Command.ImageCount)
	require.Equal(t, "failed-price", claims[0].Usage.Command.RequestFingerprint)
	require.Equal(t, 0.125, claims[0].Usage.Command.BalanceCost)
	_, err = repo.Commit(ctx, completed, failed)
	require.NoError(t, err)
	claims, err = repo.Claim(ctx, completed.Task.ID, 1)
	require.NoError(t, err)
	require.Empty(t, claims, "duplicate commit must preserve an active claim lease")
}

func TestImageTaskCompletionRepositoryConcurrentCommitKeepsOneWinner(t *testing.T) {
	db := imageCompletionTestDB(t)
	repo := NewImageTaskCompletionRepository(db)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const workers = 12
	id := uuid.NewString()
	start := make(chan struct{})
	type result struct {
		task *service.ImageTaskRecord
		err  error
	}
	results := make(chan result, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			completed, failed := imageCompletionPair(id)
			completed.Task.Result = json.RawMessage(fmt.Sprintf(`{"winner":%d}`, index))
			completed.Usage.Command.RequestFingerprint = fmt.Sprintf("candidate-%d", index)
			completed.Usage.Command.BalanceCost = float64(index + 1)
			<-start
			task, err := repo.Commit(ctx, completed, failed)
			results <- result{task, err}
		}(i)
	}
	close(start)
	wg.Wait()
	close(results)
	var first *service.ImageTaskRecord
	for result := range results {
		require.NoError(t, result.err)
		if first == nil {
			first = result.task
		}
		require.JSONEq(t, imageCompletionJSON(t, first), imageCompletionJSON(t, result.task))
	}
	var selected struct {
		Winner int `json:"winner"`
	}
	require.NoError(t, json.Unmarshal(first.Result, &selected))
	claims, err := repo.Claim(ctx, id, workers)
	require.NoError(t, err)
	require.Len(t, claims, 1)
	require.Equal(t, fmt.Sprintf("candidate-%d", selected.Winner), claims[0].Usage.Command.RequestFingerprint)
	require.Equal(t, float64(selected.Winner+1), claims[0].Usage.Command.BalanceCost)
}

func TestImageTaskCompletionRepositoryCompletionRacesInterruption(t *testing.T) {
	db := imageCompletionTestDB(t)
	repo := NewImageTaskCompletionRepository(db)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for range 20 {
		completed, failed := imageCompletionPair(uuid.NewString())
		interruptedTask := *failed.Task
		interruptedTask.HTTPStatus = 503
		interruptedTask.Error = json.RawMessage(`{"type":"interrupted_error"}`)
		interrupted := &service.ImageTaskCompletion{Task: &interruptedTask}
		start := make(chan struct{})
		type result struct {
			task *service.ImageTaskRecord
			err  error
		}
		results := make(chan result, 2)
		var wg sync.WaitGroup
		for _, candidate := range []*service.ImageTaskCompletion{completed, interrupted} {
			wg.Add(1)
			go func(candidate *service.ImageTaskCompletion) {
				defer wg.Done()
				<-start
				alternative := failed
				if candidate == interrupted {
					alternative = interrupted
				}
				winner, err := repo.Commit(ctx, candidate, alternative)
				results <- result{winner, err}
			}(candidate)
		}
		close(start)
		wg.Wait()
		first, second := <-results, <-results
		require.NoError(t, first.err)
		require.NoError(t, second.err)
		require.JSONEq(t, imageCompletionJSON(t, first.task), imageCompletionJSON(t, second.task))
		expectedUsage := completed.Usage
		if first.task.Status == service.ImageTaskStatusFailed {
			expectedUsage = failed.Usage
		}
		requireImageCompletionRow(t, db, first.task, expectedUsage)
	}
}

func TestImageTaskCompletionRepositoryConcurrentClaimsAreExclusive(t *testing.T) {
	db := imageCompletionTestDB(t)
	repo := NewImageTaskCompletionRepository(db)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	const tasks, workers = 64, 16
	for i := range tasks {
		completed, failed := imageCompletionPair(fmt.Sprintf("claim-%03d", i))
		_, err := repo.Commit(ctx, completed, failed)
		require.NoError(t, err)
	}
	start := make(chan struct{})
	type result struct {
		items []service.ImageTaskCompletion
		err   error
	}
	results := make(chan result, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			items, err := repo.Claim(ctx, "", 5)
			results <- result{items, err}
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	seen := make(map[string]bool)
	for result := range results {
		require.NoError(t, result.err)
		require.LessOrEqual(t, len(result.items), 5)
		for _, item := range result.items {
			require.False(t, seen[item.Task.ID], "duplicate claim for %s", item.Task.ID)
			seen[item.Task.ID] = true
		}
	}
	require.Len(t, seen, tasks)
	claims, err := repo.Claim(ctx, "", tasks)
	require.NoError(t, err)
	require.Empty(t, claims)
	_, err = db.ExecContext(ctx, "UPDATE image_task_completions SET next_attempt_at=now()-interval '1 second' WHERE task_id='claim-000'")
	require.NoError(t, err)
	claims, err = repo.Claim(ctx, "claim-000", 1)
	require.NoError(t, err)
	require.Len(t, claims, 1, "expired lease is recoverable")
	require.Equal(t, "claim-000", claims[0].Task.ID)
}

func TestImageTaskCompletionRepositoryClaimSkipsLockedRows(t *testing.T) {
	db := imageCompletionTestDB(t)
	repo := NewImageTaskCompletionRepository(db)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, id := range []string{"locked", "ready"} {
		completed, failed := imageCompletionPair(id)
		_, err := repo.Commit(ctx, completed, failed)
		require.NoError(t, err)
	}
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, "SELECT task_id FROM image_task_completions WHERE task_id='locked' FOR UPDATE")
	require.NoError(t, err)
	claims, err := repo.Claim(ctx, "", 2)
	require.NoError(t, err, "SKIP LOCKED must not wait for the other worker")
	require.Len(t, claims, 1)
	require.Equal(t, "ready", claims[0].Task.ID)
	require.NoError(t, tx.Rollback())
	claims, err = repo.Claim(ctx, "locked", 0)
	require.NoError(t, err)
	require.Empty(t, claims)
	claims, err = repo.Claim(ctx, "absent", 1)
	require.NoError(t, err)
	require.Empty(t, claims)
	claims, err = repo.Claim(ctx, "locked", 1)
	require.NoError(t, err)
	require.Len(t, claims, 1)
}

func TestImageTaskCompletionRepositoryRetryAndAcknowledge(t *testing.T) {
	db := imageCompletionTestDB(t)
	repo := NewImageTaskCompletionRepository(db)
	ctx := context.Background()
	completed, failed := imageCompletionPair(uuid.NewString())
	id := completed.Task.ID
	_, err := repo.Commit(ctx, completed, failed)
	require.NoError(t, err)
	claims, err := repo.Claim(ctx, id, 1)
	require.NoError(t, err)
	require.Len(t, claims, 1)
	var beforeRetry time.Time
	require.NoError(t, db.QueryRowContext(ctx, "SELECT clock_timestamp()").Scan(&beforeRetry))
	require.NoError(t, repo.Retry(ctx, id, "  transient storage error \n"))
	var retryAt, afterRetry time.Time
	var message string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT next_attempt_at,last_error,clock_timestamp() FROM image_task_completions WHERE task_id=$1", id).Scan(&retryAt, &message, &afterRetry))
	require.Equal(t, "transient storage error", message)
	require.WithinRange(t, retryAt, beforeRetry.Add(10*time.Second), afterRetry.Add(10*time.Second))
	claims, err = repo.Claim(ctx, id, 1)
	require.NoError(t, err)
	require.Empty(t, claims)
	_, err = db.ExecContext(ctx, "UPDATE image_task_completions SET next_attempt_at=now()-interval '1 second' WHERE task_id=$1", id)
	require.NoError(t, err)
	claims, err = repo.Claim(ctx, id, 1)
	require.NoError(t, err)
	require.Len(t, claims, 1)
	require.NoError(t, repo.Acknowledge(ctx, id))
	require.NoError(t, repo.Retry(ctx, id, "late worker retry"))
	require.NoError(t, repo.Acknowledge(ctx, id))
	var settled sql.NullTime
	var lastError sql.NullString
	require.NoError(t, db.QueryRowContext(ctx, "SELECT settled_at,last_error FROM image_task_completions WHERE task_id=$1", id).Scan(&settled, &lastError))
	require.True(t, settled.Valid)
	require.False(t, lastError.Valid)
	claims, err = repo.Claim(ctx, id, 1)
	require.NoError(t, err)
	require.Empty(t, claims)
	require.NoError(t, repo.Retry(ctx, "absent", "error"))
	require.NoError(t, repo.Acknowledge(ctx, "absent"))
}

func TestImageTaskCompletionRepositorySettled(t *testing.T) {
	t.Run("follows durable settlement state including expired results", func(t *testing.T) {
		db := imageCompletionTestDB(t)
		repo := NewImageTaskCompletionRepository(db)
		ctx := context.Background()
		check := func(id string, want bool) {
			t.Helper()
			got, err := repo.Settled(ctx, id)
			require.NoError(t, err)
			require.Equal(t, want, got)
		}
		check("absent", false)
		completed, failed := imageCompletionPair(uuid.NewString())
		interrupted := &service.ImageTaskCompletion{Task: failed.Task}
		_, err := repo.Commit(ctx, interrupted, interrupted)
		require.NoError(t, err)
		check(completed.Task.ID, true) // A terminal result without usage has no pending settlement.
		_, err = repo.Commit(ctx, completed, failed)
		require.NoError(t, err)
		check(completed.Task.ID, false) // Late failed usage must become observable to another instance.
		claims, err := repo.Claim(ctx, completed.Task.ID, 1)
		require.NoError(t, err)
		require.Len(t, claims, 1)
		check(completed.Task.ID, false)
		require.NoError(t, repo.Retry(ctx, completed.Task.ID, "retry pending"))
		check(completed.Task.ID, false)
		_, err = db.ExecContext(ctx, "UPDATE image_task_completions SET expires_at=now()-interval '1 hour' WHERE task_id=$1", completed.Task.ID)
		require.NoError(t, err)
		check(completed.Task.ID, false)
		require.NoError(t, repo.Acknowledge(ctx, completed.Task.ID))
		check(completed.Task.ID, true)
		require.NoError(t, repo.Prune(ctx))
		check(completed.Task.ID, false)

		noUsage, noUsageFailed := imageCompletionPair(uuid.NewString())
		noUsage.Usage, noUsageFailed.Usage = nil, nil
		_, err = repo.Commit(ctx, noUsage, noUsageFailed)
		require.NoError(t, err)
		check(noUsage.Task.ID, true)
	})

	t.Run("observes another connection only after its acknowledgement commits", func(t *testing.T) {
		db := imageCompletionTestDB(t)
		repo := NewImageTaskCompletionRepository(db)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		completed, failed := imageCompletionPair(uuid.NewString())
		_, err := repo.Commit(ctx, completed, failed)
		require.NoError(t, err)
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		_, err = tx.ExecContext(ctx, "UPDATE image_task_completions SET settled_at=now() WHERE task_id=$1", completed.Task.ID)
		require.NoError(t, err)
		got, err := repo.Settled(ctx, completed.Task.ID)
		require.NoError(t, err, "the reader must not block on another connection's uncommitted update")
		require.False(t, got)
		require.NoError(t, tx.Commit())
		got, err = repo.Settled(ctx, completed.Task.ID)
		require.NoError(t, err)
		require.True(t, got)
		requireImageCompletionRow(t, db, completed.Task, completed.Usage)
	})

	t.Run("is read only and propagates cancellation", func(t *testing.T) {
		db := imageCompletionTestDB(t)
		repo := NewImageTaskCompletionRepository(db)
		ctx := context.Background()
		completed, failed := imageCompletionPair(uuid.NewString())
		_, err := repo.Commit(ctx, completed, failed)
		require.NoError(t, err)
		require.NoError(t, repo.Retry(ctx, completed.Task.ID, "retain error and retry time"))
		var before, after string
		require.NoError(t, db.QueryRowContext(ctx, "SELECT row_to_json(c)::text FROM image_task_completions c WHERE task_id=$1", completed.Task.ID).Scan(&before))
		// Keep SET and all subsequent operations on this pool's sole session.
		db.SetMaxOpenConns(1)
		_, err = db.ExecContext(ctx, "SET default_transaction_read_only=on")
		require.NoError(t, err)
		got, err := repo.Settled(ctx, completed.Task.ID)
		require.NoError(t, err, "Settled must work in a PostgreSQL read-only transaction")
		require.False(t, got)
		require.NoError(t, db.QueryRowContext(ctx, "SELECT row_to_json(c)::text FROM image_task_completions c WHERE task_id=$1", completed.Task.ID).Scan(&after))
		require.JSONEq(t, before, after, "reading settlement must not change the lease, retry or terminal data")
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		got, err = repo.Settled(cancelled, completed.Task.ID)
		require.ErrorIs(t, err, context.Canceled)
		require.False(t, got)
	})
}

func TestImageTaskCompletionRepositoryPrunePreservesPendingSettlement(t *testing.T) {
	db := imageCompletionTestDB(t)
	repo := NewImageTaskCompletionRepository(db)
	ctx := context.Background()
	for _, id := range []string{"expired-pending", "expired-settled", "expired-no-usage", "active-settled", "active-no-usage"} {
		completed, failed := imageCompletionPair(id)
		if strings.HasSuffix(id, "no-usage") {
			completed.Usage, failed.Usage = nil, nil
		}
		_, err := repo.Commit(ctx, completed, failed)
		require.NoError(t, err)
		if strings.HasSuffix(id, "settled") {
			require.NoError(t, repo.Acknowledge(ctx, id))
		}
	}
	_, err := db.ExecContext(ctx, "UPDATE image_task_completions SET expires_at=now()-interval '1 second' WHERE task_id LIKE 'expired-%'")
	require.NoError(t, err)
	got, err := repo.Get(ctx, "expired-pending")
	require.NoError(t, err)
	require.Nil(t, got, "expired public result is hidden while settlement remains durable")
	require.NoError(t, repo.Prune(ctx))
	var count int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM image_task_completions").Scan(&count))
	require.Equal(t, 3, count)
	claims, err := repo.Claim(ctx, "expired-pending", 1)
	require.NoError(t, err)
	require.Len(t, claims, 1)
	require.NoError(t, repo.Acknowledge(ctx, "expired-pending"))
	require.NoError(t, repo.Prune(ctx))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM image_task_completions").Scan(&count))
	require.Equal(t, 2, count)
	got, err = repo.Get(ctx, "active-settled")
	require.NoError(t, err)
	require.NotNil(t, got)
	got, err = repo.Get(ctx, "absent")
	require.NoError(t, err)
	require.Nil(t, got)
}

func TestImageTaskCompletionRepositoryPruneBatchLimit(t *testing.T) {
	db := imageCompletionTestDB(t)
	repo := NewImageTaskCompletionRepository(db)
	_, err := db.Exec(`INSERT INTO image_task_completions(task_id,task,expires_at)
		SELECT 'expired-'||n,jsonb_build_object('id','expired-'||n,'status','failed'),now()-interval '1 hour'
		FROM generate_series(1,1001) n`)
	require.NoError(t, err)
	require.NoError(t, repo.Prune(context.Background()))
	var count int
	require.NoError(t, db.QueryRow("SELECT count(*) FROM image_task_completions").Scan(&count))
	require.Equal(t, 1, count)
	require.NoError(t, repo.Prune(context.Background()))
	require.NoError(t, db.QueryRow("SELECT count(*) FROM image_task_completions").Scan(&count))
	require.Zero(t, count)
}

func TestImageTaskCompletionRepositoryPruneRechecksConcurrentUsage(t *testing.T) {
	db := imageCompletionTestDB(t)
	repo := NewImageTaskCompletionRepository(db)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, failed := imageCompletionPair(uuid.NewString())
	interrupted := &service.ImageTaskCompletion{Task: failed.Task}
	_, err := repo.Commit(ctx, interrupted, interrupted)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "UPDATE image_task_completions SET expires_at=now()-interval '1 hour' WHERE task_id=$1", failed.Task.ID)
	require.NoError(t, err)

	// Hold a real row update uncommitted: Prune's snapshot sees usage=NULL, but
	// must recheck eligibility after waiting for the usage publisher's row lock.
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	var publisherPID int
	require.NoError(t, tx.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&publisherPID))
	_, err = tx.ExecContext(ctx, "UPDATE image_task_completions SET usage=$2::jsonb WHERE task_id=$1", failed.Task.ID, imageCompletionJSON(t, failed.Usage))
	require.NoError(t, err)
	done := make(chan error, 1)
	finished := make(chan struct{})
	go func() { defer close(finished); done <- repo.Prune(ctx) }()
	defer func() { cancel(); <-finished }()
	require.Eventually(t, func() bool {
		select {
		case <-finished:
			return true // A locking candidate query may legitimately skip the busy row.
		default:
		}
		var blocked bool
		err := integrationDB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
			WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid))
			AND query LIKE 'DELETE FROM image_task_completions%')`, publisherPID).Scan(&blocked)
		return err == nil && blocked
	}, 5*time.Second, time.Millisecond, "Prune must skip the busy row or reach the controlled row-lock boundary")
	require.NoError(t, tx.Commit())
	err = <-done
	require.NoError(t, err)
	var retained int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM image_task_completions WHERE task_id=$1 AND usage IS NOT NULL AND settled_at IS NULL", failed.Task.ID).Scan(&retained))
	require.Equal(t, 1, retained, "Prune must not delete usage published while it waited for the row lock")
}
