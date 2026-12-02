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
	for _, scenario := range []string{"main", "spark", "spark_identity_unavailable", "no_five_hour", "no_windows", "unknown_member", "unavailable", "display_unavailable", "weekly_period", "expired"} {
		t.Run(scenario, func(t *testing.T) {
			now := time.Now().UTC().Truncate(time.Second)
			fiveHourPresent := scenario != "no_five_hour" && scenario != "no_windows"
			sevenDayPresent := scenario != "no_windows"
			fiveHourStart := now.Add(-4*time.Hour - OpenAIQuotaObservationResetJitter)
			sevenDayStart := now.Add(-6 * 24 * time.Hour)
			parent := Account{ID: 11, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member"}}
			account := parent
			account.Extra = map[string]any{codexWhamPresenceSchemaKey: codexWhamPresenceSchemaV1, codexWhamUsageUpdatedAtKey: formatCodexWhamSnapshotGeneration(now), codexWham5hWindowPresentKey: fiveHourPresent, codexWham7dWindowPresentKey: sevenDayPresent, codexWham5hUsedPercentKey: 20.0, codexWham7dUsedPercentKey: 60.0, "codex_wham_5h_reset_at": now.Add(time.Hour).Format(time.RFC3339), "codex_wham_7d_reset_at": now.Add(24 * time.Hour).Format(time.RFC3339)}
			if scenario == "expired" {
				account.Extra["codex_wham_5h_reset_at"], account.Extra["codex_wham_7d_reset_at"] = now.Format(time.RFC3339), now.Format(time.RFC3339)
			}
			if scenario == "weekly_period" {
				// 周期内重置/换档产生的起点位于当前 7d 窗口 [now-6d, now] 之内，不得倒流到上一周期。
				sevenDayStart = now.Add(-2 * 24 * time.Hour)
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
				if scenario == "expired" {
					require.Zero(t, window.progress.Utilization)
					requireQuotaCollecting(t, window.progress.OfficialQuota, "window_expired")
					continue
				}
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
				if scenario != "expired" {
					require.Equal(t, expectedStarts[i], call.start)
				}
			}
		})
	}
}

func TestAccountUsageOfficialQuotaPairedObservationsAfterLogsCleared(t *testing.T) {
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
					cost, used := 1.0+float64(i)*1.5, 2.0+float64(i)*3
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
				require.Equal(t, samples, progress.OfficialQuota.Samples)
				if samples == 1 {
					require.Equal(t, "collecting", progress.OfficialQuota.Status)
					require.Equal(t, "insufficient_samples", progress.OfficialQuota.Reason)
					require.Nil(t, progress.OfficialQuota.TotalUSD)
					continue
				}
				require.Equal(t, "ready", progress.OfficialQuota.Status)
				require.NotNil(t, progress.OfficialQuota.TotalUSD)
				require.InDelta(t, 50, *progress.OfficialQuota.TotalUSD, 1e-9)
			}
		})
	}
}

func TestAccountUsageOfficialQuotaKeepsCurrentBoundaryEstimateAcrossCycles(t *testing.T) {
	for _, pool := range []string{"main", "spark"} {
		for _, state := range []string{"boundary_overlap", "pending_usage", "observation_stale"} {
			t.Run(pool+"/"+state, func(t *testing.T) {
				now := time.Now().UTC().Truncate(time.Second)
				parent := Account{ID: 71, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
					Credentials: map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member"}}
				account := parent
				account.Extra = map[string]any{codexWhamPresenceSchemaKey: codexWhamPresenceSchemaV1,
					codexWhamUsageUpdatedAtKey:  formatCodexWhamSnapshotGeneration(now),
					codexWham5hWindowPresentKey: true, codexWham7dWindowPresentKey: true,
					codexWham5hUsedPercentKey: 46.0, codexWham7dUsedPercentKey: 46.0,
					"codex_wham_5h_reset_at": now.Add(4 * time.Hour).Format(time.RFC3339),
					"codex_wham_7d_reset_at": now.Add(167 * time.Hour).Format(time.RFC3339)}
				if pool == "spark" {
					account.ID, account.ParentAccountID, account.QuotaDimension = 72, &parent.ID, QuotaDimensionSpark
					account.Credentials = nil
				}
				repo := &officialQuotaUsageRepo{observations: map[string][]OpenAIQuotaObservation{}}
				for _, window := range []string{"5h", "7d"} {
					duration := 5 * time.Hour
					if window == "7d" {
						duration = 7 * 24 * time.Hour
					}
					period := now.Add(-time.Hour)
					at := now.Add(-10 * time.Minute)
					if state == "observation_stale" {
						at = at.Add(-40 * time.Minute)
					}
					makeReading := func(at, start time.Time, used, cost float64, requests int64) OpenAIQuotaObservation {
						return OpenAIQuotaObservation{MemberIdentity: OpenAIConsumptionIdentity(&parent), Pool: pool, Window: window,
							Present: true, Verified: true, QueryStarted: at, QueryEnded: at.Add(time.Second),
							PeriodStart: start, ResetAt: start.Add(duration), WindowSeconds: int(duration.Seconds()), Plan: "business",
							UsedPercent: used, CostUSD: cost, Requests: requests, Workloads: map[string]float64{"model": cost}}
					}
					oldStart := period.Add(-duration)
					readings := []OpenAIQuotaObservation{
						makeReading(period.Add(-30*time.Minute), oldStart, 40, 100, 10),
						makeReading(period.Add(-20*time.Minute), oldStart, 50, 172.336, 20),
						makeReading(at, period, 45, 0, 0),
						makeReading(at.Add(2*time.Minute), period, 48, .68, 1),
					}
					readings[2].Boundary, readings[2].BoundaryCostUSD = 1, .1
					readings[3].Boundary, readings[3].BoundaryCostUSD = 1, .2
					if state == "pending_usage" {
						next := readings[3]
						next.QueryStarted, next.QueryEnded = next.QueryStarted.Add(time.Minute), next.QueryEnded.Add(time.Minute)
						next.Pending = 1
						readings = append(readings, next)
					}
					repo.observations[window] = readings
				}
				svc := &AccountUsageService{accountRepo: &stubOpenAIAccountRepo{accounts: []Account{parent, account}}, usageLogRepo: repo, cache: NewUsageCache(), openAIQuotaService: &OpenAIQuotaService{}}
				svc.cache.openAIProbeCache.Store(account.ID, now.Add(time.Hour))
				usage, err := svc.getOpenAIUsage(t.Context(), &account, false)
				require.NoError(t, err)
				require.Equal(t, pool, repo.pool)
				for window, progress := range map[string]*UsageProgress{"5h": usage.FiveHour, "7d": usage.SevenDay} {
					require.NotNil(t, progress)
					estimate := progress.OfficialQuota
					require.NotNil(t, estimate)
					require.NotNil(t, estimate.TotalUSD)
					require.InDelta(t, .68/3*100, *estimate.TotalUSD, 1e-9)
					require.InDelta(t, 14.5, *estimate.LowerUSD, 1e-9)
					require.InDelta(t, 44, *estimate.UpperUSD, 1e-9)
					require.Equal(t, repo.observations[window][2].QueryEnded, *estimate.SampleFrom)
					require.Equal(t, repo.observations[window][3].QueryEnded, *estimate.SampleTo)
					require.Equal(t, "ready", estimate.Status)
					require.Equal(t, state, estimate.Reason)
				}
			})
		}
	}
}
