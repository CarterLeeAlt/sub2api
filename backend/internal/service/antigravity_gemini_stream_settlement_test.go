//go:build unit

package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAntigravityGeminiStreamTerminalAndImageEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, stream string
		wantImages   int
		incomplete   bool
	}{
		{"text image model ends early", geminiAbortUsageChunk, 0, true},
		{"relay done without image", geminiAbortUsageChunk + "data: [DONE]\n\n", 0, false},
		{"text final on image model", geminiAbortFinalChunk, 0, false},
		{"inline image final", geminiAbortImageChunk, 1, false},
		{"file image final", `data: {"candidates":[{"content":{"parts":[{"fileData":{"mimeType":"image/png","fileUri":"https://example.test/image"}}]},"finishReason":"STOP"}]}` + "\n\n", 1, false},
		{"two candidates both finished", `data: {"candidates":[{"index":0,"content":{"parts":[{"fileData":{"mimeType":"image/png","fileUri":"a"}}]},"finishReason":"STOP"},{"index":1,"content":{"parts":[{"fileData":{"mimeType":"image/png","fileUri":"b"}}]},"finishReason":"STOP"}]}` + "\n\n", 2, false},
		{"candidates across events", `data: {"candidates":[{"index":0,"content":{"parts":[{"fileData":{"mimeType":"image/png","fileUri":"a"}}]},"finishReason":"STOP"}]}` + "\n\n" + `data: {"candidates":[{"index":1,"content":{"parts":[{"fileData":{"mimeType":"image/png","fileUri":"a"}}]},"finishReason":"STOP"}]}` + "\n\n", 2, false},
		{"distinct images across events", `data: {"candidates":[{"content":{"parts":[{"fileData":{"mimeType":"image/png","fileUri":"a"}}]}}]}` + "\n\n" + `data: {"candidates":[{"content":{"parts":[{"fileData":{"mimeType":"image/png","fileUri":"b"}}]},"finishReason":"STOP"}]}` + "\n\n", 2, false},
		{"snake case terminal", `data: {"candidates":[{"content":{"parts":[{"text":"done"}]},"finish_reason":"STOP"}]}` + "\n\n", 0, false},
		{"one candidate unfinished", `data: {"candidates":[{"index":0,"finishReason":"STOP"},{"index":1,"content":{"parts":[{"text":"unfinished"}]}}],"usageMetadata":{"promptTokenCount":10}}` + "\n\n", 0, true},
		{"relay done completes candidates", `data: {"candidates":[{"index":1,"content":{"parts":[{"text":"text"}]}}]}` + "\n\ndata: [DONE]\n\n", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := newGeminiSignalService("text/event-stream", tc.stream)
			c, rec := newGeminiNativeTestContext(t)
			result, err := svc.ForwardGemini(t.Context(), c, geminiSignalTestAccount(), "gemini-3-pro-image", "streamGenerateContent", true, geminiSignalTestRequest(), false)
			if tc.incomplete {
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			} else {
				require.NoError(t, err)
			}
			require.NotNil(t, result)
			require.Equal(t, tc.wantImages, result.ImageCount)
			require.Equal(t, tc.stream, rec.Body.String())
			require.False(t, result.ClientDisconnect)
			if tc.incomplete {
				errors := GetOpsStreamErrors(c)
				require.Len(t, errors, 1)
				require.True(t, errors[0].CountTowardsSLA)
				require.Equal(t, http.StatusBadGateway, errors[0].IntendedStatus)
			} else {
				require.Empty(t, GetOpsStreamErrors(c))
			}
		})
	}
}

func TestAntigravityGeminiStreamReadFailureRetainsDeliveredImage(t *testing.T) {
	for _, sse := range []string{geminiAbortImageChunk, geminiAbortFinalChunk, geminiAbortUsageChunk, geminiAbortTextChunk} {
		svc, c, rec := newGeminiAbortingStreamService(t, "/v1beta/models/gemini-3-pro-image:streamGenerateContent", geminiSignalTestRequest(), sse, false)
		result, err := svc.ForwardGemini(context.Background(), c, geminiSignalTestAccount(), "gemini-3-pro-image", "streamGenerateContent", true, geminiSignalTestRequest(), false)
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		require.Equal(t, sse, rec.Body.String())
		if sse == geminiAbortTextChunk {
			require.Nil(t, result)
			continue
		}
		require.NotNil(t, result)
		require.Equal(t, 10, result.Usage.InputTokens)
		if sse == geminiAbortImageChunk {
			require.Equal(t, 1, result.ImageCount)
		} else {
			require.Zero(t, result.ImageCount)
		}
	}
}

