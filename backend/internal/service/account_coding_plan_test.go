package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGetCodingPlanProvider_ZhipuOfficialEndpoints(t *testing.T) {
	for _, testCase := range []struct {
		platform string
		baseURL  string
	}{
		{PlatformZhipu, "https://open.bigmodel.cn/api/coding/paas/v4"},
		{PlatformZhipu, "https://api.z.ai/api/coding/paas/v4"},
	} {
		t.Run(testCase.baseURL, func(t *testing.T) {
			account := &Account{Platform: testCase.platform, Type: AccountTypeAPIKey, Credentials: map[string]any{
				"account_mode": AccountModeCoding,
				"base_url":     testCase.baseURL,
			}}
			require.Equal(t, testCase.platform, account.GetCodingPlanProvider())
		})
	}
}
