package service

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"
)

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
	if err := repo.BeginOpenAIConsumption(ctx, id, account.ID, identity, pool, at); err != nil {
		return "", err
	}
	return id, nil
}

func (s *OpenAIGatewayService) finishOpenAIConsumption(id string, result *OpenAIForwardResult, attempted bool) {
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
				consumption = s.prepareOpenAIConsumption(priceCtx, result)
				if consumption != nil {
					pool, finished = consumption.Pool, consumption.CompletedAt
				}
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := repo.FinishOpenAIConsumption(ctx, id, pool, status, finished, consumption); err != nil {
		slog.Error("openai_consumption_completion_pending", "invocation_id", id, "error", err)
	}
}
