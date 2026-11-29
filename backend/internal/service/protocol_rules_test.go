package service

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProtocolRulesFirstMatchAndFallback(t *testing.T) {
	rules := []ProtocolRule{
		{Pattern: "gpt-5.6", Protocol: APIProtocolChatCompletions},
		{Pattern: "gpt-*", Protocol: APIProtocolResponses},
		{Pattern: "claude-*", Protocol: APIProtocolAnthropic},
	}
	for model, expected := range map[string]string{
		"gpt-5.6":           APIProtocolChatCompletions,
		" GPT-5.5 ":         APIProtocolResponses,
		"claude-opus-4-6":   APIProtocolAnthropic,
		"deepseek-v4-flash": APIProtocolChatCompletions,
		"":                  APIProtocolChatCompletions,
	} {
		require.Equal(t, expected, matchProtocolRules(model, rules), model)
	}
	require.Equal(t, APIProtocolChatCompletions, matchProtocolRules("gpt-5.5", nil))
	protocols, matched := matchProtocolRuleSet("any-model", []ProtocolRule{
		{Pattern: "*", Protocol: APIProtocolResponses, Protocols: []string{APIProtocolAnthropic, APIProtocolResponses}},
	})
	require.True(t, matched)
	require.Equal(t, []string{APIProtocolResponses, APIProtocolAnthropic}, protocols)
}

func TestParseProtocolRulesAcceptsTypedMaps(t *testing.T) {
	rules, err := parseProtocolRules([]map[string]any{
		{"pattern": "grok-*", "protocol": APIProtocolResponses},
		{"pattern": "qwen*", "protocol": APIProtocolAnthropic},
	})
	require.NoError(t, err)
	require.Equal(t, []ProtocolRule{
		{Pattern: "grok-*", Protocol: APIProtocolResponses},
		{Pattern: "qwen*", Protocol: APIProtocolAnthropic},
	}, rules)
}

func TestNormalizeProtocolRulesCredentials(t *testing.T) {
	require.NoError(t, NormalizeProtocolRulesCredentials(nil))
	require.NoError(t, NormalizeProtocolRulesCredentials(map[string]any{}))
	credentials := map[string]any{
		protocolRulesCredentialKey: []any{
			map[string]any{"pattern": " Grok-* ", "protocol": APIProtocolResponses},
		},
	}
	require.NoError(t, NormalizeProtocolRulesCredentials(credentials))
	require.Equal(t, []any{map[string]any{"pattern": "grok-*", "protocol": APIProtocolResponses}}, credentials[protocolRulesCredentialKey])
	for _, invalid := range []any{
		"not an array",
		[]any{"not an object"},
		[]any{map[string]any{"pattern": "", "protocol": APIProtocolResponses}},
		[]any{map[string]any{"pattern": "*grok", "protocol": APIProtocolResponses}},
		[]any{map[string]any{"pattern": "grok **", "protocol": APIProtocolResponses}},
		[]any{map[string]any{"pattern": strings.Repeat("a", maxProtocolRulePatternLength+1), "protocol": APIProtocolResponses}},
		[]any{map[string]any{"pattern": "grok-*", "protocol": APIProtocolAdaptive}},
		[]any{map[string]any{"pattern": "*", "protocol": APIProtocolResponses, "protocols": []any{"unknown"}}},
		[]any{map[string]any{"pattern": "*", "protocol": APIProtocolResponses, "protocols": "responses"}},
		make([]any, maxProtocolRules+1),
	} {
		require.Error(t, NormalizeProtocolRulesCredentials(map[string]any{protocolRulesCredentialKey: invalid}), "%#v", invalid)
	}
}

func TestStampOpenAIResponsesUpstreamEndpoint(t *testing.T) {
	result := &OpenAIForwardResult{}
	stampOpenAIResponsesUpstreamEndpoint(nil, result)
	require.Equal(t, "/v1/responses", result.UpstreamEndpoint)
	existing := &OpenAIForwardResult{UpstreamEndpoint: "/v1/messages"}
	stampOpenAIResponsesUpstreamEndpoint(nil, existing)
	require.Equal(t, "/v1/messages", existing.UpstreamEndpoint)
}
