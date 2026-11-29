//go:build unit

package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProviderProfileDefaultEndpoints(t *testing.T) {
	for _, tc := range []struct{ platform, mode, chat, anthropic, responses string }{
		{PlatformZhipu, AccountModePayG, DefaultZhipuPayGBaseURL, DefaultZhipuAnthropicBaseURL, ""},
		{PlatformZhipu, AccountModeCoding, DefaultZhipuCodingBaseURL, DefaultZhipuAnthropicBaseURL, ""},
		{PlatformZhipu, " coding ", DefaultZhipuCodingBaseURL, DefaultZhipuAnthropicBaseURL, ""},
		{PlatformZhipu, "", DefaultZhipuPayGBaseURL, DefaultZhipuAnthropicBaseURL, ""},
		{PlatformZhipu, "unknown", DefaultZhipuPayGBaseURL, DefaultZhipuAnthropicBaseURL, ""},
		{PlatformDeepseek, AccountModePayG, DefaultDeepseekBaseURL, DefaultDeepseekAnthropicBaseURL, DefaultDeepseekBaseURL},
		{PlatformDeepseek, "", DefaultDeepseekBaseURL, DefaultDeepseekAnthropicBaseURL, DefaultDeepseekBaseURL},
		{PlatformDeepseek, "unknown", DefaultDeepseekBaseURL, DefaultDeepseekAnthropicBaseURL, DefaultDeepseekBaseURL},
	} {
		t.Run(tc.platform+"/"+tc.mode, func(t *testing.T) {
			account := &Account{Platform: tc.platform, Type: AccountTypeAPIKey, Credentials: map[string]any{
				"account_mode": tc.mode, "api_protocol": APIProtocolAdaptive,
			}}
			require.Equal(t, tc.chat, account.GetCNProtocolBaseURL(APIProtocolChatCompletions))
			require.Equal(t, tc.anthropic, account.GetCNProtocolBaseURL(APIProtocolAnthropic))
			require.Equal(t, tc.responses, account.GetCNProtocolBaseURL(APIProtocolResponses))
			require.Empty(t, account.GetCNProtocolBaseURL("unknown"))
			require.Equal(t, tc.responses != "", account.SupportsNativeCNResponses())
		})
	}
}

func TestProviderProfilesOnlyRegisterRetainedMultiProtocolPlatforms(t *testing.T) {
	require.Len(t, providerProfiles, 2)
	for _, platform := range []string{PlatformAnthropic, PlatformOpenAI, PlatformAntigravity, PlatformGrok, PlatformZhipu, PlatformDeepseek, PlatformComposite, "", "gemini", "kimi", "minimax", "typesafe", "opencode_go", "command_code", "cline"} {
		want := platform == PlatformZhipu || platform == PlatformDeepseek
		require.Equal(t, want, IsMultiProtocolAPIKeyProvider(platform), platform)
		require.Equal(t, want, LookupProviderProfile(platform) != nil, platform)
	}
	for platform, profile := range providerProfiles {
		require.Equal(t, platform, profile.Platform)
		_, registered := profile.Modes[profile.DefaultMode]
		require.True(t, registered)
		for _, endpoints := range profile.Modes {
			require.NotEmpty(t, endpoints.BaseURLs[APIProtocolChatCompletions])
			for protocol, base := range endpoints.BaseURLs {
				require.True(t, isNativeUpstreamProtocol(protocol))
				require.NotEmpty(t, base)
			}
		}
	}
	require.False(t, (*Account)(nil).SupportsNativeCNResponses())
}

func TestProviderProfileResponsesPaths(t *testing.T) {
	for _, base := range []string{"https://api.deepseek.com", "https://relay.example.com", "https://relay.example.com/v1", "https://open.bigmodel.cn/api/paas/v4"} {
		for _, platform := range []string{PlatformOpenAI, PlatformGrok, PlatformZhipu, PlatformDeepseek} {
			endpoint := "/v1/responses"
			if platform == PlatformDeepseek {
				endpoint = "/responses"
			}
			require.Equal(t, buildOpenAIEndpointURL(base, endpoint), buildOpenAIResponsesURLForPlatform(platform, base))
		}
	}
}
