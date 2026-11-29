//go:build unit

package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAccountCreationPlatformAndTypeValidation(t *testing.T) {
	for _, platform := range []string{PlatformAnthropic, PlatformOpenAI, PlatformAntigravity, PlatformGrok, PlatformZhipu, PlatformDeepseek} {
		for _, accountType := range []string{AccountTypeOAuth, AccountTypeSetupToken, AccountTypeAPIKey, AccountTypeUpstream, AccountTypeBedrock, AccountTypeServiceAccount} {
			t.Run(platform+"/"+accountType, func(t *testing.T) {
				input := &CreateAccountInput{Name: "fixture", Platform: platform, Type: accountType}
				require.NoError(t, ValidateAccountPlatformAndType(platform, accountType))
				account, err := buildAccountForCreate(input, map[string]any{})
				require.NoError(t, err)
				require.Equal(t, platform, account.Platform)
				require.Equal(t, accountType, account.Type)
			})
		}
	}
	for _, tc := range []struct{ platform, accountType string }{
		{"gemini", AccountTypeServiceAccount}, {"typesafe", AccountTypeAPIKey}, {"opencode_go", AccountTypeAPIKey},
		{PlatformComposite, AccountTypeAPIKey}, {PlatformAnthropic, "unknown"}, {PlatformAnthropic, ""},
	} {
		input := &CreateAccountInput{Platform: tc.platform, Type: tc.accountType}
		_, err := buildAccountForCreate(input, map[string]any{})
		require.Error(t, err)
		svc := &adminServiceImpl{}
		_, err = svc.CreateAccount(t.Context(), input)
		require.Error(t, err, "invalid input must fail before any repository access")
	}
}

func TestAccountCreationPlatformAndTypeRejectsInvalidUpdate(t *testing.T) {
	account := &Account{ID: 1, Platform: PlatformAnthropic, Type: AccountTypeServiceAccount}
	repo := &platformBoundaryAccountRepo{accounts: []*Account{account}}
	svc := &adminServiceImpl{accountRepo: repo}
	_, err := svc.UpdateAccount(t.Context(), account.ID, &UpdateAccountInput{Type: "unknown"})
	require.Error(t, err)
	require.Zero(t, repo.writes)
	require.Equal(t, AccountTypeServiceAccount, account.Type)
}
