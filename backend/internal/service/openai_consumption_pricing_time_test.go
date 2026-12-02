//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func consumptionPricingTimeInput() *OpenAIRecordUsageInput {
	captured := time.Date(2027, 3, 1, 8, 0, 0, 0, time.UTC)
	tier := "ultrafast"
	return &OpenAIRecordUsageInput{
		PricingAt: captured.Add(-time.Second), APIKey: &APIKey{ID: 2}, User: &User{ID: 1},
		Account: &Account{ID: 3, Platform: PlatformOpenAI, Type: AccountTypeAPIKey},
		Result: &OpenAIForwardResult{
			RequestID: "pricing-time", UsageInvocationID: "pricing-time-call", Model: "gpt-6.2-sol", UpstreamModel: "gpt-6.2-sol",
			ServiceTier: &tier, UpstreamResponseServiceTier: tier, Usage: OpenAIUsage{InputTokens: 100},
			PriceSnapshot: (&BillingService{}).OpenAIPriceSnapshot(), PriceCapturedAt: captured,
			UsageMemberIdentity: "frozen-member", UsageCompletedAt: captured.Add(time.Second), UpstreamEndpoint: "/v1/responses",
		},
	}
}

func TestOpenAIConsumptionPricingTimePromotionAndRecovery(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		name, status := "known_completion", "complete"
		if unknown {
			name, status = "unknown_completion", "completion_time_unknown"
		}
		t.Run(name, func(t *testing.T) {
			logRepo := &openAIRecordUsageLogRepoStub{inserted: true}
			lifecycle := &consumptionLifecycleStub{UsageLogRepository: logRepo}
			billingRepo := &openAIRecordUsageBillingRepoStub{}
			gateway := newOpenAIRecordUsageServiceWithBillingRepoForTest(lifecycle, billingRepo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
			gateway.cfg.Default.RateMultiplier = 1
			input := consumptionPricingTimeInput()
			input.Result.UsageCompletionUnknown = unknown
			require.Equal(t, input.PricingAt, openAIUsagePricingAt(input))

			// Freeze through the real recovery entry point before normal settlement.
			gateway.finishOpenAIConsumption(input.Result.UsageInvocationID, input.Result, true)
			frozen := lifecycle.frozen[input.Result.UsageInvocationID]
			require.NotNil(t, frozen)
			require.Equal(t, "awaiting", lifecycle.finished[input.Result.UsageInvocationID])
			body, err := json.Marshal(frozen)
			require.NoError(t, err)
			var restored OpenAIConsumption
			require.NoError(t, json.Unmarshal(body, &restored))

			require.NoError(t, gateway.RecordUsage(t.Context(), input))
			require.NotNil(t, billingRepo.lastCmd)
			require.Equal(t, 1, billingRepo.calls)
			require.InDelta(t, .0006, billingRepo.lastCmd.BalanceCost, 1e-12)
			require.InDelta(t, .0006, logRepo.lastLog.ActualCost, 1e-12)
			entry := billingRepo.lastCmd.OpenAIConsumption
			require.NotNil(t, entry)
			require.Equal(t, &restored, entry)
			require.Equal(t, status, entry.Status)
			require.Equal(t, "complete", entry.Parts[0].Status)
			require.InDelta(t, .0012, entry.CostUSD, 1e-12)
			require.Equal(t, input.Result.PriceCapturedAt, entry.PricingAt)
			require.Equal(t, input.Result.PriceSnapshot.Model(input.Result.Model).Version, entry.Parts[0].PriceVersion)
		})
	}
}

