package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// OpenAIPriceSnapshot holds immutable catalog maps for one upstream invocation.
// Refresh publishes new maps; an in-flight invocation keeps its original prices.
type OpenAIPriceSnapshot struct {
	models  map[string]PlatformModelPrice
	builtin map[string]PlatformModelPrice
	version string
}

func (s *BillingService) OpenAIPriceSnapshot() *OpenAIPriceSnapshot {
	if s != nil && s.pricingService != nil && s.pricingService.openAIPrices != nil {
		catalog := s.pricingService.openAIPrices
		catalog.mu.RLock()
		defer catalog.mu.RUnlock()
		return &OpenAIPriceSnapshot{models: catalog.models, builtin: catalog.builtin, version: catalog.snapshot.Version}
	}
	return &OpenAIPriceSnapshot{builtin: builtinOpenAIPrices()}
}

func (snapshot *OpenAIPriceSnapshot) Model(model string) PlatformModelPrice {
	model = strings.ToLower(strings.TrimSpace(model))
	if price, ok := snapshot.models[model]; ok {
		price.Version = snapshot.version
		return price
	}
	if price, ok := snapshot.builtin[model]; ok {
		price.FallbackReason = "model_not_in_official_catalog"
		if snapshot.version == "" {
			price.FallbackReason = "official_catalog_unavailable"
		}
		return price
	}
	return PlatformModelPrice{Model: model, Source: "unpriced", Rates: []PlatformPriceRate{}}
}

// OpenAIDefaultPricing returns the same Standard/short-context cells used by the
// gateway. Null cells remain unavailable, so form filling cannot make them free.
func (s *BillingService) OpenAIDefaultPricing(model string) map[string]any {
	price := s.OpenAIPriceSnapshot().Model(model)
	now := time.Now()
	text, image := price.rate("standard", "text", 1, now), price.rate("standard", "image", 1, now)
	result := map[string]any{"found": text != nil || image != nil, "source": price.Source, "version": price.Version, "source_url": price.SourceURL, "fallback_reason": price.FallbackReason, "service_tier": "standard", "context": "short"}
	if text == nil && image == nil {
		result["source"] = "unpriced"
	}
	scale := func(value *float64) *float64 {
		if value == nil {
			return nil
		}
		v := *value / 1e6
		return &v
	}
	result["input_price"], result["output_price"], result["cache_read_price"], result["cache_write_price"], result["cache_write_12h_price"], result["cache_write_1h_price"], result["image_input_price"], result["image_output_price"] = nil, nil, nil, nil, nil, nil, nil, nil
	if text != nil {
		result["input_price"], result["output_price"], result["cache_read_price"], result["cache_write_price"], result["cache_write_12h_price"] = scale(text.Input), scale(text.Output), scale(text.CacheRead), scale(text.CacheWrite30m), scale(text.CacheWrite12h)
		result["cache_read_endpoints"] = text.CacheReadEndpoints
		// An endpoint-dependent discount has no universal channel default.
		if len(text.CacheReadEndpoints) > 0 {
			result["cache_read_price"] = nil
		}
	}
	if image != nil {
		result["image_input_price"], result["image_output_price"] = scale(image.Input), scale(image.Output)
	}
	return result
}

type upstreamPriceContextKey struct{}

type upstreamPriceContext struct {
	platform                     string
	endpoint                     string
	at                           time.Time
	snapshot                     *OpenAIPriceSnapshot
	disableOtherPlatformFallback bool
}

func withUpstreamPriceContext(ctx context.Context, platform, endpoint string, at time.Time, snapshot *OpenAIPriceSnapshot) context.Context {
	return context.WithValue(ctx, upstreamPriceContextKey{}, upstreamPriceContext{platform: platform, endpoint: endpoint, at: at, snapshot: snapshot})
}

func withStrictOpenAIPriceContext(ctx context.Context) context.Context {
	selection, ok := upstreamPricingContext(ctx)
	if !ok {
		return ctx
	}
	selection.disableOtherPlatformFallback = true
	return context.WithValue(ctx, upstreamPriceContextKey{}, selection)
}

func upstreamPricingContext(ctx context.Context) (upstreamPriceContext, bool) {
	if ctx == nil {
		return upstreamPriceContext{}, false
	}
	selection, ok := ctx.Value(upstreamPriceContextKey{}).(upstreamPriceContext)
	return selection, ok && selection.platform == PlatformOpenAI && selection.snapshot != nil
}

