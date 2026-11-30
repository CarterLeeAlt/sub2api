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

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOpenAIImageToolMissingCacheBillsKnownInputsAndOutput(t *testing.T) {
	billing, ctx := consumptionPriceFixture(t)
	gateway := &OpenAIGatewayService{billingService: billing}
	usage, ok := extractOpenAIUsageFromJSONBytes([]byte(`{"usage":{"input_tokens":2720,"output_tokens":369},"tool_usage":{"image_gen":{"input_tokens":289,"input_tokens_details":{"text_tokens":289,"image_tokens":0},"output_tokens":515,"output_tokens_details":{"text_tokens":0,"image_tokens":515}}}}`))
	require.True(t, ok)
	result := &OpenAIForwardResult{Model: "gpt-6-astra", ImageToolModel: "gpt-image-2.5-sunburst", Usage: usage, UsageCompletedAt: time.Now(), UsageMemberIdentity: "member", ImageCount: 1}
	entry := gateway.prepareOpenAIConsumption(ctx, result)
	require.Len(t, entry.Parts, 2)
	require.Equal(t, "complete", entry.Status)
	wantToolCost := 289*5.0/1e6 + 515*30.0/1e6
	require.InDelta(t, wantToolCost, entry.Parts[1].CostUSD, 1e-8, "omitted cached_tokens defaults to zero cache and bills known text input + image output")
	main, err := billing.CalculateCostUnified(CostInput{Ctx: ctx, Model: result.Model, Tokens: usage.billingUsageTokens(), RateMultiplier: 1})
	require.NoError(t, err)
	sale, err := gateway.calculateOpenAIRecordUsageCost(ctx, result, &APIKey{}, []string{result.Model}, 1, 1, 1, 1, usage.billingUsageTokens(), "", nil, false, time.Now(), OpenAIImageBillingModeToken)
	require.NoError(t, err)
	require.InDelta(t, main.TotalCost+wantToolCost, sale.TotalCost, 1e-8)
}

func TestOpenAIImageToolPartialUsageThroughHTTPForward(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("passthrough=%t/stream=%t", passthrough, stream), func(t *testing.T) {
				body := `{"id":"resp_partial_tool","object":"response","model":"gpt-6-astra","status":"completed","output":[{"id":"img_1","type":"image_generation_call","status":"completed","result":"` + strings.Repeat("A", 3<<20) + `"}],"usage":{"input_tokens":2720,"output_tokens":369},"tool_usage":{"image_gen":{"input_tokens":289,"input_tokens_details":{"text_tokens":289,"image_tokens":0},"output_tokens":515,"output_tokens_details":{"image_tokens":515,"text_tokens":0}}}}`
				contentType := "application/json"
				if stream {
					body = "data: {\"type\":\"response.completed\",\"response\":" + body + "}\n\n"
					contentType = "text/event-stream"
				}
				upstream := &httpUpstreamRecorder{onRequest: func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(body))}, nil
				}}
				gateway := newOpenAIImageGenerationControlTestService(upstream)
				billing, ctx := consumptionPriceFixture(t)
				gateway.billingService = billing
				account := newOpenAIImageGenerationControlTestAccount()
				account.Extra = map[string]any{"openai_passthrough": passthrough}
				c, _ := newOpenAIImageGenerationControlTestContext(true, "partial-tool")
				result, err := gateway.Forward(t.Context(), c, account, []byte(fmt.Sprintf(`{"model":"gpt-6-astra","input":"draw","stream":%t,"tools":[{"type":"image_generation","model":"gpt-image-2.5-sunburst"}]}`, stream)))
				require.NoError(t, err)
				require.NotNil(t, result)
				require.NotNil(t, result.Usage.ImageTool)
				require.Equal(t, "missing", result.Usage.ImageTool.Fields["cached_tokens"])
				require.Equal(t, 1, result.ImageCount)
				entry := gateway.prepareOpenAIConsumption(ctx, result)
				require.Equal(t, "complete", entry.Status)
				require.InDelta(t, 289*5.0/1e6+515*30.0/1e6, entry.Parts[1].CostUSD, 1e-8)
				cost, err := gateway.calculateOpenAIRecordUsageCost(ctx, result, &APIKey{}, []string{result.Model}, 1, 1, 1, 1, result.Usage.billingUsageTokens(), "", nil, false, time.Now(), OpenAIImageBillingModeToken)
				require.NoError(t, err)
				require.InDelta(t, .01545, cost.ImageOutputCost, 1e-8)
			})
		}
	}
}