func TestOpenAIConsumptionCodexFastDefaultEchoSettlesAndFreezesAtFastPrice(t *testing.T) {
	for _, test := range []struct {
		name, credential, outbound, observed, saleTier, officialTier string
		shadow                                                       bool
	}{
		{"oauth", AccountTypeOAuth, "fast", "default", "fast", "fast", false},
		{"oauth priority alias", AccountTypeOAuth, "priority", "default", "priority", "fast", false},
		{"setup token", AccountTypeSetupToken, "priority", " default ", "priority", "fast", false},
		{"oauth parent", AccountTypeOAuth, "priority", "default", "priority", "fast", true},
		{"api key", AccountTypeAPIKey, "priority", "default", "default", "standard", false},
		{"oauth flex", AccountTypeOAuth, "flex", "default", "flex", "standard", false},
		{"oauth ultrafast", AccountTypeOAuth, "ultrafast", "default", "ultrafast", "standard", false},
		{"oauth explicit downgrade", AccountTypeOAuth, "priority", "flex", "flex", "flex", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			logRepo := &openAIRecordUsageLogRepoStub{inserted: true}
			lifecycle := &consumptionLifecycleStub{UsageLogRepository: logRepo}
			billingRepo := &openAIRecordUsageBillingRepoStub{}
			gateway := newOpenAIRecordUsageServiceWithBillingRepoForTest(lifecycle, billingRepo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
			input := consumptionPricingTimeInput()
			input.Result.Model, input.Result.UpstreamModel = "gpt-5.4", "gpt-5.4"
			input.Result.ServiceTier, input.Result.UpstreamResponseServiceTier = &test.outbound, test.observed
			input.Result.UsageInvocationID = ""
			input.Account.Type = test.credential
			input.Account.Credentials = map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member", "api_key": "test-api-key"}
			if test.shadow {
				parent := input.Account
				gateway.accountRepo = &stubOpenAIAccountRepo{accounts: []Account{*parent}}
				input.Account = &Account{ID: 4, Platform: PlatformOpenAI, Type: AccountTypeOAuth, ParentAccountID: &parent.ID, QuotaDimension: QuotaDimensionSpark}
			}
			_, capture, err := gateway.captureOpenAIUsage(t.Context(), nil, input.Account)
			require.NoError(t, err)
			capture(input.Result)
			id := input.Result.UsageInvocationID
			require.NotEmpty(t, id)
			frozen := lifecycle.frozen[id]
			require.NotNil(t, frozen)
			require.Equal(t, "awaiting", lifecycle.finished[id])
			require.Equal(t, "complete", frozen.Status)
			require.Equal(t, test.officialTier, frozen.Parts[0].ServiceTier)
			price := input.Result.PriceSnapshot.Model(input.Result.Model)
			rate := price.rate(test.officialTier, "text", 100, input.Result.PriceCapturedAt)
			require.NotNil(t, rate)
			require.InDelta(t, *rate.Input*100/1e6, frozen.CostUSD, 1e-12)
			if test.officialTier == "fast" {
				base := price.rate("standard", "text", 100, input.Result.PriceCapturedAt)
				require.NotNil(t, base)
				require.Greater(t, frozen.CostUSD, *base.Input*100/1e6)
			}
			body, err := json.Marshal(frozen)
			require.NoError(t, err)
			var restored OpenAIConsumption
			require.NoError(t, json.Unmarshal(body, &restored))
			require.NoError(t, gateway.RecordUsage(t.Context(), input))
			require.Equal(t, test.saleTier, *logRepo.lastLog.ServiceTier)
			require.Equal(t, test.outbound, *input.Result.ServiceTier)
			require.Equal(t, &restored, billingRepo.lastCmd.OpenAIConsumption)
		})
	}
}

