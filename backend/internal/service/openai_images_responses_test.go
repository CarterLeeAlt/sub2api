package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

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