func TestOpenAIImageToolMissingPriceKeepsOtherComponents(t *testing.T) {
	billing, ctx, price := imageToolPriceFixture()
	price.Rates[1].Input = nil
	selection, _ := upstreamPricingContext(ctx)
	selection.snapshot.models[price.Model] = price
	tool := openai.ParseImageToolUsage(gjson.Parse(`{"input_tokens":1000,"input_tokens_details":{"text_tokens":200,"image_tokens":800},"output_tokens":600,"output_tokens_details":{"text_tokens":0,"image_tokens":600},"cached_tokens":0}`))
	cost, components, err := billing.calculateOpenAIImageToolCost(CostInput{Ctx: ctx, Model: price.Model, RateMultiplier: 1}, tool)
	require.NoError(t, err)
	require.InDelta(t, .001+.018, cost.TotalCost, 1e-12)
	require.Equal(t, "unpriced", components[1].Status)
	require.Equal(t, "complete", components[3].Status)
	require.Equal(t, "unpriced", openAIImageToolPartStatus(tool, components))
}

func TestOpenAIImageToolUnknownContextOnlyUsesFlatPrices(t *testing.T) {
	billing, ctx, price := imageToolPriceFixture()
	tool := openai.ParseImageToolUsage(gjson.Parse(`{"output_tokens":515,"output_tokens_details":{"image_tokens":515,"text_tokens":0}}`))
	input := CostInput{Ctx: ctx, Model: price.Model, RateMultiplier: 1}
	cost, _, err := billing.calculateOpenAIImageToolCost(input, tool)
	require.NoError(t, err)
	require.InDelta(t, .01545, cost.TotalCost, 1e-12)
	price.Rates[1].Context = "short"
	price.Rates[1].ContextThresholdTokens = 1000
	selection, _ := upstreamPricingContext(ctx)
	selection.snapshot.models[price.Model] = price
	cost, components, err := billing.calculateOpenAIImageToolCost(input, tool)
	require.NoError(t, err)
	require.Zero(t, cost.TotalCost)
	require.Equal(t, "context_unknown", components[3].Status)
}

func imageToolPriceFixture() (*BillingService, context.Context, PlatformModelPrice) {
	price := PlatformModelPrice{Model: "gpt-image-partial", Kind: "image", Source: "openai_official", Version: "partial-fixture", Rates: []PlatformPriceRate{
		{Tier: "standard", Context: "all", Modality: "text", Input: testPtrFloat64(5), Output: testPtrFloat64(20), CacheRead: testPtrFloat64(1)},
		{Tier: "standard", Context: "all", Modality: "image", Input: testPtrFloat64(8), Output: testPtrFloat64(30), CacheRead: testPtrFloat64(2)},
	}}
	snapshot := &OpenAIPriceSnapshot{models: map[string]PlatformModelPrice{price.Model: price}, version: price.Version}
	at := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	return &BillingService{}, withUpstreamPriceContext(context.Background(), PlatformOpenAI, "/v1/responses", at, snapshot), price
}

func TestOpenAIImageToolCostComponents(t *testing.T) {
	for _, tc := range []struct {
		name, cache, output string
		want                float64
		complete            bool
	}{
		{"full", `,"cached_tokens":500,"cached_tokens_details":{"cached_text_tokens":100,"cached_image_tokens":400}`, `"output_tokens":600,"output_tokens_details":{"text_tokens":0,"image_tokens":600}`, .0226, true},
		{"no_cache", "", `"output_tokens":600,"output_tokens_details":{"text_tokens":0,"image_tokens":600}`, .0254, true},
		{"zero_cache", `,"cached_tokens":0`, `"output_tokens":600,"output_tokens_details":{"text_tokens":0,"image_tokens":600}`, .0254, true},
		{"partial_cache_detail", `,"cached_tokens_details":{"cached_text_tokens":100}`, `"output_tokens":600,"output_tokens_details":{"text_tokens":0,"image_tokens":600}`, .0186, false},
		{"no_output_split", `,"cached_tokens":0`, `"output_tokens":600`, .0074, false},
		{"derived_output_split", `,"cached_tokens":0`, `"output_tokens":600,"output_tokens_details":{"image_tokens":600}`, .0254, true},
		{"text_and_image_output", "", `"output_tokens":650,"output_tokens_details":{"text_tokens":50,"image_tokens":600}`, .0264, true},
		{"invalid_cache", `,"cached_tokens":-2`, `"output_tokens":600,"output_tokens_details":{"text_tokens":0,"image_tokens":600}`, .018, false},
		{"conflicting_cache", `,"cached_tokens":900,"cached_tokens_details":{"cached_text_tokens":300,"cached_image_tokens":600}`, `"output_tokens":600,"output_tokens_details":{"text_tokens":0,"image_tokens":600}`, .018, false},
		{"conflicting_output", `,"cached_tokens":0`, `"output_tokens":600,"output_tokens_details":{"text_tokens":1,"image_tokens":600}`, .0074, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			billing, ctx, price := imageToolPriceFixture()
			tool := openai.ParseImageToolUsage(gjson.Parse(`{"input_tokens":1000,"input_tokens_details":{"text_tokens":200,"image_tokens":800},` + tc.output + tc.cache + `}`))
			cost, components, err := billing.calculateOpenAIImageToolCost(CostInput{Ctx: ctx, Model: price.Model, ServiceTier: "standard", RateMultiplier: 3}, tool)
			require.NoError(t, err)
			require.InDelta(t, tc.want, cost.TotalCost, 1e-12)
			require.InDelta(t, tc.want*3, cost.ActualCost, 1e-12)
			complete := true
			for _, component := range components {
				complete = complete && component.Status == "complete"
			}
			require.Equal(t, tc.complete, complete)
		})
	}
}

