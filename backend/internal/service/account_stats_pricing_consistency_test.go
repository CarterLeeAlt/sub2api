//go:build unit

package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAccountStatsPricingMatchesCustomerTokenIntervals(t *testing.T) {
	price := &ChannelModelPricing{BillingMode: BillingModeToken, InputPrice: testPtrFloat64(1e-6), OutputPrice: testPtrFloat64(1e-6),
		CacheWritePrice: testPtrFloat64(1e-6), CacheReadPrice: testPtrFloat64(1e-6), ImageInputPrice: testPtrFloat64(3e-6), ImageOutputPrice: testPtrFloat64(4e-6),
		Intervals: []PricingInterval{
			{MinTokens: 0, MaxTokens: testPtrInt(100), InputPrice: testPtrFloat64(1e-6), OutputPrice: testPtrFloat64(1e-6), CacheWritePrice: testPtrFloat64(1e-6), CacheReadPrice: testPtrFloat64(1e-6)},
			{MinTokens: 100, InputPrice: testPtrFloat64(2e-6), OutputPrice: testPtrFloat64(2e-6), CacheWritePrice: testPtrFloat64(2e-6), CacheReadPrice: testPtrFloat64(2e-6)},
		}}
	for _, tc := range []struct {
		name   string
		tokens UsageTokens
		want   float64
	}{
		{"output does not raise tier", UsageTokens{InputTokens: 90, OutputTokens: 20}, 110e-6},
		{"threshold equality stays lower", UsageTokens{InputTokens: 100, OutputTokens: 20}, 120e-6},
		{"cache read raises tier", UsageTokens{InputTokens: 90, CacheReadTokens: 11, OutputTokens: 20}, 242e-6},
		{"cache write raises tier", UsageTokens{InputTokens: 90, CacheCreationTokens: 11, OutputTokens: 20}, 242e-6},
		{"cache equality stays lower", UsageTokens{InputTokens: 90, CacheCreationTokens: 5, CacheReadTokens: 5, OutputTokens: 20}, 120e-6},
		{"mixed image and text", UsageTokens{InputTokens: 90, ImageInputTokens: 30, OutputTokens: 20, ImageOutputTokens: 5}, 185e-6},
		{"mixed cached image crosses tier", UsageTokens{InputTokens: 90, ImageInputTokens: 30, CacheReadTokens: 11, ImageCacheReadTokens: 8, OutputTokens: 20, ImageOutputTokens: 5}, 282e-6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolver := &ModelPricingResolver{}
			resolved := &ResolvedPricing{Mode: BillingModeToken, Source: PricingSourceChannel, longContextPricingEnabled: true}
			resolver.applyTokenOverrides(price, resolved)
			customer, err := (&BillingService{}).CalculateCostUnified(CostInput{Model: "custom-image", Tokens: tc.tokens, RateMultiplier: 1, Resolver: resolver, Resolved: resolved})
			require.NoError(t, err)
			require.InDelta(t, tc.want, customer.TotalCost, 1e-12)
			account := calculateTokenStatsCost(price, tc.tokens)
			require.NotNil(t, account)
			require.InDelta(t, customer.TotalCost, *account, 1e-12)
		})
	}
}

func TestAccountStatsPricingSharesIntervalOverridesAndCacheBuckets(t *testing.T) {
	for _, tc := range []struct {
		name     string
		interval PricingInterval
		tokens   UsageTokens
		want     float64
	}{
		{"partial interval retains base prices", PricingInterval{MinTokens: 0, InputPrice: testPtrFloat64(2e-6)}, UsageTokens{InputTokens: 90, OutputTokens: 20}, 200e-6},
		{"interval multipliers", PricingInterval{MinTokens: 0, InputMultiplier: testPtrFloat64(2), OutputMultiplier: testPtrFloat64(3)}, UsageTokens{InputTokens: 90, OutputTokens: 20}, 240e-6},
		{"explicit free output", PricingInterval{MinTokens: 0, OutputPrice: testPtrFloat64(0)}, UsageTokens{InputTokens: 90, OutputTokens: 20, ImageOutputTokens: 5}, 110e-6},
		{"OpenAI cache write TTLs", PricingInterval{MinTokens: 0, CacheWritePrice: testPtrFloat64(2e-6), CacheWrite12hPrice: testPtrFloat64(5e-6)}, UsageTokens{InputTokens: 1, CacheCreationTokens: 100, CacheCreation30mTokens: 40, CacheCreation12hTokens: 60}, 381e-6},
		{"Anthropic cache write TTLs", PricingInterval{MinTokens: 0, CacheWritePrice: testPtrFloat64(2e-6), CacheWrite1hPrice: testPtrFloat64(5e-6)}, UsageTokens{InputTokens: 1, CacheCreationTokens: 100, CacheCreation5mTokens: 40, CacheCreation1hTokens: 60}, 381e-6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			price := &ChannelModelPricing{InputPrice: testPtrFloat64(1e-6), OutputPrice: testPtrFloat64(1e-6), ImageOutputPrice: testPtrFloat64(4e-6), Intervals: []PricingInterval{tc.interval}}
			resolver := &ModelPricingResolver{}
			resolved := &ResolvedPricing{Source: PricingSourceChannel, longContextPricingEnabled: true}
			resolver.applyTokenOverrides(price, resolved)
			customer, err := (&BillingService{}).CalculateCostUnified(CostInput{Model: "custom", Tokens: tc.tokens, RateMultiplier: 1, Resolver: resolver, Resolved: resolved})
			require.NoError(t, err)
			require.InDelta(t, tc.want, customer.TotalCost, 1e-12)
			account := calculateTokenStatsCost(price, tc.tokens)
			require.NotNil(t, account)
			require.InDelta(t, customer.TotalCost, *account, 1e-12)
		})
	}
}
