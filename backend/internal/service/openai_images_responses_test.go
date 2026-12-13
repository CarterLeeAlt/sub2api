package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// forwardOpenAIImagesOAuth (non-direct branch) must turn a failed dynamic
// main-model resolution into an account-level failover signal. A plain error
// would bypass both OpenAIImagesUpstreamError and UpstreamFailoverError
// handling in the handler and surface a hard 502 without switching accounts.
func TestOAuthImagesDoNotRequireResponsesMainModel(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// Manifest parses fine but exposes no API-supported image-capable model,
	// which makes resolveOpenAIImagesResponsesMainModel return an error.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"models":[{"slug":"gpt-5.5-text-only","supported_in_api":true,"priority":1,"input_modalities":["text"]}]}`))
	}))
	defer server.Close()

	originalURL := chatgptCodexModelsURL
	chatgptCodexModelsURL = server.URL
	defer func() { chatgptCodexModelsURL = originalURL }()

	upstream := &httpUpstreamRecorder{resp: openAIImagesJSONResponse()}
	svc := newOpenAIImagesTestService(upstream)
	account := &Account{
		ID:       771001,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"access_token":       "oauth-access-token",
			"chatgpt_account_id": "acc-771001",
		},
	}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)

	// Exact image requests do not depend on the manifest containing a text driver.
	result, err := svc.forwardOpenAIImagesOAuth(context.Background(), c, account, &OpenAIImagesRequest{
		Endpoint: "/v1/images/generations",
		Model:    "gpt-image-1",
		Prompt:   "draw a cat",
		N:        1,
	}, "")
	require.NoError(t, err)
	require.Equal(t, "gpt-image-1", result.UpstreamModel)
	require.Equal(t, "/backend-api/codex/images/generations", upstream.lastReq.URL.Path)
}

// Hosted tool usage has independent input/cache counters. Earlier base-model
// cache details survive, without being attributed to the image tool.
func TestParseOpenAIImagesSSEUsageBytesPreservesCacheDetailsWithToolUsage(t *testing.T) {
	svc := &OpenAIGatewayService{}
	usage := OpenAIUsage{
		CacheReadInputTokens:     300,
		ImageCacheReadTokens:     120,
		CacheCreationInputTokens: 7,
	}
	data := []byte(`{"type":"response.completed","response":{"tool_usage":{"image_gen":{"input_tokens":50,"output_tokens":4096,"input_tokens_details":{"image_tokens":30},"output_tokens_details":{"image_tokens":4096}}}}}`)

	svc.parseOpenAIImagesSSEUsageBytes(data, &usage)

	require.Zero(t, usage.InputTokens)
	require.Zero(t, usage.OutputTokens)
	require.NotNil(t, usage.ImageTool)
	require.Equal(t, 50, usage.ImageTool.InputTokens)
	require.Equal(t, 30, usage.ImageTool.ImageInputTokens)
	require.Equal(t, 4096, usage.ImageTool.OutputTokens)
	require.Equal(t, 4096, usage.ImageTool.ImageOutputTokens)
	require.False(t, usage.ImageTool.CacheKnown)
	// Cache details parsed earlier survive the completed frame.
	require.Equal(t, 300, usage.CacheReadInputTokens)
	require.Equal(t, 120, usage.ImageCacheReadTokens)
	require.Equal(t, 7, usage.CacheCreationInputTokens)
}

func TestParseOpenAIImagesSSEUsageBytesWithoutToolUsageKeepsParsedUsage(t *testing.T) {
	svc := &OpenAIGatewayService{}
	usage := OpenAIUsage{InputTokens: 11, OutputTokens: 22, CacheReadInputTokens: 33}
	// No response.usage and no tool_usage.image_gen: nothing may overwrite the
	// usage accumulated from earlier SSE frames.
	data := []byte(`{"type":"response.completed","response":{"tool_usage":{"other_tool":{"input_tokens":1}}}}`)

	svc.parseOpenAIImagesSSEUsageBytes(data, &usage)

	require.Equal(t, 11, usage.InputTokens)
	require.Equal(t, 22, usage.OutputTokens)
	require.Equal(t, 33, usage.CacheReadInputTokens)
}

