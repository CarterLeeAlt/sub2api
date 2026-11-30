//go:build unit

package service

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func historicalConsumptionFixture() *OpenAIConsumption {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	input, output, cached := 10.0, 20.0, 1.0
	return &OpenAIConsumption{MemberIdentity: "frozen-member", Pool: "main", Endpoint: "/v1/responses", PricingAt: at, CompletedAt: at.Add(time.Second), Status: "complete", CostUSD: 99,
		Parts: []OpenAIConsumptionPart{{Source: "model", Model: "historical-model", ServiceTier: "standard", Status: "complete", PriceVersion: "historical-version", CostUSD: 99,
			Usage: OpenAIUsage{InputTokens: 100, CacheReadInputTokens: 20, OutputTokens: 10},
			Price: &PlatformModelPrice{Model: "historical-model", Kind: "chat", Source: "openai_official", Version: "historical-version", Rates: []PlatformPriceRate{{Tier: "standard", Context: "all", Modality: "text", Input: &input, Output: &output, CacheRead: &cached}}}}}}
}

func TestRevalueOpenAIConsumptionPartialToolEvidence(t *testing.T) {
	entry := historicalConsumptionFixture()
	_, _, price := imageToolPriceFixture()
	// Omitting the entire cache block (normal OpenAI zero-cache payload) revalues cleanly to complete.
	omittedCacheTool := openai.ParseImageToolUsage(gjson.Parse(`{"input_tokens":289,"input_tokens_details":{"text_tokens":289,"image_tokens":0},"output_tokens":515,"output_tokens_details":{"image_tokens":515}}`))
	entry.Status = "incomplete"
	entry.Parts = append(entry.Parts, OpenAIConsumptionPart{Source: "image_gen", Model: price.Model, ServiceTier: "standard", Status: "tool_usage_incomplete", PriceVersion: price.Version, Price: &price, Usage: openAIImageToolUsageSummary(omittedCacheTool), ToolUsage: omittedCacheTool})
	before, err := json.Marshal(entry)
	require.NoError(t, err)
	got, err := RevalueOpenAIConsumption(entry)
	require.NoError(t, err)
	expectedCompletePart := 289*5.0/1e6 + 515*30.0/1e6
	require.Equal(t, "complete", got.Status)
	require.Equal(t, "complete", got.Parts[1].Status)
	require.InDelta(t, .00102+expectedCompletePart, got.CostUSD, 1e-8)
	require.InDelta(t, expectedCompletePart, got.Parts[1].CostUSD, 1e-8)
	after, err := json.Marshal(entry)
	require.NoError(t, err)
	require.Equal(t, before, after)

	// Partial cache (cached_tokens without cached_tokens_details split) remains incomplete.
	partialCacheTool := openai.ParseImageToolUsage(gjson.Parse(`{"input_tokens":289,"input_tokens_details":{"text_tokens":289,"image_tokens":0},"output_tokens":515,"output_tokens_details":{"image_tokens":515},"cached_tokens":10}`))
	entry.Parts[1].Usage = openAIImageToolUsageSummary(partialCacheTool)
	entry.Parts[1].ToolUsage = partialCacheTool
	before, err = json.Marshal(entry)
	require.NoError(t, err)
	got, err = RevalueOpenAIConsumption(entry)
	require.NoError(t, err)
	require.Equal(t, "incomplete", got.Status)
	require.Equal(t, "tool_usage_incomplete", got.Parts[1].Status)
	require.InDelta(t, .00102+.01545, got.CostUSD, 1e-8)
	require.InDelta(t, .01545, got.Parts[1].CostUSD, 1e-8)
	after, err = json.Marshal(entry)
	require.NoError(t, err)
	require.Equal(t, before, after)
	entry.Parts[1].Usage.OutputTokens++
	_, err = RevalueOpenAIConsumption(entry)
	require.ErrorContains(t, err, "evidence")
	entry.Parts[1].Usage.OutputTokens--
	entry.Parts[1].ToolUsage = nil
	_, err = RevalueOpenAIConsumption(entry)
	require.Error(t, err, "old partial metadata cannot be promoted into field-level evidence")
}

