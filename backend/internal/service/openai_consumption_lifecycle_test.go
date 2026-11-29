//go:build unit

package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type consumptionLifecycleStub struct {
	UsageLogRepository
	err      error
	started  []string
	finished map[string]string
	frozen   map[string]*OpenAIConsumption
}

func (r *consumptionLifecycleStub) BeginOpenAIConsumption(_ context.Context, id string, _ int64, _, _ string, _ time.Time) error {
	if r.err != nil {
		return r.err
	}
	r.started = append(r.started, id)
	return nil
}

func (r *consumptionLifecycleStub) FinishOpenAIConsumption(_ context.Context, id, _, status string, _ time.Time, entry *OpenAIConsumption) error {
	if r.finished == nil {
		r.finished = map[string]string{}
		r.frozen = map[string]*OpenAIConsumption{}
	}
	r.finished[id] = status
	r.frozen[id] = entry
	return nil
}

func TestOpenAIConsumptionLifecycleBeforeForwardAndFreeze(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "freeze", true: "database_unavailable"}[fail], func(t *testing.T) {
			calls := 0
			upstream := &httpUpstreamRecorder{onRequest: func(*http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: 500, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"error":{"message":"failed"},"usage":{"input_tokens":100,"output_tokens":20}}`))}, nil
			}}
			gateway := newOpenAIImageGenerationControlTestService(upstream)
			repo := &consumptionLifecycleStub{}
			if fail {
				repo.err = errors.New("database unavailable")
			}
			gateway.usageLogRepo = repo
			c, _ := newOpenAIImageGenerationControlTestContext(true, "freeze")
			result, err := gateway.Forward(t.Context(), c, newOpenAIImageGenerationControlTestAccount(), []byte(`{"model":"gpt-5.4","input":"hello"}`))
			require.Error(t, err)
			if fail {
				require.Zero(t, calls)
				require.Nil(t, result)
				require.ErrorContains(t, err, "database unavailable")
				return
			}
			require.Equal(t, 1, calls)
			require.Len(t, repo.started, 1)
			require.NotEmpty(t, result.UsageInvocationID)
			entry := repo.frozen[result.UsageInvocationID]
			require.NotNil(t, entry)
			require.Positive(t, entry.CostUSD)
			require.Equal(t, result.UsageInvocationID, entry.InvocationID)
			require.Equal(t, "awaiting", repo.finished[result.UsageInvocationID])
		})
	}
}

func TestOpenAIConsumptionLifecycleWebSocketTurns(t *testing.T) {
	billing, _ := consumptionPriceFixture(t)
	repo := &consumptionLifecycleStub{}
	gateway := &OpenAIGatewayService{billingService: billing, usageLogRepo: repo}
	account := &Account{ID: 3, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "fixture"}}
	hooks, finish, err := gateway.openAIConsumptionHooks(t.Context(), account, nil)
	require.NoError(t, err)
	first := &OpenAIForwardResult{Model: "gpt-6-astra", Usage: OpenAIUsage{InputTokens: 100, OutputTokens: 20}}
	hooks.AfterTurn(1, first, nil)
	firstVersion := repo.frozen[first.UsageInvocationID].Parts[0].PriceVersion
	billing.pricingService.openAIPrices.snapshot.Version = "next"
	require.NoError(t, hooks.BeforeTurn(2))
	second := &OpenAIForwardResult{Model: "gpt-6-astra", Usage: OpenAIUsage{InputTokens: 100, OutputTokens: 20}}
	hooks.AfterTurn(2, second, nil)
	require.NotEqual(t, first.UsageInvocationID, second.UsageInvocationID)
	require.Equal(t, "fixture", firstVersion)
	require.Equal(t, "next", repo.frozen[second.UsageInvocationID].Parts[0].PriceVersion)
	require.NoError(t, hooks.BeforeTurn(3))
	finish()
	require.Equal(t, "unmetered", repo.finished[repo.started[2]])
}

func TestOpenAIConsumptionLifecycleTurnAdmissionFailure(t *testing.T) {
	repo := &consumptionLifecycleStub{}
	account := &Account{ID: 3, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "fixture"}}
	gateway := &OpenAIGatewayService{usageLogRepo: repo}
	hooks, finish, err := gateway.openAIConsumptionHooks(t.Context(), account, &OpenAIWSIngressHooks{BeforeTurn: func(int) error { return errors.New("admission rejected") }})
	require.NoError(t, err)
	require.ErrorContains(t, hooks.BeforeTurn(1), "admission rejected")
	finish()
	require.Len(t, repo.started, 1)
	require.Equal(t, "ignored", repo.finished[repo.started[0]])
	require.Nil(t, repo.frozen[repo.started[0]])
}

func TestOpenAIConsumptionLifecycleCapturesPriceAfterTurnAdmission(t *testing.T) {
	billing, _ := consumptionPriceFixture(t)
	repo := &consumptionLifecycleStub{}
	account := &Account{ID: 3, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "fixture"}}
	gateway := &OpenAIGatewayService{billingService: billing, usageLogRepo: repo}
	var admitted time.Time
	hooks, finish, err := gateway.openAIConsumptionHooks(t.Context(), account, &OpenAIWSIngressHooks{BeforeTurn: func(int) error {
		billing.pricingService.openAIPrices.snapshot.Version = "after-admission"
		admitted = time.Now()
		return nil
	}})
	require.NoError(t, err)
	defer finish()
	require.NoError(t, hooks.BeforeTurn(1))
	completed := time.Now()
	result := &OpenAIForwardResult{Model: "gpt-6-astra", Usage: OpenAIUsage{InputTokens: 100, OutputTokens: 20}, UsageCompletedAt: completed}
	hooks.AfterTurn(1, result, nil)
	entry := repo.frozen[result.UsageInvocationID]
	require.NotNil(t, entry)
	require.Equal(t, "after-admission", entry.Parts[0].PriceVersion)
	require.False(t, entry.PricingAt.Before(admitted))
	require.Equal(t, completed, entry.CompletedAt)
	require.Equal(t, "complete", entry.Status)
}

func TestOpenAIConsumptionLifecyclePartialUsageKeepsKnownAmount(t *testing.T) {
	billing, ctx := consumptionPriceFixture(t)
	result := &OpenAIForwardResult{Model: "gpt-6-astra", Usage: OpenAIUsage{InputTokens: 100, OutputTokens: 20}, UsageCompletedAt: time.Now(), UsageMemberIdentity: "member", UsageCompletionUnknown: true}
	entry := (&OpenAIGatewayService{billingService: billing}).prepareOpenAIConsumption(ctx, result)
	require.Equal(t, "completion_time_unknown", entry.Status)
	require.Positive(t, entry.CostUSD)
	require.Equal(t, "complete", entry.Parts[0].Status)
}
