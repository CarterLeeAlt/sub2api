//go:build unit

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	"github.com/stretchr/testify/require"
)

type officialQuotaUsageRepo struct {
	usageBatchLogRepoStub
	member, pool string
	err          error
	legacyCalls  int
}

func (r *officialQuotaUsageRepo) GetOpenAIConsumptionStats(context.Context, int64) (*OfficialConsumptionStats, error) {
	return &OfficialConsumptionStats{CostUSD: 123, Requests: 100}, r.err
}

func (r *officialQuotaUsageRepo) GetOpenAIQuotaEstimates(_ context.Context, member, pool string, _ time.Time) (map[string]*OpenAIQuotaEstimate, error) {
	r.member, r.pool = member, pool
	total := 50.0
	return map[string]*OpenAIQuotaEstimate{"5h": {Status: "ready", TotalUSD: &total, WindowCostUSD: 2}, "7d": {Status: "ready", TotalUSD: &total, WindowCostUSD: 10}}, r.err
}

func (r *officialQuotaUsageRepo) GetAccountWindowStats(context.Context, int64, time.Time) (*usagestats.AccountStats, error) {
	r.legacyCalls++
	return nil, errors.New("unbounded request-log query")
}

func TestAccountUsageOfficialQuotaUsesMemberPoolAndRetainedLedger(t *testing.T) {
	for _, scenario := range []string{"main", "spark", "spark_identity_unavailable", "no_five_hour", "unknown_member", "unavailable"} {
		t.Run(scenario, func(t *testing.T) {
			now := time.Now()
			parent := Account{ID: 11, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member"}}
			account := parent
			account.Extra = map[string]any{codexWhamPresenceSchemaKey: codexWhamPresenceSchemaV1, codexWhamUsageUpdatedAtKey: formatCodexWhamSnapshotGeneration(now), codexWham5hWindowPresentKey: scenario != "no_five_hour", codexWham7dWindowPresentKey: true, codexWham5hUsedPercentKey: 20.0, codexWham7dUsedPercentKey: 60.0, "codex_wham_5h_reset_at": now.Add(time.Hour).Format(time.RFC3339), "codex_wham_7d_reset_at": now.Add(24 * time.Hour).Format(time.RFC3339)}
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
			repo := &officialQuotaUsageRepo{}
			if scenario == "unavailable" {
				repo.err = errors.New("database unavailable")
			}
			svc := &AccountUsageService{accountRepo: &stubOpenAIAccountRepo{accounts: []Account{parent, account}}, usageLogRepo: repo, cache: NewUsageCache(), openAIQuotaService: &OpenAIQuotaService{}}
			svc.cache.openAIProbeCache.Store(account.ID, now.Add(time.Hour))
			usage, err := svc.getOpenAIUsage(t.Context(), &account, false)
			require.NoError(t, err)
			require.Zero(t, repo.legacyCalls)
			require.NotNil(t, usage.SevenDay)
			require.Nil(t, usage.SevenDay.WindowStats)
			if scenario == "no_five_hour" {
				require.Nil(t, usage.FiveHour)
			} else {
				require.NotNil(t, usage.FiveHour)
			}
			switch scenario {
			case "unknown_member", "spark_identity_unavailable":
				require.Equal(t, "identity_unknown", usage.SevenDay.OfficialQuota.Reason)
			case "unavailable":
				require.Equal(t, "observation_unavailable", usage.SevenDay.OfficialQuota.Reason)
				require.Equal(t, "consumption_unavailable", usage.OpenAIConsumption.Error)
			default:
				require.InDelta(t, 50, *usage.SevenDay.OfficialQuota.TotalUSD, 1e-10)
				require.Equal(t, OpenAIConsumptionIdentity(&parent), repo.member)
			}
			if scenario == "spark" || scenario == "spark_identity_unavailable" {
				require.Equal(t, "spark", repo.pool)
			} else {
				require.Equal(t, "main", repo.pool)
			}
		})
	}
}