func TestRevalueOpenAIConsumptionFrozenPrice(t *testing.T) {
	entry := historicalConsumptionFixture()
	before, err := json.Marshal(entry)
	require.NoError(t, err)
	got, err := RevalueOpenAIConsumption(entry)
	require.NoError(t, err)
	require.Equal(t, 0.00102, got.CostUSD)
	after, err := json.Marshal(entry)
	require.NoError(t, err)
	require.Equal(t, before, after, "revaluation must not modify its frozen source")
	require.Equal(t, "historical-version", got.Parts[0].PriceVersion)
	// Endpoint restrictions are evaluated against the frozen endpoint.
	entry.Parts[0].Price.Rates[0].CacheReadEndpoints = []string{"/v1/responses"}
	entry.Endpoint = "/v1/chat/completions"
	got, err = RevalueOpenAIConsumption(entry)
	require.NoError(t, err)
	require.Equal(t, 0.0012, got.CostUSD)
	// Explicit zero is valid; a missing cell is not a zero-price substitution.
	zero := 0.0
	entry.Parts[0].Price.Rates[0].Input = &zero
	got, err = RevalueOpenAIConsumption(entry)
	require.NoError(t, err)
	require.Equal(t, 0.0002, got.CostUSD)
}

func TestRevalueOpenAIConsumptionRejectsUnverifiable(t *testing.T) {
	tests := map[string]func(*OpenAIConsumption){
		"control identity":      func(e *OpenAIConsumption) { e.MemberIdentity = "member\x00" },
		"whitespace invocation": func(e *OpenAIConsumption) { e.InvocationID = " " },
		"missing identity":      func(e *OpenAIConsumption) { e.MemberIdentity = " " },
		"missing time":          func(e *OpenAIConsumption) { e.PricingAt = time.Time{} },
		"reverse time":          func(e *OpenAIConsumption) { e.CompletedAt = e.PricingAt.Add(-time.Second) },
		"future time":           func(e *OpenAIConsumption) { e.CompletedAt = time.Now().Add(time.Hour) },
		"incomplete":            func(e *OpenAIConsumption) { e.Status = "incomplete" },
		"unknown endpoint":      func(e *OpenAIConsumption) { e.Endpoint = "/v1/messages" },
		"pool mismatch":         func(e *OpenAIConsumption) { e.Pool = "spark" },
		"unknown pool":          func(e *OpenAIConsumption) { e.Pool = "all" },
		"negative old cost":     func(e *OpenAIConsumption) { e.CostUSD = -1 },
		"nonfinite old cost":    func(e *OpenAIConsumption) { e.Parts[0].CostUSD = math.NaN() },
		"missing model":         func(e *OpenAIConsumption) { e.Parts[0].Model = "" },
		"missing price":         func(e *OpenAIConsumption) { e.Parts[0].Price = nil },
		"version mismatch":      func(e *OpenAIConsumption) { e.Parts[0].PriceVersion = "today" },
		"untrusted price":       func(e *OpenAIConsumption) { e.Parts[0].Price.Source = "channel" },
		"missing tier":          func(e *OpenAIConsumption) { e.Parts[0].ServiceTier = "" },
		"duplicate source":      func(e *OpenAIConsumption) { e.Parts = append(e.Parts, e.Parts[0]) },
		"unknown usage":         func(e *OpenAIConsumption) { e.Parts[0].Usage.Quality = "cache_unknown" },
		"missing usage":         func(e *OpenAIConsumption) { e.Parts[0].Usage = OpenAIUsage{} },
		"negative bucket":       func(e *OpenAIConsumption) { e.Parts[0].Usage.ImageCacheReadTokens = -1 },
		"cached over input":     func(e *OpenAIConsumption) { e.Parts[0].Usage.CacheReadInputTokens = 101 },
		"image cache over total cache": func(e *OpenAIConsumption) {
			e.Parts[0].Usage.ImageInputTokens = 80
			e.Parts[0].Usage.ImageCacheReadTokens = 21
		},
		"image cache over image input":       func(e *OpenAIConsumption) { e.Parts[0].Usage.ImageCacheReadTokens = 1 },
		"image uncached over uncached input": func(e *OpenAIConsumption) { e.Parts[0].Usage.ImageInputTokens = 81 },
		"image output over output":           func(e *OpenAIConsumption) { e.Parts[0].Usage.ImageOutputTokens = 11 },
		"unknown cache duration":             func(e *OpenAIConsumption) { e.Parts[0].Usage.CacheCreationInputTokens = 1 },
		"cache duration overflow":            func(e *OpenAIConsumption) { e.Parts[0].Usage.CacheCreation12hInputTokens = 1 },
		"cache alias":                        func(e *OpenAIConsumption) { e.Parts[0].Usage.CacheCreation5mTokens = 1 },
		"missing price cell":                 func(e *OpenAIConsumption) { e.Parts[0].Price.Rates[0].Input = nil },
		"negative cell":                      func(e *OpenAIConsumption) { v := -1.0; e.Parts[0].Price.Rates[0].Input = &v },
		"infinite cell":                      func(e *OpenAIConsumption) { v := math.Inf(1); e.Parts[0].Price.Rates[0].Input = &v },
		"cost overflow": func(e *OpenAIConsumption) {
			v := 1e15
			e.Parts[0].Price.Rates[0].Input = &v
			e.Parts[0].Usage.InputTokens = 100000000
		},
		"overlapping rates": func(e *OpenAIConsumption) {
			e.Parts[0].Price.Rates = append(e.Parts[0].Price.Rates, e.Parts[0].Price.Rates[0])
		},
		"expired price": func(e *OpenAIConsumption) { at := e.PricingAt; e.Parts[0].Price.Rates[0].EffectiveUntil = &at },
		"invalid price interval": func(e *OpenAIConsumption) {
			at := e.PricingAt
			e.Parts[0].Price.Rates[0].EffectiveFrom = &at
			e.Parts[0].Price.Rates[0].EffectiveUntil = &at
		},
		"unknown context": func(e *OpenAIConsumption) { e.Parts[0].Price.Rates[0].Context = "unknown" },
	}
	_, err := RevalueOpenAIConsumption(nil)
	require.Error(t, err)
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			entry := historicalConsumptionFixture()
			mutate(entry)
			got, err := RevalueOpenAIConsumption(entry)
			require.Error(t, err)
			require.Nil(t, got)
		})
	}
}

