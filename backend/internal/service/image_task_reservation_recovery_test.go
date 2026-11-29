//go:build unit

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type imageTaskReconciliationRepository struct {
	pendingImageSettlement
	getErr     error
	commitErr  error
	settledErr error
	operations []string
}

func (r *imageTaskReconciliationRepository) Get(_ context.Context, id string) (*ImageTaskRecord, error) {
	r.operations = append(r.operations, "get")
	if r.getErr != nil || r.item.Task == nil || r.item.Task.ID != id {
		return nil, r.getErr
	}
	copy := *r.item.Task
	return &copy, nil
}

func (r *imageTaskReconciliationRepository) Commit(_ context.Context, candidate, _ *ImageTaskCompletion) (*ImageTaskRecord, error) {
	r.operations = append(r.operations, "commit")
	if r.commitErr != nil {
		return nil, r.commitErr
	}
	if r.item.Task == nil {
		copy := *candidate.Task
		r.item = ImageTaskCompletion{Task: &copy, Usage: candidate.Usage}
	}
	copy := *r.item.Task
	return &copy, nil
}

func (r *imageTaskReconciliationRepository) Settled(context.Context, string) (bool, error) {
	r.operations = append(r.operations, "settled")
	if r.settledErr != nil {
		return false, r.settledErr
	}
	return r.item.Task != nil && (r.item.Usage == nil || r.acknowledged), nil
}

func (r *imageTaskReconciliationRepository) Claim(ctx context.Context, id string, limit int) ([]ImageTaskCompletion, error) {
	r.operations = append(r.operations, "claim")
	if r.item.Task == nil || r.item.Usage == nil {
		return nil, nil
	}
	return r.pendingImageSettlement.Claim(ctx, id, limit)
}

func newImageTaskReconciliationFixture(t *testing.T) (*ImageTaskSettlementService, *imageTaskReconciliationRepository, *memInflightCache, *InflightReservation, string) {
	t.Helper()
	cache := newMemInflightCache(1)
	billing := newInflightSvc(t, cache, 60)
	reservation, err := billing.ReserveInflight(t.Context(), &User{ID: 9}, nil, nil, 0.9)
	require.NoError(t, err)
	t.Cleanup(reservation.Release)
	repo := &imageTaskReconciliationRepository{}
	tasks := NewImageTaskServiceWithOptions(&imageTaskMemoryStore{}, time.Hour, time.Minute)
	tasks.SetCompletionRepository(repo)
	task, err := tasks.Create(t.Context(), ImageTaskOwner{UserID: 9, APIKeyID: 2})
	require.NoError(t, err)
	worker := NewImageTaskSettlementService(repo, nil, nil)
	worker.tasks = tasks
	worker.settle = func(context.Context, *ImageTaskUsage) error {
		t.Error("reservation reconciliation must not settle another worker's bill")
		return errors.New("unexpected settlement")
	}
	worker.RetainReservation(task.ID, reservation)
	worker.ReconcileReservation(task.ID, nil)
	reservation.HandlerDone()
	t.Cleanup(func() { require.NoError(t, worker.Stop(t.Context())) })
	return worker, repo, cache, reservation, task.ID
}

func TestImageTaskReconcileUncommittedReleasesOnlyAfterConfirmation(t *testing.T) {
	worker, repo, cache, _, id := newImageTaskReconciliationFixture(t)
	databaseUnavailable := errors.New("completion database unavailable")
	repo.getErr = databaseUnavailable
	require.ErrorIs(t, worker.SettlePending(t.Context(), id), databaseUnavailable)
	require.Equal(t, []string{"get", "claim"}, repo.operations)
	require.Equal(t, 1, cache.count())
	require.Zero(t, cache.releaseCt.Load())

	// A reachable read returning no row still needs the serialized failure write.
	repo.getErr, repo.commitErr, repo.operations = nil, databaseUnavailable, nil
	require.ErrorIs(t, worker.SettlePending(t.Context(), id), databaseUnavailable)
	require.Equal(t, []string{"get", "commit", "claim"}, repo.operations)
	require.Nil(t, repo.item.Task)
	require.Equal(t, 1, cache.count())

	// Even after the failure write succeeds, a failed confirmation retains the hold.
	repo.commitErr, repo.settledErr, repo.operations = nil, databaseUnavailable, nil
	require.ErrorIs(t, worker.SettlePending(t.Context(), id), databaseUnavailable)
	require.Equal(t, []string{"get", "commit", "settled", "claim"}, repo.operations)
	require.Equal(t, ImageTaskStatusFailed, repo.item.Task.Status)
	require.Nil(t, repo.item.Usage)
	require.Equal(t, 1, cache.count())

	repo.settledErr, repo.operations = nil, nil
	require.NoError(t, worker.SettlePending(t.Context(), id))
	require.Equal(t, []string{"settled", "claim"}, repo.operations)
	require.Zero(t, cache.count())
	require.Equal(t, int32(1), cache.releaseCt.Load())
	require.NoError(t, worker.SettlePending(t.Context(), id))
	require.Equal(t, int32(1), cache.releaseCt.Load(), "confirmed release is idempotent")
}

