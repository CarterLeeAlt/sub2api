//go:build unit

package service

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOpenAIAccountImageBillingPriority(t *testing.T) {
	billing, ctx := consumptionPriceFixture(t)
	for _, source := range []string{"", PricingSourceGroup, PricingSourceChannel} {
		for _, cardMode := range []BillingMode{BillingModeToken, BillingModeImage, BillingModePerRequest} {
			if source == "" && cardMode != BillingModeToken {
				continue
			}
			for _, mode := range []OpenAIImageBillingMode{OpenAIImageBillingModeInherit, OpenAIImageBillingModePerImage, OpenAIImageBillingModeToken} {
				for _, mixed := range []bool{false, true} {
					for _, groupCount := range []bool{false, true} {
						for _, count := range []int{0, 2} {
							name := fmt.Sprintf("%s/%s/%s/mixed=%t/group_count=%t/count=%d", source, cardMode, mode, mixed, groupCount, count)
							t.Run(name, func(t *testing.T) {
								gateway := &OpenAIGatewayService{billingService: billing, resolver: NewModelPricingResolver(nil, billing)}
								key := &APIKey{Group: &Group{ID: 1, Platform: PlatformOpenAI, Hydrated: true, ImageCountBilling: groupCount}}
								if source != "" {
									gateway, key = newResponsesImagePricingBilling(t, source, []ChannelModelPricing{{Platform: PlatformOpenAI, Models: []string{"gpt-image-2"}, BillingMode: cardMode, PerRequestPrice: testPtrFloat64(.25)}}, groupCount)
									gateway.billingService = billing
									gateway.resolver = NewModelPricingResolver(gateway.channelService, billing)
								}
								result := &OpenAIForwardResult{Model: "gpt-image-2", ImageEndpoint: !mixed, ImageCount: count, ImageOutputObserved: true,
									ImageSize: "1K", UsageMemberIdentity: "member", UsageCompletedAt: time.Now(),
									Usage: OpenAIUsage{InputTokens: 100, ImageInputTokens: 80, OutputTokens: 600, ImageOutputTokens: 600}}
								mainCost := 0.0
								toolTokenCost := 0.0
								if mixed {
									result.Model, result.ImageToolModel = "gpt-6-astra", "gpt-image-2"
									usage, ok := extractOpenAIUsageFromJSONBytes([]byte(`{"usage":{"input_tokens":100,"output_tokens":20},"tool_usage":{"image_gen":{"input_tokens":1000,"input_tokens_details":{"text_tokens":200,"image_tokens":800},"output_tokens":600,"output_tokens_details":{"text_tokens":0,"image_tokens":600},"cached_tokens":0}}}`))
									require.True(t, ok)
									result.Usage = usage
									main, err := billing.CalculateCostUnified(CostInput{Ctx: ctx, Model: result.Model, Tokens: usage.billingUsageTokens(), RateMultiplier: 1})
									require.NoError(t, err)
									mainCost = main.TotalCost
									tool, _, err := billing.calculateOpenAIImageToolCost(CostInput{Ctx: ctx, Model: result.ImageToolModel, RateMultiplier: 1}, usage.ImageTool)
									require.NoError(t, err)
									toolTokenCost = tool.TotalCost
								} else {
									cost, err := billing.CalculateCostUnified(CostInput{Ctx: ctx, Model: result.Model, Tokens: result.Usage.billingUsageTokens(), RateMultiplier: 1})
									require.NoError(t, err)
									toolTokenCost = cost.TotalCost
								}
								cost, err := gateway.calculateOpenAIRecordUsageCost(ctx, result, key, []string{result.Model}, 3, 2, 1, 1,
									result.Usage.billingUsageTokens(), "", nil, false, time.Now(), mode)
								require.NoError(t, err)
								var perImage bool
								switch mode {
								case OpenAIImageBillingModePerImage:
									perImage = true
								case OpenAIImageBillingModeToken:
									perImage = false
								default:
									if !mixed && groupCount {
										perImage = true
									} else if source != "" {
										perImage = cardMode != BillingModeToken
									} else {
										perImage = true
									}
								}
								imageCost := toolTokenCost
								imageMultiplier := 3.0
								if perImage {
									imageMultiplier = 2
									if source != "" && cardMode != BillingModeToken {
										imageCost = float64(count) * .25
									} else {
										imageCost = billing.CalculateImageCost("gpt-image-2", "1K", count, nil, 1).TotalCost
									}
								}
								require.InDelta(t, mainCost+imageCost, cost.TotalCost, 1e-10)
								require.InDelta(t, mainCost*3+imageCost*imageMultiplier, cost.ActualCost, 1e-10)
								entry := gateway.prepareOpenAIConsumption(ctx, result, &Account{Platform: PlatformOpenAI, Extra: map[string]any{openAIImageBillingModeKey: string(mode)}})
								require.InDelta(t, mainCost+toolTokenCost, entry.CostUSD, 1e-8, "official token valuation is independent of sale mode and count")
							})
						}
					}
				}
			}
		}
	}
}

