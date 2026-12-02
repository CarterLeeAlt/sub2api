package service

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
)

// OpenAIConsumption is frozen alongside the settlement command. It contains no
// request content, images or credentials. Costs are official API-equivalent USD.
type OpenAIConsumption struct {
	InvocationID   string                  `json:"invocation_id,omitempty"`
	MemberIdentity string                  `json:"member_identity"`
	Pool           string                  `json:"pool"`
	CompletedAt    time.Time               `json:"completed_at"`
	PricingAt      time.Time               `json:"pricing_at"`
	Endpoint       string                  `json:"endpoint"`
	Status         string                  `json:"status"`
	CostUSD        float64                 `json:"cost_usd"`
	Parts          []OpenAIConsumptionPart `json:"parts"`
}

func (s *OpenAIGatewayService) openAIConsumptionHooks(ctx context.Context, account *Account, hooks *OpenAIWSIngressHooks) (context.Context, *OpenAIWSIngressHooks, func(), error) {
	if account == nil || !account.IsOpenAI() {
		return ctx, hooks, func() {}, nil
	}
	credential, err := resolveCredentialAccount(ctx, s.accountRepo, account)
	if err != nil {
		return ctx, nil, nil, err
	}
	ctx, release, err := s.openAIConsumptionContext(ctx, account)
	if err != nil {
		return ctx, nil, nil, err
	}
	next := OpenAIWSIngressHooks{}
	if hooks != nil {
		next = *hooks
	}
	type turnPrice struct {
		at       time.Time
		snapshot *OpenAIPriceSnapshot
		id       string
	}
	var mu sync.Mutex
	identity := OpenAIConsumptionIdentity(credential)
	started := time.Now()
	firstID, err := s.beginOpenAIConsumption(ctx, account, identity, started)
	if err != nil {
		release()
		return ctx, nil, nil, err
	}
	firstSnapshot, firstCapturedAt := s.billingService.OpenAIPriceSnapshot(), time.Now()
	prices := map[int]turnPrice{1: {at: firstCapturedAt, snapshot: firstSnapshot, id: firstID}}
	before := next.BeforeTurn
	next.BeforeTurn = func(turn int) error {
		mu.Lock()
		if _, ok := prices[turn]; !ok {
			at := time.Now()
			id, err := s.beginOpenAIConsumption(ctx, account, identity, at)
			if err != nil {
				mu.Unlock()
				return err
			}
			prices[turn] = turnPrice{at: at, snapshot: s.billingService.OpenAIPriceSnapshot(), id: id}
		}
		mu.Unlock()
		if before != nil {
			if err := before(turn); err != nil {
				mu.Lock()
				price := prices[turn]
				delete(prices, turn)
				mu.Unlock()
				s.finishOpenAIConsumption(price.id, nil, false)
				return err
			}
		}
		mu.Lock()
		if price, ok := prices[turn]; ok {
			price.snapshot, price.at = s.billingService.OpenAIPriceSnapshot(), time.Now()
			prices[turn] = price
		}
		mu.Unlock()
		return nil
	}
	after := next.AfterTurn
	next.AfterTurn = func(turn int, result *OpenAIForwardResult, turnErr error) {
		mu.Lock()
		price, ok := prices[turn]
		delete(prices, turn)
		mu.Unlock()
		if result != nil && ok {
			result.PriceSnapshot, result.PriceCapturedAt = price.snapshot, price.at
			result.UsageMemberIdentity = identity
			if result.UsageCompletedAt.IsZero() {
				result.UsageCompletedAt = time.Now()
				result.UsageCompletionUnknown = true
			}
			if result.UpstreamEndpoint == "" {
				result.UpstreamEndpoint = "/v1/responses"
			}
		}
		if ok {
			s.finishOpenAIConsumption(price.id, result, true, credential)
		}
		if after != nil {
			after(turn, result, turnErr)
		}
	}
	return ctx, &next, func() {
		defer release()
		mu.Lock()
		pending := prices
		prices = map[int]turnPrice{}
		mu.Unlock()
		for _, price := range pending {
			s.finishOpenAIConsumption(price.id, nil, true)
		}
	}, nil
}

