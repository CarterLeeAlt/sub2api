package service

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/google/uuid"
)

type OpenAIConsumptionOwner struct {
	ID      string
	Context context.Context
	Release func()
}

type openAIConsumptionOwnerRepository interface {
	AcquireOpenAIConsumptionOwner(context.Context) (*OpenAIConsumptionOwner, error)
	BeginOwnedOpenAIConsumption(context.Context, string, int64, string, string, time.Time, string) error
}

type openAIConsumptionOwnerKey struct{}

func (s *OpenAIGatewayService) openAIConsumptionContext(ctx context.Context, account *Account) (context.Context, func(), error) {
	repo, ok := s.usageLogRepo.(openAIConsumptionOwnerRepository)
	if !ok || account == nil || !account.IsOpenAI() {
		return ctx, func() {}, nil
	}
	owner, err := repo.AcquireOpenAIConsumptionOwner(ctx)
	if err != nil {
		return nil, nil, err
	}
	fence, closeFence := context.WithCancel(owner.Context)
	var stopParentFence func() bool
	if parentFence := httputil.UpstreamExecutionContext(ctx); parentFence != nil {
		// Preserve the server shutdown fence alongside ownership cancellation.
		stopParentFence = context.AfterFunc(parentFence, closeFence)
		if parentFence.Err() != nil {
			closeFence()
		}
	}
	execution, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(fence, cancel)
	if fence.Err() != nil {
		cancel()
	}
	execution = httputil.WithUpstreamExecutionContext(context.WithValue(execution, openAIConsumptionOwnerKey{}, owner), fence)
	var once sync.Once
	return execution, func() {
		once.Do(func() {
			cancel()
			stop()
			if stopParentFence != nil {
				stopParentFence()
			}
			closeFence()
			owner.Release()
		})
	}, nil
}

type openAIConsumptionLifecycleRepository interface {
	BeginOpenAIConsumption(context.Context, string, int64, string, string, time.Time) error
	FinishOpenAIConsumption(context.Context, string, string, string, time.Time, *OpenAIConsumption) error
}

// A durable pending marker lets quota readers distinguish no traffic from
// traffic whose upstream result or asynchronous settlement has not arrived.
func (s *OpenAIGatewayService) beginOpenAIConsumption(ctx context.Context, account *Account, identity string, at time.Time) (string, error) {
	repo, ok := s.usageLogRepo.(openAIConsumptionLifecycleRepository)
	if !ok || identity == "" {
		return "", nil
	}
	pool := "all"
	if account.IsShadow() {
		pool = "spark"
	}
	id := uuid.NewString()
	var err error
	if owner, ok := ctx.Value(openAIConsumptionOwnerKey{}).(*OpenAIConsumptionOwner); ok {
		ownedRepo, ok := s.usageLogRepo.(openAIConsumptionOwnerRepository)
		if !ok {
			return "", errors.New("OpenAI consumption repository does not support execution ownership")
		}
		err = ownedRepo.BeginOwnedOpenAIConsumption(ctx, id, account.ID, identity, pool, at, owner.ID)
	} else {
		err = repo.BeginOpenAIConsumption(ctx, id, account.ID, identity, pool, at)
	}
	if err != nil {
		return "", err
	}
	return id, nil
}

func (s *OpenAIGatewayService) finishOpenAIConsumption(id string, result *OpenAIForwardResult, attempted bool, billingAccounts ...*Account) {
	if id == "" {
		return
	}
	repo, ok := s.usageLogRepo.(openAIConsumptionLifecycleRepository)
	if !ok {
		return
	}
	status, pool := "unmetered", "all"
	if !attempted {
		status = "ignored"
	}
	finished := time.Now()
	var consumption *OpenAIConsumption
	if result != nil {
		if result.UsageInvocationID != "" && result.UsageInvocationID != id {
			status = "ignored"
		} else {
			status = "awaiting"
			result.UsageInvocationID = id
			model := upstreamSentModel(result.Model, result.UpstreamModel)
			if result.UsageModel != "" {
				model = result.UsageModel
			}
			pool = "main"
			if isCodexSparkModel(model) {
				pool = "spark"
			}
			if !result.UsageCompletedAt.IsZero() {
				finished = result.UsageCompletedAt
			}
			if result.PriceSnapshot != nil {
				priceCtx := withUpstreamPriceContext(context.Background(), PlatformOpenAI, result.UpstreamEndpoint, result.PriceCapturedAt, result.PriceSnapshot)
				consumption = s.prepareOpenAIConsumption(priceCtx, result, billingAccounts...)
				if consumption != nil {
					pool, finished = consumption.Pool, consumption.CompletedAt
				}
			}
		}
	}
	// Retry the same frozen terminal; never reprice or replace unknown usage.
	// The owner remains held until this bounded flush returns. If all attempts
	// fail, owner recovery records an explicit unknown gap after release.
	for attempt := 0; attempt < 3; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := repo.FinishOpenAIConsumption(ctx, id, pool, status, finished, consumption)
		cancel()
		if err == nil {
			return
		}
		slog.Error("openai_consumption_completion_pending", "invocation_id", id, "attempt", attempt+1, "error", err)
	}
}