func officialPriceTier(tier string) string {
	tier = normalizeBillingServiceTier(tier)
	switch tier {
	case "", "auto", "default", "standard":
		return "standard"
	case "priority", "fast":
		return "fast"
	default:
		return tier
	}
}

func (price PlatformModelPrice) rate(tier, modality string, contextTokens int, at time.Time) *PlatformPriceRate {
	for i := range price.Rates {
		rate := &price.Rates[i]
		if rate.Tier != officialPriceTier(tier) || rate.Modality != modality ||
			(rate.EffectiveFrom != nil && at.Before(*rate.EffectiveFrom)) ||
			(rate.EffectiveUntil != nil && !at.Before(*rate.EffectiveUntil)) {
			continue
		}
		long := contextTokens > rate.ContextThresholdTokens
		if (rate.Context == "short" && long) || (rate.Context == "long" && !long) {
			continue
		}
		return rate
	}
	return nil
}

// modelPricing selects actual table cells before the shared token calculator.
// Unsupported nonzero buckets fail explicitly; missing cells never become free.
func (price PlatformModelPrice) modelPricing(tokens UsageTokens, tier, endpoint string, at time.Time, contextTokens int) (*ModelPricing, error) {
	if price.Source == "unpriced" {
		return nil, fmt.Errorf("%w: OpenAI model %s", ErrModelPricingUnavailable, price.Model)
	}
	text := price.rate(tier, "text", contextTokens, at)
	image := text
	if price.Kind == "image" {
		image = price.rate(tier, "image", contextTokens, at)
	}
	if text == nil && image == nil {
		return nil, fmt.Errorf("%w: %s has no applicable %s/context rate", ErrModelPricingUnavailable, price.Model, officialPriceTier(tier))
	}
	flat := &ModelPricing{exactPlatformRates: true, CacheCreationPriceExplicit: true, ImageInputPriceExplicit: true, ImageOutputPriceExplicit: true, ImageCacheReadPriceExplicit: true}
	unit := func(rate *PlatformPriceRate, field string, count int) (float64, error) {
		if rate == nil {
			if count == 0 {
				return 0, nil
			}
			return 0, fmt.Errorf("%w: %s has no %s rate for %s", ErrModelPricingUnavailable, price.Model, field, officialPriceTier(tier))
		}
		var value *float64
		switch field {
		case "input":
			value = rate.Input
		case "output":
			value = rate.Output
		case "cache_read":
			value = rate.CacheRead
			if len(rate.CacheReadEndpoints) > 0 {
				allowed := false
				for _, path := range rate.CacheReadEndpoints {
					allowed = allowed || endpoint == path || strings.HasSuffix(endpoint, "/codex"+strings.TrimPrefix(path, "/v1"))
				}
				if !allowed {
					if endpoint == "" && count > 0 {
						return 0, fmt.Errorf("%w: %s cache pricing requires upstream endpoint", ErrModelPricingUnavailable, price.Model)
					}
					value = rate.Input // This endpoint does not receive a cache discount.
				}
			}
		case "cache_write_30m":
			value = rate.CacheWrite30m
		case "cache_write_12h":
			value = rate.CacheWrite12h
		}
		if value == nil {
			if count == 0 {
				return 0, nil
			}
			return 0, fmt.Errorf("%w: %s %s is unsupported for %s", ErrModelPricingUnavailable, price.Model, field, officialPriceTier(tier))
		}
		return *value / 1e6, nil
	}
	imageInput := min(max(tokens.ImageInputTokens, 0), max(tokens.InputTokens, 0))
	imageCache := min(max(tokens.ImageCacheReadTokens, 0), max(tokens.CacheReadTokens, 0))
	fields := []struct {
		target *float64
		rate   *PlatformPriceRate
		field  string
		count  int
	}{
		{&flat.InputPricePerToken, text, "input", tokens.InputTokens - imageInput},
		{&flat.ImageInputPricePerToken, image, "input", imageInput},
		{&flat.OutputPricePerToken, text, "output", max(tokens.OutputTokens-tokens.ImageOutputTokens, 0)},
		{&flat.ImageOutputPricePerToken, image, "output", tokens.ImageOutputTokens},
		{&flat.CacheReadPricePerToken, text, "cache_read", tokens.CacheReadTokens - imageCache},
		{&flat.ImageCacheReadPricePerToken, image, "cache_read", imageCache},
		{&flat.CacheCreationPricePerToken, text, "cache_write_30m", max(tokens.CacheCreationTokens-tokens.CacheCreation12hTokens, 0)},
	}
	for _, field := range fields {
		value, err := unit(field.rate, field.field, field.count)
		if err != nil {
			return nil, err
		}
		*field.target = value
	}
	longWrite, err := unit(text, "cache_write_12h", tokens.CacheCreation12hTokens)
	if err != nil {
		return nil, err
	}
	if text != nil && text.CacheWrite12h != nil {
		flat.CacheCreation12hPricePerToken = &longWrite
	}
	return flat, nil
}

