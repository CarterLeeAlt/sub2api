//go:build unit

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/resources"
	"github.com/stretchr/testify/require"
)

func consumptionPriceFixture(t *testing.T) (*BillingService, context.Context) {
	t.Helper()
	pricing := NewPricingService(&config.Config{}, nil)
	models, _, err := parseOpenAIOfficialPricing(readOfficialPricingDocumentFixture(t))
	require.NoError(t, err)
	pricing.openAIPrices.models = models
	pricing.openAIPrices.snapshot.Version = "fixture"
	billing := NewBillingService(&config.Config{}, pricing)
	return billing, withUpstreamPriceContext(t.Context(), PlatformOpenAI, "/v1/responses", time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC), billing.OpenAIPriceSnapshot())
}

func TestOpenAIConsumptionMeteredHTTPFailures(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, status := range []int{400, 500} {
			t.Run(fmt.Sprintf("passthrough=%t/status=%d", passthrough, status), func(t *testing.T) {
				calls := 0
				upstream := &httpUpstreamRecorder{onRequest: func(*http.Request) (*http.Response, error) {
					calls++
					return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}, "X-Request-Id": {"metered-failure"}}, Body: io.NopCloser(strings.NewReader(`{"error":{"message":"failed after processing"},"usage":{"input_tokens":100,"output_tokens":20}}`))}, nil
				}}
				gateway := newOpenAIImageGenerationControlTestService(upstream)
				account := newOpenAIImageGenerationControlTestAccount()
				account.Extra = map[string]any{"openai_passthrough": passthrough}
				c, _ := newOpenAIImageGenerationControlTestContext(true, "metered-failure")
				result, err := gateway.Forward(t.Context(), c, account, []byte(`{"model":"gpt-5.4","input":"hello","stream":false,"service_tier":"priority"}`))
				require.Error(t, err)
				require.NotNil(t, result)
				require.Equal(t, 1, calls)
				require.Equal(t, 100, result.Usage.InputTokens)
				require.Equal(t, 20, result.Usage.OutputTokens)
				require.NotNil(t, result.PriceSnapshot)
				require.NotNil(t, result.ServiceTier)
				require.Equal(t, "priority", *result.ServiceTier)
				require.False(t, result.UsageCompletedAt.IsZero())
				billing, ctx := consumptionPriceFixture(t)
				entry := (&OpenAIGatewayService{billingService: billing}).prepareOpenAIConsumption(ctx, result)
				require.Positive(t, entry.CostUSD)
			})
		}
	}
}

func TestOpenAIConsumptionFailedResponseModelAndTier(t *testing.T) {
	result := meteredOpenAIHTTPFailure(&Account{Platform: PlatformOpenAI}, &http.Response{Header: http.Header{}}, []byte(`{"response":{"model":"gpt-6.2-sol","service_tier":"priority","usage":{"input_tokens":100,"output_tokens":20}}}`), "gpt-5.4")
	require.NotNil(t, result)
	require.Equal(t, "gpt-6.2-sol", result.UpstreamResponseModel)
	require.Equal(t, "priority", result.UpstreamResponseServiceTier)
}

func TestOpenAIConsumptionIgnoresSaleContextExemption(t *testing.T) {
	billing, ctx := consumptionPriceFixture(t)
	tokens := UsageTokens{InputTokens: 300000, OutputTokens: 100}
	sale, err := billing.CalculateCostUnified(CostInput{Ctx: ctx, Model: "gpt-6-astra", Tokens: tokens, RateMultiplier: 1, DisableModelLongContextPricing: true})
	require.NoError(t, err)
	entry := (&OpenAIGatewayService{billingService: billing}).prepareOpenAIConsumption(ctx, &OpenAIForwardResult{Model: "gpt-6-astra", Usage: OpenAIUsage{InputTokens: 300000, OutputTokens: 100}, UsageCompletedAt: time.Now(), UsageMemberIdentity: "member"})
	require.Equal(t, "complete", entry.Status)
	require.Greater(t, entry.CostUSD, sale.TotalCost)
}

