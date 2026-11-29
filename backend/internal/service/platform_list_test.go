//go:build unit

package service

import (
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/stretchr/testify/require"
)

// 平台目录的业务边界：六个具体平台，以及仅用于分组的 composite。
var (
	expectedConcretePlatforms = []string{
		PlatformAnthropic, PlatformOpenAI, PlatformAntigravity, PlatformGrok, PlatformZhipu, PlatformDeepseek,
	}
	expectedSchedulerPlatforms = []string{
		PlatformAnthropic, PlatformOpenAI, PlatformAntigravity, PlatformGrok, PlatformZhipu, PlatformDeepseek,
	}
	expectedCompositePlatforms     = expectedSchedulerPlatforms
	expectedMultiProtocolProviders = []string{PlatformZhipu, PlatformDeepseek}
	platformProbeValues            = append(append([]string{}, expectedConcretePlatforms...), PlatformComposite, "", "gemini", "typesafe", "kimi", "minimax", "opencode_go", "command_code", "cline", "moonshot", "Kimi", "openai ", "glm", "bogus")
	platformProbeAccountTypes      = []string{AccountTypeAPIKey, AccountTypeOAuth, AccountTypeSetupToken, AccountTypeUpstream, ""}
)

func expectedCNProvider(platform string) bool {
	switch platform {
	case PlatformZhipu, PlatformDeepseek:
		return true
	}
	return false
}

func expectedOpenAICompatible(platform string) bool {
	return platform == PlatformOpenAI || platform == PlatformGrok || expectedCNProvider(platform)
}

func expectedNormalizedOpenAIPlatform(platform string) string {
	switch platform {
	case PlatformGrok, PlatformZhipu, PlatformDeepseek:
		return platform
	}
	return PlatformOpenAI
}

func expectedUpstreamBillingProbeIdentity(platform, accountType string) bool {
	if accountType != AccountTypeAPIKey {
		return false
	}
	switch platform {
	case PlatformOpenAI, PlatformAnthropic, PlatformAntigravity, PlatformGrok, PlatformZhipu, PlatformDeepseek:
		return true
	}
	return false
}

func expectedHeaderOverrideEligible(platform, accountType string) bool {
	switch platform {
	case PlatformAnthropic, PlatformOpenAI, PlatformZhipu, PlatformDeepseek:
		return accountType == AccountTypeAPIKey
	case PlatformGrok:
		return accountType == AccountTypeAPIKey || accountType == AccountTypeOAuth
	}
	return false
}

func expectedConcreteRequestPlatform(platform string) bool {
	for _, p := range expectedConcretePlatforms {
		if p == platform {
			return true
		}
	}
	return false
}

func TestPlatformListDerivedLists(t *testing.T) {
	require.Equal(t, expectedConcretePlatforms, AllowedQuotaPlatforms)
	require.Equal(t, expectedSchedulerPlatforms, schedulerSnapshotPlatforms())
	require.Equal(t, expectedCompositePlatforms, matchingPlatforms(PlatformComposite))
	require.Equal(t, []string{PlatformZhipu}, matchingPlatforms(PlatformZhipu))

	var multiProtocol []string
	for _, platform := range expectedConcretePlatforms {
		if IsMultiProtocolAPIKeyProvider(platform) {
			multiProtocol = append(multiProtocol, platform)
		}
	}
	require.Equal(t, expectedMultiProtocolProviders, multiProtocol)
}

func TestPlatformListDerivedPredicates(t *testing.T) {
	for _, platform := range platformProbeValues {
		require.Equal(t, expectedCNProvider(platform), IsCNProvider(platform), platform)
		require.Equal(t, expectedConcreteRequestPlatform(platform), isConcreteRequestPlatform(platform), platform)
		require.Equal(t, expectedNormalizedOpenAIPlatform(platform), NormalizeOpenAICompatiblePlatform(platform), platform)
		require.Equal(t, expectedOpenAICompatible(platform), (&Account{Platform: platform}).IsOpenAICompatible(), platform)
		for _, accountType := range platformProbeAccountTypes {
			require.Equal(t, expectedUpstreamBillingProbeIdentity(platform, accountType),
				IsUpstreamBillingProbeIdentity(platform, accountType), "%s/%s", platform, accountType)
			require.Equal(t, expectedHeaderOverrideEligible(platform, accountType),
				(&Account{Platform: platform, Type: accountType}).IsHeaderOverrideEligible(), "%s/%s", platform, accountType)
		}
	}
}

