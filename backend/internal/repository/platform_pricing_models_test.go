//go:build unit

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestPlatformPricingUsedModelsRetainsDailyEvidence(t *testing.T) {
	db := consumptionTestDB(t)
	command := consumptionCommand("pricing-model-evidence")
	command.BalanceCost = 0
	command.OpenAIConsumption.CompletedAt = time.Now().AddDate(-2, 0, 0)
	command.OpenAIConsumption.PricingAt = command.OpenAIConsumption.CompletedAt
	part := &command.OpenAIConsumption.Parts[0]
	part.Model, part.Price.Model = "gpt-6-astra", "gpt-6-astra"
	command.OpenAIConsumption.Parts = append(command.OpenAIConsumption.Parts, service.OpenAIConsumptionPart{Source: "image_gen", Model: "gpt-image-2.5-sunburst", Status: "unpriced"})
	_, err := NewUsageBillingRepository(nil, db).Apply(t.Context(), command)
	require.NoError(t, err)
	repo := &usageLogRepository{sql: db}
	want := map[int64][]service.OpenAIUsedModel{3: {{Model: "gpt-6-astra", ViaModel: "gpt-6-astra"}, {Model: "gpt-image-2.5-sunburst", ViaModel: "gpt-6-astra"}}}
	got, err := repo.ListOpenAIUsedModels(t.Context(), []int64{3})
	require.NoError(t, err)
	require.Equal(t, want, got, "daily Model and detail model must deduplicate")
	_, err = db.Exec(`DROP TABLE usage_logs; DELETE FROM openai_consumption`)
	require.NoError(t, err)
	got, err = repo.ListOpenAIUsedModels(t.Context(), []int64{3})
	require.NoError(t, err)
	require.Equal(t, want, got, "retained daily models survive request-log and detail cleanup, without a date cutoff")
	got, err = repo.ListOpenAIUsedModels(t.Context(), []int64{999})
	require.NoError(t, err)
	require.Empty(t, got)
	got, err = repo.ListOpenAIUsedModels(t.Context(), nil)
	require.NoError(t, err)
	require.Empty(t, got)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = repo.ListOpenAIUsedModels(ctx, []int64{3})
	require.ErrorIs(t, err, context.Canceled)
}

func TestPlatformPricingUsedModelsReadsDetailOnly(t *testing.T) {
	db := consumptionTestDB(t)
	command := consumptionCommand("pricing-detail-only")
	command.BalanceCost = 0
	_, err := NewUsageBillingRepository(nil, db).Apply(t.Context(), command)
	require.NoError(t, err)
	_, err = db.Exec(`DELETE FROM openai_consumption_daily`)
	require.NoError(t, err)
	got, err := (&usageLogRepository{sql: db}).ListOpenAIUsedModels(t.Context(), []int64{3})
	require.NoError(t, err)
	require.Equal(t, map[int64][]service.OpenAIUsedModel{3: {{Model: "model", ViaModel: "model"}}}, got)
}
