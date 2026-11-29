package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"go.uber.org/zap"
)

// ImageTaskUsage contains the priced money event, never account credentials or
// request/image bodies. Recovery must not resolve a newer price card.
type ImageTaskUsage struct {
	Reservation                *InflightReservationSnapshot
	Log                        *UsageLog
	Command                    *UsageBillingCommand
	Cost                       *CostBreakdown
	Platform                   string
	SubscriptionBilling        bool
	SimpleMode                 bool
	SimpleModeKeyRateLimitOnly bool
}

type ImageTaskCompletion struct {
	Task  *ImageTaskRecord
	Usage *ImageTaskUsage
}

// ImageTaskCompletionRepository is the durable authority for terminal tasks.
// Processing records remain in ImageTaskStore. Commit publishes the terminal
// result and its frozen settlement together, and returns the winning result.
type ImageTaskCompletionRepository interface {
	Get(context.Context, string) (*ImageTaskRecord, error)
	Commit(context.Context, *ImageTaskCompletion, *ImageTaskCompletion) (*ImageTaskRecord, error)
	Claim(context.Context, string, int) ([]ImageTaskCompletion, error)
	Acknowledge(context.Context, string) error
	Retry(context.Context, string, string) error
	Settled(context.Context, string) (bool, error)
	Prune(context.Context) error
}

func (s *OpenAIGatewayService) PrepareImageTaskUsage(ctx context.Context, taskID string, input *OpenAIRecordUsageInput, delivered bool) (*ImageTaskUsage, error) {
	if input == nil || input.Result == nil {
		return nil, errors.New("image task usage result is required")
	}
	snapshot := *input
	result := *input.Result
	result.RequestID = "image_task:" + taskID
	if !delivered {
		result.ImageCount = 0
		result.ImageOutputSizes = nil
		result.ImageSizeBreakdown = nil
	}
	snapshot.Result = &result
	prepared, err := s.prepareUsage(ctx, &snapshot)
	if err != nil {
		return nil, err
	}
	params := prepared.billing
	return &ImageTaskUsage{
		Reservation: InflightReservationFromContext(ctx).Snapshot(),
		Log:         prepared.log, Command: buildUsageBillingCommand(prepared.log.RequestID, prepared.log, params),
		Cost: params.Cost, Platform: params.Platform, SubscriptionBilling: params.IsSubscriptionBill,
		SimpleMode: prepared.simpleMode, SimpleModeKeyRateLimitOnly: params.SimpleModeKeyRateLimitOnly,
	}, nil
}

type ImageTaskSettlementService struct {
	repo         ImageTaskCompletionRepository
	tasks        *ImageTaskService
	settle       func(context.Context, *ImageTaskUsage) error
	pruneUsage   func(context.Context) error
	cancel       context.CancelFunc
	done         chan struct{}
	start        sync.Once
	wake         chan struct{}
	mu           sync.Mutex
	reservations map[string]imageTaskReservation
	stopping     bool
}

type imageTaskReservation struct {
	handle    *InflightReservation
	done      func()
	published bool
	uncertain bool
	recovery  *ImageTaskCompletion
}

func (s *ImageTaskSettlementService) RetainReservation(id string, reservation *InflightReservation) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping {
		reservation.DetachForRecovery()
		return
	}
	if s.reservations == nil {
		s.reservations = make(map[string]imageTaskReservation)
	}
	s.reservations[id] = imageTaskReservation{handle: reservation, done: reservation.AcquireDurable()}
}

func (s *ImageTaskSettlementService) PublishReservation(id string) {
	s.publishReservation(id, false)
}

// ReconcileReservation resolves a commit whose acknowledgement was lost before
// releasing the original reservation. It never assumes an error means rollback.
func (s *ImageTaskSettlementService) ReconcileReservation(id string, failure *ImageTaskCompletion) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if held, ok := s.reservations[id]; ok {
		held.recovery = failure
		s.reservations[id] = held
	}
	s.mu.Unlock()
	s.publishReservation(id, true)
}

func (s *ImageTaskSettlementService) publishReservation(id string, uncertain bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if held, ok := s.reservations[id]; ok {
		held.published = true
		held.uncertain = uncertain
		s.reservations[id] = held
	}
	s.mu.Unlock()
	s.Notify()
}

func (s *ImageTaskSettlementService) ReleaseReservation(id string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	held, ok := s.reservations[id]
	delete(s.reservations, id)
	s.mu.Unlock()
	if ok {
		held.done()
	}
}

