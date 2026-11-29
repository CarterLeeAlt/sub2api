//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func routingTestAccount(platform, accountType string, credentials, extra map[string]any) *Account {
	if credentials == nil {
		credentials = map[string]any{}
	}
	credentials["api_key"] = "sk-test"
	return &Account{Platform: platform, Type: accountType, Credentials: credentials, Extra: extra}
}

func TestResolveUpstreamProtocol(t *testing.T) {
	const (
		cc        = APIProtocolChatCompletions
		responses = APIProtocolResponses
		anthropic = APIProtocolAnthropic
	)
	originalZhipu := providerProfiles[PlatformZhipu]
	adaptive := func(platform string) func(*testing.T) *Account {
		return func(*testing.T) *Account {
			return routingTestAccount(platform, AccountTypeAPIKey, map[string]any{"api_protocol": APIProtocolAdaptive}, nil)
		}
	}
	pinned := func(platform, protocol string) func(*testing.T) *Account {
		return func(*testing.T) *Account {
			return routingTestAccount(platform, AccountTypeAPIKey, map[string]any{"api_protocol": protocol}, nil)
		}
	}
	modelRouted := func(credentials map[string]any) func(*testing.T) *Account {
		return func(t *testing.T) *Account {
			account := modelCatalogTestAccount(t, 703)
			for key, value := range credentials {
				account.Credentials[key] = value
			}
			return account
		}
	}
	openAIWithProbe := func(accountType string, supported any) func(*testing.T) *Account {
		return func(*testing.T) *Account {
			extra := map[string]any{}
			if supported != nil {
				extra[openai_compat.ExtraKeyResponsesSupported] = supported
			}
			return routingTestAccount(PlatformOpenAI, accountType, nil, extra)
		}
	}

	cases := []struct {
		name    string
		account func(*testing.T) *Account
		inbound string
		model   string
		want    string
	}{
		// 按入站协议分流（国产单一厂商 adaptive）
		{"deepseek adaptive anthropic inbound", adaptive(PlatformDeepseek), anthropic, "", anthropic},
		{"deepseek adaptive cc inbound", adaptive(PlatformDeepseek), cc, "", cc},
		{"deepseek adaptive responses inbound", adaptive(PlatformDeepseek), responses, "", responses},
		{"zhipu adaptive responses inbound falls back to cc", adaptive(PlatformZhipu), responses, "", cc},
		{"zhipu adaptive anthropic inbound", adaptive(PlatformZhipu), anthropic, "", anthropic},

		// 显式固定协议，与入站无关
		{"deepseek pinned anthropic", pinned(PlatformDeepseek, anthropic), cc, "", anthropic},
		{"deepseek pinned cc", pinned(PlatformDeepseek, cc), responses, "", cc},
		{"deepseek pinned responses", pinned(PlatformDeepseek, responses), anthropic, "", responses},
		{"zhipu pinned responses is unsupported and stays cc", pinned(PlatformZhipu, responses), responses, "", cc},

		// 按模型分流（多模型聚合平台），与入站无关
		{"account rules select anthropic", modelRouted(map[string]any{
			"protocol_rules": []any{map[string]any{"pattern": "glm-*", "protocol": anthropic}},
		}), cc, "glm-5.3", anthropic},
		{"account rules miss falls back to cc", modelRouted(map[string]any{
			"protocol_rules": []any{map[string]any{"pattern": "glm-*", "protocol": anthropic}},
		}), cc, "gpt-5.6-luna", cc},
		{"pinned protocol beats rules", modelRouted(map[string]any{
			"api_protocol":   cc,
			"protocol_rules": []any{map[string]any{"pattern": "gpt-*", "protocol": responses}},
		}), anthropic, "gpt-5.6-luna", cc},
		{"model rule ignores responses probe", func(t *testing.T) *Account {
			account := modelRouted(map[string]any{
				"protocol_rules": []any{map[string]any{"pattern": "gpt-*", "protocol": responses}},
			})(t)
			account.Extra = map[string]any{openai_compat.ExtraKeyResponsesSupported: false}
			return account
		}, cc, "gpt-5.6-luna", responses},

		// 无 profile 的账号按探针决定 Responses / CC
		{"openai apikey unknown probe", openAIWithProbe(AccountTypeAPIKey, nil), cc, "", responses},
		{"openai apikey probe unsupported", openAIWithProbe(AccountTypeAPIKey, false), anthropic, "", cc},
		{"openai oauth ignores probe", openAIWithProbe(AccountTypeOAuth, false), cc, "", responses},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, resolveUpstreamProtocol(tc.account(t), tc.inbound, tc.model, nil), tc.name)
		})
		require.Same(t, originalZhipu, providerProfiles[PlatformZhipu], "a model fixture must not escape its case")
	}
}

func TestBuiltinProfilesRouteByInboundProtocol(t *testing.T) {
	t.Parallel()

	for platform, profile := range providerProfiles {
		account := &Account{Platform: platform}
		require.False(t, account.routesByModel(), platform)
		require.NotEqual(t, ProviderRoutingByModel, profile.Routing, platform)
	}
	require.False(t, (&Account{Platform: PlatformOpenAI}).routesByModel())
	require.False(t, (*Account)(nil).routesByModel())
}

func TestUpstreamRoutingModelOnlyForModelRoutedAccounts(t *testing.T) {
	body := []byte(`{"model":"gpt-5.6-luna","input":"hi"}`)
	t.Run("model routed", func(t *testing.T) {
		account := modelCatalogTestAccount(t, 704)
		account.Credentials["model_mapping"] = map[string]any{"gpt-5.6-luna": "glm-5.3"}
		require.Equal(t, "glm-5.3", upstreamRoutingModel(account, body, ""))
	})
	t.Run("builtin", func(t *testing.T) {
		require.Empty(t, upstreamRoutingModel(routingTestAccount(PlatformDeepseek, AccountTypeAPIKey, nil, nil), body, ""))
	})
}

// /v1/responses 转 Anthropic 上游时，计费模型名与上游模型名都应是去除首尾空白的
// 请求模型；按模型分流与显式 anthropic 协议账号行为一致。
func TestResponsesToNativeAnthropicTrimsBillingModel(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for _, tc := range []struct {
		name    string
		account func(*testing.T) *Account
		model   string
	}{
		{"routed by model", func(t *testing.T) *Account {
			account := modelCatalogTestAccount(t, 703)
			account.Credentials["api_base_urls"] = map[string]any{APIProtocolAnthropic: "http://anthropic.example"}
			account.Credentials["protocol_rules"] = []any{map[string]any{"pattern": "claude-*", "protocol": APIProtocolAnthropic}}
			return account
		}, "claude-sonnet-4"},
		{"pinned anthropic", func(*testing.T) *Account { return nativeAnthropicTestAccount() }, "glm-5.3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := tc.account(t)
			body := []byte(`{"model":" ` + tc.model + ` ","input":"hello","stream":false}`)
			upstream := &httpUpstreamRecorder{onRequest: func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodGet {
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(modelProtocolCatalogSample))}, nil
				}
				return nativeAnthropicStreamResponse(), nil
			}}
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}

			result, err := svc.Forward(context.Background(), adaptiveProtocolTestContext("/v1/responses", body), account, body)
			require.NoError(t, err)
			require.True(t, strings.HasSuffix(upstream.lastReq.URL.Path, "/v1/messages"), upstream.lastReq.URL.String())
			require.Equal(t, tc.model, gjson.GetBytes(upstream.lastBody, "model").String())
			require.Equal(t, tc.model, result.BillingModel)
		})
	}
}