func TestAntigravityGeminiMalformedTailKeepsLastValidUsage(t *testing.T) {
	svc := newGeminiSignalService("text/event-stream", geminiAbortUsageChunk+`data: {"usageMetadata":{`)
	c, _ := newGeminiNativeTestContext(t)
	result, err := svc.ForwardGemini(t.Context(), c, geminiSignalTestAccount(), "gemini-3-pro-image", "streamGenerateContent", true, geminiSignalTestRequest(), false)
	require.Error(t, err)
	require.NotNil(t, result)
	require.Equal(t, 10, result.Usage.InputTokens)
	require.Equal(t, 2, result.Usage.OutputTokens)
	require.Zero(t, result.ImageCount)
}

func TestAntigravityGeminiJSONRelayCountsActualImages(t *testing.T) {
	for _, array := range []bool{false, true} {
		payload := `{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"image/png","data":"` + strings.Repeat("A", geminiSSEFallbackBodyLimit+4) + `"}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2}}`
		if array {
			payload = "[" + payload + "]"
		}
		svc := newGeminiSignalService("application/json", payload)
		c, rec := newGeminiNativeTestContext(t)
		result, err := svc.ForwardGemini(t.Context(), c, geminiSignalTestAccount(), "custom-image-alias", "streamGenerateContent", true, geminiSignalTestRequest(), false)
		require.NoError(t, err)
		require.Equal(t, payload, rec.Body.String())
		require.Equal(t, 1, result.ImageCount)
		require.Equal(t, 10, result.Usage.InputTokens)
		require.Equal(t, 2, result.Usage.OutputTokens)
		require.True(t, result.Stream)
	}
}

func TestAntigravityGeminiImageEndpointWithZeroOutput(t *testing.T) {
	const response = `{"candidates":[{"content":{"parts":[{"text":"no image"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2}}`
	for _, tc := range []struct {
		name, model, mapped, config string
		wantImageEndpoint           bool
	}{
		{name: "image model", model: "gemini-3-pro-image", mapped: "gemini-3-pro-image", wantImageEndpoint: true},
		{name: "mapped image alias", model: "public-alias", mapped: "gemini-3-pro-image", wantImageEndpoint: true},
		{name: "IMAGE modality", model: "gemini-2.5-flash", mapped: "gemini-2.5-flash", config: `,"generationConfig":{"responseModalities":["IMAGE","TEXT"]}`, wantImageEndpoint: true},
		{name: "text request", model: "gemini-2.5-flash", mapped: "gemini-2.5-flash"},
	} {
		for _, oauth := range []bool{false, true} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/oauth=%t/stream=%t", tc.name, oauth, stream), func(t *testing.T) {
					payload, contentType := response, "application/json"
					if stream || oauth {
						payload = "data: " + response + "\n\n"
						contentType = "text/event-stream"
					}
					svc := newGeminiSignalService(contentType, payload)
					account := geminiSignalTestAccount()
					account.Credentials["model_mapping"] = map[string]any{tc.model: tc.mapped}
					if oauth {
						account.Type = AccountTypeOAuth
						account.Credentials["access_token"] = "fixture"
						account.Credentials["project_id"] = "fixture-project"
						svc.tokenProvider = &AntigravityTokenProvider{}
					}
					body := []byte(`{"contents":[{"parts":[{"text":"draw"}]}]` + tc.config + `}`)
					c, _ := newGeminiNativeTestContext(t)
					action := "generateContent"
					if stream {
						action = "streamGenerateContent"
					}
					result, err := svc.ForwardGemini(t.Context(), c, account, tc.model, action, stream, body, false)
					require.NoError(t, err)
					require.Zero(t, result.ImageCount)
					require.Equal(t, tc.wantImageEndpoint, result.ImageEndpoint)
				})
			}
		}
	}
}
