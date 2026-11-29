//go:build unit

package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type imageCompletionMemory struct {
	mu        sync.Mutex
	items     map[string]service.ImageTaskCompletion
	settled   map[string]bool
	claimed   map[string]bool
	commitErr error
}

type imageTaskReceiptRepository struct {
	logs    service.UsageLogRepository
	mu      sync.Mutex
	applied map[string]bool
}

func (r *imageTaskReceiptRepository) ApplyImageUsage(ctx context.Context, usage *service.ImageTaskUsage) (*service.UsageBillingApplyResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.applied[usage.Command.RequestID] {
		return &service.UsageBillingApplyResult{}, nil
	}
	copy := *usage.Log
	if _, err := r.logs.Create(ctx, &copy); err != nil {
		return nil, err
	}
	r.applied[usage.Command.RequestID] = true
	return &service.UsageBillingApplyResult{Applied: true}, nil
}

func (*imageTaskReceiptRepository) PruneImageUsage(context.Context) error { return nil }

func (*imageTaskReceiptRepository) LoadImagePlatformQuota(context.Context, int64, string, time.Time, *service.UserPlatformQuotaCacheEntry) (*service.ImagePlatformQuota, error) {
	return nil, nil
}

func newImageCompletionMemory() *imageCompletionMemory {
	return &imageCompletionMemory{items: make(map[string]service.ImageTaskCompletion), settled: make(map[string]bool), claimed: make(map[string]bool)}
}

func (s *imageCompletionMemory) Get(_ context.Context, id string) (*service.ImageTaskRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.items[id]
	if !ok {
		return nil, nil
	}
	copy := *item.Task
	return &copy, nil
}

func (s *imageCompletionMemory) Commit(_ context.Context, candidate, failed *service.ImageTaskCompletion) (*service.ImageTaskRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.commitErr != nil {
		return nil, s.commitErr
	}
	if old, ok := s.items[candidate.Task.ID]; ok {
		if old.Usage == nil && old.Task.Status == service.ImageTaskStatusFailed {
			old.Usage = failed.Usage
			s.items[candidate.Task.ID] = old
		}
		copy := *old.Task
		return &copy, nil
	}
	if candidate.Task.Status == service.ImageTaskStatusCompleted && time.Now().UnixMilli() >= candidate.Task.DeadlineMS {
		candidate = failed
	}
	data, _ := json.Marshal(candidate)
	var copy service.ImageTaskCompletion
	_ = json.Unmarshal(data, &copy)
	s.items[candidate.Task.ID] = copy
	return copy.Task, nil
}

func (s *imageCompletionMemory) Claim(_ context.Context, id string, limit int) ([]service.ImageTaskCompletion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var result []service.ImageTaskCompletion
	for key, item := range s.items {
		if (id == "" || id == key) && item.Usage != nil && !s.settled[key] && !s.claimed[key] {
			s.claimed[key] = true
			result = append(result, item)
			if len(result) == limit {
				break
			}
		}
	}
	return result, nil
}

func (s *imageCompletionMemory) Acknowledge(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settled[id] = true
	return nil
}
func (s *imageCompletionMemory) Retry(_ context.Context, id, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.claimed, id)
	return nil
}
func (s *imageCompletionMemory) Prune(context.Context) error { return nil }

func (s *imageCompletionMemory) Settled(_ context.Context, id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settled[id], nil
}

func TestAsyncImageShutdownCancelsRealUpstreamAndRejectsNewJobs(t *testing.T) {
	started, cancelled := make(chan struct{}), make(chan struct{})
	abortFixture := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(started)
		select {
		case <-r.Context().Done():
			close(cancelled)
		case <-abortFixture:
		}
	}))
	defer upstream.Close()
	defer close(abortFixture)
	store := &asyncImageMemoryStore{tasks: make(map[string]*service.ImageTaskRecord)}
	tasks := service.NewImageTaskServiceWithUploader(store, nil, time.Hour, 30*time.Minute)
	tasks.SetCompletionRepository(newImageCompletionMemory())
	h := NewAsyncImageHandler(tasks, nativeImageTestGateway(t, upstream, nil))
	router := gin.New()
	router.Use(nativeImageTestIdentity)
	router.POST("/v1/images/generations/async", h.Submit)
	submit := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/images/generations/async", strings.NewReader(`{"model":"gpt-image-2.6-sunburst","prompt":"draw"}`))
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		return response
	}
	accepted := submit()
	require.Equal(t, http.StatusAccepted, accepted.Code)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream did not start")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	require.NoError(t, h.Stop(ctx))
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("shutdown left upstream generation running")
	}
	result, err := tasks.Get(t.Context(), service.ImageTaskOwner{UserID: 1, APIKeyID: 1}, gjson.Get(accepted.Body.String(), "id").String())
	require.NoError(t, err)
	require.Equal(t, service.ImageTaskStatusFailed, result.Status)
	require.Contains(t, string(result.Error), "interrupted")
	require.Equal(t, http.StatusServiceUnavailable, submit().Code)
	require.NoError(t, h.Stop(ctx))
}

