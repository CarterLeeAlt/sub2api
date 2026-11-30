package service

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"
)

// RevalueOpenAIConsumption accepts a frozen historical meter and price. It
// deliberately has no catalog lookup and cannot substitute today's prices.
func RevalueOpenAIConsumption(entry *OpenAIConsumption) (*OpenAIConsumption, error) {
	if entry == nil || !validHistoricalIdentity(entry.MemberIdentity) || (entry.InvocationID != "" && !validHistoricalIdentity(entry.InvocationID)) || (entry.Pool != "main" && entry.Pool != "spark") || entry.PricingAt.IsZero() || entry.PricingAt.Year() < 1 || entry.CompletedAt.Before(entry.PricingAt) || entry.CompletedAt.After(time.Now()) || len(entry.Parts) == 0 {
		return nil, fmt.Errorf("historical identity, completion time, endpoint, usage and prices are required")
	}
	if (entry.Status != "complete" && entry.Status != "incomplete") || !validHistoricalAmount(entry.CostUSD) {
		return nil, fmt.Errorf("historical consumption is incomplete or has an invalid amount")
	}
	switch entry.Endpoint {
	case "/v1/responses", "/v1/responses/compact", "/v1/chat/completions", "/v1/images/generations", "/v1/images/edits", "/backend-api/codex/responses", "/backend-api/codex/responses/compact":
	default:
		return nil, fmt.Errorf("unverifiable historical OpenAI endpoint %q", entry.Endpoint)
	}
	result := *entry
	result.Parts = nil
	result.CostUSD = 0
	result.Status = "complete"
	billing := &BillingService{}
	seen := map[string]bool{}
	partialEvidence := false
	for _, part := range entry.Parts {
		toolEvidence := part.Source == "image_gen" && part.ToolUsage != nil
		validStatus := part.Status == "complete" || toolEvidence && (part.Status == "tool_usage_incomplete" || part.Status == "unpriced")
		if !validStatus || part.Price == nil || !validHistoricalIdentity(part.PriceVersion) || part.Price.Version != part.PriceVersion || !validHistoricalIdentity(part.Model) || part.Price.Model != part.Model || (part.Price.Source != "openai_official" && part.Price.Source != "upstream_builtin") || (part.Source != "model" && part.Source != "image_gen") || seen[part.Source] || !validHistoricalAmount(part.CostUSD) {
			return nil, fmt.Errorf("unverifiable historical part %s/%s", part.Source, part.Model)
		}
		seen[part.Source] = true
		if part.ServiceTier == "" || officialPriceTier(part.ServiceTier) != part.ServiceTier {
			return nil, fmt.Errorf("historical service tier must be explicit and canonical")
		}
		if part.Source == "model" && (entry.Pool == "spark") != isCodexSparkModel(part.Model) {
			return nil, fmt.Errorf("historical model and quota pool disagree")
		}
		if part.Source == "image_gen" && (!strings.HasPrefix(part.Model, "gpt-image-") || part.Price.Kind != "image" || part.ServiceTier != "standard") {
			return nil, fmt.Errorf("unverifiable historical image tool model or tier")
		}
		if toolEvidence {
			if !part.ToolUsage.ValidEvidence() || part.Usage != openAIImageToolUsageSummary(part.ToolUsage) {
				return nil, fmt.Errorf("historical image tool evidence is missing or inconsistent")
			}
			partialEvidence = partialEvidence || part.Status != "complete"
		} else {
			if part.ToolUsage != nil {
				return nil, fmt.Errorf("historical tool evidence cannot be attached to primary usage")
			}
			if err := validateHistoricalOpenAIUsage(part.Usage); err != nil {
				return nil, err
			}
		}
		if err := validateHistoricalOpenAIPrice(part, entry.PricingAt); err != nil {
			return nil, err
		}
		snapshot := &OpenAIPriceSnapshot{models: map[string]PlatformModelPrice{part.Model: *part.Price}, version: part.PriceVersion}
		ctx := withUpstreamPriceContext(context.Background(), PlatformOpenAI, entry.Endpoint, entry.PricingAt, snapshot)
		if toolEvidence {
			cost, components, err := billing.calculateOpenAIImageToolCost(CostInput{Ctx: ctx, Model: part.Model, RateMultiplier: 1, PricingAt: entry.PricingAt, ServiceTier: part.ServiceTier}, part.ToolUsage)
			if err != nil {
				return nil, err
			}
			part.Components, part.CostUSD = components, QuantizeUsageBillingAmount(cost.TotalCost)
			part.Status = openAIImageToolPartStatus(part.ToolUsage, components)
			if part.Status != "complete" {
				result.Status = "incomplete"
			}
		} else {
			tier := part.ServiceTier
			var repriceAccount *Account
			if part.LongContextExempt {
				repriceAccount = &Account{Platform: PlatformOpenAI, Extra: map[string]any{openAILongContextBillingEnabledKey: false}}
			}
			repriced := (&OpenAIGatewayService{billingService: billing}).prepareOpenAIConsumption(ctx, &OpenAIForwardResult{Model: part.Model, Usage: part.Usage, ServiceTier: &tier, UsageMemberIdentity: entry.MemberIdentity, UsageCompletedAt: entry.CompletedAt}, repriceAccount)
			if repriced == nil || repriced.Status != "complete" {
				return nil, fmt.Errorf("historical part %s cannot be priced using its frozen price", part.Model)
			}
			part.CostUSD = repriced.CostUSD
		}
		result.CostUSD += part.CostUSD
		if !validHistoricalAmount(part.CostUSD) || !validHistoricalAmount(result.CostUSD) {
			return nil, fmt.Errorf("historical recalculation exceeds the supported monetary range")
		}
		result.Parts = append(result.Parts, part)
	}
	if !seen["model"] {
		return nil, fmt.Errorf("historical primary model usage is required")
	}
	if entry.Status == "incomplete" && !partialEvidence {
		return nil, fmt.Errorf("historical incomplete consumption requires explicit image tool field evidence")
	}
	result.CostUSD = QuantizeUsageBillingAmount(result.CostUSD)
	return &result, nil
}

