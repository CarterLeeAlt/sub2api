package handler

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// Keep the same expiration rules as Redis, including refusing to revive a
// member whose deadline has passed before a renewal arrives.
type expiringHandlerInflightCache struct {
	*handlerInflightCache
	expires map[string]time.Time
	renews  atomic.Int32
}

func (m *expiringHandlerInflightCache) expireLocked() {
	for id, deadline := range m.expires {
		if !deadline.After(time.Now()) {
			delete(m.res, id)
			delete(m.expires, id)
		}
	}
}

func (m *expiringHandlerInflightCache) ReserveInflightBalance(_ context.Context, _ int64, id string, amount, balance float64, ttl time.Duration) (bool, float64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.expireLocked()
	var sum float64
	for _, value := range m.res {
		sum += value
	}
	if len(m.res) > 0 && balance-sum < amount {
		return false, sum, nil
	}
	m.res[id], m.expires[id] = amount, time.Now().Add(ttl)
	return true, sum, nil
}

func (m *expiringHandlerInflightCache) RenewInflightBalance(_ context.Context, _ int64, id string, ttl time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.expireLocked()
	m.renews.Add(1)
	if _, ok := m.res[id]; !ok {
		return false, nil
	}
	m.expires[id] = time.Now().Add(ttl)
	return true, nil
}

func (m *expiringHandlerInflightCache) DeductUserBalance(_ context.Context, _ int64, amount float64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.balance -= amount
	return nil
}

func (m *expiringHandlerInflightCache) ReleaseInflightBalance(_ context.Context, _ int64, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.res, id)
	delete(m.expires, id)
	return nil
}

func TestUsageReservation_TerminalPathsRelease(t *testing.T) {
	for _, entry := range []string{"gateway", "openai", "gateway_mandatory", "openai_mandatory"} {
		for _, ending := range []string{"success", "failure", "panic", "timeout", "drop", "sync", "sample_drop", "sample_sync", "stopped", "no_pool"} {
			t.Run(entry+"/"+ending, func(t *testing.T) {
				cache := newHandlerInflightCache(1)
				cfg := &config.Config{}
				cfg.Billing.InflightReservation = config.InflightReservationConfig{Enabled: true, TTLSeconds: 60}
				billing := service.NewBillingCacheService(cache, nil, nil, nil, nil, nil, cfg, nil)
				defer billing.Stop()
				opts := service.UsageRecordWorkerPoolOptions{WorkerCount: 1, QueueSize: 1, TaskTimeout: 20 * time.Millisecond, OverflowPolicy: config.UsageRecordOverflowPolicyDrop}
				if ending == "sync" {
					opts.OverflowPolicy = config.UsageRecordOverflowPolicySync
				}
				if ending == "sample_drop" || ending == "sample_sync" {
					opts.OverflowPolicy, opts.OverflowSamplePercent = config.UsageRecordOverflowPolicySample, 1
				}
				pool := service.NewUsageRecordWorkerPoolWithOptions(opts)
				defer pool.Stop()
				if ending == "drop" || ending == "sync" || ending == "sample_drop" || ending == "sample_sync" {
					started, unblock := make(chan struct{}), make(chan struct{})
					defer close(unblock)
					require.Equal(t, service.UsageRecordSubmitModeEnqueued, pool.Submit(func(context.Context) { close(started); <-unblock }))
					<-started
					require.Equal(t, service.UsageRecordSubmitModeEnqueued, pool.Submit(func(context.Context) {}))
					if ending == "sample_drop" {
						require.Equal(t, service.UsageRecordSubmitModeSync, pool.Submit(func(context.Context) {}))
					}
				}
				if ending == "stopped" {
					pool.Stop()
				}
				injected := pool
				if ending == "no_pool" {
					injected = nil
				}
				gateway := &GatewayHandler{usageRecordWorkerPool: injected}
				openai := &OpenAIGatewayHandler{usageRecordWorkerPool: injected}
				submit := gateway.submitUsageRecordTask
				mandatory := false
				switch entry {
				case "openai":
					submit = openai.submitUsageRecordTask
				case "gateway_mandatory":
					submit, mandatory = gateway.submitMandatoryUsageRecordTask, true
				case "openai_mandatory":
					submit, mandatory = openai.submitMandatoryUsageRecordTask, true
				}
				res, err := billing.ReserveInflight(t.Context(), &service.User{ID: 88}, nil, nil, 0.9)
				require.NoError(t, err)
				defer res.Release()
				var ran atomic.Bool
				submit(service.WithInflightReservation(t.Context(), res), func(ctx context.Context) {
					ran.Store(true)
					switch ending {
					case "panic":
						panic("billing task failed")
					case "timeout":
						<-ctx.Done()
					case "failure":
						return // UsageRecordTask reports failures itself and returns no error.
					}
				})
				res.HandlerDone()
				require.Eventually(t, func() bool { return cache.count() == 0 }, time.Second, time.Millisecond)
				wantRun := mandatory || (ending != "drop" && ending != "sample_drop")
				require.Equal(t, wantRun, ran.Load())
			})
		}
	}
}