func TestOpenAIImageToolUsesFullContextForEveryComponent(t *testing.T) {
	for _, count := range []int{1000, 1001} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			billing, ctx, price := imageToolPriceFixture()
			price.Rates = nil
			for _, tier := range []struct {
				name   string
				output float64
			}{{"short", 30}, {"long", 60}} {
				price.Rates = append(price.Rates, PlatformPriceRate{Tier: "standard", Modality: "image", Context: tier.name, ContextThresholdTokens: 1000, Output: testPtrFloat64(tier.output)})
			}
			selection, _ := upstreamPricingContext(ctx)
			selection.snapshot.models[price.Model] = price
			tool := openai.ParseImageToolUsage(gjson.Parse(fmt.Sprintf(`{"input_tokens":%d,"input_tokens_details":{"text_tokens":%d,"image_tokens":0},"output_tokens":515,"output_tokens_details":{"image_tokens":515,"text_tokens":0}}`, count, count)))
			cost, _, err := billing.calculateOpenAIImageToolCost(CostInput{Ctx: ctx, Model: price.Model, RateMultiplier: 1}, tool)
			require.NoError(t, err)
			want := .01545
			if count > 1000 {
				want *= 2
			}
			require.InDelta(t, want, cost.TotalCost, 1e-12)
		})
	}
}

func TestOpenAIImageToolExplicitImageCardBeforeUsageCompleteness(t *testing.T) {
	billing, ctx := consumptionPriceFixture(t)
	gateway := &OpenAIGatewayService{billingService: billing, resolver: NewModelPricingResolver(nil, billing)}
	key := &APIKey{Group: &Group{ID: 1, Platform: PlatformOpenAI, Hydrated: true, ModelPricing: []ChannelModelPricing{{Platform: PlatformOpenAI, Models: []string{"gpt-image-2.5-sunburst"}, BillingMode: BillingModeImage, PerRequestPrice: testPtrFloat64(.25)}}}}
	usage, _ := extractOpenAIUsageFromJSONBytes([]byte(`{"usage":{"input_tokens":100,"output_tokens":20},"tool_usage":{"image_gen":{"input_tokens":289,"input_tokens_details":{"text_tokens":289,"image_tokens":0},"output_tokens":515,"output_tokens_details":{"text_tokens":0,"image_tokens":515}}}}`))
	for _, delivered := range []int{0, 1, 3} {
		result := &OpenAIForwardResult{Model: "gpt-6-astra", ImageToolModel: "gpt-image-2.5-sunburst", Usage: usage, ImageCount: delivered, ImageOutputObserved: true}
		main, err := billing.CalculateCostUnified(CostInput{Ctx: ctx, Model: result.Model, Tokens: usage.billingUsageTokens(), RateMultiplier: 1})
		require.NoError(t, err)
		cost, err := gateway.calculateOpenAIRecordUsageCost(ctx, result, key, []string{result.Model}, 1, 2, 1, 1, usage.billingUsageTokens(), "", nil, false, time.Now())
		require.NoError(t, err)
		require.InDelta(t, main.ActualCost+float64(delivered)*.25*2, cost.ActualCost, 1e-12)
	}
}

