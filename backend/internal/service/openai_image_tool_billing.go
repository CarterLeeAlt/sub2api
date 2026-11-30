package service

import (
	"errors"
	"fmt"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
)

// OpenAIConsumptionComponent records the priced portion without representing an
// unknown count as zero. ToolUsage.Fields carries the underlying field evidence.
type OpenAIConsumptionComponent struct {
	Kind    string  `json:"kind"`
	Tokens  *int    `json:"tokens"`
	Status  string  `json:"status"`
	CostUSD float64 `json:"cost_usd"`
}

func openAIImageToolModel(result *OpenAIForwardResult) string {
	if model := strings.TrimSpace(result.ImageToolModel); model != "" {
		return model
	}
	if model := strings.TrimSpace(result.BillingModel); strings.HasPrefix(model, "gpt-image-") {
		return model
	}
	return ""
}

func openAIImageToolUsageSummary(tool *openai.ImageToolUsage) OpenAIUsage {
	return OpenAIUsage{InputTokens: tool.InputTokens, OutputTokens: tool.OutputTokens, ImageInputTokens: tool.ImageInputTokens, ImageOutputTokens: tool.ImageOutputTokens, CacheReadInputTokens: tool.CachedTokens, ImageCacheReadTokens: tool.CachedImageTokens}
}

func openAIImageToolPartStatus(tool *openai.ImageToolUsage, components []OpenAIConsumptionComponent) string {
	for _, state := range tool.Fields {
		if state == "invalid" || state == "inconsistent" {
			return "tool_usage_incomplete"
		}
	}
	unpriced := false
	for _, component := range components {
		if component.Status == "usage_unknown" || component.Status == "context_unknown" {
			return "tool_usage_incomplete"
		}
		unpriced = unpriced || component.Status == "unpriced"
	}
	if unpriced {
		return "unpriced"
	}
	return "complete"
}

func addOpenAICost(total, part *CostBreakdown) {
	total.InputCost += part.InputCost
	total.ImageInputCost += part.ImageInputCost
	total.OutputCost += part.OutputCost
	total.ImageOutputCost += part.ImageOutputCost
	total.CacheReadCost += part.CacheReadCost
	total.CacheCreationCost += part.CacheCreationCost
	total.TotalCost += part.TotalCost
	total.ActualCost += part.ActualCost
	total.LongContextBillingApplied = total.LongContextBillingApplied || part.LongContextBillingApplied
}

// calculateOpenAIImageToolCost shares the meter between sales and official
// valuation. Each caller supplies its own frozen price, time and overrides.
func (s *BillingService) calculateOpenAIImageToolCost(input CostInput, tool *openai.ImageToolUsage) (*CostBreakdown, []OpenAIConsumptionComponent, error) {
	if input.Resolver == nil {
		input.Resolver = NewModelPricingResolver(nil, s)
	}
	if input.Resolved == nil {
		input.Resolved = input.Resolver.Resolve(input.Ctx, PricingInput{Model: input.Model, GroupID: input.GroupID, Group: input.Group})
	}
	if input.Resolved.Mode != "" && input.Resolved.Mode != BillingModeToken {
		return nil, nil, fmt.Errorf("image tool component valuation requires token pricing")
	}
	// A missing context total may still price an output bucket when the entire
	// selected card is context-independent. Never invent a short-context total.
	contextIndependent := len(input.Resolved.Intervals) == 0
	if base := input.Resolved.BasePricing; base != nil {
		contextIndependent = contextIndependent && base.LongContextInputThreshold <= 0
		if base.platformPrice != nil {
			for _, rate := range base.platformPrice.Rates {
				contextIndependent = contextIndependent && rate.Context == "all"
			}
		}
	}
	known := func(fields ...string) bool {
		for _, field := range fields {
			if !tool.Known(field) {
				return false
			}
		}
		return true
	}
	// Upstream OpenAI image tool payloads omit cached_tokens and cached_tokens_details
	// when prompt caching did not occur. Treat an all-missing cache block as 0 cached
	// tokens while continuing to reject partial, invalid, or conflicting cache fields.
	cacheOmitted := tool.Fields["cached_tokens"] == "missing" &&
		tool.Fields["cached_tokens_details.cached_text_tokens"] == "missing" &&
		tool.Fields["cached_tokens_details.cached_image_tokens"] == "missing"
	components := []struct {
		kind   string
		count  int
		known  bool
		tokens UsageTokens
	}{
		{"text_input", tool.TextInputTokens - tool.CachedTextTokens, known("input_tokens", "input_tokens_details.text_tokens") && (cacheOmitted || known("cached_tokens_details.cached_text_tokens")), UsageTokens{InputTokens: tool.TextInputTokens - tool.CachedTextTokens}},
		{"image_input", tool.ImageInputTokens - tool.CachedImageTokens, known("input_tokens", "input_tokens_details.image_tokens") && (cacheOmitted || known("cached_tokens_details.cached_image_tokens")), UsageTokens{InputTokens: tool.ImageInputTokens - tool.CachedImageTokens, ImageInputTokens: tool.ImageInputTokens - tool.CachedImageTokens}},
		{"text_output", tool.TextOutputTokens, known("output_tokens", "output_tokens_details.text_tokens"), UsageTokens{OutputTokens: tool.TextOutputTokens}},
		{"image_output", tool.ImageOutputTokens, known("output_tokens", "output_tokens_details.image_tokens"), UsageTokens{OutputTokens: tool.ImageOutputTokens, ImageOutputTokens: tool.ImageOutputTokens}},
		{"text_cache", tool.CachedTextTokens, known("input_tokens", "input_tokens_details.text_tokens") && (cacheOmitted || known("cached_tokens_details.cached_text_tokens")), UsageTokens{CacheReadTokens: tool.CachedTextTokens}},
		{"image_cache", tool.CachedImageTokens, known("input_tokens", "input_tokens_details.image_tokens") && (cacheOmitted || known("cached_tokens_details.cached_image_tokens")), UsageTokens{CacheReadTokens: tool.CachedImageTokens, ImageCacheReadTokens: tool.CachedImageTokens}},
	}
	total := &CostBreakdown{BillingMode: string(BillingModeToken)}
	details := make([]OpenAIConsumptionComponent, 0, len(components))
	for _, component := range components {
		detail := OpenAIConsumptionComponent{Kind: component.kind, Status: "usage_unknown"}
		if component.known {
			count := component.count
			detail.Tokens = &count
			if count == 0 {
				detail.Status = "complete"
			} else if !tool.Known("input_tokens") && !contextIndependent {
				detail.Status = "context_unknown"
			} else {
				componentInput := input
				componentInput.Tokens = component.tokens
				if tool.Known("input_tokens") {
					componentInput.Tokens.ContextTokens = &tool.InputTokens
				}
				cost, err := s.CalculateCostUnified(componentInput)
				if err != nil {
					if !errors.Is(err, ErrModelPricingUnavailable) {
						return nil, nil, err
					}
					detail.Status = "unpriced"
				} else {
					detail.Status, detail.CostUSD = "complete", cost.TotalCost
					addOpenAICost(total, cost)
				}
			}
		}
		details = append(details, detail)
	}
	return total, details, nil
}
