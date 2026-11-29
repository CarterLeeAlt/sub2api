package service

import (
	"context"
	"time"
)

// DeliveryWindow summarizes received observations. Published time buckets do not
// establish collection completeness across gateway instances.
type DeliveryWindow struct {
	// Seconds counts observed buckets; From and To bound them and may contain gaps.
	Seconds       int64          `json:"seconds"`
	From          *time.Time     `json:"from"`
	To            *time.Time     `json:"to"`
	Unit          string         `json:"unit"`
	Output        int64          `json:"output"`
	TokenCoverage *float64       `json:"token_coverage"`
	Requests      int64          `json:"requests"`
	QPS           OpsRateSummary `json:"qps"`
	Rate          OpsRateSummary `json:"rate"`
	// CurrentAvailable means the latest completed time bucket has an observation.
	CurrentAvailable bool           `json:"current_available"`
	Complete         int64          `json:"completed"`
	Failed           int64          `json:"failed"`
	Limited          int64          `json:"limited"`
	Cancelled        int64          `json:"cancelled"`
	Attempts         int64          `json:"attempts"`
	AttemptErrors    int64          `json:"attempt_errors"`
	AttemptLimited   int64          `json:"limited_attempts"`
	TTFT             OpsPercentiles `json:"ttft"`
	TTFTSamples      OpsTTFTSamples `json:"ttft_samples"`
	Duration         OpsPercentiles `json:"duration"`
	Speed            OpsOutputTPS   `json:"speed"`
	SpeedUnit        string         `json:"speed_unit"`
	Missing          bool           `json:"missing"`
}

type OpsTTFTSamples struct {
	Included        int64 `json:"included"`
	NotCollected    int64 `json:"not_collected"`
	NonStream       int64 `json:"non_stream"`
	Incomplete      int64 `json:"incomplete"`
	MediaOnly       int64 `json:"media_only"`
	NoContent       int64 `json:"no_content"`
	ImageGeneration int64 `json:"image_generation"`
}
type OpsDeliveryReader interface {
	DeliveryWindow(context.Context, *OpsDashboardFilter, bool) (*DeliveryWindow, error)
}