func TestImageTaskReconcileCommittedKeepsHoldUntilOtherWorkerAcknowledges(t *testing.T) {
	worker, repo, cache, _, id := newImageTaskReconciliationFixture(t)
	repo.item = ImageTaskCompletion{
		Task:  &ImageTaskRecord{ID: id, Status: ImageTaskStatusCompleted},
		Usage: &ImageTaskUsage{Command: &UsageBillingCommand{RequestID: "image_task:" + id, BalanceCost: 0.25}},
	}
	repo.claimed = true // A different process owns this bill's SQL lease.
	repo.getErr = errors.New("database temporarily unreachable after lost reply")
	require.Error(t, worker.SettlePending(t.Context(), id))
	require.Equal(t, 1, cache.count())
	repo.getErr, repo.operations = nil, nil
	require.NoError(t, worker.SettlePending(t.Context(), id))
	require.Equal(t, []string{"get", "settled", "claim"}, repo.operations)
	require.Equal(t, ImageTaskStatusCompleted, repo.item.Task.Status)
	require.Equal(t, 0.25, repo.item.Usage.Command.BalanceCost)
	require.Equal(t, 1, cache.count(), "an empty claim does not prove another process finished billing")
	require.Zero(t, cache.releaseCt.Load())

	repo.acknowledged = true
	require.NoError(t, worker.SettlePending(t.Context(), id))
	require.Zero(t, cache.count())
	require.Equal(t, int32(1), cache.releaseCt.Load())
}

func TestImageTaskReconcileUncertainStopPreservesRecoveryReservation(t *testing.T) {
	worker, repo, cache, reservation, id := newImageTaskReconciliationFixture(t)
	repo.getErr = errors.New("database remains unavailable")
	require.Error(t, worker.SettlePending(t.Context(), id))
	snapshot := reservation.Snapshot()
	lateReferenceDone := reservation.Acquire()
	require.NoError(t, worker.Stop(t.Context()))
	lateReferenceDone()
	reservation.HandlerDone()
	require.Equal(t, 1, cache.count(), "late local references must not erase the recovery hold")
	require.Zero(t, cache.releaseCt.Load())
	select {
	case <-reservation.renewDone:
	default:
		t.Fatal("stopped process is still renewing the reservation")
	}
	before := len(repo.operations)
	require.ErrorIs(t, worker.SettlePending(t.Context(), id), context.Canceled)
	require.Len(t, repo.operations, before, "no repository operation may start after Stop")
	recovered := newInflightSvc(t, cache, 60)
	require.NoError(t, recovered.ReleaseRecoveredInflight(t.Context(), snapshot))
	require.Zero(t, cache.count())
	require.Equal(t, int32(1), cache.releaseCt.Load())
}

func TestImageTaskReconcileFrozenFailurePersistsAndRetriesBilling(t *testing.T) {
	worker, repo, cache, _, id := newImageTaskReconciliationFixture(t)
	failure := &ImageTaskCompletion{
		Task: &ImageTaskRecord{ID: id, Status: ImageTaskStatusFailed},
		Usage: &ImageTaskUsage{
			Command: &UsageBillingCommand{RequestID: "image_task:" + id, InputTokens: 4, OutputTokens: 8, BalanceCost: 3},
			Log:     &UsageLog{RequestID: "image_task:" + id, InputTokens: 4, OutputTokens: 8, ActualCost: 3},
			Cost:    &CostBreakdown{ActualCost: 3, BillingMode: string(BillingModeToken)},
		},
	}
	worker.ReconcileReservation(id, failure)
	worker.tasks = nil // The frozen failure is sufficient; no processing record is needed.
	databaseUnavailable := errors.New("completion database unavailable")
	repo.commitErr = databaseUnavailable
	require.ErrorIs(t, worker.SettlePending(t.Context(), id), databaseUnavailable)
	require.Equal(t, []string{"commit", "claim"}, repo.operations)
	require.Equal(t, 1, cache.count())

	attempts := 0
	billingUnavailable := errors.New("billing temporarily unavailable")
	worker.settle = func(_ context.Context, usage *ImageTaskUsage) error {
		attempts++
		require.Equal(t, 3.0, usage.Command.BalanceCost)
		require.Equal(t, 4, usage.Command.InputTokens)
		require.Equal(t, 8, usage.Command.OutputTokens)
		require.Zero(t, usage.Command.ImageCount)
		if attempts == 1 {
			return billingUnavailable
		}
		return nil
	}
	repo.commitErr, repo.operations = nil, nil
	require.ErrorIs(t, worker.SettlePending(t.Context(), id), billingUnavailable)
	require.Equal(t, []string{"commit", "settled", "claim"}, repo.operations)
	require.Equal(t, ImageTaskStatusFailed, repo.item.Task.Status)
	require.Equal(t, 1, repo.retries)
	require.False(t, repo.acknowledged)
	require.Equal(t, 1, cache.count(), "persisting a failed token bill does not settle it")

	repo.operations = nil
	require.NoError(t, worker.SettlePending(t.Context(), id))
	require.Equal(t, []string{"settled", "claim"}, repo.operations)
	require.Equal(t, 2, attempts)
	require.True(t, repo.acknowledged)
	require.Zero(t, cache.count())
	require.Equal(t, int32(1), cache.releaseCt.Load())
	require.NoError(t, worker.SettlePending(t.Context(), id))
	require.Equal(t, 2, attempts, "acknowledged work must not run again")
}