func TestOpenAIConsumptionIndependentPrice(t *testing.T) {
	billing, ctx := consumptionPriceFixture(t)
	for _, tokens := range []int{601, 1372} {
		price := PlatformModelPrice{Model: "gpt-image-fixture", Source: "openai_official", Version: "fixture", Kind: "image", Rates: []PlatformPriceRate{
			{Tier: "standard", Context: "all", Modality: "text", Input: testPtrFloat64(5)},
			{Tier: "standard", Context: "all", Modality: "image", Input: testPtrFloat64(8), Output: testPtrFloat64(30)},
		}}
		selection, _ := upstreamPricingContext(ctx)
		snapshot := &OpenAIPriceSnapshot{models: map[string]PlatformModelPrice{price.Model: price}, version: "fixture"}
		ctx := withUpstreamPriceContext(ctx, PlatformOpenAI, selection.endpoint, selection.at, snapshot)
		usage := UsageTokens{InputTokens: 100, ImageInputTokens: 80, OutputTokens: tokens, ImageOutputTokens: tokens}
		cost, err := billing.CalculateCostUnified(CostInput{Ctx: ctx, Model: price.Model, Tokens: usage, RateMultiplier: 7})
		require.NoError(t, err)
		want := 20*5e-6 + 80*8e-6 + float64(tokens)*30e-6
		require.InDelta(t, want, cost.TotalCost, 1e-12)
		require.InDelta(t, want*7, cost.ActualCost, 1e-12)
		gateway := &OpenAIGatewayService{billingService: billing}
		result := &OpenAIForwardResult{Model: price.Model, ImageEndpoint: true, Usage: OpenAIUsage{InputTokens: 100, ImageInputTokens: 80, OutputTokens: tokens, ImageOutputTokens: tokens}, UsageCompletedAt: selection.at, UsageMemberIdentity: "member"}
		entry := gateway.prepareOpenAIConsumption(ctx, result)
		require.Equal(t, "complete", entry.Status)
		require.InDelta(t, want, entry.CostUSD, 1e-8)
		for _, count := range []int{0, 1} {
			result.ImageCount = count
			got, err := gateway.calculateOpenAIRecordUsageCost(ctx, result, &APIKey{}, []string{price.Model}, 1, 1, 1, 1, usage, "", nil, false, selection.at, OpenAIImageBillingModeToken)
			require.NoError(t, err)
			require.InDelta(t, want, got.TotalCost, 1e-12)
		}
	}
}

func TestOpenAIConsumptionCatalogSelection(t *testing.T) {
	billing, ctx := consumptionPriceFixture(t)
	selection, _ := upstreamPricingContext(ctx)
	price := selection.snapshot.Model("gpt-6-astra")
	for _, tier := range []string{"standard", "fast", "flex", "ultrafast"} {
		for _, count := range []int{272000, 272001} {
			tokens := UsageTokens{InputTokens: count, OutputTokens: 11, CacheReadTokens: 0}
			rate := price.rate(tier, "text", tokens.contextTokens(), selection.at)
			cost, err := billing.CalculateCostUnified(CostInput{Ctx: ctx, Model: price.Model, Tokens: tokens, ServiceTier: tier, RateMultiplier: 1})
			if rate == nil {
				require.ErrorIs(t, err, ErrModelPricingUnavailable)
				continue
			}
			require.NoError(t, err)
			require.InDelta(t, (float64(count)*(*rate.Input)+11*(*rate.Output))/1e6, cost.TotalCost, 1e-12)
		}
	}
	_, err := billing.CalculateCostUnified(CostInput{Ctx: ctx, Model: "gpt-6-astra-does-not-exist", Tokens: UsageTokens{InputTokens: 100}, RateMultiplier: 1})
	require.ErrorIs(t, err, ErrModelPricingUnavailable)
	before := selection.snapshot.Model(price.Model)
	billing.pricingService.openAIPrices.models = map[string]PlatformModelPrice{}
	require.Equal(t, before, selection.snapshot.Model(price.Model), "in-flight snapshot must survive refresh")
}

func TestOpenAIConsumptionImagePriceInheritance(t *testing.T) {
	billing, ctx := consumptionPriceFixture(t)
	group := &Group{ID: 1, Platform: PlatformOpenAI, Hydrated: true, ModelPricing: []ChannelModelPricing{{Models: []string{"gpt-image-2"}, BillingMode: BillingModeToken, InputPrice: testPtrFloat64(.25), OutputPrice: testPtrFloat64(.25)}}}
	input := CostInput{Ctx: ctx, Model: "gpt-image-2", Group: group, GroupID: &group.ID, Resolver: NewModelPricingResolver(nil, billing), RateMultiplier: 1, Tokens: UsageTokens{InputTokens: 4, OutputTokens: 8, ImageOutputTokens: 8}}
	selection, _ := upstreamPricingContext(ctx)
	rate := selection.snapshot.Model(input.Model).rate("standard", "image", 4, selection.at)
	require.NotNil(t, rate)
	require.NotNil(t, rate.Output)
	cost, err := billing.CalculateCostUnified(input)
	require.NoError(t, err)
	require.InDelta(t, 1+8**rate.Output/1e6, cost.TotalCost, 1e-12)
	group.ModelPricing[0].ImageOutputPrice = testPtrFloat64(.25)
	cost, err = billing.CalculateCostUnified(input)
	require.NoError(t, err)
	require.Equal(t, 3.0, cost.TotalCost)
}

