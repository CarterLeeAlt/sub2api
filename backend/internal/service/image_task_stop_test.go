//go:build unit

package service

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type imageTaskStopRepository struct {
	ImageTaskCompletionRepository
	claimEntered chan struct{}
	once         sync.Once
	calls        atomic.Int64
	waitCancel   bool
}

func (r *imageTaskStopRepository) Claim(ctx context.Context, _ string, _ int) ([]ImageTaskCompletion, error) {
	r.calls.Add(1)
	r.once.Do(func() { close(r.claimEntered) })
	if r.waitCancel {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return nil, nil
}

func TestImageTaskStopRejectsQueuedSettlementBeforeRepositoryAccess(t *testing.T) {
	for _, waitCancel := range []bool{false, true} {
		name := "idle worker"
		if waitCancel {
			name = "SQL claim awaiting cancellation"
		}
		t.Run(name, func(t *testing.T) {
			repo := &imageTaskStopRepository{claimEntered: make(chan struct{}), waitCancel: waitCancel}
			worker := NewImageTaskSettlementService(repo, nil, nil)
			worker.settle = func(context.Context, *ImageTaskUsage) error {
				t.Error("stopped worker must not execute billing")
				return nil
			}
			worker.Start()
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				require.NoError(t, worker.Stop(ctx))
			})
			select {
			case <-repo.claimEntered:
			case <-time.After(time.Second):
				t.Fatal("dedicated worker never entered the repository")
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			require.NoError(t, worker.Stop(ctx))
			select {
			case <-worker.done:
			default:
				t.Fatal("Stop returned before the real worker loop exited")
			}
			before := repo.calls.Load()
			worker.Notify()
			for _, id := range []string{"imgtask_queued", ""} {
				require.ErrorIs(t, worker.SettlePending(ctx, id), context.Canceled)
			}
			require.NoError(t, worker.Stop(ctx))
			require.Equal(t, before, repo.calls.Load(), "queued work must not issue another SQL claim after Stop")
		})
	}
}