func TestOpenAIUsageLongContextAccountAndOfficialLedger(t *testing.T) {
	for _, groupEnabled := range []bool{false, true} {
		for _, enabled := range []bool{false, true} {
			for _, shadow := range []bool{false, true} {
				t.Run(fmt.Sprintf("group=%t/account=%t/shadow=%t", groupEnabled, enabled, shadow), func(t *testing.T) {
					logs, charges := &openAIRecordUsageLogRepoStub{inserted: true}, &openAIRecordUsageBillingRepoStub{}
					gateway := newOpenAIRecordUsageServiceWithBillingRepoForTest(logs, charges, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
					gateway.billingService, _ = consumptionPriceFixture(t)
					key := openAIRecordUsageAPIKeyWithGroup(gateway, 1, groupEnabled)
					key.Group.RateMultiplier, key.GroupID = 1, &key.Group.ID
					account := &Account{ID: 4, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: map[string]any{openAILongContextBillingEnabledKey: enabled}}
					if shadow {
						gateway.accountRepo = &openAIRecordUsageAccountRepoStub{account: account}
						account = &Account{ID: 5, Platform: PlatformOpenAI, Type: AccountTypeOAuth, ParentAccountID: &account.ID, QuotaDimension: QuotaDimensionSpark, Extra: map[string]any{openAILongContextBillingEnabledKey: !enabled}}
					}
					err := gateway.RecordUsage(t.Context(), &OpenAIRecordUsageInput{APIKey: key, Account: account, User: &User{ID: 7}, Result: &OpenAIForwardResult{
						RequestID: "long", Model: "gpt-6-astra", Usage: OpenAIUsage{InputTokens: 300000, OutputTokens: 100},
						UsageCompletedAt: time.Now(), UsageMemberIdentity: "member",
					}})
					require.NoError(t, err)
					require.Equal(t, enabled, logs.lastLog.LongContextBillingApplied)
					require.Nil(t, logs.lastLog.AccountStatsCost, "no channel leaves account cost on total_cost * account_rate_multiplier")
					require.InDelta(t, logs.lastLog.TotalCost, logs.lastLog.ActualCost, 1e-12)
					require.InDelta(t, logs.lastLog.TotalCost, charges.lastCmd.OpenAIConsumption.CostUSD, 1e-8)
				})
			}
		}
	}
}

func TestOpenAIUsageImageModeUsesCredentialAccount(t *testing.T) {
	for _, mode := range []string{"per_image", "token"} {
		logs := &openAIRecordUsageLogRepoStub{inserted: true}
		gateway := newOpenAIRecordUsageServiceForTest(logs, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
		parent := &Account{ID: 4, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: map[string]any{openAIImageBillingModeKey: mode}}
		gateway.accountRepo = &openAIRecordUsageAccountRepoStub{account: parent}
		prepared, err := gateway.prepareUsage(t.Context(), &OpenAIRecordUsageInput{APIKey: &APIKey{}, User: &User{},
			Account: &Account{ID: 5, Platform: PlatformOpenAI, Type: AccountTypeOAuth, ParentAccountID: &parent.ID, QuotaDimension: QuotaDimensionSpark},
			Result:  &OpenAIForwardResult{Model: "gpt-image-2", ImageEndpoint: true, ImageCount: 1, Usage: OpenAIUsage{InputTokens: 100, OutputTokens: 600, ImageOutputTokens: 600}},
		})
		require.NoError(t, err)
		wantMode := string(BillingModeImage)
		if mode == "token" {
			wantMode = string(BillingModeToken)
		}
		require.Equal(t, wantMode, *prepared.log.BillingMode)
	}
}
