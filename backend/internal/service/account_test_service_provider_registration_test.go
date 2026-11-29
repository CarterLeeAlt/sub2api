//go:build unit

package service

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestAccountTestService_ByInboundProviderSkipsMissingNativeEndpoints(t *testing.T) {
	const platform = PlatformZhipu
	original := providerProfiles[platform]
	providerProfiles[platform] = &ProviderProfile{
		Platform: platform, DefaultMode: AccountModePayG, Routing: ProviderRoutingByInbound,
		DefaultTestModel: "inbound-test-model",
		Modes: map[string]ProviderEndpoints{AccountModePayG: {BaseURLs: map[string]string{
			APIProtocolChatCompletions: "https://inbound.example.com/v1",
		}}},
	}
	t.Cleanup(func() { providerProfiles[platform] = original })
	account := &Account{
		ID: 601, Name: "inbound", Platform: platform, Type: AccountTypeAPIKey, Status: StatusActive, Concurrency: 1,
		Credentials: map[string]any{"api_key": "sk-inbound", "api_protocol": APIProtocolAdaptive},
	}
	svc, upstream := adaptiveCNAccountTestService(account, adaptiveCNChatTestResponse())
	c, recorder := newTestContext()
	err := svc.TestAccountConnection(c, account.ID, "", "hi", AccountTestModeDefault)
	require.NoError(t, err)
	require.Len(t, upstream.requests, 1)
	require.Equal(t, "https://inbound.example.com/v1/chat/completions", upstream.requests[0].URL.String())
	require.Equal(t, "inbound-test-model", gjson.GetBytes(upstream.lastBody, "model").String())
	require.Contains(t, recorder.Body.String(), `"type":"test_complete"`)
}
