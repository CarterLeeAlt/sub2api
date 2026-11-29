//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/stretchr/testify/require"
)

var retiredPlatformTestIDs = []string{"gemini", "typesafe", "kimi", "minimax", "opencode_go", "command_code", "cline"}

type platformBoundaryAccountRepo struct {
	AccountRepository
	accounts []*Account
	writes   int
}

func (r *platformBoundaryAccountRepo) GetByIDs(context.Context, []int64) ([]*Account, error) {
	return r.accounts, nil
}
func (r *platformBoundaryAccountRepo) GetByID(context.Context, int64) (*Account, error) {
	return r.accounts[0], nil
}
func (r *platformBoundaryAccountRepo) Update(context.Context, *Account) error {
	r.writes++
	return nil
}
func (r *platformBoundaryAccountRepo) BulkUpdate(context.Context, []int64, AccountBulkUpdate) (int64, error) {
	r.writes++
	return 1, nil
}

func TestPlatformBoundaryRejectsRetiredAccountsAndGroups(t *testing.T) {
	for _, platform := range append(append([]string(nil), retiredPlatformTestIDs...), "", "unknown", PlatformComposite) {
		t.Run(platform, func(t *testing.T) {
			account := &Account{ID: 1, Platform: platform, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "fixture"}}
			gateway := &GatewayService{cfg: &config.Config{}}
			c, _ := newGeminiNativeTestContext(t)
			request, _, err := gateway.buildUpstreamRequest(t.Context(), c, account, []byte(`{"model":"test","messages":[]}`), "fixture", "apikey", "test", false, false)
			require.Error(t, err)
			require.Nil(t, request)
			_, _, err = gateway.GetAccessToken(t.Context(), account)
			require.Error(t, err)
			_, _, err = (&OpenAIGatewayService{}).GetAccessToken(t.Context(), account)
			require.Error(t, err)
			_, _, err = gateway.resolvePlatform(WithResolvedTargetPlatform(t.Context(), platform), nil, &Group{Platform: platform}, "test")
			require.Error(t, err)
			_, _, err = gateway.resolvePlatform(context.WithValue(t.Context(), ctxkey.ForcePlatform, platform), nil, &Group{Platform: platform}, "test")
			require.Error(t, err)
			_, _, err = (&SchedulerSnapshotService{}).ListSchedulableAccounts(t.Context(), nil, platform, false)
			require.Error(t, err, "reject before touching cache or database")
			repo := &platformBoundaryAccountRepo{accounts: []*Account{account}}
			_, err = (&adminServiceImpl{accountRepo: repo}).BulkUpdateAccounts(t.Context(), &BulkUpdateAccountsInput{AccountIDs: []int64{1}, Status: StatusActive})
			require.Error(t, err)
			require.Zero(t, repo.writes)
			_, err = (&AccountService{accountRepo: repo}).Update(t.Context(), account.ID, UpdateAccountRequest{})
			require.Error(t, err)
			require.Error(t, (&AccountService{accountRepo: repo}).UpdateStatus(t.Context(), account.ID, StatusActive, ""))
			require.Zero(t, repo.writes)
			require.Error(t, (&AccountTestService{accountRepo: repo}).TestAccountConnection(c, account.ID, "test", "hi", ""), "reject before contacting any upstream")
		})
	}
	for _, platform := range retiredPlatformTestIDs {
		t.Run("group/"+platform, func(t *testing.T) {
			source := &Group{ID: 10, Name: "retired", Platform: platform}
			repo := newDuplicateGroupRepoStub(source)
			_, err := (&adminServiceImpl{groupRepo: repo, groupDuplicateRepo: repo}).DuplicateGroup(t.Context(), source.ID, "test", "")
			require.Error(t, err)
			require.Empty(t, repo.createdFromSources)
			groupRepo := &groupRepoStubForAdmin{getByID: source}
			admin := &adminServiceImpl{groupRepo: groupRepo}
			_, err = admin.UpdateGroup(t.Context(), source.ID, &UpdateGroupInput{Status: StatusActive})
			require.Error(t, err)
			require.Nil(t, groupRepo.updated)
			_, err = admin.CreateGroup(t.Context(), &CreateGroupInput{Platform: platform, Name: "invalid", RateMultiplier: 1})
			require.Error(t, err)
			require.Nil(t, groupRepo.created)
		})
	}
}

func TestPlatformBoundaryPreservesRegisteredProtocols(t *testing.T) {
	for _, platform := range domain.ConcretePlatformIDs() {
		t.Run(platform, func(t *testing.T) {
			account := &Account{ID: 1, Platform: platform, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "fixture", "base_url": "https://relay.example.com"}}
			gateway := &GatewayService{cfg: &config.Config{}}
			c, _ := newGeminiNativeTestContext(t)
			request, _, err := gateway.buildUpstreamRequest(t.Context(), c, account, []byte(`{"model":"custom-model","messages":[]}`), "fixture", "apikey", "custom-model", false, false)
			require.NoError(t, err)
			require.NotNil(t, request)
			_, _, err = gateway.GetAccessToken(t.Context(), account)
			require.NoError(t, err)
			resolved, _, err := gateway.resolvePlatform(t.Context(), nil, &Group{Platform: platform}, "test")
			require.NoError(t, err)
			require.Equal(t, platform, resolved)
			repo := &platformBoundaryAccountRepo{accounts: []*Account{account}}
			result, err := (&adminServiceImpl{accountRepo: repo}).BulkUpdateAccounts(t.Context(), &BulkUpdateAccountsInput{AccountIDs: []int64{1}, Status: StatusActive})
			require.NoError(t, err)
			require.Equal(t, 1, result.Success)
		})
	}
	require.NoError(t, ValidateGroupPlatform(PlatformComposite))
	_, _, err := (&GatewayService{}).resolvePlatform(WithResolvedTargetPlatform(t.Context(), PlatformAntigravity), nil, &Group{Platform: PlatformComposite}, "gemini-2.5-flash")
	require.NoError(t, err)
}
