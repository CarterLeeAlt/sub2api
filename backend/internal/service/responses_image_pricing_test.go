//go:build unit

package service

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// Exercise the actual HTTP Forward result, including its model choice and
// delivery facts, before computing the bill. The transport is local to the test.
func forwardResponsesImagePricing(t *testing.T, passthrough, stream bool, output string, failWrite bool) (*OpenAIForwardResult, *Account) {
	t.Helper()
	items := "[]"
	if output == "complete" {
		items = `[{"id":"img_1","type":"image_generation_call","status":"completed","result":"image-one","size":"1024x1024"},{"id":"img_2","type":"image_generation_call","status":"completed","result":"image-two","size":"1024x1024"}]`
	}
	body := fmt.Sprintf(`{"id":"resp_image_pricing","object":"response","model":"gpt-5.4","status":"completed","output":%s,"usage":{"input_tokens":4,"output_tokens":8}}`, items)
	contentType := "application/json"
	if stream {
		body = "data: {\"type\":\"response.completed\",\"response\":" + body + "}\n\n"
		if output == "partial" {
			body = "data: {\"type\":\"response.image_generation_call.partial_image\",\"partial_image_b64\":\"preview\"}\n\n" + body
		}
		contentType = "text/event-stream"
	}
	upstream := &httpUpstreamRecorder{onRequest: func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	}}
	gateway := newOpenAIImageGenerationControlTestService(upstream)
	c, _ := newOpenAIImageGenerationControlTestContext(true, "responses-image-pricing-test")
	writerContext, _ := gin.CreateTestContext(&responsesImageDeliveryWriter{ResponseRecorder: httptest.NewRecorder(), failWrite: failWrite})
	c.Writer = writerContext.Writer
	account := newOpenAIImageGenerationControlTestAccount()
	account.Extra = map[string]any{"openai_passthrough": passthrough}
	request := []byte(fmt.Sprintf(`{"model":"gpt-5.4","input":"draw an image","tools":[{"type":"image_generation","model":"gpt-image-2","size":"1024x1024"}],"stream":%t}`, stream))
	result, err := gateway.Forward(t.Context(), c, account, request)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, upstream.lastReq)
	require.False(t, result.ImageEndpoint, "declaring an image tool cannot turn Responses into the Images endpoint")
	require.Equal(t, output == "complete", result.ImageOutputObserved)
	require.Equal(t, 4, result.Usage.InputTokens)
	require.Equal(t, 8, result.Usage.OutputTokens)
	wantCount := 0
	if output == "complete" && !failWrite {
		wantCount = 2
	}
	require.Equal(t, wantCount, result.ImageCount)
	return result, account
}

func newResponsesImagePricingBilling(t *testing.T, source string, cards []ChannelModelPricing, forceImageCount bool) (*OpenAIGatewayService, *APIKey) {
	t.Helper()
	billing := newOpenAIRecordUsageServiceForTest(&openAIRecordUsageLogRepoStub{}, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
	group := &Group{ID: 4242, Platform: PlatformOpenAI, Hydrated: true, Status: StatusActive,
		RateMultiplier: 1, ImageRateMultiplier: 1, ImageCountBilling: forceImageCount}
	if source == PricingSourceGroup {
		group.ModelPricing = cards
	} else {
		channel := Channel{ID: 71, Status: StatusActive, GroupIDs: []int64{group.ID}, ModelPricing: cards}
		billing.channelService = newTestChannelService(makeStandardRepo(channel, map[int64]string{group.ID: PlatformOpenAI}))
	}
	billing.resolver = NewModelPricingResolver(billing.channelService, billing.billingService)
	apiKey := &APIKey{ID: 7, GroupID: &group.ID, Group: group}
	for _, card := range cards {
		for _, model := range card.Models {
			resolved := billing.resolveOpenAIChannelPricing(t.Context(), model, apiKey)
			require.NotNil(t, resolved)
			require.Equal(t, source, resolved.Source, "exercise the requested pricing source")
			require.Equal(t, card.BillingMode, resolved.Mode)
		}
	}
	return billing, apiKey
}

func TestResponsesImagePricingActualDeliveredCount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, source := range []string{PricingSourceGroup, PricingSourceChannel} {
		for _, mode := range []BillingMode{BillingModeImage, BillingModeToken, BillingModePerRequest} {
			for _, forceImageCount := range []bool{false, true} {
				for _, passthrough := range []bool{false, true} {
					for _, stream := range []bool{false, true} {
						for _, outcome := range []struct {
							name      string
							output    string
							failWrite bool
						}{
							{name: "empty", output: "empty"},
							{name: "partial", output: "partial"},
							{name: "delivered", output: "complete"},
							{name: "zero_delivery", output: "complete", failWrite: true},
						} {
							if outcome.output == "partial" && !stream {
								continue // Partial previews are SSE events.
							}
							name := fmt.Sprintf("%s/%s/force=%t/passthrough=%t/stream=%t/%s", source, mode, forceImageCount, passthrough, stream, outcome.name)
							t.Run(name, func(t *testing.T) {
								result, account := forwardResponsesImagePricing(t, passthrough, stream, outcome.output, outcome.failWrite)
								cards := []ChannelModelPricing{{Platform: PlatformOpenAI, Models: []string{"gpt-5.4", "gpt-image-2"}, BillingMode: mode,
									PerRequestPrice: testPtrFloat64(0.25), InputPrice: testPtrFloat64(0.001), OutputPrice: testPtrFloat64(0.002)}}
								billing, apiKey := newResponsesImagePricingBilling(t, source, cards, forceImageCount)
								if mode == BillingModeToken && forceImageCount {
									apiKey.Group.ImagePrice1K = testPtrFloat64(9)
								}
								prepared, err := billing.prepareUsage(t.Context(), &OpenAIRecordUsageInput{Result: result, User: &User{ID: 9}, Account: account, APIKey: apiKey})
								require.NoError(t, err)
								want := float64(result.ImageCount) * 0.25
								if mode == BillingModeToken {
									want = 4*0.001 + 8*0.002
								} else if mode == BillingModePerRequest && !result.ImageOutputObserved {
									want = 0.25 // Ordinary per-request cards retain their request fee.
								}
								require.InDelta(t, want, prepared.log.ActualCost, 1e-12)
								require.Equal(t, 4, prepared.log.InputTokens)
								require.Equal(t, 8, prepared.log.OutputTokens)
								require.Equal(t, result.ImageCount, prepared.log.ImageCount)
							})
						}
					}
				}
			}
		}
	}
}

