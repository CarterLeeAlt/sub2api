//go:build unit

package service

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	"github.com/stretchr/testify/require"
)

type officialQuotaUsageRepo struct {
	usageBatchLogRepoStub
	member, pool         string
	err                  error
	consumptionAccountID int64
	windowStats          map[time.Time]*usagestats.AccountStats
	windowErr            error
	observations         map[string][]OpenAIQuotaObservation
	windowCalls          []struct {
		accountID int64
		start     time.Time
	}
}

func (r *officialQuotaUsageRepo) GetOpenAIConsumptionStats(_ context.Context, accountID int64) (*OfficialConsumptionStats, error) {
	r.consumptionAccountID = accountID
	return &OfficialConsumptionStats{CostUSD: 123, Requests: 100}, r.err
}

func (r *officialQuotaUsageRepo) GetOpenAIQuotaEstimates(_ context.Context, member, pool string, now time.Time) (map[string]*OpenAIQuotaEstimate, error) {
	r.member, r.pool = member, pool
	if r.observations != nil {
		estimates := map[string]*OpenAIQuotaEstimate{}
		for window, readings := range r.observations {
			estimates[window] = EstimateOpenAIQuota(readings, now)
		}
		return estimates, r.err
	}
	total := 50.0
	return map[string]*OpenAIQuotaEstimate{"5h": {Status: "ready", TotalUSD: &total, WindowCostUSD: 2}, "7d": {Status: "ready", TotalUSD: &total, WindowCostUSD: 10}}, r.err
}

func (r *officialQuotaUsageRepo) GetAccountWindowStats(_ context.Context, accountID int64, start time.Time) (*usagestats.AccountStats, error) {
	r.windowCalls = append(r.windowCalls, struct {
		accountID int64
		start     time.Time
	}{accountID, start})
	return r.windowStats[start], r.windowErr
}

