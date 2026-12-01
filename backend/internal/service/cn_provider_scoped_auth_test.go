//go:build unit

package service

import (
	"context"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/stretchr/testify/require"
)

type cnScopedAccountRepoStub struct {
	AccountRepository
	account *Account
}

func (r *cnScopedAccountRepoStub) GetByID(_ context.Context, _ int64) (*Account, error) {
	return r.account, nil
}

type cnScopedFailUpstreamStub struct {
	HTTPUpstream
	called bool
}

func (u *cnScopedFailUpstreamStub) Do(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	u.called = true
	return nil, nil
}

func TestCNProviderProbes_ReverifyScopedAdminAccessAfterReload(t *testing.T) {
	// 账号在分页之后已被移出授权分组 1（现位于分组 99），再次加载必须拒绝探测且绝不发起上游请求。
	principal := &adminaccess.Principal{
		Policy: adminaccess.Policy{
			Rules: []adminaccess.Rule{{
				Permissions:  []string{"accounts.quota_summary.read"},
				GroupIDs:     []int64{1},
				AccountTypes: []string{AccountTypeAPIKey},
				Platforms:    []string{PlatformZhipu, PlatformDeepseek},
			}},
		},
	}
	ctx := WithScopedAdminAccountOperation(adminaccess.WithPrincipal(context.Background(), principal), "accounts.quota_summary.read")

	t.Run("zhipu coding plan probe rejects moved account before upstream request", func(t *testing.T) {
		moved := &Account{
			ID:          201,
			Platform:    PlatformZhipu,
			Type:        AccountTypeAPIKey,
			GroupIDs:    []int64{99},
			Credentials: map[string]any{"account_mode": "coding", "api_key": "secret-key"},
		}
		upstream := &cnScopedFailUpstreamStub{}
		svc := NewCNProviderQuotaService(&cnScopedAccountRepoStub{account: moved}, nil, upstream, nil)
		_, err := svc.QueryUsage(ctx, moved.ID)
		require.Error(t, err)
		require.False(t, upstream.called, "越权账号不应触发任何上游网络请求")
	})

	t.Run("deepseek balance probe rejects moved account before upstream request", func(t *testing.T) {
		moved := &Account{
			ID:          202,
			Platform:    PlatformDeepseek,
			Type:        AccountTypeAPIKey,
			GroupIDs:    []int64{99},
			Credentials: map[string]any{"api_key": "secret-key"},
		}
		upstream := &cnScopedFailUpstreamStub{}
		svc := NewCNProviderBalanceService(&cnScopedAccountRepoStub{account: moved}, nil, upstream, nil)
		_, err := svc.QueryBalance(ctx, moved.ID)
		require.Error(t, err)
		require.False(t, upstream.called, "越权账号不应触发任何上游网络请求")
	})
}