func TestUsageReservation_QueuedBeyondTTL(t *testing.T) {
	for _, entry := range []string{"gateway", "openai", "gateway_mandatory", "openai_mandatory"} {
		t.Run(entry, func(t *testing.T) {
			t.Parallel()
			cache := &expiringHandlerInflightCache{handlerInflightCache: newHandlerInflightCache(1), expires: make(map[string]time.Time)}
			cfg := &config.Config{}
			cfg.Billing.InflightReservation = config.InflightReservationConfig{Enabled: true, TTLSeconds: 1}
			billing := service.NewBillingCacheService(cache, nil, nil, nil, nil, nil, cfg, nil)
			defer billing.Stop()
			pool := service.NewUsageRecordWorkerPoolWithOptions(service.UsageRecordWorkerPoolOptions{WorkerCount: 1, QueueSize: 1, TaskTimeout: 10 * time.Second})
			defer pool.Stop()
			unblock, started := make(chan struct{}), make(chan struct{})
			defer close(unblock)
			require.Equal(t, service.UsageRecordSubmitModeEnqueued, pool.Submit(func(context.Context) { close(started); <-unblock }))
			<-started
			gateway := &GatewayHandler{usageRecordWorkerPool: pool}
			openai := &OpenAIGatewayHandler{usageRecordWorkerPool: pool}
			submit := gateway.submitUsageRecordTask
			switch entry {
			case "openai":
				submit = openai.submitUsageRecordTask
			case "gateway_mandatory":
				submit = gateway.submitMandatoryUsageRecordTask
			case "openai_mandatory":
				submit = openai.submitMandatoryUsageRecordTask
			}
			user := &service.User{ID: 77}
			reservation, err := billing.ReserveInflight(context.Background(), user, nil, nil, 0.9)
			require.NoError(t, err)
			defer reservation.Release()
			parent, cancel := context.WithCancel(service.WithInflightReservation(context.Background(), reservation))
			defer cancel()
			var billed atomic.Bool
			billingStarted, finishBilling := make(chan struct{}), make(chan struct{})
			defer close(finishBilling)
			submit(parent, func(ctx context.Context) {
				close(billingStarted)
				<-finishBilling
				if ctx.Err() != nil {
					t.Errorf("queued billing inherited an expired context: %v", ctx.Err())
				}
				_ = cache.DeductUserBalance(ctx, user.ID, 0.9)
				billed.Store(true)
			})
			reservation.HandlerDone()
			cancel()
			time.Sleep(2200 * time.Millisecond)
			require.Equal(t, uint64(1), pool.Stats().WaitingTasks)
			require.False(t, billed.Load())
			next, err := billing.ReserveInflight(context.Background(), user, nil, nil, 0.9)
			defer next.Release()
			require.ErrorIs(t, err, service.ErrInsufficientBalance, "pending billing must still prevent admission after its initial TTL")
			unblock <- struct{}{}
			<-billingStarted
			time.Sleep(1200 * time.Millisecond)
			runningNext, err := billing.ReserveInflight(context.Background(), user, nil, nil, 0.9)
			defer runningNext.Release()
			require.ErrorIs(t, err, service.ErrInsufficientBalance, "executing billing retains admission protection until deduction finishes")
			finishBilling <- struct{}{}
			pool.Stop()
			require.True(t, billed.Load())
			require.Zero(t, cache.count(), "settled usage releases the hold")
			balance, err := cache.GetUserBalance(context.Background(), user.ID)
			require.NoError(t, err)
			require.InDelta(t, 0.1, balance, 1e-12)
			renews := cache.renews.Load()
			time.Sleep(400 * time.Millisecond)
			require.Equal(t, renews, cache.renews.Load(), "settlement stops renewal")
		})
	}
}