func TestRevalueOpenAIConsumptionImageBucketsAndTime(t *testing.T) {
	entry := historicalConsumptionFixture()
	input, output, cached := 8.0, 30.0, 2.0
	price := PlatformModelPrice{Model: "gpt-image-archive", Kind: "image", Source: "openai_official", Version: "image-history", Rates: []PlatformPriceRate{
		{Tier: "standard", Context: "all", Modality: "text", Input: &input, CacheRead: &cached},
		{Tier: "standard", Context: "all", Modality: "image", Input: &input, CacheRead: &cached, Output: &output},
	}}
	part := OpenAIConsumptionPart{Source: "image_gen", Model: price.Model, ServiceTier: "standard", Status: "complete", PriceVersion: price.Version, Price: &price, Usage: OpenAIUsage{InputTokens: 100, CacheReadInputTokens: 20, ImageInputTokens: 80, ImageCacheReadTokens: 10, OutputTokens: 10, ImageOutputTokens: 10}}
	entry.Parts = append(entry.Parts, part)
	got, err := RevalueOpenAIConsumption(entry)
	require.NoError(t, err)
	require.Equal(t, .002, got.CostUSD)
	require.Equal(t, .00098, got.Parts[1].CostUSD)
	entry.Parts = []OpenAIConsumptionPart{part}
	_, err = RevalueOpenAIConsumption(entry)
	require.ErrorContains(t, err, "primary model")
}