func (s *ImageTaskSettlementService) refreshReservations(ctx context.Context) error {
	s.mu.Lock()
	pending := make(map[string]imageTaskReservation)
	for id, held := range s.reservations {
		if held.published {
			pending[id] = held
		}
	}
	s.mu.Unlock()
	var failures []error
	for id, held := range pending {
		if ctx.Err() != nil {
			return errors.Join(append(failures, ctx.Err())...)
		}
		confirmCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := func() error {
			if held.recovery != nil {
				if _, err := s.repo.Commit(confirmCtx, held.recovery, held.recovery); err != nil {
					return err
				}
			} else if held.uncertain {
				if s.tasks == nil {
					return errors.New("image task commit reconciliation is unavailable")
				}
				if err := s.tasks.Fail(confirmCtx, id, http.StatusServiceUnavailable, imageTaskErrorJSON("api_error", "failed to confirm image result persistence")); err != nil {
					// No frozen bill existed for this branch. Once the task stores
					// confirm it has expired, the local hold has nothing to protect.
					if errors.Is(err, ErrImageTaskNotFound) {
						s.ReleaseReservation(id)
					}
					return err
				}
			}
			if held.recovery != nil || held.uncertain {
				s.mu.Lock()
				if current, ok := s.reservations[id]; ok {
					current.recovery = nil
					current.uncertain = false
					s.reservations[id] = current
				}
				s.mu.Unlock()
			}
			settled, err := s.repo.Settled(confirmCtx, id)
			if err != nil {
				return err
			}
			if settled {
				s.ReleaseReservation(id)
			}
			return nil
		}()
		cancel()
		if err != nil {
			failures = append(failures, fmt.Errorf("image task %s reservation: %w", id, err))
		}
	}
	return errors.Join(failures...)
}

func NewImageTaskSettlementService(repo ImageTaskCompletionRepository, gateway *OpenAIGatewayService, keys *APIKeyService) *ImageTaskSettlementService {
	s := &ImageTaskSettlementService{repo: repo, done: make(chan struct{}), wake: make(chan struct{}, 1),
		settle: func(ctx context.Context, usage *ImageTaskUsage) error {
			if err := gateway.RecordImageTaskUsage(ctx, usage, keys); err != nil {
				return err
			}
			return gateway.billingCacheService.ReleaseRecoveredInflight(ctx, usage.Reservation)
		}}
	if gateway != nil {
		s.pruneUsage = gateway.PruneImageTaskUsage
	}
	return s
}

func (s *ImageTaskSettlementService) Start() {
	s.start.Do(func() {
		ctx, cancel := context.WithCancel(context.Background())
		s.cancel = cancel
		go func() {
			defer close(s.done)
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			prune := time.NewTicker(5 * time.Minute)
			defer prune.Stop()
			for {
				if ctx.Err() != nil {
					return
				}
				if err := s.SettlePending(ctx, ""); err != nil && ctx.Err() == nil {
					logger.L().Error("image_task.settlement_failed", zap.Error(err))
				}
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				case <-s.wake:
				case <-prune.C:
					pruneCtx, pruneCancel := context.WithTimeout(ctx, 5*time.Second)
					if err := s.repo.Prune(pruneCtx); err != nil {
						logger.L().Error("image_task.prune_failed", zap.Error(err))
					}
					if s.pruneUsage != nil {
						if err := s.pruneUsage(pruneCtx); err != nil {
							logger.L().Error("image_task.quota_prune_failed", zap.Error(err))
						}
					}
					pruneCancel()
				}
			}
		}()
	})
}

func (s *ImageTaskSettlementService) Notify() {
	if s != nil {
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
}

func (s *ImageTaskSettlementService) Stop(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	s.stopping = true
	held := s.reservations
	s.reservations = nil
	s.mu.Unlock()
	for _, reservation := range held {
		reservation.handle.DetachForRecovery()
	}
	if s.cancel == nil {
		return nil
	}
	s.cancel()
	select {
	case <-s.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *ImageTaskSettlementService) SettlePending(ctx context.Context, id string) error {
	s.mu.Lock()
	stopping := s.stopping
	s.mu.Unlock()
	if stopping {
		return context.Canceled
	}
	var failures []error
	if err := s.refreshReservations(ctx); err != nil {
		failures = append(failures, err)
	}
	if ctx.Err() != nil {
		return errors.Join(append(failures, ctx.Err())...)
	}
	claimCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	items, err := s.repo.Claim(claimCtx, id, 16)
	cancel()
	if err != nil {
		return errors.Join(append(failures, err)...)
	}
	for index, item := range items {
		if ctx.Err() != nil {
			retryCtx, release := context.WithTimeout(context.Background(), 2*time.Second)
			for _, pending := range items[index:] {
				if retryCtx.Err() != nil {
					break
				}
				if err := s.repo.Retry(retryCtx, pending.Task.ID, "settlement interrupted by shutdown"); err != nil {
					logger.L().Error("image_task.release_claim_failed", zap.String("task_id", pending.Task.ID), zap.Error(err))
				}
			}
			release()
			return ctx.Err()
		}
		billingCtx, finish := context.WithTimeout(ctx, 10*time.Second)
		err := s.settle(billingCtx, item.Usage)
		if err == nil {
			err = s.repo.Acknowledge(billingCtx, item.Task.ID)
			if err == nil {
				s.ReleaseReservation(item.Task.ID)
			}
		}
		finish()
		if err != nil {
			retryCtx, retryCancel := context.WithTimeout(context.Background(), 2*time.Second)
			retryErr := s.repo.Retry(retryCtx, item.Task.ID, err.Error())
			retryCancel()
			failures = append(failures, fmt.Errorf("image task %s: %w", item.Task.ID, errors.Join(err, retryErr)))
		}
	}
	return errors.Join(failures...)
}