// Configured cards override the selected base cells. Explicit service-tier
// multipliers use the Standard cells; the catalog's tier is otherwise final.
func (s *BillingService) calculateOpenAIPlatformCost(resolved *ResolvedPricing, input CostInput) (*CostBreakdown, error) {
	selection, _ := upstreamPricingContext(input.Ctx)
	contextEnabled := resolved.longContextPricingEnabled
	if input.LongContextBillingEnabled != nil && len(resolved.Intervals) == 0 {
		contextEnabled = *input.LongContextBillingEnabled
	}
	contextTokens := input.Tokens.contextTokens()
	if !contextEnabled || (input.DisableModelLongContextPricing && len(resolved.Intervals) == 0) {
		contextTokens = 1
	}
	price := *resolved.BasePricing.platformPrice
	tier := input.ServiceTier
	config := resolved.channelPricing
	explicitTier := 1.0
	if config != nil {
		var override *float64
		switch officialPriceTier(tier) {
		case "fast":
			override = config.FastMultiplier
		case "flex":
			override = config.FlexMultiplier
		case "ultrafast":
			override = config.UltrafastMultiplier
		}
		if override != nil {
			explicitTier, tier = *override, "standard"
		}
	}
	// Resolve each missing cell strictly after applying explicit configuration.
	// This permits a fully configured card for an otherwise unpriced model.
	if config != nil {
		original := price
		price.Rates = append([]PlatformPriceRate(nil), price.Rates...)
		if price.Source == "unpriced" {
			price.Source = resolved.Source
			if input.Tokens.ImageInputTokens > 0 || input.Tokens.ImageOutputTokens > 0 {
				price.Kind = "image"
			}
			price.Rates = []PlatformPriceRate{{Tier: officialPriceTier(tier), Context: "all", Modality: "text"}, {Tier: officialPriceTier(tier), Context: "all", Modality: "image"}}
		}
		if price.Kind != "image" && (config.ImageInputPrice != nil || config.ImageOutputPrice != nil) {
			price.Kind = "image"
			for _, rate := range original.Rates {
				if rate.Modality == "text" {
					rate.Modality = "image"
					price.Rates = append(price.Rates, rate)
				}
			}
		}
		iv := FindMatchingInterval(resolved.Intervals, contextTokens)
		for i := range price.Rates {
			rate := &price.Rates[i]
			originalRate := *rate
			set := func(dst **float64, value *float64) {
				if value != nil {
					ratio := 1.0
					if standard := original.rate("standard", rate.Modality, 1, selection.at); standard != nil {
						var baseline, current *float64
						switch dst {
						case &rate.Input:
							baseline = standard.Input
							current = originalRate.Input
						case &rate.Output:
							baseline = standard.Output
							current = originalRate.Output
						case &rate.CacheRead:
							baseline = standard.CacheRead
							current = originalRate.CacheRead
						case &rate.CacheWrite30m:
							baseline = standard.CacheWrite30m
							current = originalRate.CacheWrite30m
						case &rate.CacheWrite12h:
							baseline = standard.CacheWrite12h
							current = originalRate.CacheWrite12h
						}
						if current != nil && baseline != nil && *baseline > 0 {
							ratio = *current / *baseline
						}
					}
					scaled := *value * 1e6 * ratio
					*dst = &scaled
				}
			}
			set(&rate.CacheRead, config.CacheReadPrice)
			set(&rate.CacheWrite30m, config.CacheWritePrice)
			set(&rate.CacheWrite12h, config.CacheWritePrice)
			set(&rate.CacheWrite12h, config.CacheWrite12hPrice)
			if config.CacheReadPrice != nil {
				rate.CacheReadEndpoints = nil
			}
			if rate.Modality == "image" {
				set(&rate.Input, config.ImageInputPrice)
				set(&rate.Output, config.ImageOutputPrice)
			} else {
				set(&rate.Input, config.InputPrice)
				set(&rate.Output, config.OutputPrice)
			}
			if iv != nil {
				apply := func(dst **float64, value, multiplier *float64) {
					if value != nil {
						scaled := *value * 1e6
						*dst = &scaled
					} else if multiplier != nil && *dst != nil {
						scaled := **dst * *multiplier
						*dst = &scaled
					}
				}
				if rate.Modality == "text" {
					apply(&rate.Input, iv.InputPrice, iv.InputMultiplier)
					apply(&rate.Output, iv.OutputPrice, iv.OutputMultiplier)
				}
				apply(&rate.CacheRead, iv.CacheReadPrice, iv.CacheReadMultiplier)
				apply(&rate.CacheWrite30m, iv.CacheWritePrice, iv.CacheWriteMultiplier)
				apply(&rate.CacheWrite12h, iv.CacheWrite12hPrice, iv.CacheWriteMultiplier)
				if iv.CacheReadPrice != nil {
					rate.CacheReadEndpoints = nil
				}
			}
		}
	}
	pricing, err := price.modelPricing(input.Tokens, tier, selection.endpoint, selection.at, contextTokens)
	if err != nil {
		return nil, err
	}
	cost := s.computeTokenBreakdown(pricing, input.Tokens, input.RateMultiplier, "", false)
	applyCostBreakdownMultiplier(cost, explicitTier)
	if config != nil {
		applyCostBreakdownMultiplier(cost, resolvedChannelTimeMultiplier(resolved, input.PricingAt))
		applyCostBreakdownMultiplier(cost, reasoningEffortBillingMultiplier(input.ReasoningEffort, config.ReasoningEffortMultipliers))
	}
	if rate := price.rate(tier, "text", contextTokens, selection.at); rate != nil {
		cost.LongContextBillingApplied = rate.Context == "long"
	}
	return cost, nil
}

