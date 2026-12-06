//go:build unit

package service

import (
	"context"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
)

// accountRepositoryStub provides account lookup and scheduling fixtures.
type accountRepositoryStub struct {
	accounts           []Account
	accountsByID       map[int64]*Account
	listByGroupFunc    func(context.Context, int64, []string) ([]Account, error)
	listByPlatformFunc func(context.Context, []string) ([]Account, error)
}

func (m *accountRepositoryStub) GetByID(_ context.Context, id int64) (*Account, error) {
	if account, ok := m.accountsByID[id]; ok {
		return account, nil
	}
	return nil, errors.New("account not found")
}
func (m *accountRepositoryStub) GetByIDs(_ context.Context, ids []int64) ([]*Account, error) {
	var result []*Account
	for _, id := range ids {
		if account, ok := m.accountsByID[id]; ok {
			result = append(result, account)
		}
	}
	return result, nil
}
func (m *accountRepositoryStub) ExistsByID(_ context.Context, id int64) (bool, error) {
	_, exists := m.accountsByID[id]
	return exists, nil
}
func (m *accountRepositoryStub) ListSchedulableByPlatform(_ context.Context, platform string) ([]Account, error) {
	var result []Account
	for _, account := range m.accounts {
		if account.Platform == platform && account.IsSchedulable() {
			result = append(result, account)
		}
	}
	return result, nil
}
func (m *accountRepositoryStub) ListSchedulableByGroupIDAndPlatform(ctx context.Context, _ int64, platform string) ([]Account, error) {
	return m.ListSchedulableByPlatform(ctx, platform)
}
func (*accountRepositoryStub) Create(context.Context, *Account) error { return nil }
func (*accountRepositoryStub) GetByCRSAccountID(context.Context, string) (*Account, error) {
	return nil, nil
}
func (*accountRepositoryStub) FindByExtraField(context.Context, string, any) ([]Account, error) {
	return nil, nil
}
func (*accountRepositoryStub) ListCRSAccountIDs(context.Context) (map[string]int64, error) {
	return nil, nil
}
func (*accountRepositoryStub) Update(context.Context, *Account) error { return nil }
func (*accountRepositoryStub) Delete(context.Context, int64) error    { return nil }
func (*accountRepositoryStub) List(context.Context, pagination.PaginationParams) ([]Account, *pagination.PaginationResult, error) {
	return nil, nil, nil
}
func (*accountRepositoryStub) ListWithFilters(context.Context, pagination.PaginationParams, string, string, string, string, int64, string) ([]Account, *pagination.PaginationResult, error) {
	return nil, nil, nil
}
func (*accountRepositoryStub) ListAllWithFilters(context.Context, string, string, string, string, int64, string) ([]Account, error) {
	return nil, nil
}
func (*accountRepositoryStub) ListByGroup(context.Context, int64) ([]Account, error) { return nil, nil }
func (*accountRepositoryStub) ListActive(context.Context) ([]Account, error)         { return nil, nil }
func (*accountRepositoryStub) ListByPlatform(context.Context, string) ([]Account, error) {
	return nil, nil
}
func (*accountRepositoryStub) UpdateLastUsed(context.Context, int64) error { return nil }
func (*accountRepositoryStub) BatchUpdateLastUsed(context.Context, map[int64]time.Time) error {
	return nil
}
func (*accountRepositoryStub) SetError(context.Context, int64, string) error     { return nil }
func (*accountRepositoryStub) ClearError(context.Context, int64) error           { return nil }
func (*accountRepositoryStub) SetSchedulable(context.Context, int64, bool) error { return nil }
func (*accountRepositoryStub) AutoPauseExpiredAccounts(context.Context, time.Time) (int64, error) {
	return 0, nil
}
func (*accountRepositoryStub) BindGroups(context.Context, int64, []int64) error   { return nil }
func (*accountRepositoryStub) ListSchedulable(context.Context) ([]Account, error) { return nil, nil }
func (*accountRepositoryStub) ListSchedulableByGroupID(context.Context, int64) ([]Account, error) {
	return nil, nil
}
func (m *accountRepositoryStub) ListSchedulableByPlatforms(ctx context.Context, platforms []string) ([]Account, error) {
	if m.listByPlatformFunc != nil {
		return m.listByPlatformFunc(ctx, platforms)
	}
	var result []Account
	platformSet := make(map[string]bool)
	for _, platform := range platforms {
		platformSet[platform] = true
	}
	for _, account := range m.accounts {
		if platformSet[account.Platform] && account.IsSchedulable() {
			result = append(result, account)
		}
	}
	return result, nil
}
func (m *accountRepositoryStub) ListSchedulableByGroupIDAndPlatforms(ctx context.Context, groupID int64, platforms []string) ([]Account, error) {
	if m.listByGroupFunc != nil {
		return m.listByGroupFunc(ctx, groupID, platforms)
	}
	return m.ListSchedulableByPlatforms(ctx, platforms)
}
func (m *accountRepositoryStub) ListSchedulableUngroupedByPlatform(ctx context.Context, platform string) ([]Account, error) {
	return m.ListSchedulableByPlatform(ctx, platform)
}
func (m *accountRepositoryStub) ListSchedulableUngroupedByPlatforms(ctx context.Context, platforms []string) ([]Account, error) {
	return m.ListSchedulableByPlatforms(ctx, platforms)
}
func (m *accountRepositoryStub) ListModelAvailabilityCandidates(ctx context.Context, _ *int64, platforms []string, _ bool) ([]Account, error) {
	return m.ListSchedulableByPlatforms(ctx, platforms)
}
func (*accountRepositoryStub) SetRateLimited(context.Context, int64, time.Time) error { return nil }
func (*accountRepositoryStub) SetModelRateLimit(context.Context, int64, string, time.Time, ...string) error {
	return nil
}
func (*accountRepositoryStub) SetOverloaded(context.Context, int64, time.Time) error { return nil }
func (*accountRepositoryStub) SetTempUnschedulable(context.Context, int64, time.Time, string) error {
	return nil
}
func (*accountRepositoryStub) ClearTempUnschedulable(context.Context, int64) error      { return nil }
func (*accountRepositoryStub) ClearRateLimit(context.Context, int64) error              { return nil }
func (*accountRepositoryStub) ClearAntigravityQuotaScopes(context.Context, int64) error { return nil }
func (*accountRepositoryStub) ClearModelRateLimits(context.Context, int64) error        { return nil }
func (*accountRepositoryStub) ClearModelRateLimit(context.Context, int64, string) error { return nil }
func (*accountRepositoryStub) UpdateSessionWindow(context.Context, int64, *time.Time, *time.Time, string) error {
	return nil
}
func (*accountRepositoryStub) UpdateSessionWindowEnd(context.Context, int64, time.Time) error {
	return nil
}
func (*accountRepositoryStub) UpdateExtra(context.Context, int64, map[string]any) error { return nil }

func (*accountRepositoryStub) UpdateOpenAISubscriptionState(context.Context, int64, *Account, map[string]any, []string) (bool, error) {
	return false, nil
}
func (*accountRepositoryStub) BulkUpdate(context.Context, []int64, AccountBulkUpdate) (int64, error) {
	return 0, nil
}
func (*accountRepositoryStub) IncrementQuotaUsed(context.Context, int64, float64) error { return nil }
func (*accountRepositoryStub) ResetQuotaUsedAndClearRateLimitCooldown(context.Context, int64) error {
	return nil
}
func (*accountRepositoryStub) RevertProxyFallback(context.Context, int64) error { return nil }
func (*accountRepositoryStub) ListShadowsByParent(context.Context, int64) ([]*Account, error) {
	return nil, nil
}

var _ AccountRepository = (*accountRepositoryStub)(nil)