func TestOpenAIImageToolRequestImageCardUsesDeliveredCount(t *testing.T) {
	for _, source := range []string{PricingSourceGroup, PricingSourceChannel} {
		for _, mode := range []BillingMode{BillingModeImage, BillingModePerRequest} {
			for _, delivered := range []int{0, 1, 3} {
				t.Run(fmt.Sprintf("%s/%s/%d", source, mode, delivered), func(t *testing.T) {
					billing, ctx := consumptionPriceFixture(t)
					gateway, key := newResponsesImagePricingBilling(t, source, []ChannelModelPricing{{Platform: PlatformOpenAI, Models: []string{"gpt-6-astra"}, BillingMode: mode, PerRequestPrice: testPtrFloat64(.25)}}, false)
					gateway.billingService = billing
					gateway.resolver = NewModelPricingResolver(gateway.channelService, billing)
					usage, _ := extractOpenAIUsageFromJSONBytes([]byte(`{"usage":{"input_tokens":100,"output_tokens":20},"tool_usage":{"image_gen":{"input_tokens":289,"input_tokens_details":{"text_tokens":289,"image_tokens":0},"output_tokens":515,"output_tokens_details":{"text_tokens":0,"image_tokens":515}}}}`))
					result := &OpenAIForwardResult{Model: "gpt-6-astra", ImageToolModel: "gpt-image-2.5-sunburst", Usage: usage, ImageCount: delivered, ImageOutputObserved: true}
					cost, err := gateway.calculateOpenAIRecordUsageCost(ctx, result, key, []string{result.Model}, 1, 2, 1, 1, usage.billingUsageTokens(), "", nil, false, time.Now())
					require.NoError(t, err)
					require.InDelta(t, float64(delivered)*.25*2, cost.ActualCost, 1e-12)
				})
			}
		}
	}
}

func TestOpenAIImageToolUnknownModelNeverUsesMainPrice(t *testing.T) {
	billing, ctx := consumptionPriceFixture(t)
	gateway := &OpenAIGatewayService{billingService: billing}
	usage, _ := extractOpenAIUsageFromJSONBytes([]byte(`{"usage":{"input_tokens":100,"output_tokens":20},"tool_usage":{"image_gen":{"input_tokens":289,"input_tokens_details":{"text_tokens":289,"image_tokens":0},"output_tokens":515,"output_tokens_details":{"text_tokens":0,"image_tokens":515}}}}`))
	for _, name := range []string{"", "gpt-6-astra"} {
		result := &OpenAIForwardResult{Model: "gpt-6-astra", BillingModel: "gpt-6-astra", ImageToolModel: name, Usage: usage, UsageMemberIdentity: "member", UsageCompletedAt: time.Now()}
		main, err := billing.CalculateCostUnified(CostInput{Ctx: ctx, Model: result.Model, Tokens: usage.billingUsageTokens(), RateMultiplier: 1})
		require.NoError(t, err)
		cost, err := gateway.calculateOpenAIRecordUsageCost(ctx, result, &APIKey{}, []string{result.Model}, 1, 1, 1, 1, usage.billingUsageTokens(), "", nil, false, time.Now())
		require.NoError(t, err)
		require.Equal(t, main.TotalCost, cost.TotalCost)
		entry := gateway.prepareOpenAIConsumption(ctx, result)
		require.Equal(t, "tool_model_unknown", entry.Parts[1].Status)
		require.Empty(t, entry.Parts[1].Model)
		require.Empty(t, entry.Parts[1].PriceVersion)
		require.Equal(t, "unpriced", entry.Parts[1].Price.Source)
	}
}

func TestOpenAIImageToolFrozenEvidence(t *testing.T) {
	billing, ctx := consumptionPriceFixture(t)
	usage, _ := extractOpenAIUsageFromJSONBytes([]byte(`{"usage":{"input_tokens":100,"output_tokens":20},"tool_usage":{"image_gen":{"input_tokens":289,"input_tokens_details":{"text_tokens":289,"image_tokens":0},"output_tokens":515,"output_tokens_details":{"image_tokens":515}}}}`))
	result := &OpenAIForwardResult{Model: "gpt-6-astra", ImageToolModel: "gpt-image-2.5-sunburst", Usage: usage, UsageCompletedAt: time.Now(), UsageMemberIdentity: "member"}
	entry := (&OpenAIGatewayService{billingService: billing}).prepareOpenAIConsumption(ctx, result)
	encoded, err := json.Marshal(entry)
	require.NoError(t, err)
	usage.ImageTool.Fields["cached_tokens"] = "reported"
	usage.ImageTool.ImageOutputTokens = 999
	after, err := json.Marshal(entry)
	require.NoError(t, err)
	require.Equal(t, encoded, after)
	var restored OpenAIConsumption
	require.NoError(t, json.Unmarshal(encoded, &restored))
	require.Equal(t, "missing", restored.Parts[1].ToolUsage.Fields["cached_tokens"])
	require.Equal(t, "derived", restored.Parts[1].ToolUsage.Fields["output_tokens_details.text_tokens"])
	require.InDelta(t, 289*5.0/1e6+515*30.0/1e6, restored.Parts[1].CostUSD, 1e-8)
}

