//go:build unit

package service

import (
	"context"
	"testing"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/stretchr/testify/require"
)

type activeQuotaSamplingRepo struct {
	quotaSnapshotRefreshRepoStub
	active bool
}

func (r *activeQuotaSamplingRepo) HasRecentOpenAIConsumption(context.Context, string, time.Time) (bool, error) {
	return r.active, nil
}

func (r *activeQuotaSamplingRepo) UpdateOpenAICodexWhamSnapshotIfNewer(ctx context.Context, id int64, identity *Account, generation string, updates map[string]any) (bool, error) {
	changed, err := r.quotaSnapshotRefreshRepoStub.UpdateOpenAICodexWhamSnapshotIfNewer(ctx, id, identity, generation, updates)
	if changed {
		r.mu.Lock()
		defer r.mu.Unlock()
		for i := range r.accounts {
			if r.accounts[i].ID == id {
				r.accounts[i].Extra = cloneQuotaSnapshotMap(updates)
			}
		}
	}
	return changed, err
}

func TestOpenAIQuotaSamplingActiveCadenceAndMemberCoalescing(t *testing.T) {
	now := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	first := quotaSnapshotParent(1, StatusActive, true)
	first.Credentials = map[string]any{"access_token": "first", "chatgpt_account_id": "workspace", "chatgpt_user_id": "member"}
	second := first
	second.ID = 2
	second.Credentials = map[string]any{"access_token": "second", "chatgpt_account_id": "workspace", "chatgpt_user_id": "member"}
	repo := &activeQuotaSamplingRepo{quotaSnapshotRefreshRepoStub: quotaSnapshotRefreshRepoStub{accounts: []Account{first, second}}, active: true}
	usage := quotaSnapshotTestUsage()
	usage.queryIdentity = &first
	usage.windowsObservedAt = now
	usage.windowsQueryStartedAt = now.Add(-time.Second)
	reader := &quotaSnapshotUsageReaderStub{usage: usage}
	svc := NewOpenAIQuotaSnapshotRefreshService(repo, reader)
	t.Cleanup(svc.Stop)
	svc.now = func() time.Time { return now }
	svc.nextDelay = func() time.Duration { return 12 * time.Minute }
	require.NoError(t, svc.RunOnce(t.Context()))
	require.Equal(t, []int64{1}, reader.calls)
	require.Len(t, repo.wham, 2)
	require.Equal(t, repo.whamGeneration[1], repo.whamGeneration[2])
	for _, advance := range []time.Duration{0, 59 * time.Second} {
		now = now.Add(advance)
		require.NoError(t, svc.RunOnce(t.Context()))
		require.Len(t, reader.calls, 1)
	}
	now = now.Add(time.Second)
	usage.windowsObservedAt = now
	require.NoError(t, svc.RunOnce(t.Context()))
	require.Len(t, reader.calls, 2)
	// A new process respects the persisted one-minute generation as well.
	restarted := NewOpenAIQuotaSnapshotRefreshService(repo, reader)
	t.Cleanup(restarted.Stop)
	restarted.now = svc.now
	require.NoError(t, restarted.RunOnce(t.Context()))
	require.Len(t, reader.calls, 2)
	repo.active = false
	now = now.Add(2 * time.Minute)
	require.NoError(t, svc.RunOnce(t.Context()))
	require.Len(t, reader.calls, 2)
	now = now.Add(10 * time.Minute)
	usage.windowsObservedAt = now
	require.NoError(t, svc.RunOnce(t.Context()))
	require.Len(t, reader.calls, 3)
	// New traffic shortens a previously scheduled 12-minute idle delay.
	repo.active = true
	now = now.Add(time.Minute)
	usage.windowsObservedAt = now
	require.NoError(t, svc.RunOnce(t.Context()))
	require.Len(t, reader.calls, 4)
	reader.errors = map[int64]error{1: infraerrors.New(502, "OPENAI_UPSTREAM_RATE_LIMITED", "rate limited"), 2: infraerrors.New(502, "OPENAI_UPSTREAM_RATE_LIMITED", "rate limited")}
	now = now.Add(time.Minute)
	require.NoError(t, svc.RunOnce(t.Context()))
	before := len(reader.calls)
	now = now.Add(time.Minute)
	require.NoError(t, svc.RunOnce(t.Context()))
	require.Len(t, reader.calls, before, "active traffic must respect provider backoff")
}

func TestOpenAIQuotaSamplingUsesAbsoluteFiveHourBoundary(t *testing.T) {
	start := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member"}}
	matched := true
	usage := &OpenAIQuotaUsage{windowsQueryStartedAt: start, windowsObservedAt: start.Add(5 * time.Second), queryIdentity: account, workspaceMatched: &matched, memberMatched: &matched, PlanType: "business", RateLimit: &OpenAIRateLimit{PrimaryWindow: &OpenAIRateLimitWindow{UsedPercent: 40, LimitWindowSeconds: 18000, ResetAfterSeconds: 3600, ResetAt: end.Unix()}}}
	updates := buildCodexWhamWindowExtraUpdates(usage, usage.windowsObservedAt, false)
	require.Equal(t, end.Format(time.RFC3339), updates["codex_wham_5h_reset_at"])
	require.Equal(t, start.Format(time.RFC3339Nano), updates["codex_wham_query_started_at"])
	readings := BuildOpenAIQuotaObservations(account, updates)
	require.Len(t, readings, 2)
	require.True(t, readings[0].Verified)
	require.Equal(t, start, readings[0].QueryStarted)
	require.Equal(t, end, readings[0].ResetAt)
	require.False(t, readings[1].Present)
	usage.RateLimit = &OpenAIRateLimit{PrimaryWindow: &OpenAIRateLimitWindow{UsedPercent: 40, LimitWindowSeconds: 604800, ResetAfterSeconds: 86400, ResetAt: end.Add(24 * time.Hour).Unix()}}
	updates = buildCodexWhamWindowExtraUpdates(usage, usage.windowsObservedAt, false)
	readings = BuildOpenAIQuotaObservations(account, updates)
	require.False(t, readings[0].Present)
	require.Nil(t, updates["codex_wham_5h_reported_reset_at"])
	require.True(t, readings[1].Verified)
}

func TestOpenAIQuotaSamplingSharesWindowsWhenCreditDetailsFail(t *testing.T) {
	first := quotaSnapshotParent(1, StatusActive, true)
	first.Credentials = map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member"}
	second := first
	second.ID = 2
	repo := &activeQuotaSamplingRepo{quotaSnapshotRefreshRepoStub: quotaSnapshotRefreshRepoStub{accounts: []Account{first, second}}, active: true}
	usage := quotaSnapshotTestUsage()
	usage.queryIdentity = &first
	usage.Warning = &OpenAIUpstreamHealth{Kind: "upstream_error", Source: "reset_credits", Message: "credit details unavailable"}
	reader := &quotaSnapshotUsageReaderStub{usage: usage}
	svc := NewOpenAIQuotaSnapshotRefreshService(repo, reader)
	t.Cleanup(svc.Stop)
	svc.now = func() time.Time { return usage.windowsObservedAt }
	require.NoError(t, svc.RunOnce(t.Context()))
	require.Len(t, reader.calls, 1)
	require.Len(t, repo.wham, 2)
	require.Equal(t, repo.whamGeneration[1], repo.whamGeneration[2])
}