func TestOpenAICompatMeteredHTTPErrorUsesOutboundServiceTier(t *testing.T) {
	gin.SetMode(gin.TestMode)
	errJSON := `{"response":{"model":"gpt-5.4","service_tier":"default","usage":{"input_tokens":100,"output_tokens":20}}}`
	newErrResp := func() *http.Response {
		return &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(errJSON)),
		}
	}

	t.Run("chat completions strips priority via fast policy", func(t *testing.T) {
		body := []byte(`{"model":"gpt-5.4","service_tier":"priority","messages":[{"role":"user","content":"hi"}]}`)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")

		svc := newOpenAIGatewayServiceWithSettings(t, &OpenAIFastPolicySettings{
			Rules: []OpenAIFastPolicyRule{{ServiceTier: OpenAIFastTierPriority, Action: BetaPolicyActionFilter, Scope: BetaPolicyScopeAll}},
		})
		svc.cfg = rawChatCompletionsTestConfig()
		svc.httpUpstream = &httpUpstreamRecorder{resp: newErrResp()}

		account := rawChatCompletionsTestAccount()
		result, err := svc.forwardAsChatCompletions(context.Background(), c, account, body, "", "", false)
		require.Error(t, err)
		require.NotNil(t, result)
		require.Nil(t, result.ServiceTier, "metered error must use post-policy outbound body without stripped priority")
	})

	t.Run("anthropic messages injects priority via anthropic-beta", func(t *testing.T) {
		body := []byte(`{"model":"gpt-5.4","max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Header.Set("anthropic-beta", claude.BetaFastMode)

		svc := &OpenAIGatewayService{
			cfg:          rawChatCompletionsTestConfig(),
			httpUpstream: &httpUpstreamRecorder{resp: newErrResp()},
		}
		account := rawChatCompletionsTestAccount()
		result, err := svc.ForwardAsAnthropic(context.Background(), c, account, body, "", "")
		require.Error(t, err)
		require.NotNil(t, result)
		require.NotNil(t, result.ServiceTier)
		require.Equal(t, OpenAIFastTierPriority, *result.ServiceTier)
	})
}

func TestOpenAIConsumptionPricingTimeSalesOverridesStaySeparate(t *testing.T) {
	for _, groupOverride := range []bool{false, true} {
		name, wantSale := "channel", .0063
		if groupOverride {
			name, wantSale = "group", 7
		}
		t.Run(name, func(t *testing.T) {
			logRepo, billingRepo := &openAIRecordUsageLogRepoStub{inserted: true}, &openAIRecordUsageBillingRepoStub{}
			gateway := newOpenAIRecordUsageServiceWithBillingRepoForTest(logRepo, billingRepo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
			input := consumptionPricingTimeInput()
			group := &Group{ID: 17, Platform: PlatformOpenAI, Hydrated: true, RateMultiplier: 7}
			if groupOverride {
				group.ModelPricing = []ChannelModelPricing{{Models: []string{input.Result.Model}, BillingMode: BillingModeToken, InputPrice: testPtrFloat64(.01), UltrafastMultiplier: testPtrFloat64(1)}}
			}
			input.APIKey.Group, input.APIKey.GroupID = group, &group.ID
			gateway.resolver = newOpenAITokenImageChannelPricingResolverForTest(t, group.ID, input.Result.Model)
			ctx := context.WithValue(t.Context(), ctxkey.Group, group)
			price := input.Result.PriceSnapshot.Model(input.Result.Model)
			before, err := json.Marshal(price)
			require.NoError(t, err)
			require.NoError(t, gateway.RecordUsage(ctx, input))
			require.InDelta(t, wantSale, billingRepo.lastCmd.BalanceCost, 1e-12)
			entry := billingRepo.lastCmd.OpenAIConsumption
			require.NotNil(t, entry)
			require.Equal(t, "complete", entry.Status)
			require.InDelta(t, .0012, entry.CostUSD, 1e-12)
			require.Equal(t, price, *entry.Parts[0].Price)
			after, err := json.Marshal(input.Result.PriceSnapshot.Model(input.Result.Model))
			require.NoError(t, err)
			require.Equal(t, before, after, "sales overrides must not mutate the frozen upstream price")
		})
	}
}

func TestOpenAIConsumptionPricingTimeCapturedSelection(t *testing.T) {
	gateway := &OpenAIGatewayService{billingService: &BillingService{}}
	input := consumptionPricingTimeInput()
	for _, incoming := range []bool{false, true} {
		name := "capture_only"
		ctx := t.Context()
		if incoming {
			name = "replace_sales_selection"
			ctx = withUpstreamPriceContext(ctx, PlatformOpenAI, "/v1/chat/completions", input.PricingAt, &OpenAIPriceSnapshot{version: "unpriced-sales-snapshot"})
		}
		t.Run(name, func(t *testing.T) {
			entry := gateway.prepareOpenAIConsumption(ctx, input.Result)
			require.NotNil(t, entry)
			require.Equal(t, "complete", entry.Status)
			require.InDelta(t, .0012, entry.CostUSD, 1e-12)
			require.Equal(t, input.Result.PriceCapturedAt, entry.PricingAt)
			require.Equal(t, input.Result.UpstreamEndpoint, entry.Endpoint)
			require.Equal(t, input.Result.PriceSnapshot.Model(input.Result.Model).Version, entry.Parts[0].PriceVersion)
			if incoming {
				selection, ok := upstreamPricingContext(ctx)
				require.True(t, ok)
				require.Equal(t, input.PricingAt, selection.at, "the caller's sales context must remain immutable")
				require.Equal(t, "unpriced-sales-snapshot", selection.snapshot.version)
			}
		})
	}
}

func TestOpenAIConsumptionPricingTimeSalesFallback(t *testing.T) {
	input := consumptionPricingTimeInput()
	input.PricingAt = time.Time{}
	captured := time.Now().UTC().Add(-48 * time.Hour)
	boundary := captured.Add(time.Hour)
	tier := "standard"
	price := PlatformModelPrice{Model: "pricing-time-fallback", Kind: "chat", Source: "openai_official", Version: "frozen-fallback-window", Rates: []PlatformPriceRate{
		{Tier: tier, Context: "all", Modality: "text", Input: testPtrFloat64(4), EffectiveUntil: &boundary},
		{Tier: tier, Context: "all", Modality: "text", Input: testPtrFloat64(9), EffectiveFrom: &boundary},
	}}
	input.Result.Model, input.Result.UpstreamModel = price.Model, price.Model
	input.Result.ServiceTier, input.Result.UpstreamResponseServiceTier = &tier, tier
	input.Result.PriceCapturedAt, input.Result.UsageCompletedAt = captured, captured.Add(time.Minute)
	input.Result.PriceSnapshot = &OpenAIPriceSnapshot{models: map[string]PlatformModelPrice{price.Model: price}, version: price.Version}
	for _, value := range []*OpenAIRecordUsageInput{input, {}, nil} {
		before := timezone.Now()
		at := openAIUsagePricingAt(value)
		after := timezone.Now()
		require.False(t, at.Before(before))
		require.False(t, at.After(after))
	}
	logRepo, billingRepo := &openAIRecordUsageLogRepoStub{inserted: true}, &openAIRecordUsageBillingRepoStub{}
	gateway := newOpenAIRecordUsageServiceWithBillingRepoForTest(logRepo, billingRepo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
	gateway.cfg.Default.RateMultiplier = 1
	require.NoError(t, gateway.RecordUsage(t.Context(), input))
	require.InDelta(t, .0009, billingRepo.lastCmd.BalanceCost, 1e-12)
	entry := billingRepo.lastCmd.OpenAIConsumption
	require.NotNil(t, entry)
	require.Equal(t, "complete", entry.Status)
	require.Equal(t, captured, entry.PricingAt)
	require.InDelta(t, .0004, entry.CostUSD, 1e-12)
}

func TestOpenAIConsumptionPricingTimeHistoricalContext(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	price := PlatformModelPrice{Model: "historical-pricing-time", Kind: "chat", Source: "openai_official", Version: "historical-price", Rates: []PlatformPriceRate{{Tier: "standard", Context: "all", Modality: "text", Input: testPtrFloat64(7)}}}
	snapshot := &OpenAIPriceSnapshot{models: map[string]PlatformModelPrice{price.Model: price}, version: price.Version}
	ctx := withUpstreamPriceContext(t.Context(), PlatformOpenAI, "/v1/responses", at, snapshot)
	result := &OpenAIForwardResult{Model: price.Model, Usage: OpenAIUsage{InputTokens: 100}, UsageMemberIdentity: "historical-member", UsageCompletedAt: at.Add(time.Second)}
	gateway := &OpenAIGatewayService{billingService: &BillingService{}}
	entry := gateway.prepareOpenAIConsumption(ctx, result)
	require.NotNil(t, entry)
	require.Equal(t, "complete", entry.Status)
	require.Equal(t, at, entry.PricingAt)
	require.Equal(t, "/v1/responses", entry.Endpoint)
	require.Equal(t, price.Version, entry.Parts[0].PriceVersion)
	require.InDelta(t, .0007, entry.CostUSD, 1e-12)
	revalued, err := RevalueOpenAIConsumption(entry)
	require.NoError(t, err)
	require.Equal(t, entry, revalued)
}