func TestOpenAIConsumptionCompatibleCatalogKeepsProviderPrice(t *testing.T) {
	pricing := &PricingService{}
	data, err := pricing.parsePricingData(resources.ModelPricing)
	require.NoError(t, err)
	pricing.pricingData = data
	billing := NewBillingService(nil, pricing)
	resolver := NewModelPricingResolver(nil, billing)
	for _, model := range []string{"claude-sonnet-4-5", "gemini-2.5-pro", "deepseek-v4-pro"} {
		t.Run(model, func(t *testing.T) {
			if !isBuiltinOtherPlatformModel(model) {
				t.Fatalf("fixture %s must be an exact existing non-OpenAI catalog model", model)
			}
			at := time.Now()
			ctx := withUpstreamPriceContext(t.Context(), PlatformOpenAI, "/v1/chat/completions", at, billing.OpenAIPriceSnapshot())
			direct := resolver.Resolve(t.Context(), PricingInput{Model: model})
			compatible := resolver.Resolve(ctx, PricingInput{Model: model})
			require.NotNil(t, direct.BasePricing)
			require.Positive(t, direct.BasePricing.InputPricePerToken)
			require.Equal(t, direct, compatible)
			entry := (&OpenAIGatewayService{billingService: billing}).prepareOpenAIConsumption(ctx, &OpenAIForwardResult{Model: model, Usage: OpenAIUsage{InputTokens: 100, OutputTokens: 20}, UsageMemberIdentity: "member", UsageCompletedAt: at})
			require.Equal(t, "unpriced", entry.Parts[0].Status)
			require.Zero(t, entry.CostUSD)
		})
	}
}

func TestOpenAIConsumptionMixedToolsAndMissingUsage(t *testing.T) {
	billing, ctx := consumptionPriceFixture(t)
	gateway := &OpenAIGatewayService{billingService: billing}
	body := []byte(`{"usage":{"input_tokens":100,"output_tokens":20},"tool_usage":{"image_gen":{"input_tokens":1000,"input_tokens_details":{"image_tokens":800,"text_tokens":200},"output_tokens":600,"output_tokens_details":{"image_tokens":600,"text_tokens":0},"cached_tokens":500,"cached_tokens_details":{"cached_image_tokens":400,"cached_text_tokens":100}}}}`)
	usage, ok := extractOpenAIUsageFromJSONBytes(body)
	require.True(t, ok)
	require.Equal(t, 100, usage.InputTokens)
	require.Zero(t, usage.ImageInputTokens)
	require.Equal(t, 500, usage.ImageTool.CachedTokens)
	result := &OpenAIForwardResult{Model: "gpt-6-astra", BillingModel: "gpt-image-2", Usage: usage, UsageCompletedAt: time.Now(), UsageMemberIdentity: "member"}
	entry := gateway.prepareOpenAIConsumption(ctx, result)
	require.Len(t, entry.Parts, 2)
	require.Equal(t, "complete", entry.Status)
	require.Positive(t, entry.Parts[0].CostUSD)
	require.Positive(t, entry.Parts[1].CostUSD)
	require.InDelta(t, entry.Parts[0].CostUSD+entry.Parts[1].CostUSD, entry.CostUSD, 1e-10)
	// Omitting the entire cache block (normal OpenAI zero-cache payload) is complete and bills all known inputs + outputs.
	omittedCache, ok := extractOpenAIUsageFromJSONBytes([]byte(strings.Replace(string(body), `,"cached_tokens":500,"cached_tokens_details":{"cached_image_tokens":400,"cached_text_tokens":100}`, "", 1)))
	require.True(t, ok)
	result.Usage.ImageTool = omittedCache.ImageTool
	noCacheEntry := gateway.prepareOpenAIConsumption(ctx, result)
	require.Equal(t, "complete", noCacheEntry.Status)
	require.Equal(t, "complete", noCacheEntry.Parts[1].Status)
	require.Greater(t, noCacheEntry.Parts[1].CostUSD, entry.Parts[1].CostUSD, "uncached inputs cost more than cached inputs")

	// Partial cache (cached_tokens without details split) remains incomplete while still billing known output tokens.
	partialCache, ok := extractOpenAIUsageFromJSONBytes([]byte(strings.Replace(string(body), `,"cached_tokens_details":{"cached_image_tokens":400,"cached_text_tokens":100}`, "", 1)))
	require.True(t, ok)
	result.Usage.ImageTool = partialCache.ImageTool
	unknown := gateway.prepareOpenAIConsumption(ctx, result)
	require.Equal(t, "incomplete", unknown.Status)
	require.Equal(t, "tool_usage_incomplete", unknown.Parts[1].Status)
	selection, _ := upstreamPricingContext(ctx)
	imageRate := selection.snapshot.Model("gpt-image-2").rate("standard", "image", 1000, selection.at)
	require.NotNil(t, imageRate)
	require.NotNil(t, imageRate.Output)
	knownOutputCost := QuantizeUsageBillingAmount(600 * *imageRate.Output / 1e6)
	require.Equal(t, knownOutputCost, unknown.Parts[1].CostUSD)
	require.InDelta(t, entry.Parts[0].CostUSD+knownOutputCost, unknown.CostUSD, 1e-8)
}

