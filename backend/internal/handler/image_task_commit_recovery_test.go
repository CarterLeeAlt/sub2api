//go:build unit

package handler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type imageTaskCommitFaultRepository struct {
	*imageCompletionMemory
	rejectCommit bool
	rejectFirst  bool
	loseReply    bool
	holdClaims   bool
	claims       int
	commits      int
}

func (r *imageTaskCommitFaultRepository) Commit(ctx context.Context, candidate, failed *service.ImageTaskCompletion) (*service.ImageTaskRecord, error) {
	r.commits++
	if r.rejectCommit || (r.rejectFirst && r.commits == 1) {
		return nil, errors.New("completion database unavailable")
	}
	winner, err := r.imageCompletionMemory.Commit(ctx, candidate, failed)
	if err == nil && r.loseReply {
		return nil, errors.New("commit reply lost after durable commit")
	}
	return winner, err
}

func (r *imageTaskCommitFaultRepository) Claim(ctx context.Context, id string, limit int) ([]service.ImageTaskCompletion, error) {
	r.claims++
	if r.holdClaims {
		return nil, nil
	}
	return r.imageCompletionMemory.Claim(ctx, id, limit)
}

func TestAsyncImageCommitRecoveryRetainsReservationUntilDedicatedWorker(t *testing.T) {
	for _, tc := range []struct {
		name         string
		rejectCommit bool
		rejectFirst  bool
		loseReply    bool
		wantDelivery bool
	}{
		{name: "commit succeeded but reply lost", loseReply: true},
		{name: "database still unavailable", rejectCommit: true},
		{name: "failed terminal exists before bill recovery", rejectFirst: true},
		{name: "successful commit only notifies worker", wantDelivery: true},
	} {
		for _, tokenPriced := range []bool{false, true} {
			for _, reserve := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/token=%t/reservation=%t", tc.name, tokenPriced, reserve), func(t *testing.T) {
					gin.SetMode(gin.TestMode)
					cache := newHandlerInflightCache(1)
					cfg := &config.Config{RunMode: config.RunModeStandard}
					cfg.Billing.InflightReservation = config.InflightReservationConfig{Enabled: reserve, TTLSeconds: 60}
					billing := service.NewBillingCacheService(cache, nil, nil, nil, nil, nil, cfg, nil)
					t.Cleanup(billing.Stop)
					reservation, err := billing.ReserveInflight(t.Context(), &service.User{ID: 1}, nil, nil, 0.9)
					require.NoError(t, err)
					t.Cleanup(reservation.Release)
					journal := &imageTaskCommitFaultRepository{
						imageCompletionMemory: newImageCompletionMemory(), rejectCommit: tc.rejectCommit, rejectFirst: tc.rejectFirst, loseReply: tc.loseReply,
						holdClaims: true,
					}
					tasks := service.NewImageTaskServiceWithUploader(&asyncImageMemoryStore{tasks: make(map[string]*service.ImageTaskRecord)}, nil, time.Hour, time.Minute)
					tasks.SetCompletionRepository(journal)
					owner := service.ImageTaskOwner{UserID: 1, APIKeyID: 1}
					task, err := tasks.Create(t.Context(), owner)
					require.NoError(t, err)

					pricing := service.NewBillingService(cfg, nil)
					gateway := &OpenAIGatewayHandler{cfg: cfg, gatewayService: service.NewOpenAIGatewayService(
						nil, nil, nil, nil, nil, nil, nil, cfg, nil, nil, pricing, nil, billing,
						nil, &service.DeferredService{}, nil, nil, service.NewModelPricingResolver(nil, pricing), nil, nil, nil, nil,
					)}
					h := NewAsyncImageHandler(tasks, gateway)
					settlement := service.NewImageTaskSettlementService(journal, gateway.gatewayService, gateway.apiKeyService)
					h.SetSettlementService(settlement)
					// Leave the dedicated worker unstarted to observe the handoff boundary.
					// A successful commit must not execute billing through the ordinary pool.
					recorder := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(recorder)
					c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil).
						WithContext(service.WithInflightReservation(t.Context(), reservation))
					c.JSON(http.StatusOK, gin.H{"data": []gin.H{{"url": "https://example.test/image.png"}}})
					price := 0.25
					groupID := int64(1)
					group := &service.Group{ID: groupID, Platform: service.PlatformOpenAI, ImageCountBilling: true, ImagePrice2K: &price, RateMultiplier: 1}
					if tokenPriced {
						group.ImageCountBilling = false
						group.ModelPricing = []service.ChannelModelPricing{{Models: []string{"gpt-image-2"}, BillingMode: service.BillingModeToken, InputPrice: &price, OutputPrice: &price}}
					}
					input := &service.OpenAIRecordUsageInput{
						Result:  &service.OpenAIForwardResult{Model: "gpt-image-2", ImageEndpoint: true, ImageCount: 1, Usage: service.OpenAIUsage{InputTokens: 4, OutputTokens: 8}},
						APIKey:  &service.APIKey{ID: 1, UserID: 1, GroupID: &groupID, Group: group},
						User:    &service.User{ID: 1},
						Account: &service.Account{ID: 1, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey},
					}
					require.Equal(t, tc.wantDelivery, h.finishResponse(task.ID, c, recorder, nil, input))
					reservation.HandlerDone()
					wantHolds := 0
					if reserve {
						wantHolds = 1
					}
					require.Equal(t, wantHolds, cache.count(), "handler return must not release unconfirmed or unsettled work")
					require.Zero(t, journal.claims, "only the dedicated worker may claim the durable bill")
					visible, err := tasks.Get(t.Context(), owner, task.ID)
					require.NoError(t, err)
					if tc.rejectCommit {
						require.Equal(t, service.ImageTaskStatusProcessing, visible.Status)
						require.Empty(t, journal.items)
					} else if tc.rejectFirst {
						require.Equal(t, service.ImageTaskStatusFailed, visible.Status)
						require.Nil(t, journal.items[task.ID].Usage, "fallback terminal is waiting for its frozen failure bill")
					} else {
						require.Equal(t, service.ImageTaskStatusCompleted, visible.Status)
					}
					// Restore the database and run one dedicated-worker pass. Changing the
					// live card must not reprice the already frozen success/failure event.
					price = 99
					journal.rejectCommit, journal.loseReply = false, false
					require.NoError(t, settlement.SettlePending(t.Context(), task.ID))
					frozen := journal.items[task.ID].Usage
					require.NotNil(t, frozen, "a commit failure still has to recover when reservation is disabled")
					require.NotNil(t, frozen.Command)
					wantCost, wantImages := 0.25, 1
					wantStatus := service.ImageTaskStatusCompleted
					if tc.rejectCommit || tc.rejectFirst {
						wantCost, wantImages, wantStatus = 0, 0, service.ImageTaskStatusFailed
					}
					if tokenPriced {
						wantCost = 3
					} // 4 input + 8 output tokens, including failed delivery.
					require.Equal(t, wantStatus, journal.items[task.ID].Task.Status)
					require.Equal(t, wantCost, frozen.Command.BalanceCost)
					require.Equal(t, wantCost, frozen.Log.ActualCost)
					require.Equal(t, wantImages, frozen.Log.ImageCount)
					require.Equal(t, 4, frozen.Command.InputTokens)
					require.Equal(t, 8, frozen.Command.OutputTokens)
					require.Equal(t, reservation.Snapshot(), frozen.Reservation)
					require.False(t, journal.settled[task.ID])
					require.Equal(t, wantHolds, cache.count(), "persisted recovery remains pending until billing is acknowledged")
					commits := journal.commits
					require.NoError(t, journal.Acknowledge(t.Context(), task.ID)) // another worker finishes the bill
					require.NoError(t, settlement.SettlePending(t.Context(), task.ID))
					require.NoError(t, settlement.SettlePending(t.Context(), task.ID))
					require.Equal(t, commits, journal.commits, "resolved recovery must not keep rewriting terminal data")
					require.Zero(t, cache.count())
					require.NoError(t, settlement.Stop(t.Context()))
				})
			}
		}
	}
}
