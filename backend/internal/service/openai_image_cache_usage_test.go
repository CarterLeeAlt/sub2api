//go:build unit

package service

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOpenAIImageCacheUsageSharedParsing(t *testing.T) {
	for _, tc := range []struct {
		name, details       string
		cached, imageCached int
	}{
		{"aggregate and split", `"cached_tokens":50,"cached_tokens_details":{"text_tokens":10,"image_tokens":40}`, 50, 40},
		{"split without aggregate", `"cached_tokens_details":{"text_tokens":10,"image_tokens":40}`, 50, 40},
		{"aggregate without split", `"cached_tokens":50`, 50, 0},
		{"explicit zero aggregate", `"cached_tokens":0,"cached_tokens_details":{"text_tokens":10,"image_tokens":40}`, 0, 0},
		{"explicit zero image", `"cached_tokens":50,"cached_tokens_details":{"text_tokens":10,"image_tokens":0}`, 50, 0},
		{"image only", `"cached_tokens_details":{"image_tokens":40}`, 40, 40},
		{"text only", `"cached_tokens_details":{"text_tokens":10}`, 10, 0},
		{"negative image", `"cached_tokens_details":{"image_tokens":-1,"text_tokens":10}`, 10, 0},
		{"fractional image", `"cached_tokens_details":{"image_tokens":1.5,"text_tokens":10}`, 10, 0},
		{"unbounded image", `"cached_tokens_details":{"image_tokens":1e999,"text_tokens":10}`, 10, 0},
		{"sum capped without overflow", `"cached_tokens_details":{"image_tokens":9223372036854775807,"text_tokens":9223372036854775807}`, 100, 80},
		{"image capped by total", `"cached_tokens":20,"cached_tokens_details":{"image_tokens":40}`, 20, 20},
		{"image capped by input", `"cached_tokens":100,"cached_tokens_details":{"image_tokens":100}`, 100, 80},
	} {
		for _, fields := range []struct{ input, detail string }{{"input_tokens", "input_tokens_details"}, {"prompt_tokens", "prompt_tokens_details"}} {
			t.Run(tc.name+"/"+fields.detail, func(t *testing.T) {
				body := []byte(fmt.Sprintf(`{"usage":{%q:100,%q:{"image_tokens":80,%s},"output_tokens":20,"output_tokens_details":{"image_tokens":20}}}`, fields.input, fields.detail, tc.details))
				common, ok := extractOpenAIUsageFromJSONBytes(body)
				require.True(t, ok)
				direct, ok := codexDirectImagesUsage(body)
				require.True(t, ok)
				require.Equal(t, tc.cached, common.CacheReadInputTokens)
				require.Equal(t, tc.imageCached, common.ImageCacheReadTokens)
				require.Equal(t, common, direct)
			})
		}
	}
}

func TestOpenAIImageCacheUsageForwardRoutesSamePrice(t *testing.T) {
	for _, aggregate := range []string{`"cached_tokens":50,`, "", `"cached_tokens":0,`} {
		usage := fmt.Sprintf(`{"input_tokens":100,"input_tokens_details":{"image_tokens":80,%s"cached_tokens_details":{"text_tokens":10,"image_tokens":40}},"output_tokens":20,"output_tokens_details":{"image_tokens":20}}`, aggregate)
		var expected *CostBreakdown
		for _, route := range []string{"native", "codex", "responses"} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/stream=%t", aggregate, route, stream), func(t *testing.T) {
					model := "gpt-image-2"
					if route == "responses" {
						model = "gpt-image-1"
					}
					request := []byte(fmt.Sprintf(`{"model":%q,"prompt":"draw","size":"1024x1024","stream":%t}`, model, stream))
					c, _ := newOpenAIImagesTestContext(t, request)
					payload := fmt.Sprintf(`{"data":[{"b64_json":"aGVsbG8="}],"usage":%s}`, usage)
					contentType := "application/json"
					if stream {
						contentType = "text/event-stream"
						payload = fmt.Sprintf("event: image_generation.completed\ndata: {\"type\":\"image_generation.completed\",\"b64_json\":\"aGVsbG8=\",\"usage\":%s}\n\n", usage)
					}
					if route == "responses" {
						contentType = "text/event-stream"
						payload = fmt.Sprintf("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"output\":[{\"type\":\"image_generation_call\",\"result\":\"aGVsbG8=\"}],\"usage\":%s}}\n\n", usage)
					}
					upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(payload))}}
					svc := newOpenAIImagesTestService(upstream)
					account := directImagesTestAccount()
					if route == "responses" {
						account.Type = AccountTypeSetupToken
					}
					if route == "native" {
						account.Type = AccountTypeAPIKey
						account.Credentials = map[string]any{"api_key": "sk-test", "base_url": "https://image-upstream.example/v1"}
					}
					parsed, err := svc.ParseOpenAIImagesRequest(c, request)
					require.NoError(t, err)
					result, err := svc.ForwardImages(t.Context(), c, account, request, parsed, "")
					require.NoError(t, err)
					require.Equal(t, 1, result.ImageCount)
					switch route {
					case "native":
						require.Equal(t, "/v1/images/generations", upstream.lastReq.URL.Path)
					case "codex":
						require.Equal(t, "/backend-api/codex/images/generations", upstream.lastReq.URL.Path)
					case "responses":
						require.Equal(t, "/backend-api/codex/responses", upstream.lastReq.URL.Path)
					}
					cached, imageCached := 50, 40
					if strings.Contains(aggregate, ":0") {
						cached, imageCached = 0, 0
					}
					require.Equal(t, cached, result.Usage.CacheReadInputTokens)
					require.Equal(t, imageCached, result.Usage.ImageCacheReadTokens)
					price := &ModelPricing{InputPricePerToken: 1e-6, ImageInputPricePerToken: 2e-6, OutputPricePerToken: 1e-6, ImageOutputPricePerToken: 3e-6, CacheReadPricePerToken: 0.5e-6, ImageCacheReadPricePerToken: 0.25e-6}
					billing := &BillingService{}
					cost, err := billing.CalculateCostUnified(CostInput{Model: model, Tokens: result.Usage.billingUsageTokens(), RateMultiplier: 1, Resolver: &ModelPricingResolver{}, Resolved: &ResolvedPricing{Mode: BillingModeToken, Source: PricingSourceChannel, BasePricing: price}})
					require.NoError(t, err)
					wantCost := 165e-6
					if cached == 0 {
						wantCost = 240e-6
					}
					require.InDelta(t, wantCost, cost.TotalCost, 1e-12)
					if expected == nil {
						expected = cost
					}
					require.Equal(t, expected, cost, "identical reported usage and price cards must cost the same on every route")
				})
			}
		}
	}
}
