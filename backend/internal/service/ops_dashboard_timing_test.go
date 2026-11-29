package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type opsTimingOverviewRepo struct{ opsRepoMock }

func (r *opsTimingOverviewRepo) GetDashboardOverview(_ context.Context, f *OpsDashboardFilter) (*OpsDashboardOverview, error) {
	return &OpsDashboardOverview{StartTime: f.StartTime, EndTime: f.EndTime, RequestCountTotal: 1, RequestCountSLA: 1, TTFT: OpsPercentiles{P99: new(14000)}}, nil
}
func (r *opsTimingOverviewRepo) DeliveryWindow(_ context.Context, _ *OpsDashboardFilter, _ bool) (*DeliveryWindow, error) {
	return &DeliveryWindow{TTFT: OpsPercentiles{P99: new(1000)}, TTFTSamples: OpsTTFTSamples{Included: 1}}, nil
}
func TestOpsDashboardUsesMeasuredTTFTForHealth(t *testing.T) {
	s := &OpsService{opsRepo: &opsTimingOverviewRepo{}}
	now := time.Now()
	result, err := s.GetDashboardOverview(t.Context(), &OpsDashboardFilter{StartTime: now.Add(-time.Hour), EndTime: now})
	require.NoError(t, err)
	require.Equal(t, *result.Delivery.TTFT.P99, *result.TTFT.P99)
	_, score := opsBusinessScores(result)
	require.Equal(t, 100., score)
}
