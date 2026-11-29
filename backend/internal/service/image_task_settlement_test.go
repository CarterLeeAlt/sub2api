//go:build unit

package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type imageSettlementBilling struct {
	UsageBillingRepository
	DurableImageUsageRepository
	applied map[string]bool
	charged float64
	calls   int
	logs    *openAIRecordUsageLogRepoStub
}

func (s *imageSettlementBilling) ApplyImageUsage(ctx context.Context, usage *ImageTaskUsage) (*UsageBillingApplyResult, error) {
	copy := *usage.Log
	copy.BillingSettled = !usage.SimpleMode
	if _, err := s.logs.Create(ctx, &copy); err != nil {
		s.calls++
		return nil, err
	}
	return s.Apply(ctx, usage.Command)
}

func (*imageSettlementBilling) LoadImagePlatformQuota(context.Context, int64, string, time.Time, *UserPlatformQuotaCacheEntry) (*ImagePlatformQuota, error) {
	return nil, nil
}

func (s *imageSettlementBilling) Apply(_ context.Context, cmd *UsageBillingCommand) (*UsageBillingApplyResult, error) {
	s.calls++
	if s.applied[cmd.RequestID] {
		return &UsageBillingApplyResult{}, nil
	}
	s.applied[cmd.RequestID] = true
	s.charged += cmd.BalanceCost
	return &UsageBillingApplyResult{Applied: true}, nil
}

