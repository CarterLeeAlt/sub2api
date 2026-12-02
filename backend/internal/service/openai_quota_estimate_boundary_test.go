//go:build unit

package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEstimateOpenAIQuotaBoundaryFormula(t *testing.T) {
	readings := quotaEstimateReadings([]float64{45, 48, 51}, []float64{10, 10.68, 12.68})
	readings[0].Boundary, readings[0].BoundaryCostUSD = 1, .1
	readings[1].Boundary, readings[1].BoundaryCostUSD = 1, .2
	first := EstimateOpenAIQuota(readings[:2], readings[1].QueryEnded)
	require.Equal(t, "boundary_overlap", first.Reason)
	require.InDelta(t, .68/3*100, *first.TotalUSD, 1e-9)
	require.InDelta(t, (.68-.1)/4*100, *first.LowerUSD, 1e-9)
	require.InDelta(t, (.68+.2)/2*100, *first.UpperUSD, 1e-9)
	got := EstimateOpenAIQuota(readings, readings[2].QueryEnded)
	require.Equal(t, "ready", got.Status)
	require.Equal(t, "boundary_overlap", got.Reason)
	require.InDelta(t, (.68+2)/3*50, *got.TotalUSD, 1e-9)
	require.InDelta(t, (.68-.1+2-.2)/4*50, *got.LowerUSD, 1e-9)
	require.InDelta(t, (.68+.2+2)/2*50, *got.UpperUSD, 1e-9)
}

func TestEstimateOpenAIQuotaContinuityAcrossUnreliableReadings(t *testing.T) {
	for _, reason := range []string{"pending_usage", "boundary_overlap"} {
		t.Run(reason, func(t *testing.T) {
			readings := quotaEstimateReadings([]float64{40, 43, 46, 49, 52}, []float64{100, 101.5, 108, 120, 121.5})
			if reason == "pending_usage" {
				readings[2].Pending = 1
			} else {
				readings[2].BoundaryCostUnknown = true
			}
			got := EstimateOpenAIQuota(readings[:3], readings[2].QueryEnded)
			require.Equal(t, "ready", got.Status)
			require.Equal(t, reason, got.Reason)
			require.InDelta(t, 50, *got.TotalUSD, 1e-9)
			got = EstimateOpenAIQuota(readings, readings[4].QueryEnded)
			require.InDelta(t, 50, *got.TotalUSD, 1e-9)
			require.InDelta(t, 3, got.CostDeltaUSD, 1e-9)
			require.Equal(t, 6.0, got.PercentDelta)
		})
	}
	readings := quotaEstimateReadings([]float64{40, 43, 46}, []float64{100, 100, 101.5})
	readings[1].Boundary, readings[1].BoundaryCostUSD = 1, .01
	requireQuotaCollecting(t, EstimateOpenAIQuota(readings[:2], readings[1].QueryEnded), "boundary_overlap")
	got := EstimateOpenAIQuota(readings, readings[2].QueryEnded)
	require.InDelta(t, 25, *got.TotalUSD, 1e-9)
}