func TestAccountUsageOfficialQuotaUsesMemberPoolAndRetainedLedger(t *testing.T) {
	for _, scenario := range []string{"main", "spark", "spark_identity_unavailable", "no_five_hour", "no_windows", "unknown_member", "unavailable", "display_unavailable", "weekly_period"} {
		t.Run(scenario, func(t *testing.T) {
			now := time.Now().UTC().Truncate(time.Second)
			fiveHourPresent := scenario != "no_five_hour" && scenario != "no_windows"
			sevenDayPresent := scenario != "no_windows"
			fiveHourStart := now.Add(-4*time.Hour - OpenAIQuotaObservationResetJitter)
			sevenDayStart := now.Add(-6 * 24 * time.Hour)
			parent := Account{ID: 11, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member"}}
			account := parent
			account.Extra = map[string]any{codexWhamPresenceSchemaKey: codexWhamPresenceSchemaV1, codexWhamUsageUpdatedAtKey: formatCodexWhamSnapshotGeneration(now), codexWham5hWindowPresentKey: fiveHourPresent, codexWham7dWindowPresentKey: sevenDayPresent, codexWham5hUsedPercentKey: 20.0, codexWham7dUsedPercentKey: 60.0, "codex_wham_5h_reset_at": now.Add(time.Hour).Format(time.RFC3339), "codex_wham_7d_reset_at": now.Add(24 * time.Hour).Format(time.RFC3339)}
			if scenario == "weekly_period" {
				sevenDayStart = now.Add(-8 * 24 * time.Hour)
				account.Extra[OpenAIWeeklyPeriodStartKey] = sevenDayStart.Format(time.RFC3339)
			}
			if scenario == "spark" {
				account.ID = 12
				account.ParentAccountID = &parent.ID
				account.QuotaDimension = QuotaDimensionSpark
				account.Credentials = nil
			}
			if scenario == "spark_identity_unavailable" {
				missingParent := int64(999)
				account.ID = 12
				account.ParentAccountID = &missingParent
				account.QuotaDimension = QuotaDimensionSpark
			}
			if scenario == "unknown_member" {
				account.Credentials = nil
			}
			repo := &officialQuotaUsageRepo{windowStats: map[time.Time]*usagestats.AccountStats{
				fiveHourStart: {Requests: 3, Tokens: 1200, Cost: 7, StandardCost: 8, UserCost: 9},
				sevenDayStart: {Requests: 17, Tokens: 23000, Cost: 31, StandardCost: 37, UserCost: 41},
			}}
			if scenario == "unavailable" {
				repo.err = errors.New("database unavailable")
			}
			if scenario == "display_unavailable" {
				repo.windowErr = errors.New("usage logs unavailable")
			}
			svc := &AccountUsageService{accountRepo: &stubOpenAIAccountRepo{accounts: []Account{parent, account}}, usageLogRepo: repo, cache: NewUsageCache(), openAIQuotaService: &OpenAIQuotaService{}}
			svc.cache.openAIProbeCache.Store(account.ID, now.Add(time.Hour))
			usage, err := svc.getOpenAIUsage(t.Context(), &account, false)
			require.NoError(t, err)
			require.Equal(t, account.ID, repo.consumptionAccountID)
			if scenario == "unavailable" {
				require.Equal(t, "consumption_unavailable", usage.OpenAIConsumption.Error)
			} else {
				require.Equal(t, &OfficialConsumptionStats{CostUSD: 123, Requests: 100}, usage.OpenAIConsumption)
			}
			if scenario == "unknown_member" || scenario == "spark_identity_unavailable" {
				require.Empty(t, repo.member)
			} else {
				require.Equal(t, OpenAIConsumptionIdentity(&parent), repo.member)
			}
			if scenario == "spark" || scenario == "spark_identity_unavailable" {
				require.Equal(t, "spark", repo.pool)
			} else {
				require.Equal(t, "main", repo.pool)
			}
			var expectedStarts []time.Time
			for _, window := range []struct {
				progress    *UsageProgress
				present     bool
				start       time.Time
				utilization float64
				costUSD     float64
				stats       *WindowStats
			}{
				{usage.FiveHour, fiveHourPresent, fiveHourStart, 20, 2, &WindowStats{Requests: 3, Tokens: 1200, Cost: 7, StandardCost: 8, UserCost: 9}},
				{usage.SevenDay, sevenDayPresent, sevenDayStart, 60, 10, &WindowStats{Requests: 17, Tokens: 23000, Cost: 31, StandardCost: 37, UserCost: 41}},
			} {
				if !window.present {
					require.Nil(t, window.progress)
					continue
				}
				expectedStarts = append(expectedStarts, window.start)
				require.NotNil(t, window.progress)
				require.Equal(t, window.utilization, window.progress.Utilization)
				if scenario == "display_unavailable" {
					require.Nil(t, window.progress.WindowStats)
				} else {
					require.Equal(t, window.stats, window.progress.WindowStats)
				}
				require.NotNil(t, window.progress.OfficialQuota)
				switch scenario {
				case "unknown_member", "spark_identity_unavailable":
					require.Equal(t, "collecting", window.progress.OfficialQuota.Status)
					require.Equal(t, "identity_unknown", window.progress.OfficialQuota.Reason)
					require.Nil(t, window.progress.OfficialQuota.TotalUSD)
				case "unavailable":
					require.Equal(t, "unavailable", window.progress.OfficialQuota.Status)
					require.Equal(t, "observation_unavailable", window.progress.OfficialQuota.Reason)
					require.Nil(t, window.progress.OfficialQuota.TotalUSD)
				default:
					require.Equal(t, "ready", window.progress.OfficialQuota.Status)
					require.NotNil(t, window.progress.OfficialQuota.TotalUSD)
					require.InDelta(t, 50, *window.progress.OfficialQuota.TotalUSD, 1e-10)
					require.Equal(t, window.costUSD, window.progress.OfficialQuota.WindowCostUSD)
				}
			}
			require.Len(t, repo.windowCalls, len(expectedStarts))
			for i, call := range repo.windowCalls {
				require.Equal(t, account.ID, call.accountID)
				require.Equal(t, expectedStarts[i], call.start)
			}
		})
	}
}

func TestAccountUsageOfficialQuotaImmediateAfterLogsCleared(t *testing.T) {
	for _, samples := range []int{1, 2} {
		t.Run(fmt.Sprintf("samples_%d", samples), func(t *testing.T) {
			now := time.Now().UTC().Truncate(time.Second)
			account := Account{ID: 56, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
				Credentials: map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member"},
				Extra: map[string]any{codexWhamPresenceSchemaKey: codexWhamPresenceSchemaV1, codexWhamUsageUpdatedAtKey: formatCodexWhamSnapshotGeneration(now),
					codexWham5hWindowPresentKey: true, codexWham7dWindowPresentKey: true, codexWham5hUsedPercentKey: 2.0, codexWham7dUsedPercentKey: 2.0,
					"codex_wham_5h_reset_at": now.Add(time.Hour).Format(time.RFC3339), "codex_wham_7d_reset_at": now.Add(24 * time.Hour).Format(time.RFC3339)}}
			repo := &officialQuotaUsageRepo{observations: map[string][]OpenAIQuotaObservation{}}
			for _, window := range []string{"5h", "7d"} {
				for i := range samples {
					cost, used := 1.0+float64(i), 2.0+float64(i)*2
					at := now.Add(time.Duration(i-samples) * time.Minute)
					repo.observations[window] = append(repo.observations[window], OpenAIQuotaObservation{
						MemberIdentity: OpenAIConsumptionIdentity(&account), Pool: "main", Window: window, Present: true, Verified: true,
						QueryStarted: at, QueryEnded: at.Add(time.Second), PeriodStart: now.Add(-time.Hour), ResetAt: now.Add(time.Hour),
						WindowSeconds: 7200, Plan: "business", CostUSD: cost, UsedPercent: used, Requests: int64(i + 1), Workloads: map[string]float64{"model": cost},
					})
				}
			}
			svc := &AccountUsageService{accountRepo: &stubOpenAIAccountRepo{accounts: []Account{account}}, usageLogRepo: repo, cache: NewUsageCache(), openAIQuotaService: &OpenAIQuotaService{}}
			svc.cache.openAIProbeCache.Store(account.ID, now.Add(time.Hour))
			usage, err := svc.getOpenAIUsage(t.Context(), &account, false)
			require.NoError(t, err)
			for _, progress := range []*UsageProgress{usage.FiveHour, usage.SevenDay} {
				require.NotNil(t, progress)
				require.NotNil(t, progress.OfficialQuota)
				require.Equal(t, "ready", progress.OfficialQuota.Status)
				require.Equal(t, samples, progress.OfficialQuota.Samples)
				require.NotNil(t, progress.OfficialQuota.TotalUSD)
				require.InDelta(t, 50, *progress.OfficialQuota.TotalUSD, 1e-9)
			}
		})
	}
}