func TestImageTaskSettlementFreezesPricesAndRetriesReceiptWithoutDoubleCharge(t *testing.T) {
	logs := &openAIRecordUsageLogRepoStub{inserted: true, err: errors.New("receipt database interrupted")}
	gateway := newOpenAIRecordUsageServiceForTest(logs, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
	gateway.resolver = NewModelPricingResolver(nil, gateway.billingService)
	ledger := &imageSettlementBilling{applied: make(map[string]bool), logs: logs}
	gateway.SetImageTaskUsageRepository(ledger)
	price := 0.25
	groupID := int64(7)
	group := &Group{ID: groupID, Platform: PlatformOpenAI, Hydrated: true, RateMultiplier: 1,
		ModelPricing: []ChannelModelPricing{{Models: []string{"gpt-image-2"}, BillingMode: BillingModeToken, InputPrice: &price, OutputPrice: &price}}}
	input := &OpenAIRecordUsageInput{Result: &OpenAIForwardResult{Model: "gpt-image-2", ImageEndpoint: true, ImageCount: 1, Usage: OpenAIUsage{InputTokens: 4, OutputTokens: 8}},
		APIKey: &APIKey{ID: 2, Key: "never-persist-this-secret", GroupID: &groupID, Group: group}, User: &User{ID: 1}, Account: newOpenAIImagesAPIKeyAccount()}
	frozen, err := gateway.PrepareImageTaskUsage(t.Context(), "imgtask_fixture", input, true)
	require.NoError(t, err)
	require.Equal(t, "image_task:imgtask_fixture", frozen.Command.RequestID)
	require.Equal(t, float64(3), frozen.Command.BalanceCost)
	data, err := json.Marshal(frozen)
	require.NoError(t, err)
	require.NotContains(t, string(data), "never-persist-this-secret")
	require.NotContains(t, string(data), "Credentials")
	price = 99 // A restart must not resolve this new card.
	var restored ImageTaskUsage
	require.NoError(t, json.Unmarshal(data, &restored))
	require.ErrorContains(t, gateway.RecordImageTaskUsage(t.Context(), &restored, nil), "receipt database interrupted")
	require.Zero(t, ledger.charged, "a failed receipt rolls back the money transaction")
	logs.err = nil
	require.NoError(t, gateway.RecordImageTaskUsage(t.Context(), &restored, nil))
	require.Equal(t, float64(3), ledger.charged)
	require.Equal(t, 2, ledger.calls)
	require.Equal(t, float64(3), logs.lastLog.ActualCost)
	require.True(t, logs.lastLog.BillingSettled)
	require.NoError(t, gateway.RecordImageTaskUsage(t.Context(), &restored, nil))
	require.Equal(t, float64(3), ledger.charged, "a second successful replay cannot charge again")
	require.Equal(t, 3, ledger.calls)
	require.Equal(t, float64(3), logs.lastLog.ActualCost)
}

func TestImageTaskSettlementFailedDeliveryKeepsTokenPolicy(t *testing.T) {
	for _, tokenPriced := range []bool{false, true} {
		gateway := newOpenAIRecordUsageServiceForTest(&openAIRecordUsageLogRepoStub{}, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
		gateway.resolver = NewModelPricingResolver(nil, gateway.billingService)
		price := 0.25
		groupID := int64(7)
		group := &Group{ID: groupID, Platform: PlatformOpenAI, Hydrated: true, RateMultiplier: 1, ImageCountBilling: true, ImagePrice2K: &price}
		if tokenPriced {
			group.ImageCountBilling = false
			group.ModelPricing = []ChannelModelPricing{{Models: []string{"gpt-image-2"}, BillingMode: BillingModeToken, InputPrice: &price, OutputPrice: &price}}
		}
		input := &OpenAIRecordUsageInput{Result: &OpenAIForwardResult{Model: "gpt-image-2", ImageEndpoint: true, ImageCount: 1, Usage: OpenAIUsage{InputTokens: 4, OutputTokens: 8}},
			APIKey: &APIKey{ID: 2, GroupID: &groupID, Group: group}, User: &User{ID: 1}, Account: newOpenAIImagesAPIKeyAccount()}
		usage, err := gateway.PrepareImageTaskUsage(t.Context(), "imgtask_failed", input, false)
		require.NoError(t, err)
		require.Zero(t, usage.Log.ImageCount)
		require.Equal(t, 1, input.Result.ImageCount, "pricing a failure must not mutate the successful candidate")
		if tokenPriced {
			require.Equal(t, float64(3), usage.Command.BalanceCost)
		} else {
			require.Zero(t, usage.Command.BalanceCost)
		}
	}
}

type pendingImageSettlement struct {
	ImageTaskCompletionRepository
	item         ImageTaskCompletion
	claimed      bool
	acknowledged bool
	retries      int
}

func (r *pendingImageSettlement) Claim(context.Context, string, int) ([]ImageTaskCompletion, error) {
	if r.acknowledged || r.claimed {
		return nil, nil
	}
	r.claimed = true
	return []ImageTaskCompletion{r.item}, nil
}
func (r *pendingImageSettlement) Acknowledge(context.Context, string) error {
	r.acknowledged = true
	return nil
}
func (r *pendingImageSettlement) Retry(context.Context, string, string) error {
	r.retries++
	r.claimed = false
	return nil
}

func (r *pendingImageSettlement) Settled(context.Context, string) (bool, error) {
	return r.acknowledged, nil
}

func TestImageTaskSettlementRecoveryRetainsFailedWork(t *testing.T) {
	repo := &pendingImageSettlement{item: ImageTaskCompletion{Task: &ImageTaskRecord{ID: "imgtask_recover"}, Usage: &ImageTaskUsage{Command: &UsageBillingCommand{RequestID: "image_task:imgtask_recover"}}}}
	worker := NewImageTaskSettlementService(repo, nil, nil)
	worker.settle = func(context.Context, *ImageTaskUsage) error { return errors.New("database offline") }
	require.ErrorContains(t, worker.SettlePending(t.Context(), ""), "database offline")
	require.False(t, repo.acknowledged)
	require.Equal(t, 1, repo.retries)
	restarted := NewImageTaskSettlementService(repo, nil, nil)
	calls := 0
	restarted.settle = func(_ context.Context, usage *ImageTaskUsage) error {
		calls++
		require.Equal(t, "image_task:imgtask_recover", usage.Command.RequestID)
		return nil
	}
	require.NoError(t, restarted.SettlePending(t.Context(), ""))
	require.NoError(t, restarted.SettlePending(t.Context(), ""))
	require.True(t, repo.acknowledged)
	require.Equal(t, 1, calls)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	require.NoError(t, restarted.Stop(ctx))
}

func TestImageTaskSettlementEmptyClaimKeepsReservationUntilActualAcknowledgement(t *testing.T) {
	cache := newMemInflightCache(1)
	billing := newInflightSvc(t, cache, 1)
	reservation, err := billing.ReserveInflight(t.Context(), &User{ID: 9}, nil, nil, 0.9)
	require.NoError(t, err)
	t.Cleanup(reservation.Release)
	journal := &pendingImageSettlement{claimed: true}
	worker := NewImageTaskSettlementService(journal, nil, nil)
	worker.RetainReservation("imgtask_busy", reservation)
	worker.PublishReservation("imgtask_busy")
	reservation.HandlerDone()
	require.NoError(t, worker.SettlePending(t.Context(), "imgtask_busy"))
	require.Equal(t, 1, cache.count(), "another worker owning the claim is not settlement completion")
	renews := cache.renews.Load()
	require.Eventually(t, func() bool { return cache.renews.Load() > renews }, 2*time.Second, 10*time.Millisecond)
	journal.acknowledged = true
	require.NoError(t, worker.SettlePending(t.Context(), "imgtask_busy"))
	require.Zero(t, cache.count())
	require.Equal(t, int32(1), cache.releaseCt.Load())
}

func TestImageTaskSettlementStopHandsReservationToRecovery(t *testing.T) {
	cache := newMemInflightCache(1)
	billing := newInflightSvc(t, cache, 60)
	reservation, err := billing.ReserveInflight(t.Context(), &User{ID: 9}, nil, nil, 0.9)
	require.NoError(t, err)
	snapshot := reservation.Snapshot()
	worker := NewImageTaskSettlementService(&pendingImageSettlement{claimed: true}, nil, nil)
	worker.RetainReservation("imgtask_restart", reservation)
	worker.PublishReservation("imgtask_restart")
	reservation.HandlerDone()
	require.NoError(t, worker.Stop(t.Context()))
	require.Equal(t, 1, cache.count(), "shutdown must not erase an unbilled reservation")
	select {
	case <-reservation.renewDone:
	default:
		t.Fatal("old process renewal still active")
	}
	require.NoError(t, billing.ReleaseRecoveredInflight(t.Context(), snapshot))
	require.Zero(t, cache.count())
}