func TestOpenAIImageToolSalesAndOfficialPricingTimes(t *testing.T) {
	boundary := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	mainPrice := PlatformModelPrice{Model: "gpt-6-astra", Source: "openai_official", Version: "image-time", Rates: []PlatformPriceRate{{Tier: "standard", Context: "all", Modality: "text", Input: testPtrFloat64(0), Output: testPtrFloat64(0)}}}
	imagePrice := PlatformModelPrice{Model: "gpt-image-time", Kind: "image", Source: "openai_official", Version: "image-time", Rates: []PlatformPriceRate{
		{Tier: "standard", Context: "all", Modality: "image", Output: testPtrFloat64(30), EffectiveUntil: &boundary},
		{Tier: "standard", Context: "all", Modality: "image", Output: testPtrFloat64(60), EffectiveFrom: &boundary},
	}}
	for _, groupOverride := range []bool{false, true} {
		t.Run(fmt.Sprint(groupOverride), func(t *testing.T) {
			logs, charges := &openAIRecordUsageLogRepoStub{inserted: true}, &openAIRecordUsageBillingRepoStub{}
			gateway := newOpenAIRecordUsageServiceWithBillingRepoForTest(logs, charges, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
			gateway.cfg.Default.RateMultiplier = 1
			usage, _ := extractOpenAIUsageFromJSONBytes([]byte(`{"usage":{"input_tokens":10,"output_tokens":1},"tool_usage":{"image_gen":{"input_tokens":289,"input_tokens_details":{"text_tokens":289,"image_tokens":0},"output_tokens":515,"output_tokens_details":{"image_tokens":515,"text_tokens":0}}}}`))
			input := &OpenAIRecordUsageInput{PricingAt: boundary.Add(-time.Second), User: &User{ID: 1}, APIKey: &APIKey{ID: 2}, Account: &Account{ID: 3, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Extra: map[string]any{openAIImageBillingModeKey: "token"}}, Result: &OpenAIForwardResult{
				Model: mainPrice.Model, ImageToolModel: imagePrice.Model, Usage: usage, ImageCount: 1, ImageOutputObserved: true, RequestID: "partial-time", UsageMemberIdentity: "member", UsageCompletedAt: boundary.Add(time.Second),
				PriceCapturedAt: boundary, PriceSnapshot: &OpenAIPriceSnapshot{models: map[string]PlatformModelPrice{mainPrice.Model: mainPrice, imagePrice.Model: imagePrice}, version: "image-time"}, UpstreamEndpoint: "/v1/responses",
			}}
			want := .01545
			if groupOverride {
				group := &Group{ID: 17, Platform: PlatformOpenAI, Hydrated: true, RateMultiplier: 1, ModelPricing: []ChannelModelPricing{{Platform: PlatformOpenAI, Models: []string{imagePrice.Model}, BillingMode: BillingModeToken, ImageOutputPrice: testPtrFloat64(.0001)}}}
				input.APIKey.Group, input.APIKey.GroupID = group, &group.ID
				gateway.resolver = NewModelPricingResolver(nil, gateway.billingService)
				want = .0515
			}
			require.NoError(t, gateway.RecordUsage(t.Context(), input))
			require.Equal(t, 1, charges.calls)
			require.InDelta(t, want, logs.lastLog.ActualCost, 1e-8)
			require.InDelta(t, want, charges.lastCmd.BalanceCost, 1e-8)
			entry := charges.lastCmd.OpenAIConsumption
			require.Equal(t, "incomplete", entry.Status)
			require.Equal(t, boundary, entry.PricingAt)
			require.InDelta(t, .0309, entry.Parts[1].CostUSD, 1e-8)
		})
	}
}
