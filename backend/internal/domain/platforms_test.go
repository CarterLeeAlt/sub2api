package domain

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// 平台清单及各网关族的完整业务契约。
var (
	expectedDisplayOrder = []string{
		PlatformAnthropic, PlatformOpenAI, PlatformAntigravity, PlatformGrok,
		PlatformZhipu, PlatformDeepseek,
	}
	expectedCompositePrecedence = []string{
		PlatformAnthropic, PlatformOpenAI, PlatformAntigravity, PlatformGrok,
		PlatformZhipu, PlatformDeepseek,
	}
	expectedOpenAIGateway = []string{
		PlatformOpenAI, PlatformGrok, PlatformZhipu, PlatformDeepseek,
	}
	expectedCNProviders      = []string{PlatformZhipu, PlatformDeepseek}
	expectedLiteLLMProviders = map[string]string{
		PlatformAnthropic: "anthropic", PlatformOpenAI: "openai",
		PlatformAntigravity: "anthropic", PlatformGrok: "xai",
		PlatformZhipu: "zhipu", PlatformDeepseek: "deepseek",
	}
)

func TestPlatformListMatchesSupportedPlatforms(t *testing.T) {
	require.Equal(t, expectedDisplayOrder, ConcretePlatformIDs())
	require.Equal(t, expectedCompositePrecedence, CompositePrecedencePlatformIDs())
	require.Equal(t, expectedOpenAIGateway, PlatformIDsWhere(func(spec PlatformSpec) bool {
		return spec.Gateway == PlatformGatewayOpenAI
	}))
	require.Equal(t, expectedCNProviders, PlatformIDsWhere(func(spec PlatformSpec) bool { return spec.CNProvider }))
	for platform, provider := range expectedLiteLLMProviders {
		spec, ok := LookupPlatform(platform)
		require.True(t, ok, platform)
		require.Equal(t, provider, spec.LiteLLMProvider, platform)
	}
}

func TestPlatformListPredicates(t *testing.T) {
	for _, platform := range expectedDisplayOrder {
		require.True(t, IsConcretePlatform(platform), platform)
		require.True(t, IsGroupPlatform(platform), platform)
		spec, ok := LookupPlatform(platform)
		require.True(t, ok, platform)
		require.NotEmpty(t, spec.DisplayName, platform)
		require.NotEmpty(t, spec.Gateway, platform)
	}
	require.False(t, IsConcretePlatform(PlatformComposite))
	require.True(t, IsGroupPlatform(PlatformComposite))
	for _, invalid := range []string{"", "gemini", "typesafe", "kimi", "minimax", "opencode_go", "command_code", "cline", "moonshot", "Kimi", "openai ", "glm", "bogus"} {
		require.False(t, IsConcretePlatform(invalid), invalid)
		require.False(t, IsGroupPlatform(invalid), invalid)
		require.False(t, UsesOpenAIGateway(invalid), invalid)
	}
}

func TestPlatformsReturnsCopy(t *testing.T) {
	platforms := Platforms()
	platforms[0].ID = "mutated"
	require.Equal(t, PlatformAnthropic, Platforms()[0].ID)
}