// 多协议 API Key 供应商经 OpenAI 网关转发（NormalizeOpenAICompatiblePlatform、
// countTokens 路由等依赖此约束），ProviderProfile 登记的平台必须在平台清单中声明 openai 网关。
func TestProviderProfilesUseOpenAIGateway(t *testing.T) {
	for platform := range providerProfiles {
		spec, ok := domain.LookupPlatform(platform)
		require.True(t, ok, platform)
		require.Equal(t, domain.PlatformGatewayOpenAI, spec.Gateway, platform)
	}
}

func TestProviderProfileAccountPredicates(t *testing.T) {
	for _, platform := range platformProbeValues {
		account := &Account{Platform: platform, Type: AccountTypeAPIKey}
		require.Equal(t, expectedCNProvider(platform), account.RoutesProtocolByInbound(), platform)
		require.Equal(t, expectedCNProvider(platform), account.IsMultiProtocolAPIKey(), platform)
	}
	var nilAccount *Account
	require.False(t, nilAccount.RoutesProtocolByInbound())
}

// 供应商注册决定按入站协议分流或按模型规则分流。
func TestNewlyRegisteredProviderInheritsRoutingBehaviour(t *testing.T) {
	const byInbound, byModel = "test_inbound_provider", "test_model_provider"
	providerProfiles[byInbound] = &ProviderProfile{
		Platform: byInbound, DefaultMode: AccountModePayG, Routing: ProviderRoutingByInbound,
		Modes: map[string]ProviderEndpoints{AccountModePayG: {BaseURLs: map[string]string{
			APIProtocolChatCompletions: "https://inbound.example.com/v1",
			APIProtocolAnthropic:       "https://inbound.example.com/anthropic",
		}}},
	}
	providerProfiles[byModel] = &ProviderProfile{
		Platform: byModel, DefaultMode: AccountModePayG, Routing: ProviderRoutingByModel,
		Modes: map[string]ProviderEndpoints{AccountModePayG: {BaseURLs: map[string]string{
			APIProtocolChatCompletions: "https://model.example.com/v1",
		}}},
	}
	t.Cleanup(func() {
		delete(providerProfiles, byInbound)
		delete(providerProfiles, byModel)
	})

	inbound := &Account{Platform: byInbound, Type: AccountTypeAPIKey, Credentials: map[string]any{
		"api_key": "sk-test", "api_protocol": APIProtocolAdaptive,
		"base_url": "https://inbound.example.com/v1",
	}}
	require.True(t, inbound.IsMultiProtocolAPIKey())
	require.True(t, inbound.RoutesProtocolByInbound())
	// 无原生 Responses 端点的 adaptive 账号回退 Chat Completions（与 GLM 相同）。
	require.True(t, shouldForwardOpenAIResponsesViaRawChatCompletions(inbound))
	require.True(t, shouldEstimateOpenAIInputTokensLocally(inbound))
	require.Equal(t, "https://inbound.example.com/v1", upstreamModelRegistryBaseURL(inbound))

	model := &Account{Platform: byModel, Type: AccountTypeAPIKey, Credentials: map[string]any{
		"api_key": "sk-test", "api_protocol": APIProtocolAdaptive,
		"base_url": "https://model.example.com/v1",
	}}
	require.True(t, model.IsMultiProtocolAPIKey())
	require.False(t, model.RoutesProtocolByInbound())
	// 按模型分流：protocol_rules 决定协议，不按 Responses 能力标记回退。
	require.False(t, shouldForwardOpenAIResponsesViaRawChatCompletions(model))
	require.Equal(t, "https://model.example.com/v1", upstreamModelRegistryBaseURL(model))
}