func TestOpenAIConsumptionIdentity(t *testing.T) {
	a := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member"}}
	b := *a
	b.ID = 123
	require.NotEmpty(t, OpenAIConsumptionIdentity(a))
	require.Equal(t, OpenAIConsumptionIdentity(a), OpenAIConsumptionIdentity(&b))
	b.Credentials = map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "other"}
	require.NotEqual(t, OpenAIConsumptionIdentity(a), OpenAIConsumptionIdentity(&b))
	delete(b.Credentials, "chatgpt_user_id")
	require.Empty(t, OpenAIConsumptionIdentity(&b))
}

func TestOpenAIConsumptionDefaultPricing(t *testing.T) {
	billing, _ := consumptionPriceFixture(t)
	known := billing.OpenAIDefaultPricing("gpt-image-2")
	require.Equal(t, true, known["found"])
	require.Equal(t, "openai_official", known["source"])
	require.Nil(t, known["cache_read_price"], "Responses-only discounts must not become universal operator overrides")
	require.Nil(t, known["output_price"], "unsupported text output cannot become an explicit zero price")
	require.Equal(t, false, billing.OpenAIDefaultPricing("gpt-imaginary")["found"])
	billing.pricingService.openAIPrices.models["fast-only"] = PlatformModelPrice{Model: "fast-only", Source: "openai_official", Rates: []PlatformPriceRate{{Tier: "fast", Modality: "text", Context: "all", Input: testPtrFloat64(1)}}}
	unavailable := billing.OpenAIDefaultPricing("fast-only")
	require.Equal(t, false, unavailable["found"])
	require.Equal(t, "unpriced", unavailable["source"])
}

func TestOpenAIConsumptionFrozenImageSettlement(t *testing.T) {
	billing, ctx := consumptionPriceFixture(t)
	selection, _ := upstreamPricingContext(ctx)
	gateway := newOpenAIRecordUsageServiceForTest(&openAIRecordUsageLogRepoStub{}, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
	gateway.billingService = billing
	input := &OpenAIRecordUsageInput{APIKey: &APIKey{ID: 2}, User: &User{ID: 1}, Account: &Account{ID: 3, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, Result: &OpenAIForwardResult{Model: "gpt-image-2", ImageEndpoint: true, ImageCount: 1, PriceSnapshot: selection.snapshot, PriceCapturedAt: selection.at, UsageCompletedAt: selection.at, UsageMemberIdentity: "member", UpstreamEndpoint: "/v1/images/generations", Usage: OpenAIUsage{InputTokens: 100, ImageInputTokens: 80, OutputTokens: 601, ImageOutputTokens: 601}}}
	frozen, err := gateway.PrepareImageTaskUsage(ctx, "freeze", input, true)
	require.NoError(t, err)
	require.Positive(t, frozen.Command.OpenAIConsumption.CostUSD)
	billing.pricingService.openAIPrices.models = map[string]PlatformModelPrice{}
	body, err := json.Marshal(frozen)
	require.NoError(t, err)
	var recovered ImageTaskUsage
	require.NoError(t, json.Unmarshal(body, &recovered))
	require.Equal(t, frozen.Command.OpenAIConsumption, recovered.Command.OpenAIConsumption)
	require.Equal(t, "fixture", recovered.Command.OpenAIConsumption.Parts[0].PriceVersion)
	require.Equal(t, frozen.Command.RequestFingerprint, recovered.Command.RequestFingerprint)
}
