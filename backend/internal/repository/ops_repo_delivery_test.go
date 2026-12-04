package repository

import (
	"database/sql"
	"os"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/opsdelivery"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestOpsDeliveryCoverageWithdrawalLeavesUnobservedWindow(t *testing.T) {
	dsn := os.Getenv("OPS_DELIVERY_TEST_DSN")
	if dsn == "" {
		t.Skip("requires an isolated PostgreSQL database with the Ops delivery migration")
	}
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	repo := &opsRepository{db: db}
	start := time.Now().UTC().Truncate(opsdelivery.Window)
	ended := start.Add(time.Second)
	group := time.Now().UnixNano()
	id := uuid.NewString()
	row := opsdelivery.Row{ID: id, RequestID: id, Started: start, Ended: &ended, Platform: "openai", GroupID: group, Model: "coverage-withdrawal", Outcome: "completed", Counts: opsdelivery.Counts{Chars: 100, UnknownChars: 100}}
	require.NoError(t, repo.SaveDelivery(t.Context(), []opsdelivery.Row{row}, []opsdelivery.Bucket{{ID: id, Bucket: start, Counts: row.Counts}}, []time.Time{start}))
	f := &service.OpsDashboardFilter{StartTime: start, EndTime: start.Add(opsdelivery.Window), GroupID: &group}
	before, err := repo.DeliveryWindow(t.Context(), f, false)
	require.NoError(t, err)
	require.EqualValues(t, 5, before.Seconds)
	require.EqualValues(t, 100, before.Output)
	_, err = db.ExecContext(t.Context(), `DELETE FROM ops_delivery_coverage WHERE bucket=$1`, start)
	require.NoError(t, err)
	after, err := repo.DeliveryWindow(t.Context(), f, false)
	require.NoError(t, err)
	require.Zero(t, after.Seconds)
	require.False(t, after.CurrentAvailable)
	require.Nil(t, after.From)
	require.Nil(t, after.To)
	var remaining int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM ops_delivery_buckets WHERE id=$1`, id).Scan(&remaining))
	require.Equal(t, 1, remaining, "withdrawn coverage hides measurements while body cleanup is interrupted")
}

func TestOpsDeliveryPostgres(t *testing.T) {
	dsn := os.Getenv("OPS_DELIVERY_TEST_DSN")
	if dsn == "" {
		t.Skip("requires an isolated PostgreSQL database with the Ops delivery migration")
	}
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	db.SetMaxOpenConns(1)
	repo := &opsRepository{db: db}
	ctx := t.Context()
	start := time.Date(2026, 1, 1, 0, 0, 55, 0, time.UTC)
	second := start.Add(5 * time.Second)
	end := start.Add(6 * time.Second)
	firstMs, spanMs := 2000., 4000.
	id := uuid.NewString()
	group := time.Now().UnixNano()
	row := opsdelivery.Row{ID: id, RequestID: id, Started: start.Add(time.Second), Ended: &end, Platform: "openai", GroupID: group, Model: "test-model", Outcome: "completed", Stream: true, BodyBatches: 2, FirstMs: &firstMs, SpanMs: &spanMs, FirstChars: 10, Attempts: 2, UpstreamErrors: 1, Counts: opsdelivery.Counts{Chars: 90, UnknownChars: 90}, Timing: &opsdelivery.Timing{FirstContentMs: &firstMs, FirstContentKind: "text"}}
	row.Timing.EndedMs = new(5001.) // Deliberately differs from UTC subtraction.
	buckets := []opsdelivery.Bucket{{ID: id, Bucket: start, Counts: opsdelivery.Counts{Chars: 10, UnknownChars: 10}}, {ID: id, Bucket: second, Counts: opsdelivery.Counts{Chars: 80, UnknownChars: 80}}}
	covered := []time.Time{start, second, second.Add(5 * time.Second)}
	for range 2 {
		require.NoError(t, repo.SaveDelivery(ctx, []opsdelivery.Row{row}, buckets, covered))
	}
	f := &service.OpsDashboardFilter{StartTime: start, EndTime: start.Add(15 * time.Second), Platform: "openai", GroupID: &group}
	d, err := repo.DeliveryWindow(ctx, f, false)
	require.NoError(t, err)
	require.EqualValues(t, 15, d.Seconds)
	require.EqualValues(t, 1, d.Requests)
	require.EqualValues(t, 90, d.Output)
	require.Equal(t, "char", d.Unit)
	require.EqualValues(t, 0, d.Rate.Current)
	require.EqualValues(t, 16, d.Rate.Peak)
	require.EqualValues(t, 6, d.Rate.Avg)
	require.EqualValues(t, 20, *d.Speed.P50)
	require.EqualValues(t, 2000, *d.TTFT.P99)
	require.EqualValues(t, 5001, *d.Duration.Avg)
	require.EqualValues(t, 1, d.Complete)
	require.EqualValues(t, 2, d.Attempts)
	require.EqualValues(t, 1, d.AttemptErrors)
	points := fillOpsThroughputBuckets(f.StartTime, f.EndTime, 60, nil)
	require.NoError(t, repo.addDeliveryTrend(ctx, f, 60, points))
	require.EqualValues(t, 2, *points[0].DeliveryRate)
	require.EqualValues(t, 8, *points[1].DeliveryRate)
	stats, err := repo.GetOpenAITokenStats(ctx, &service.OpsOpenAITokenStatsFilter{StartTime: f.StartTime, EndTime: f.EndTime, Platform: f.Platform, GroupID: f.GroupID, TopN: 10})
	require.NoError(t, err)
	require.Len(t, stats.Items, 1)
	require.EqualValues(t, 90, *stats.Items[0].Output)
	require.EqualValues(t, 20, *stats.Items[0].P50)
	require.EqualValues(t, 5001, stats.Items[0].AvgDurationMs)

	t.Run("TTFT details and historical request counts use their respective sources", func(t *testing.T) {
		_, err := db.ExecContext(ctx, `
CREATE TEMP TABLE groups (id bigint,name text,platform text);
CREATE TEMP TABLE accounts (id bigint,platform text);
CREATE TEMP TABLE usage_logs (id bigint GENERATED ALWAYS AS IDENTITY,created_at timestamptz,request_id text,model text,duration_ms int,first_token_ms int,user_id bigint,api_key_id bigint,account_id bigint,group_id bigint,stream bool);
CREATE TEMP TABLE ops_error_logs (id bigint,created_at timestamptz,request_id text,client_request_id text,platform text,model text,duration_ms int,time_to_first_token_ms int,status_code int,error_phase text,severity text,error_message text,user_id bigint,api_key_id bigint,account_id bigint,group_id bigint,stream bool,is_count_tokens bool)`)
		require.NoError(t, err)
		items, total, err := repo.ListRequestDetails(ctx, &service.OpsRequestDetailFilter{StartTime: &f.StartTime, EndTime: &f.EndTime, GroupID: &group, Sort: "ttft_desc"})
		require.NoError(t, err)
		require.EqualValues(t, 1, total)
		require.Equal(t, id, items[0].RequestID)
		require.EqualValues(t, 2000, *items[0].FirstTokenMs)
		require.EqualValues(t, 5001, *items[0].DurationMs)
		require.NotNil(t, items[0].Timing)
		require.Equal(t, firstMs, *items[0].Timing.FirstContentMs)
		require.Equal(t, firstMs, *items[0].FirstBodyMs)
		require.True(t, row.Started.Equal(*items[0].StartedAt))
		_, err = db.ExecContext(ctx, `INSERT INTO groups (id,name,platform) VALUES ($1,'OpenAI','openai')`, group)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, `INSERT INTO usage_logs (created_at,request_id,group_id,stream) VALUES ($1,$2,$3,true)`, end, id, group)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, `INSERT INTO ops_error_logs (id,created_at,request_id,platform,group_id,status_code,is_count_tokens,stream) VALUES
 (1,$1,'models-failed','openai',$2,503,false,false), (2,$1,'probe-failed','openai',$2,503,true,false),
 (3,$1,'retry-recovered','openai',$2,200,false,false), (4,$3,'later-error','openai',$2,503,false,false)`, end, group, f.EndTime)
		require.NoError(t, err)
		items, total, err = repo.ListRequestDetails(ctx, &service.OpsRequestDetailFilter{StartTime: &f.StartTime, EndTime: &f.EndTime, GroupID: &group})
		require.NoError(t, err)
		require.EqualValues(t, 2, total)
		require.ElementsMatch(t, []string{id, "models-failed"}, []string{items[0].RequestID, items[1].RequestID})
		groups, err := repo.getThroughputTopGroupsByPlatform(ctx, f.StartTime, f.EndTime, "openai", 100)
		require.NoError(t, err)
		require.Len(t, groups, 1)
		require.EqualValues(t, 2, groups[0].RequestCount)

		t.Run("incomplete and boundary samples do not affect TTFT", func(t *testing.T) {
			incomplete := row
			incomplete.ID = uuid.NewString()
			incomplete.RequestID = incomplete.ID
			incomplete.Incomplete = true
			incomplete.Timing = &opsdelivery.Timing{ContentMissing: "incomplete_capture"}
			incomplete.FirstMs = new(9500.)
			incomplete.Attempts = 1
			incomplete.UpstreamErrors = 0
			incomplete.Counts = opsdelivery.Counts{Chars: 20, UnknownChars: 20}
			boundaryStart := start.Add(500 * time.Millisecond)
			boundaryEnd := f.EndTime.Add(500 * time.Millisecond)
			var boundaryRows []opsdelivery.Row
			for _, ended := range []time.Time{start.Add(time.Second), f.EndTime.Add(250 * time.Millisecond)} {
				boundaryID := uuid.NewString()
				boundaryRows = append(boundaryRows, opsdelivery.Row{
					ID: boundaryID, RequestID: boundaryID, Started: ended.Add(-time.Second), Ended: &ended,
					Platform: f.Platform, GroupID: group, Outcome: "completed", FirstMs: new(500.), BodyBatches: 1, Stream: true, Timing: &opsdelivery.Timing{FirstContentMs: new(500.)},
				})
			}
			require.NoError(t, repo.SaveDelivery(ctx, append(boundaryRows, incomplete),
				[]opsdelivery.Bucket{{ID: incomplete.ID, Bucket: second, Counts: incomplete.Counts}}, []time.Time{f.EndTime}))

			partial := *f
			partial.StartTime, partial.EndTime = boundaryStart, boundaryEnd
			stats, err := repo.DeliveryWindow(ctx, &partial, false)
			require.NoError(t, err)
			require.True(t, stats.Missing)
			require.EqualValues(t, 100, stats.Output)
			require.EqualValues(t, 10, stats.Rate.Avg)
			require.EqualValues(t, 3, stats.Attempts)
			require.EqualValues(t, 1, stats.Speed.SampleCount)
			require.EqualValues(t, 20, *stats.Speed.P50)
			require.EqualValues(t, 2000, *stats.TTFT.P99)

			items, total, err := repo.ListRequestDetails(ctx, &service.OpsRequestDetailFilter{
				StartTime: &boundaryStart, EndTime: &boundaryEnd, Platform: f.Platform, GroupID: &group, Metric: "ttft", Sort: "created_at_desc",
			})
			require.NoError(t, err)
			require.EqualValues(t, 1, total)
			require.Len(t, items, 1)
			require.Equal(t, id, items[0].RequestID)
			require.Equal(t, *stats.TTFT.P99, *items[0].FirstTokenMs)
		})
	})

	t.Run("speed and latency use only eligible samples", func(t *testing.T) {
		filteredGroup := group + 1
		filter := *f
		filter.GroupID = &filteredGroup
		var samples []opsdelivery.Row
		for _, tc := range []struct {
			batches    int
			span       float64
			stream     bool
			outcome    string
			incomplete bool
		}{
			{2, 1000, true, "completed", false},
			{2, 999, true, "completed", false},
			{1, 0, true, "completed", false},
			{2, 2000, false, "completed", false},
			{2, 3000, true, "cancelled", false},
			{2, 1000, true, "completed", true},
		} {
			sample := row
			sample.ID = uuid.NewString()
			sample.RequestID = sample.ID
			sample.GroupID = filteredGroup
			sample.BodyBatches, sample.SpanMs = tc.batches, &tc.span
			sample.Stream, sample.Outcome, sample.Incomplete = tc.stream, tc.outcome, tc.incomplete
			if tc.incomplete {
				sample.Timing = &opsdelivery.Timing{ContentMissing: "incomplete_capture"}
			}
			samples = append(samples, sample)
		}
		require.NoError(t, repo.SaveDelivery(ctx, samples, nil, nil))
		// Insert with the columns present before the migration to verify its default.
		_, err := db.ExecContext(ctx, `INSERT INTO ops_delivery_requests
 (id,started_at,ended_at,request_id,platform,group_id,model,outcome,first_ms,span_ms,chars,tokens,unknown_chars,
  first_chars,first_tokens,attempts,upstream_errors,limited_attempts,incomplete_measurement,stream)
 VALUES ($1,$2,$3,'legacy','openai',$4,'test-model','completed',99000,2,12,0,12,2,0,1,0,0,false,true)`,
			uuid.NewString(), row.Started, row.Ended, filteredGroup)
		require.NoError(t, err)
		result, err := repo.DeliveryWindow(ctx, &filter, false)
		require.NoError(t, err)
		require.EqualValues(t, 1, result.Speed.SampleCount)
		require.EqualValues(t, 80, *result.Speed.Avg)
		require.EqualValues(t, 2000, *result.TTFT.Max)
		models, err := repo.GetOpenAITokenStats(ctx, &service.OpsOpenAITokenStatsFilter{
			StartTime: filter.StartTime, EndTime: filter.EndTime, Platform: filter.Platform, GroupID: filter.GroupID, TopN: 10,
		})
		require.NoError(t, err)
		require.Len(t, models.Items, 1)
		require.EqualValues(t, 80, *models.Items[0].P50)
		require.EqualValues(t, 4, models.Items[0].RequestsWithFirstToken)
	})

	t.Run("exact percentiles across hours", func(t *testing.T) {
		longStart := start.Add(-time.Hour)
		longEnd := start.Add(24*time.Hour - time.Hour)
		cover := []time.Time{longStart, longEnd.Add(-5 * time.Second)}
		var samples []opsdelivery.Row
		for i := range 100 {
			at := cover[0]
			ms := 1000.
			if i == 99 {
				at = cover[1]
				ms = 10000
			}
			finished := at.Add(time.Second)
			samples = append(samples, opsdelivery.Row{ID: uuid.NewString(), Started: at, Ended: &finished, Platform: "anthropic", GroupID: group, Outcome: "completed", FirstMs: &ms, BodyBatches: 1, Stream: true, Timing: &opsdelivery.Timing{FirstContentMs: &ms}})
		}
		require.NoError(t, repo.SaveDelivery(ctx, samples, nil, cover))
		result, err := repo.DeliveryWindow(ctx, &service.OpsDashboardFilter{StartTime: longStart, EndTime: longEnd, Platform: "anthropic", GroupID: &group}, false)
		require.NoError(t, err)
		require.EqualValues(t, 1000, *result.TTFT.P95)
		require.EqualValues(t, 1090, *result.TTFT.P99)
		require.EqualValues(t, 10000, *result.TTFT.Max)
	})

	t.Run("TTFT counts tools and keeps confirmed timestamps after cancellation", func(t *testing.T) {
		newGroup := group + 2
		filter := *f
		filter.GroupID = &newGroup
		var samples []opsdelivery.Row
		for _, tc := range []struct {
			stream     bool
			timing     *opsdelivery.Timing
			incomplete bool
			outcome    string
		}{
			{true, &opsdelivery.Timing{FirstContentMs: new(1000.), FirstContentKind: "tool"}, false, "completed"},
			{true, &opsdelivery.Timing{FirstContentMs: new(3000.), FirstContentKind: "reasoning"}, true, "cancelled"},
			{true, &opsdelivery.Timing{FirstContentMs: new(99000.), ContentMissing: "incomplete_capture"}, true, "completed"},
			{true, &opsdelivery.Timing{Kinds: opsdelivery.ContentKinds{Media: true}}, false, "completed"},
			{true, &opsdelivery.Timing{}, false, "completed"},
			{false, &opsdelivery.Timing{FirstContentMs: new(99000.)}, false, "completed"},
			{true, nil, false, "completed"},
			{true, &opsdelivery.Timing{ImageGeneration: true, FirstContentMs: new(99000.), FirstContentKind: "reasoning"}, false, "completed"},
			{true, &opsdelivery.Timing{ImageGeneration: true, FirstContentMs: new(99000.), FirstContentKind: "tool"}, false, "failed"},
			{false, &opsdelivery.Timing{ImageGeneration: true, Kinds: opsdelivery.ContentKinds{Media: true}}, false, "completed"},
		} {
			sample := row
			sample.ID = uuid.NewString()
			sample.RequestID = sample.ID
			sample.GroupID = newGroup
			sample.Timing = tc.timing
			sample.Stream = tc.stream
			sample.Incomplete = tc.incomplete
			sample.Outcome = tc.outcome
			sample.BodyBatches = 0
			sample.FirstMs = nil
			sample.SpanMs = nil
			sample.Counts = opsdelivery.Counts{}
			samples = append(samples, sample)
		}
		require.NoError(t, repo.SaveDelivery(ctx, samples, nil, nil))
		result, err := repo.DeliveryWindow(ctx, &filter, false)
		require.NoError(t, err)
		require.EqualValues(t, 2000, *result.TTFT.Avg)
		require.Equal(t, service.OpsTTFTSamples{Included: 2, NotCollected: 1, NonStream: 1, Incomplete: 1, MediaOnly: 1, NoContent: 1, ImageGeneration: 3}, result.TTFTSamples)
		modelStats, err := repo.GetOpenAITokenStats(ctx, &service.OpsOpenAITokenStatsFilter{StartTime: filter.StartTime, EndTime: filter.EndTime, Platform: filter.Platform, GroupID: &newGroup, TopN: 10})
		require.NoError(t, err)
		require.Len(t, modelStats.Items, 1)
		require.EqualValues(t, 2, modelStats.Items[0].RequestsWithFirstToken)
		require.NotNil(t, modelStats.Items[0].AvgFirstTokenMs)
		require.EqualValues(t, *result.TTFT.Avg, *modelStats.Items[0].AvgFirstTokenMs)
		for _, sort := range []string{"created_at_desc", "created_at_asc", "ttft_desc", "ttft_asc"} {
			items, total, err := repo.ListRequestDetails(ctx, &service.OpsRequestDetailFilter{StartTime: &filter.StartTime, EndTime: &filter.EndTime, GroupID: &newGroup, Metric: "ttft", Sort: sort})
			require.NoError(t, err)
			require.EqualValues(t, 2, total)
			require.ElementsMatch(t, []int{1000, 3000}, []int{*items[0].FirstTokenMs, *items[1].FirstTokenMs})
		}
		models, err := repo.GetOpenAITokenStats(ctx, &service.OpsOpenAITokenStatsFilter{StartTime: filter.StartTime, EndTime: filter.EndTime, GroupID: filter.GroupID, TopN: 10})
		require.NoError(t, err)
		require.Len(t, models.Items, 1)
		require.EqualValues(t, 2000, *models.Items[0].AvgFirstTokenMs)
		require.EqualValues(t, 2, models.Items[0].RequestsWithFirstToken)
	})

	t.Run("model output stats exclude blank models while delivery window keeps them", func(t *testing.T) {
		blankGroup := group + 10
		filter := service.OpsDashboardFilter{StartTime: f.StartTime, EndTime: f.EndTime, Platform: "openai", GroupID: &blankGroup}
		named := row
		named.ID = uuid.NewString()
		named.RequestID = named.ID
		named.GroupID = blankGroup
		named.Model = "gpt-6.2-sol"
		named.Outcome = "completed"
		named.Counts = opsdelivery.Counts{Chars: 50, UnknownChars: 50}

		emptyModel := named
		emptyModel.ID = uuid.NewString()
		emptyModel.RequestID = emptyModel.ID
		emptyModel.Model = ""
		emptyModel.Outcome = "cancelled"
		emptyModel.Counts = opsdelivery.Counts{Chars: 30, UnknownChars: 30}
		emptyModel.FirstMs = nil
		emptyModel.SpanMs = nil

		spaceModel := emptyModel
		spaceModel.ID = uuid.NewString()
		spaceModel.RequestID = spaceModel.ID
		spaceModel.Model = "   "
		spaceModel.Counts = opsdelivery.Counts{}

		mixedWhitespaceModel := spaceModel
		mixedWhitespaceModel.ID = uuid.NewString()
		mixedWhitespaceModel.RequestID = mixedWhitespaceModel.ID
		mixedWhitespaceModel.Model = "\t\n "

		unicodeWhitespaceModel := spaceModel
		unicodeWhitespaceModel.ID = uuid.NewString()
		unicodeWhitespaceModel.RequestID = unicodeWhitespaceModel.ID
		unicodeWhitespaceModel.Model = "\u00a0\u3000"
		unicodeWhitespaceModel.Counts = opsdelivery.Counts{Chars: 20, UnknownChars: 20}

		testBuckets := []opsdelivery.Bucket{
			{ID: named.ID, Bucket: start, Counts: opsdelivery.Counts{Chars: 50, UnknownChars: 50}},
			{ID: emptyModel.ID, Bucket: start, Counts: opsdelivery.Counts{Chars: 30, UnknownChars: 30}},
			{ID: unicodeWhitespaceModel.ID, Bucket: start, Counts: opsdelivery.Counts{Chars: 20, UnknownChars: 20}},
		}
		require.NoError(t, repo.SaveDelivery(ctx, []opsdelivery.Row{named, emptyModel, spaceModel, mixedWhitespaceModel, unicodeWhitespaceModel}, testBuckets, nil))

		window, err := repo.DeliveryWindow(ctx, &filter, false)
		require.NoError(t, err)
		require.EqualValues(t, 5, window.Requests)
		require.EqualValues(t, 4, window.Cancelled)
		require.EqualValues(t, 100, window.Output)

		models, err := repo.GetOpenAITokenStats(ctx, &service.OpsOpenAITokenStatsFilter{
			StartTime: filter.StartTime,
			EndTime:   filter.EndTime,
			Platform:  filter.Platform,
			GroupID:   filter.GroupID,
			TopN:      10,
		})
		require.NoError(t, err)
		require.EqualValues(t, 1, models.Total)
		require.Len(t, models.Items, 1)
		require.Equal(t, "gpt-6.2-sol", models.Items[0].Model)
		require.EqualValues(t, 1, models.Items[0].RequestCount)
		require.NotNil(t, models.Items[0].Output)
		require.EqualValues(t, 50, *models.Items[0].Output)
	})
}