type imageCompletionCommitBarrier struct {
	*imageCompletionMemory
	committed chan struct{}
	release   chan struct{}
	once      sync.Once
}

func (r *imageCompletionCommitBarrier) Commit(ctx context.Context, candidate, failed *service.ImageTaskCompletion) (*service.ImageTaskRecord, error) {
	winner, err := r.imageCompletionMemory.Commit(ctx, candidate, failed)
	if err == nil && candidate.Usage != nil {
		r.once.Do(func() { close(r.committed); <-r.release })
	}
	return winner, err
}

func TestAsyncImageRestartRecoversCommittedResultBeforeBillingSubmission(t *testing.T) {
	var upstreamCalls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"b64_json":"AA=="}],"usage":{"input_tokens":4,"output_tokens":8}}`)
	}))
	defer upstream.Close()
	logs := &openAIWSUsageHandlerUsageLogRepoStub{created: make(chan *service.UsageLog, 2)}
	gateway := nativeImageTestGateway(t, upstream, logs)
	journal := &imageCompletionCommitBarrier{imageCompletionMemory: newImageCompletionMemory(), committed: make(chan struct{}), release: make(chan struct{})}
	var release sync.Once
	defer release.Do(func() { close(journal.release) })
	store := &asyncImageMemoryStore{tasks: make(map[string]*service.ImageTaskRecord)}
	tasks := service.NewImageTaskServiceWithUploader(store, nil, time.Hour, time.Minute)
	tasks.SetCompletionRepository(journal)
	h := NewAsyncImageHandler(tasks, gateway)
	router := gin.New()
	router.Use(nativeImageTestIdentity)
	router.POST("/v1/images/generations/async", h.Submit)
	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations/async", strings.NewReader(`{"model":"gpt-image-2.6-sunburst","prompt":"draw"}`))
	req.Header.Set("Content-Type", "application/json")
	accepted := httptest.NewRecorder()
	router.ServeHTTP(accepted, req)
	require.Equal(t, http.StatusAccepted, accepted.Code)
	select {
	case <-journal.committed:
	case <-time.After(3 * time.Second):
		t.Fatal("terminal result never committed")
	}
	id := gjson.Get(accepted.Body.String(), "id").String()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	require.ErrorIs(t, h.Stop(ctx), context.DeadlineExceeded)
	cancel()
	visible, err := tasks.Get(t.Context(), service.ImageTaskOwner{UserID: 1, APIKeyID: 1}, id)
	require.NoError(t, err)
	require.Equal(t, service.ImageTaskStatusCompleted, visible.Status)
	require.Empty(t, logs.created, "original process has not submitted billing")
	// A new service instance sees the durable journal; it needs no live task goroutine.
	restarted := service.NewImageTaskSettlementService(journal, gateway.gatewayService, gateway.apiKeyService)
	require.NoError(t, restarted.SettlePending(t.Context(), ""))
	receipt := <-logs.created
	require.Equal(t, "image_task:"+id, receipt.RequestID)
	require.Equal(t, 1, receipt.ImageCount)
	require.Equal(t, 0.25, receipt.ActualCost)
	require.NoError(t, restarted.SettlePending(t.Context(), ""))
	require.Empty(t, logs.created)
	require.Equal(t, int64(1), upstreamCalls.Load())
	release.Do(func() { close(journal.release) })
	stopCtx, finish := context.WithTimeout(t.Context(), time.Second)
	defer finish()
	require.NoError(t, h.Stop(stopCtx))
}

func TestAsyncImageDurabilityFailureCannotPublishCompletedResult(t *testing.T) {
	store := &asyncImageMemoryStore{tasks: make(map[string]*service.ImageTaskRecord)}
	tasks := service.NewImageTaskServiceWithUploader(store, nil, time.Hour, time.Minute)
	journal := newImageCompletionMemory()
	journal.commitErr = errors.New("completion database unavailable")
	tasks.SetCompletionRepository(journal)
	h := NewAsyncImageHandler(tasks, nil)
	h.execute = func(_ string, c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"data": []gin.H{{"url": "https://example.test/image.png"}}})
	}
	router := gin.New()
	router.Use(nativeImageTestIdentity)
	router.POST("/v1/images/generations/async", h.Submit)
	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations/async", strings.NewReader(`{"model":"gpt-image-2","prompt":"draw"}`))
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)
	require.Equal(t, http.StatusAccepted, response.Code)
	h.mu.Lock()
	idle := h.idle
	h.mu.Unlock()
	select {
	case <-idle:
	case <-time.After(time.Second):
		t.Fatal("failed commit did not return")
	}
	task, err := tasks.Get(t.Context(), service.ImageTaskOwner{UserID: 1, APIKeyID: 1}, gjson.Get(response.Body.String(), "id").String())
	require.NoError(t, err)
	require.NotEqual(t, service.ImageTaskStatusCompleted, task.Status)
	require.Empty(t, task.Result)
	require.Empty(t, journal.items)
}
