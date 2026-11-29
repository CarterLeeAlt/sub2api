package handler

import (
	"context"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

type lifecycleOpsRepo struct {
	service.OpsRepository
	mu      sync.Mutex
	ids     map[string]int
	entered chan struct{}
	resume  chan struct{}
	once    sync.Once
}

func (r *lifecycleOpsRepo) InsertErrorLog(ctx context.Context, entry *service.OpsInsertErrorLogInput) (int64, error) {
	return r.BatchInsertErrorLogs(ctx, []*service.OpsInsertErrorLogInput{entry})
}

func (r *lifecycleOpsRepo) BatchInsertErrorLogs(ctx context.Context, entries []*service.OpsInsertErrorLogInput) (int64, error) {
	if r.entered != nil {
		r.once.Do(func() { close(r.entered) })
		select {
		case <-r.resume:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, entry := range entries {
		r.ids[entry.RequestID]++
	}
	return int64(len(entries)), nil
}

func newLifecycleOpsService(t *testing.T, repo *lifecycleOpsRepo) *service.OpsService {
	t.Helper()
	resetOpsErrorLoggerStateForTest(t)
	t.Cleanup(func() { resetOpsErrorLoggerStateForTest(t) })
	return service.NewOpsService(repo, nil, nil, nil, nil, nil, nil, nil, nil, nil)
}

func assertOpsLogsDrained(t *testing.T, repo *lifecycleOpsRepo) {
	t.Helper()
	require.True(t, StopOpsErrorLogWorkers())
	require.Zero(t, OpsErrorLogQueueLength())
	require.Zero(t, OpsErrorLogQueueBytes())
	require.EqualValues(t, OpsErrorLogEnqueuedTotal(), len(repo.ids))
	for id, count := range repo.ids {
		require.Equal(t, 1, count, "request %s must be recorded once", id)
	}
}

func TestOpsErrorLogLifecycleStopBeforeStartAndEmptyQueue(t *testing.T) {
	for _, start := range []bool{false, true} {
		repo := &lifecycleOpsRepo{ids: make(map[string]int)}
		ops := newLifecycleOpsService(t, repo)
		if start {
			opsErrorLogOnce.Do(startOpsErrorLogWorkers)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		require.True(t, StopOpsErrorLogWorkersContext(ctx))
		cancel()
		require.True(t, StopOpsErrorLogWorkers())
		enqueueOpsErrorLog(ops, &service.OpsInsertErrorLogInput{RequestID: "after-stop"})
		require.Zero(t, OpsErrorLogEnqueuedTotal())
		require.Zero(t, OpsErrorLogQueueCapacity())
	}
}

func TestOpsErrorLogLifecycleDrainsPendingBatches(t *testing.T) {
	repo := &lifecycleOpsRepo{ids: make(map[string]int)}
	ops := newLifecycleOpsService(t, repo)
	const jobs = 200
	for i := range jobs {
		enqueueOpsErrorLog(ops, &service.OpsInsertErrorLogInput{RequestID: strconv.Itoa(i), ErrorMessage: "failure"})
	}
	assertOpsLogsDrained(t, repo)
	require.EqualValues(t, jobs, OpsErrorLogEnqueuedTotal())
}

func TestOpsErrorLogLifecycleTimeoutThenRepeatedStopWaitsForInFlightWrite(t *testing.T) {
	repo := &lifecycleOpsRepo{ids: make(map[string]int), entered: make(chan struct{}), resume: make(chan struct{})}
	ops := newLifecycleOpsService(t, repo)
	var release sync.Once
	t.Cleanup(func() { release.Do(func() { close(repo.resume) }) })
	enqueueOpsErrorLog(ops, &service.OpsInsertErrorLogInput{RequestID: "in-flight"})
	select {
	case <-repo.entered:
	case <-time.After(time.Second):
		t.Fatal("worker did not reach the repository")
	}
	for i := range 60 {
		enqueueOpsErrorLog(ops, &service.OpsInsertErrorLogInput{RequestID: "pending-" + strconv.Itoa(i)})
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	require.False(t, StopOpsErrorLogWorkersContext(ctx), "an in-flight repository write has not drained")
	cancel()
	accepted := OpsErrorLogEnqueuedTotal()
	enqueueOpsErrorLog(ops, &service.OpsInsertErrorLogInput{RequestID: "rejected-after-timeout"})
	require.Equal(t, accepted, OpsErrorLogEnqueuedTotal())
	release.Do(func() { close(repo.resume) })
	results := make(chan bool, 8)
	for range 8 {
		go func() { results <- StopOpsErrorLogWorkers() }()
	}
	for range 8 {
		require.True(t, <-results)
	}
	assertOpsLogsDrained(t, repo)
	require.EqualValues(t, 61, accepted)
}

func TestOpsErrorLogLifecycleConcurrentProducersAndStop(t *testing.T) {
	repo := &lifecycleOpsRepo{ids: make(map[string]int)}
	ops := newLifecycleOpsService(t, repo)
	// Keep one accepted job so the drain contract is exercised even when Stop wins.
	enqueueOpsErrorLog(ops, &service.OpsInsertErrorLogInput{RequestID: "first"})
	start := make(chan struct{})
	var producers sync.WaitGroup
	for i := range 200 {
		producers.Go(func() {
			<-start
			enqueueOpsErrorLog(ops, &service.OpsInsertErrorLogInput{RequestID: strconv.Itoa(i)})
		})
	}
	stopped := make(chan bool, 1)
	go func() { <-start; stopped <- StopOpsErrorLogWorkers() }()
	close(start)
	producers.Wait()
	require.True(t, <-stopped)
	assertOpsLogsDrained(t, repo)
	require.Zero(t, OpsErrorLogDroppedTotal())
}

func TestOpsErrorLogLifecycleFullQueueAndStop(t *testing.T) {
	repo := &lifecycleOpsRepo{ids: make(map[string]int), entered: make(chan struct{}), resume: make(chan struct{})}
	ops := newLifecycleOpsService(t, repo)
	var release sync.Once
	t.Cleanup(func() { release.Do(func() { close(repo.resume) }) })
	enqueueOpsErrorLog(ops, &service.OpsInsertErrorLogInput{RequestID: "first"})
	select {
	case <-repo.entered:
	case <-time.After(time.Second):
		t.Fatal("worker did not reach the repository")
	}
	capacity := OpsErrorLogQueueCapacity()
	for i := range capacity + opsErrorLogMaxWorkerCount*opsErrorLogBatchSize {
		enqueueOpsErrorLog(ops, &service.OpsInsertErrorLogInput{RequestID: "fill-" + strconv.Itoa(i)})
	}
	require.Positive(t, OpsErrorLogDroppedTotal(), "bounded overflow must have been exercised")
	opsErrorLogLastDropLogAt.Store(0)
	start := make(chan struct{})
	var producers sync.WaitGroup
	for i := range 64 {
		producers.Go(func() {
			<-start
			enqueueOpsErrorLog(ops, &service.OpsInsertErrorLogInput{RequestID: "race-" + strconv.Itoa(i)})
		})
	}
	stopped := make(chan bool, 1)
	go func() { <-start; stopped <- StopOpsErrorLogWorkers() }()
	close(start)
	producers.Wait()
	release.Do(func() { close(repo.resume) })
	require.True(t, <-stopped)
	assertOpsLogsDrained(t, repo)
}

func TestOpsErrorLogLifecycleConcurrentFirstStartAndStop(t *testing.T) {
	repo := &lifecycleOpsRepo{ids: make(map[string]int)}
	ops := newLifecycleOpsService(t, repo)
	start := make(chan struct{})
	var workers sync.WaitGroup
	for i := range 64 {
		workers.Go(func() {
			<-start
			enqueueOpsErrorLog(ops, &service.OpsInsertErrorLogInput{RequestID: strconv.Itoa(i)})
		})
	}
	workers.Go(func() { <-start; StopOpsErrorLogWorkers() })
	close(start)
	workers.Wait()
	assertOpsLogsDrained(t, repo)
}