func TestImageTaskReconcileUnpricedMissingProcessingRecordDoesNotBlockClaims(t *testing.T) {
	worker, repo, cache, _, id := newImageTaskReconciliationFixture(t)
	// nil recovery means pricing failed before a frozen bill existed. PostgreSQL
	// confirms no terminal row; the Redis processing record has since expired.
	store, ok := worker.tasks.store.(*imageTaskMemoryStore)
	require.True(t, ok, "fixture must use the in-memory processing store")
	store.task = nil
	require.Nil(t, repo.item.Task)
	if err := worker.SettlePending(t.Context(), id); err != nil {
		require.ErrorIs(t, err, ErrImageTaskNotFound, "a missing processing record may be reported after its hold is resolved")
	}
	require.Zero(t, cache.count(), "there is no pending durable bill to retain this reservation for")
	require.Equal(t, int32(1), cache.releaseCt.Load())
	require.Contains(t, repo.operations, "claim", "other persisted bills must remain claimable")
}

func TestImageTaskReconcileFailureDoesNotBlockOtherPendingBills(t *testing.T) {
	for _, phase := range []string{"processing read", "failure commit", "settlement confirmation"} {
		t.Run(phase, func(t *testing.T) {
			worker, repo, cache, _, uncertainID := newImageTaskReconciliationFixture(t)
			reconcileFailure := errors.New(phase + " unavailable")
			switch phase {
			case "processing read":
				store, ok := worker.tasks.store.(*imageTaskMemoryStore)
				require.True(t, ok, "fixture must use the in-memory processing store")
				store.getErr = reconcileFailure
			case "failure commit":
				repo.commitErr = reconcileFailure
				worker.ReconcileReservation(uncertainID, &ImageTaskCompletion{Task: &ImageTaskRecord{ID: uncertainID, Status: ImageTaskStatusFailed}, Usage: &ImageTaskUsage{}})
			case "settlement confirmation":
				repo.settledErr = reconcileFailure
				worker.PublishReservation(uncertainID)
			}
			const healthyID = "imgtask_healthy_pending"
			repo.item = ImageTaskCompletion{
				Task:  &ImageTaskRecord{ID: healthyID, Status: ImageTaskStatusCompleted},
				Usage: &ImageTaskUsage{Command: &UsageBillingCommand{RequestID: "image_task:" + healthyID, BalanceCost: 0.25}},
			}
			settlements := 0
			worker.settle = func(_ context.Context, usage *ImageTaskUsage) error {
				settlements++
				require.Equal(t, "image_task:"+healthyID, usage.Command.RequestID)
				require.Equal(t, 0.25, usage.Command.BalanceCost)
				return nil
			}
			// The dedicated worker uses an empty ID to drain all durable pending bills.
			err := worker.SettlePending(t.Context(), "")
			require.ErrorIs(t, err, reconcileFailure, "retain the reconciliation failure in the returned aggregate")
			require.Equal(t, 1, settlements, "one uncertain record must not block an unrelated PostgreSQL bill")
			require.True(t, repo.acknowledged)
			require.Contains(t, repo.operations, "claim")
			require.Equal(t, 1, cache.count(), "the unresolved task must retain its reservation")
			require.Contains(t, worker.reservations, uncertainID)
			require.Zero(t, cache.releaseCt.Load())
			require.ErrorIs(t, worker.SettlePending(t.Context(), ""), reconcileFailure)
			require.Equal(t, 1, settlements, "the healthy bill must stay acknowledged across later reconciliation failures")
		})
	}
}
