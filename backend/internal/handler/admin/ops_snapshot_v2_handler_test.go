//go:build unit

package admin

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type opsSnapshotRepo struct {
	service.OpsRepository
	started chan context.Context
	release chan struct{}
}

func (r *opsSnapshotRepo) wait(ctx context.Context) error {
	r.started <- ctx
	select {
	case <-r.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *opsSnapshotRepo) GetDashboardOverview(ctx context.Context, _ *service.OpsDashboardFilter) (*service.OpsDashboardOverview, error) {
	return &service.OpsDashboardOverview{}, r.wait(ctx)
}

func (r *opsSnapshotRepo) GetThroughputTrend(ctx context.Context, _ *service.OpsDashboardFilter, _ int) (*service.OpsThroughputTrendResponse, error) {
	return &service.OpsThroughputTrendResponse{}, r.wait(ctx)
}

func (r *opsSnapshotRepo) GetErrorTrend(ctx context.Context, _ *service.OpsDashboardFilter, _ int) (*service.OpsErrorTrendResponse, error) {
	return &service.OpsErrorTrendResponse{}, r.wait(ctx)
}

func (*opsSnapshotRepo) GetLatestSystemMetrics(context.Context, int) (*service.OpsSystemMetricsSnapshot, error) {
	return nil, sql.ErrNoRows
}

func (*opsSnapshotRepo) ListJobHeartbeats(context.Context) ([]*service.OpsJobHeartbeat, error) {
	return nil, nil
}

func TestOpsDashboardSnapshotV2SharesLoadAfterFirstCallerCancels(t *testing.T) {
	gin.SetMode(gin.TestMode)
	testCtx, cancelTest := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelTest()
	repo := &opsSnapshotRepo{started: make(chan context.Context, 9), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(repo.release) })
	defer release()
	h := NewOpsHandler(service.NewOpsService(repo, nil, nil, nil, nil, nil, nil, nil, nil, nil))
	router := gin.New()
	const path = "/api/v1/admin/ops/dashboard/snapshot-v2"
	endpoint := path + "?start_time=2026-11-30T00:00:00Z&end_time=2026-11-30T01:00:00Z&platform=" + uuid.NewString()
	router.GET(path, h.GetDashboardSnapshotV2)

	requestAsync := func(ctx context.Context) <-chan *httptest.ResponseRecorder {
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil))
			done <- recorder
		}()
		return done
	}
	firstCtx, cancelFirst := context.WithCancel(testCtx)
	defer cancelFirst()
	firstDone := requestAsync(firstCtx)
	var loadCtx context.Context
	for range 3 {
		select {
		case loadCtx = <-repo.started:
		case first := <-firstDone:
			t.Fatalf("first request returned before the load started: status=%d body=%s", first.Code, first.Body.String())
		case <-testCtx.Done():
			t.Fatal("all three queries should start before replying")
		}
	}
	deadline, ok := loadCtx.Deadline()
	require.True(t, ok)
	require.Greater(t, time.Until(deadline), 20*time.Second)
	require.LessOrEqual(t, time.Until(deadline), snapshotCacheLoadTimeout)

	secondCtx := &snapshotWaitingContext{Context: testCtx, waiting: make(chan struct{})}
	secondDone := requestAsync(secondCtx)
	select {
	case <-secondCtx.waiting:
	case <-testCtx.Done():
		t.Fatal("second request did not wait for the shared load")
	}
	cancelFirst()
	select {
	case first := <-firstDone:
		require.Equal(t, httputil.StatusClientClosedRequest, first.Code)
	case <-testCtx.Done():
		t.Fatal("canceled request did not return before the shared load completed")
	}
	require.NoError(t, loadCtx.Err())

	release()
	var second *httptest.ResponseRecorder
	select {
	case second = <-secondDone:
	case <-testCtx.Done():
		t.Fatal("second request did not receive the shared snapshot")
	}
	require.Equal(t, http.StatusOK, second.Code, second.Body.String())
	require.Equal(t, "miss", second.Header().Get("X-Snapshot-Cache"))
	require.NotEmpty(t, second.Header().Get("ETag"))
	require.Contains(t, second.Body.String(), "\"throughput_trend\":{")
	require.Contains(t, second.Body.String(), "\"error_trend\":{")

	cached := httptest.NewRecorder()
	request := httptest.NewRequestWithContext(testCtx, http.MethodGet, endpoint, nil)
	request.Header.Set("If-None-Match", second.Header().Get("ETag"))
	router.ServeHTTP(cached, request)
	require.Equal(t, http.StatusNotModified, cached.Code)
	require.Empty(t, repo.started, "same-key requests must share all three queries")
}

type opsCanceledRequestDetailsRepo struct{ service.OpsRepository }

func (opsCanceledRequestDetailsRepo) ListRequestDetails(ctx context.Context, _ *service.OpsRequestDetailFilter) ([]*service.OpsRequestDetail, int64, error) {
	return nil, 0, fmt.Errorf("query request details: %w", ctx.Err())
}

func TestOpsListRequestDetailsReturns499WhenCanceled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewOpsHandler(service.NewOpsService(opsCanceledRequestDetailsRepo{}, nil, nil, nil, nil, nil, nil, nil, nil, nil))
	router := gin.New()
	const path = "/api/v1/admin/ops/requests"
	router.GET(path, h.ListRequestDetails)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil))
	require.Equal(t, httputil.StatusClientClosedRequest, recorder.Code)
}