type OpenAIConsumptionPart struct {
	Source            string                       `json:"source"`
	Model             string                       `json:"model"`
	ServiceTier       string                       `json:"service_tier"`
	Usage             OpenAIUsage                  `json:"usage"`
	Price             *PlatformModelPrice          `json:"price,omitempty"`
	PriceVersion      string                       `json:"price_version"`
	LongContextExempt bool                         `json:"long_context_exempt,omitempty"`
	Status            string                       `json:"status"`
	CostUSD           float64                      `json:"cost_usd"`
	ToolUsage         *openai.ImageToolUsage       `json:"tool_usage,omitempty"`
	Components        []OpenAIConsumptionComponent `json:"components,omitempty"`
}

// OfficialConsumptionStats describes the retained, priced portion only. Missing
// requests and the first recorded time are shown alongside the amount.
type OfficialConsumptionStats struct {
	CostUSD            float64    `json:"cost_usd"`
	Requests           int64      `json:"requests"`
	IncompleteRequests int64      `json:"incomplete_requests"`
	FirstCompletedAt   *time.Time `json:"first_completed_at"`
	LastCompletedAt    *time.Time `json:"last_completed_at"`
	Error              string     `json:"error,omitempty"`
}

type openAIConsumptionStatsReader interface {
	GetOpenAIConsumptionStats(context.Context, int64) (*OfficialConsumptionStats, error)
}

func meteredOpenAIHTTPFailure(account *Account, response *http.Response, body []byte, model string) *OpenAIForwardResult {
	if account == nil || !account.IsOpenAI() {
		return nil
	}
	usage, _ := extractOpenAIUsageFromJSONBytes(body)
	if !openAIUsageHasTokens(&usage) {
		return nil
	}
	observer := &upstreamResponseModelObserver{}
	observer.ObserveOpenAI(body, "response.failed")
	return &OpenAIForwardResult{RequestID: response.Header.Get("x-request-id"), Usage: usage, Model: model, UpstreamModel: model, UpstreamHeaders: response.Header, ResponseHeaders: response.Header.Clone(), UpstreamTerminalEvent: "response.failed", UpstreamResponseModel: observer.Model(), UpstreamResponseServiceTier: observer.ServiceTier(), UsageCompletedAt: time.Now()}
}

// A workspace alone is not a member identity. Incomplete identities remain
// unassigned rather than merging unrelated members' consumption.
func OpenAIConsumptionIdentity(account *Account) string {
	if account == nil || !account.IsOpenAI() {
		return ""
	}
	var identity string
	if account.IsOpenAIOAuthLike() {
		workspace, member := account.GetChatGPTAccountID(), account.GetCredential("chatgpt_user_id")
		if workspace != "" && member != "" {
			identity = fmt.Sprintf("chatgpt:%t:%s:user:%s", account.IsChatGPTAccountFedRAMP(), workspace, member)
		}
	} else if account.Type == AccountTypeAPIKey && account.GetCredential("api_key") != "" {
		identity = "api:" + account.GetCredential("base_url") + ":" + account.GetCredential("api_key")
	}
	if identity == "" {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(identity)))
}