func validHistoricalAmount(value float64) bool {
	// Official ledger columns are NUMERIC(24,8).
	return value >= 0 && value < 1e16 && !math.IsNaN(value) && !math.IsInf(value, 0)
}

func validHistoricalIdentity(value string) bool {
	return value != "" && value == strings.TrimSpace(value) && strings.IndexFunc(value, unicode.IsControl) < 0
}

func validateHistoricalOpenAIUsage(usage OpenAIUsage) error {
	invalid := fmt.Errorf("historical usage buckets are incomplete or inconsistent")
	if usage.Quality != "" || usage.ImageTool != nil {
		return invalid
	}
	for _, count := range []int{usage.InputTokens, usage.OutputTokens, usage.ImageInputTokens, usage.ImageOutputTokens, usage.ImageCacheReadTokens, usage.CacheReadInputTokens, usage.CacheCreationInputTokens, usage.CacheCreation30mInputTokens, usage.CacheCreation12hInputTokens} {
		if count < 0 {
			return invalid
		}
	}
	// These aliases have no official OpenAI duration cells. Do not infer a
	// duration or let the shared calculator silently clamp inconsistent buckets.
	if usage.CacheCreation5mTokens != 0 || usage.CacheCreation1hTokens != 0 ||
		usage.CacheReadInputTokens > usage.InputTokens || usage.CacheCreationInputTokens > usage.InputTokens-usage.CacheReadInputTokens ||
		usage.ImageInputTokens > usage.InputTokens || usage.ImageOutputTokens > usage.OutputTokens ||
		usage.ImageCacheReadTokens > usage.ImageInputTokens || usage.ImageCacheReadTokens > usage.CacheReadInputTokens ||
		usage.ImageInputTokens-usage.ImageCacheReadTokens > usage.InputTokens-usage.CacheReadInputTokens-usage.CacheCreationInputTokens ||
		usage.CacheCreation30mInputTokens > usage.CacheCreationInputTokens || usage.CacheCreation12hInputTokens > usage.CacheCreationInputTokens-usage.CacheCreation30mInputTokens {
		return invalid
	}
	if usage.CacheCreationInputTokens != usage.CacheCreation30mInputTokens+usage.CacheCreation12hInputTokens {
		return fmt.Errorf("historical cache creation duration is unknown")
	}
	return nil
}

func validateHistoricalOpenAIPrice(part OpenAIConsumptionPart, at time.Time) error {
	price := part.Price
	if (price.Kind != "" && price.Kind != "chat" && price.Kind != "image") || len(price.Rates) == 0 {
		return fmt.Errorf("historical price kind or rates are missing")
	}
	selected := map[string]bool{}
	for _, rate := range price.Rates {
		if rate.Tier == "" || officialPriceTier(rate.Tier) != rate.Tier || (rate.Modality != "text" && rate.Modality != "image") || (rate.Modality == "image" && price.Kind != "image") ||
			(rate.Context != "all" && rate.Context != "short" && rate.Context != "long") || (rate.Context != "all" && rate.ContextThresholdTokens <= 0) || rate.ContextThresholdTokens < 0 ||
			(rate.EffectiveFrom != nil && rate.EffectiveFrom.IsZero()) || (rate.EffectiveUntil != nil && rate.EffectiveUntil.IsZero()) ||
			(rate.EffectiveFrom != nil && rate.EffectiveUntil != nil && !rate.EffectiveUntil.After(*rate.EffectiveFrom)) {
			return fmt.Errorf("historical price contains invalid applicability rules")
		}
		for _, cell := range []*float64{rate.Input, rate.Output, rate.CacheRead, rate.CacheWrite30m, rate.CacheWrite12h} {
			if cell != nil && !validHistoricalAmount(*cell) {
				return fmt.Errorf("historical price contains an invalid monetary cell")
			}
		}
		if rate.Tier != part.ServiceTier || (rate.EffectiveFrom != nil && at.Before(*rate.EffectiveFrom)) || (rate.EffectiveUntil != nil && !at.Before(*rate.EffectiveUntil)) ||
			(rate.Context == "short" && part.Usage.InputTokens > rate.ContextThresholdTokens) || (rate.Context == "long" && part.Usage.InputTokens <= rate.ContextThresholdTokens) {
			continue
		}
		if selected[rate.Modality] {
			return fmt.Errorf("historical price has overlapping applicable rates")
		}
		selected[rate.Modality] = true
	}
	return nil
}