// Model text and diagnostic snippets can carry multi-byte UTF-8; truncation
// must stay on rune boundaries so client-facing errors and ops logs never
// contain invalid bytes.
func TestExtractOpenAIImagesModelTextTruncatesOnRuneBoundary(t *testing.T) {
	payload := strings.Repeat("a", 599) + "汉"
	body := []byte(`{"type":"response.completed","response":{"output":[{"type":"message","content":[{"type":"output_text","text":"` + payload + `"}]}]}}`)

	truncated := extractOpenAIImagesModelText(body)
	require.True(t, utf8.ValidString(truncated), "must not end with a partial rune")
	require.Len(t, []rune(truncated), 599, "the rune spanning the byte limit must be dropped whole")
}

func TestSummarizeOpenAIImagesNoOutputBodyTruncatesOnRuneBoundary(t *testing.T) {
	body := []byte(strings.Repeat("a", 1023) + "汉汉汉")

	summary := summarizeOpenAIImagesNoOutputBody(body)

	require.Contains(t, summary, "...(truncated)")
	require.True(t, utf8.ValidString(summary), "ops summary must not end with a partial rune")
}

func TestOAuthImagesPrecheckUsesOfficialSnapshotAndAccountBillingMode(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const officialOnlyImage = "gpt-image-2.7-nova"
	const unpricedImage = "gpt-image-99-unpriced"

	textIn, imgIn, imgOut := 5.0, 8.0, 30.0
	snapshot := &OpenAIPriceSnapshot{
		models: map[string]PlatformModelPrice{
			officialOnlyImage: {
				Model:  officialOnlyImage,
				Kind:   "image",
				Source: "openai_official",
				Rates: []PlatformPriceRate{
					{Tier: "standard", Context: "all", Modality: "image", Input: &imgIn, Output: &imgOut},
					{Tier: "standard", Context: "all", Modality: "text", Input: &textIn},
				},
			},
		},
		builtin: builtinOpenAIPrices(),
		version: "test-official-image",
	}

	makeService := func(upstream HTTPUpstream) *OpenAIGatewayService {
		svc := newOpenAIImagesTestService(upstream)
		cfg := &config.Config{}
		pricingSvc := NewPricingService(&config.Config{Pricing: config.PricingConfig{DataDir: t.TempDir()}}, nil)
		pricingSvc.openAIPrices.models = snapshot.models
		pricingSvc.openAIPrices.snapshot.Version = snapshot.version
		svc.billingService = NewBillingService(cfg, pricingSvc)
		svc.resolver = NewModelPricingResolver(nil, svc.billingService)
		return svc
	}

	makeAccount := func(billingMode OpenAIImageBillingMode, models ...string) *Account {
		nativeImages := map[string]any{}
		for _, m := range models {
			nativeImages[m] = true
		}
		extra := map[string]any{}
		if billingMode != "" {
			extra["openai_image_billing_mode"] = string(billingMode)
		}
		account := &Account{
			ID:       771099,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Credentials: map[string]any{
				"access_token":       "oauth-access-token",
				"chatgpt_account_id": "acc-771099",
			},
			Extra: extra,
		}
		SetAccountModelCatalog(account, AccountModelCatalog{
			Source:       "upstream",
			Ready:        true,
			NativeImages: nativeImages,
		})
		return account
	}

	forward := func(t *testing.T, ctx context.Context, svc *OpenAIGatewayService, account *Account, key *APIKey, model, channelMappedModel string) (*OpenAIForwardResult, error) {
		t.Helper()
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
		if key != nil {
			c.Set("api_key", key)
		}
		return svc.forwardOpenAIImagesOAuth(ctx, c, account, &OpenAIImagesRequest{
			Endpoint: "/v1/images/generations",
			Model:    model,
			Prompt:   "draw",
			SizeTier: "1K",
			N:        1,
		}, channelMappedModel)
	}

	t.Run("allows_official_snapshot_only_image_model_without_group_override", func(t *testing.T) {
		for _, mode := range []OpenAIImageBillingMode{OpenAIImageBillingModeInherit, OpenAIImageBillingModeToken} {
			upstream := &httpUpstreamRecorder{resp: openAIImagesJSONResponse()}
			svc := makeService(upstream)
			require.False(t, svc.billingService.HasIdentifiedTokenPricing(officialOnlyImage))
			account := makeAccount(mode, officialOnlyImage)
			key := &APIKey{ID: 1, Group: &Group{ID: 1, RateMultiplier: 1.0}}
			res, err := forward(t, context.Background(), svc, account, key, officialOnlyImage, "")
			require.NoError(t, err, "mode=%s", mode)
			require.NotNil(t, upstream.lastReq, "request should have been forwarded for mode=%s", mode)
			if mode == OpenAIImageBillingModeToken {
				ctx := withUpstreamPriceContext(context.Background(), PlatformOpenAI, res.UpstreamEndpoint, time.Now(), snapshot)
				cost, usedModel, _, costErr := svc.calculateOpenAIRecordUsageCostWithSource(ctx, res, key, []string{officialOnlyImage}, 1, 1, 1, 1, res.Usage.billingUsageTokens(), "", nil, false, time.Now(), mode)
				require.NoError(t, costErr)
				require.Equal(t, officialOnlyImage, usedModel)
				require.Equal(t, string(BillingModeToken), cost.BillingMode)
				require.Greater(t, cost.ActualCost, 0.0, "forwarded token-mode image response must settle to a positive cost")
			}
		}
	})

	t.Run("blocks_unpriced_upstream_image_model_when_unconfigured", func(t *testing.T) {
		upstream := &httpUpstreamRecorder{resp: openAIImagesJSONResponse()}
		svc := makeService(upstream)
		account := makeAccount(OpenAIImageBillingModeInherit, unpricedImage)
		key := &APIKey{ID: 1, Group: &Group{ID: 1}}
		_, err := forward(t, context.Background(), svc, account, key, unpricedImage, "")
		require.ErrorContains(t, err, `configure image pricing for "gpt-image-99-unpriced"`)
		require.Nil(t, upstream.lastReq)
	})

	t.Run("token_mode_account_does_not_pass_via_group_per_image_price", func(t *testing.T) {
		upstream := &httpUpstreamRecorder{resp: openAIImagesJSONResponse()}
		svc := makeService(upstream)
		price1K := 0.05
		group := &Group{ID: 2, ImageCountBilling: true, ImagePrice1K: &price1K}
		gid := group.ID
		key := &APIKey{ID: 2, GroupID: &gid, Group: group}
		account := makeAccount(OpenAIImageBillingModeToken, unpricedImage)
		_, err := forward(t, context.Background(), svc, account, key, unpricedImage, "")
		require.ErrorContains(t, err, `configure image pricing for "gpt-image-99-unpriced"`)
		require.Nil(t, upstream.lastReq)
	})

	t.Run("token_mode_account_passes_with_explicit_group_token_image_price", func(t *testing.T) {
		upstream := &httpUpstreamRecorder{resp: openAIImagesJSONResponse()}
		svc := makeService(upstream)
		inPrice := 5.0 / 1e6
		outPrice := 30.0 / 1e6
		group := &Group{
			ID:             3,
			RateMultiplier: 1.0,
			ModelPricing: []ChannelModelPricing{
				{
					Platform:         PlatformOpenAI,
					Models:           []string{unpricedImage},
					BillingMode:      BillingModeToken,
					InputPrice:       &inPrice,
					ImageOutputPrice: &outPrice,
				},
			},
		}
		gid := group.ID
		key := &APIKey{ID: 3, GroupID: &gid, Group: group}
		account := makeAccount(OpenAIImageBillingModeToken, unpricedImage)
		res, err := forward(t, context.Background(), svc, account, key, unpricedImage, "")
		require.NoError(t, err)
		require.NotNil(t, upstream.lastReq)
		ctx := withUpstreamPriceContext(context.Background(), PlatformOpenAI, res.UpstreamEndpoint, time.Now(), snapshot)
		cost, usedModel, _, costErr := svc.calculateOpenAIRecordUsageCostWithSource(ctx, res, key, []string{unpricedImage}, 1, 1, 1, 1, res.Usage.billingUsageTokens(), "", nil, false, time.Now(), OpenAIImageBillingModeToken)
		require.NoError(t, costErr)
		require.Equal(t, unpricedImage, usedModel)
		require.Equal(t, string(BillingModeToken), cost.BillingMode)
		require.Greater(t, cost.ActualCost, 0.0, "explicit token image card must settle to a positive cost")
	})

	t.Run("token_mode_account_passes_when_channel_mapped_model_is_priced", func(t *testing.T) {
		upstream := &httpUpstreamRecorder{resp: openAIImagesJSONResponse()}
		svc := makeService(upstream)
		group := &Group{ID: 5, RateMultiplier: 1.0}
		gid := group.ID
		key := &APIKey{ID: 5, GroupID: &gid, Group: group}
		account := makeAccount(OpenAIImageBillingModeToken, unpricedImage)
		res, err := forward(t, context.Background(), svc, account, key, unpricedImage, officialOnlyImage)
		require.NoError(t, err)
		require.NotNil(t, upstream.lastReq)
		require.Equal(t, unpricedImage, res.UpstreamModel, "OAuth must still forward the native model ID")
		ctx := withUpstreamPriceContext(context.Background(), PlatformOpenAI, res.UpstreamEndpoint, time.Now(), snapshot)
		cost, usedModel, _, costErr := svc.calculateOpenAIRecordUsageCostWithSource(ctx, res, key, []string{unpricedImage, officialOnlyImage}, 1, 1, 1, 1, res.Usage.billingUsageTokens(), "", nil, false, time.Now(), OpenAIImageBillingModeToken)
		require.NoError(t, costErr)
		require.Equal(t, officialOnlyImage, usedModel)
		require.Equal(t, string(BillingModeToken), cost.BillingMode)
		require.Greater(t, cost.ActualCost, 0.0, "token mode must settle via mapped model candidate")
	})

	t.Run("inherit_mode_with_channel_mapped_source_passes_via_mapped_per_image_card", func(t *testing.T) {
		upstream := &httpUpstreamRecorder{resp: openAIImagesJSONResponse()}
		svc := makeService(upstream)
		perImage := 0.09
		group := &Group{
			ID:             6,
			RateMultiplier: 1.0,
			ModelPricing: []ChannelModelPricing{
				{
					Platform:        PlatformOpenAI,
					Models:          []string{officialOnlyImage},
					BillingMode:     BillingModeImage,
					PerRequestPrice: &perImage,
				},
			},
		}
		gid := group.ID
		key := &APIKey{ID: 6, GroupID: &gid, Group: group}
		account := makeAccount(OpenAIImageBillingModeInherit, unpricedImage)
		ctx := WithOpenAIImagesBillingModelSource(context.Background(), BillingModelSourceChannelMapped)
		res, err := forward(t, ctx, svc, account, key, unpricedImage, officialOnlyImage)
		require.NoError(t, err)
		require.NotNil(t, upstream.lastReq)
		settleCtx := withUpstreamPriceContext(ctx, PlatformOpenAI, res.UpstreamEndpoint, time.Now(), snapshot)
		cost, usedModel, _, costErr := svc.calculateOpenAIRecordUsageCostWithSource(settleCtx, res, key, []string{officialOnlyImage, unpricedImage}, 1, 1, 1, 1, res.Usage.billingUsageTokens(), "", nil, false, time.Now(), OpenAIImageBillingModeInherit)
		require.NoError(t, costErr)
		require.Equal(t, officialOnlyImage, usedModel)
		require.Equal(t, string(BillingModeImage), cost.BillingMode)
		require.InDelta(t, perImage, cost.ActualCost, 1e-12)
	})

	t.Run("inherit_mode_with_response_model_source_does_not_pass_via_channel_mapped_card", func(t *testing.T) {
		upstream := &httpUpstreamRecorder{resp: openAIImagesJSONResponse()}
		svc := makeService(upstream)
		inPrice := 5.0 / 1e6
		outPrice := 30.0 / 1e6
		group := &Group{
			ID:             7,
			RateMultiplier: 1.0,
			ModelPricing: []ChannelModelPricing{
				{
					Platform:         PlatformOpenAI,
					Models:           []string{officialOnlyImage},
					BillingMode:      BillingModeToken,
					InputPrice:       &inPrice,
					ImageOutputPrice: &outPrice,
				},
			},
		}
		gid := group.ID
		key := &APIKey{ID: 7, GroupID: &gid, Group: group}
		account := makeAccount(OpenAIImageBillingModeInherit, unpricedImage)
		ctx := WithOpenAIImagesBillingModelSource(context.Background(), BillingModelSourceResponse)
		_, err := forward(t, ctx, svc, account, key, unpricedImage, officialOnlyImage)
		require.ErrorContains(t, err, `configure image pricing for "gpt-image-99-unpriced"`)
		require.Nil(t, upstream.lastReq)
	})

	t.Run("per_image_mode_account_passes_with_group_size_price", func(t *testing.T) {
		upstream := &httpUpstreamRecorder{resp: openAIImagesJSONResponse()}
		svc := makeService(upstream)
		price1K := 0.05
		group := &Group{ID: 4, ImagePrice1K: &price1K}
		gid := group.ID
		key := &APIKey{ID: 4, GroupID: &gid, Group: group}
		account := makeAccount(OpenAIImageBillingModePerImage, unpricedImage)
		_, err := forward(t, context.Background(), svc, account, key, unpricedImage, "")
		require.NoError(t, err)
		require.NotNil(t, upstream.lastReq)
	})
}