func (s *OpenAIGatewayService) prepareOpenAIConsumption(ctx context.Context, result *OpenAIForwardResult, billingAccounts ...*Account) *OpenAIConsumption {
	var billingAccount *Account
	if len(billingAccounts) > 0 {
		billingAccount = billingAccounts[0]
	}
	longContextEnabled := openAILongContextBillingGate(billingAccount)
	modelLongContextExempt := openAISubscriptionLongContextExempt(billingAccount, result)
	selection, ok := upstreamPricingContext(ctx)
	if result.PriceSnapshot != nil && !result.PriceCapturedAt.IsZero() {
		endpoint := result.UpstreamEndpoint
		if endpoint == "" && ok {
			endpoint = selection.endpoint
		}
		selection = upstreamPriceContext{platform: PlatformOpenAI, endpoint: endpoint, at: result.PriceCapturedAt, snapshot: result.PriceSnapshot}
		ok = true
	}
	if !ok {
		return nil
	}
	// Official valuation carries only its frozen price selection. Sales group,
	// resolver and time overrides are never inputs to this independent cost.
	ctx = withUpstreamPriceContext(context.Background(), PlatformOpenAI, selection.endpoint, selection.at, selection.snapshot)
	model := upstreamSentModel(result.Model, result.UpstreamModel)
	if result.UsageModel != "" {
		model = result.UsageModel
	}
	if result.UpstreamResponseModel != "" && !result.UpstreamResponseModelConflict {
		model = result.UpstreamResponseModel
	}
	tier := openAIConsumptionServiceTier(billingAccount, optionalStringValue(result.ServiceTier), result.UpstreamResponseServiceTier)
	entry := &OpenAIConsumption{InvocationID: result.UsageInvocationID, MemberIdentity: result.UsageMemberIdentity, Pool: "main", CompletedAt: result.UsageCompletedAt, PricingAt: selection.at, Endpoint: selection.endpoint, Status: "complete"}
	if isCodexSparkModel(model) {
		entry.Pool = "spark"
	}
	if entry.CompletedAt.IsZero() {
		entry.CompletedAt = time.Now()
		entry.Status = "completion_time_unknown"
	}
	if result.UsageCompletionUnknown {
		entry.Status = "completion_time_unknown"
	}
	if entry.MemberIdentity == "" {
		entry.Status = "member_unknown"
	}
	appendPart := func(source, model, tier string, usage OpenAIUsage, status string) {
		usage.ImageTool = nil
		if usage.Quality != "" {
			status = usage.Quality
		}
		if usage.InputTokens < 0 || usage.OutputTokens < 0 || usage.CacheReadInputTokens < 0 || usage.CacheCreationInputTokens < 0 || usage.ImageInputTokens < 0 || usage.ImageOutputTokens < 0 || usage.CacheReadInputTokens > usage.InputTokens || usage.CacheCreationInputTokens > usage.InputTokens-usage.CacheReadInputTokens || usage.ImageInputTokens > usage.InputTokens || usage.ImageOutputTokens > usage.OutputTokens {
			status = "usage_invalid"
		}
		price := selection.snapshot.Model(model)
		selected := price.rate(tier, "text", usage.InputTokens, selection.at)
		longContextExempt := selected != nil && selected.Context == "long" && ((longContextEnabled != nil && !*longContextEnabled) || modelLongContextExempt)
		part := OpenAIConsumptionPart{Source: source, Model: model, ServiceTier: officialPriceTier(tier), Usage: usage, Price: &price, PriceVersion: price.Version, LongContextExempt: longContextExempt, Status: status}
		if part.Status == "complete" {
			if price.Source == "unpriced" {
				part.Status = "unpriced"
			} else if !openAIUsageHasTokens(&usage) {
				part.Status = "usage_missing"
			} else {
				cost, err := s.billingService.CalculateCostUnified(CostInput{Ctx: ctx, Model: model, Tokens: usage.billingUsageTokens(), ServiceTier: tier, RateMultiplier: 1, PricingAt: selection.at, LongContextBillingEnabled: longContextEnabled, DisableModelLongContextPricing: modelLongContextExempt})
				if err != nil {
					part.Status = "unpriced"
				} else {
					part.CostUSD = QuantizeUsageBillingAmount(cost.TotalCost)
				}
			}
		}
		if part.Status != "complete" {
			entry.Status = "incomplete"
		}
		entry.CostUSD += part.CostUSD
		entry.Parts = append(entry.Parts, part)
	}
	appendPart("model", model, tier, result.Usage, "complete")
	if tool := result.Usage.ImageTool; tool != nil && (tool.InputTokens > 0 || tool.OutputTokens > 0 || result.ImageOutputObserved || result.ImageCount > 0) {
		frozenTool := *tool
		frozenTool.Fields = maps.Clone(tool.Fields)
		tool = &frozenTool
		usage := openAIImageToolUsageSummary(tool)
		toolModel := openAIImageToolModel(result)
		knownModel := strings.HasPrefix(toolModel, "gpt-image-")
		if !knownModel {
			toolModel = ""
		}
		price := selection.snapshot.Model(toolModel)
		part := OpenAIConsumptionPart{Source: "image_gen", Model: toolModel, ServiceTier: "standard", Usage: usage, ToolUsage: tool, Price: &price, PriceVersion: price.Version, Status: "complete"}
		if !knownModel {
			part.Status = "tool_model_unknown"
		} else {
			cost, components, err := s.billingService.calculateOpenAIImageToolCost(CostInput{Ctx: ctx, Model: toolModel, ServiceTier: "standard", RateMultiplier: 1, PricingAt: selection.at}, tool)
			part.Components = components
			if err != nil {
				part.Status = "pricing_error"
			} else {
				part.CostUSD = QuantizeUsageBillingAmount(cost.TotalCost)
				part.Status = openAIImageToolPartStatus(tool, components)
			}
		}
		if part.Status != "complete" {
			entry.Status = "incomplete"
		}
		entry.CostUSD += part.CostUSD
		entry.Parts = append(entry.Parts, part)
	}
	return entry
}