func TestResponsesImagePricingFallbackCardKeepsZeroCount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, source := range []string{PricingSourceGroup, PricingSourceChannel} {
		for _, passthrough := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/passthrough=%t", source, passthrough), func(t *testing.T) {
				result, account := forwardResponsesImagePricing(t, passthrough, false, "empty", false)
				cards := []ChannelModelPricing{{Platform: PlatformOpenAI, Models: []string{"gpt-5.4"}, BillingMode: BillingModeImage, PerRequestPrice: testPtrFloat64(0.25)}}
				billing, apiKey := newResponsesImagePricingBilling(t, source, cards, false)
				prepared, err := billing.prepareUsage(t.Context(), &OpenAIRecordUsageInput{
					Result: result, User: &User{ID: 9}, Account: account, APIKey: apiKey,
					ChannelUsageFields: ChannelUsageFields{BillingModelSource: BillingModelSourceRequested, OriginalModel: "unpriced-client-alias-no-base-price"},
				})
				require.NoError(t, err)
				require.Zero(t, prepared.log.ActualCost, "a fallback image card also uses zero delivered images")
				require.Equal(t, string(BillingModeImage), prepared.billing.Cost.BillingMode)
			})
		}
	}
}

func TestResponsesImagePricingResponseModelKeepsObservedImage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, source := range []string{PricingSourceGroup, PricingSourceChannel} {
		for _, forceImageCount := range []bool{false, true} {
			for _, passthrough := range []bool{false, true} {
				for _, stream := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/force=%t/passthrough=%t/stream=%t", source, forceImageCount, passthrough, stream), func(t *testing.T) {
						for _, failWrite := range []bool{false, true} {
							result, account := forwardResponsesImagePricing(t, passthrough, stream, "complete", failWrite)
							require.Equal(t, "gpt-image-2", result.BillingModel)
							require.Equal(t, "gpt-5.4", result.UpstreamResponseModel)
							cards := []ChannelModelPricing{
								{Platform: PlatformOpenAI, Models: []string{"gpt-image-2"}, BillingMode: BillingModeToken, InputPrice: testPtrFloat64(0.001), OutputPrice: testPtrFloat64(0.002)},
								{Platform: PlatformOpenAI, Models: []string{"gpt-5.4"}, BillingMode: BillingModeToken, InputPrice: testPtrFloat64(0.0001), OutputPrice: testPtrFloat64(0.0002)},
							}
							billing, apiKey := newResponsesImagePricingBilling(t, source, cards, forceImageCount)
							apiKey.Group.ImagePrice1K = testPtrFloat64(9)
							prepared, err := billing.prepareUsage(t.Context(), &OpenAIRecordUsageInput{
								Result: result, User: &User{ID: 9}, Account: account, APIKey: apiKey,
								ChannelUsageFields: ChannelUsageFields{BillingModelSource: BillingModelSourceResponse},
							})
							require.NoError(t, err)
							require.InDelta(t, 0.02, prepared.log.ActualCost, 1e-12, "failWrite=%t: delivery cannot change the token pricing model", failWrite)
							require.Equal(t, string(BillingModeToken), prepared.billing.Cost.BillingMode)
						}
					})
				}
			}
		}
	}
}