func (s *OpenAIGatewayService) captureOpenAIUsage(ctx context.Context, c *gin.Context, account *Account) (context.Context, func(*OpenAIForwardResult), error) {
	if account == nil || !account.IsOpenAI() {
		return ctx, func(*OpenAIForwardResult) {}, nil
	}
	if c != nil {
		c.Set(openAIUsageCompletedAtKey, time.Time{})
		clearOpenAIUpstreamRejectedWithoutUsage(c)
	}
	credential, err := resolveCredentialAccount(ctx, s.accountRepo, account)
	if err != nil {
		return ctx, nil, err
	}
	ctx, release, err := s.openAIConsumptionContext(ctx, account)
	if err != nil {
		return ctx, nil, err
	}
	identity := OpenAIConsumptionIdentity(credential)
	invocationID, err := s.beginOpenAIConsumption(ctx, account, identity, time.Now())
	if err != nil {
		release()
		return ctx, nil, err
	}
	snapshot, capturedAt := s.billingService.OpenAIPriceSnapshot(), time.Now()
	return ctx, func(result *OpenAIForwardResult) {
		defer release()
		defer func() {
			attempted := GetActualOpenAIUpstreamEndpoint(c) != "" && !isOpenAIUpstreamRejectedWithoutUsage(c)
			s.finishOpenAIConsumption(invocationID, result, attempted, credential)
		}()
		if result == nil {
			return
		}
		if result.PriceSnapshot == nil {
			result.PriceSnapshot, result.PriceCapturedAt = snapshot, capturedAt
			result.UsageMemberIdentity = identity
		}
		if result.UsageCompletedAt.IsZero() {
			result.UsageCompletedAt = observedOpenAIUsageCompleted(c)
		}
		if result.UsageCompletedAt.IsZero() {
			result.UsageCompletedAt = time.Now()
			result.UsageCompletionUnknown = true
		}
		if result.UpstreamEndpoint == "" {
			result.UpstreamEndpoint = GetActualOpenAIUpstreamEndpoint(c)
		}
	}, nil
}
