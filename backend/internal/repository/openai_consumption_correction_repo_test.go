//go:build unit

package repository

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/migrations"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func correctionTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db := consumptionTestDB(t)
	ddl, err := migrations.FS.ReadFile("262_image_task_completions.sql")
	require.NoError(t, err)
	_, err = db.Exec(string(ddl))
	require.NoError(t, err)
	return db
}

func partialImageConsumptionCommand(id string) *service.UsageBillingCommand {
	cmd := correctionCommand(id)
	tool := openai.ParseImageToolUsage(gjson.Parse(`{"input_tokens":289,"input_tokens_details":{"text_tokens":289,"image_tokens":0},"output_tokens":515,"output_tokens_details":{"image_tokens":515,"text_tokens":0}}`))
	output := 30.0
	price := &service.PlatformModelPrice{Model: "gpt-image-partial", Kind: "image", Source: "openai_official", Version: "partial-frozen", Rates: []service.PlatformPriceRate{{Tier: "standard", Modality: "image", Context: "all", Output: &output}}}
	cmd.OpenAIConsumption.Status = "incomplete"
	cmd.OpenAIConsumption.Parts = append(cmd.OpenAIConsumption.Parts, service.OpenAIConsumptionPart{Source: "image_gen", Model: price.Model, ServiceTier: "standard", Status: "tool_usage_incomplete", Price: price, PriceVersion: price.Version, Usage: service.OpenAIUsage{InputTokens: 289, OutputTokens: 515, ImageOutputTokens: 515}, ToolUsage: tool})
	return cmd
}

func TestOpenAIConsumptionCorrectionPartialPreviewNeverWrites(t *testing.T) {
	db := correctionTestDB(t)
	cmd := partialImageConsumptionCommand("partial-image")
	evidence := saveCorrectionTask(t, db, "partial", cmd)
	options := correctionOptions(cmd)
	options.Evidence = []OpenAIConsumptionEvidence{evidence}
	_, err := db.Exec(`INSERT INTO usage_logs(request_id,api_key_id,account_id,created_at,actual_cost,total_cost) VALUES($1,2,3,$2,.04565,.04565)`, cmd.RequestID, cmd.OpenAIConsumption.CompletedAt)
	require.NoError(t, err)
	for _, apply := range []bool{false, true, false} {
		options.Apply = apply
		report, err := CorrectOpenAIConsumption(t.Context(), db, options)
		require.NoError(t, err)
		require.Zero(t, report.RecordedCalls)
		require.Zero(t, report.EligibleCalls)
		require.Zero(t, report.EligibleLogs)
		require.Equal(t, int64(1), report.UnverifiableLogs)
		require.Len(t, report.Rows, 2)
		require.Equal(t, "partial_preview", report.Rows[0].Status)
		require.NotNil(t, report.Rows[0].KnownCostUSD)
		require.InDelta(t, .001+.01545, *report.Rows[0].KnownCostUSD, 1e-8)
		require.Equal(t, "duplicate_evidence", report.Rows[1].Status)
		var rows int
		require.NoError(t, db.QueryRow(`SELECT (SELECT count(*) FROM openai_consumption)+(SELECT count(*) FROM openai_consumption_daily)+(SELECT count(*) FROM openai_consumption_claims)+(SELECT count(*) FROM openai_consumption_prices)`).Scan(&rows))
		require.Zero(t, rows)
		var balance, actual float64
		require.NoError(t, db.QueryRow(`SELECT (SELECT balance FROM users WHERE id=1),(SELECT actual_cost FROM usage_logs WHERE request_id=$1)`, cmd.RequestID).Scan(&balance, &actual))
		require.Equal(t, 100.0, balance)
		require.Equal(t, .04565, actual)
	}
}

func TestOpenAIConsumptionPartialToolLedgerReplay(t *testing.T) {
	db := correctionTestDB(t)
	cmd := partialImageConsumptionCommand("partial-ledger")
	cmd.OpenAIConsumption.InvocationID = "partial-image-invocation"
	valued, err := service.RevalueOpenAIConsumption(cmd.OpenAIConsumption)
	require.NoError(t, err)
	cmd.OpenAIConsumption, cmd.BalanceCost = valued, valued.CostUSD
	cmd.Normalize()
	_, err = db.Exec(`INSERT INTO openai_consumption_invocations(id,account_id,member_identity,pool,started_at,finished_at,status) VALUES($1,$2,$3,$4,$5,$6,'awaiting')`, valued.InvocationID, cmd.AccountID, valued.MemberIdentity, valued.Pool, valued.PricingAt, valued.CompletedAt)
	require.NoError(t, err)
	repo := NewUsageBillingRepository(nil, db)
	for range 3 {
		_, err = repo.Apply(t.Context(), cmd)
		require.NoError(t, err)
	}
	var balance, cost float64
	var requests, incomplete int
	var detail []byte
	var invocationStatus string
	require.NoError(t, db.QueryRow(`SELECT (SELECT balance FROM users WHERE id=1),SUM(cost_usd),SUM(requests),SUM(incomplete_requests) FROM openai_consumption_daily`).Scan(&balance, &cost, &requests, &incomplete))
	require.InDelta(t, .01645, cost, 1e-8)
	require.InDelta(t, 100-.01645, balance, 1e-8)
	require.Equal(t, 1, requests)
	require.Equal(t, 1, incomplete)
	require.NoError(t, db.QueryRow(`SELECT detail FROM openai_consumption WHERE request_id=$1`, cmd.RequestID).Scan(&detail))
	var restored service.OpenAIConsumption
	require.NoError(t, json.Unmarshal(detail, &restored))
	require.Equal(t, "incomplete", restored.Status)
	require.Equal(t, "missing", restored.Parts[1].ToolUsage.Fields["cached_tokens"])
	require.InDelta(t, .01545, restored.Parts[1].Components[3].CostUSD, 1e-8)
	require.NoError(t, db.QueryRow(`SELECT status FROM openai_consumption_invocations WHERE id=$1`, valued.InvocationID).Scan(&invocationStatus))
	require.Equal(t, "settled", invocationStatus, "known partial cost must not keep an invocation pending")
}

func correctionCommand(id string) *service.UsageBillingCommand {
	cmd := consumptionCommand(id)
	cmd.OpenAIConsumption.CompletedAt = time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Microsecond)
	cmd.OpenAIConsumption.PricingAt = cmd.OpenAIConsumption.CompletedAt.Add(-time.Minute)
	cmd.OpenAIConsumption.Endpoint = "/v1/responses"
	cmd.OpenAIConsumption.CostUSD = .001
	part := &cmd.OpenAIConsumption.Parts[0]
	unit := 10.0
	part.CostUSD, part.ServiceTier = .001, "standard"
	part.Price.Rates = []service.PlatformPriceRate{{Tier: "standard", Context: "all", Modality: "text", Input: &unit}}
	return cmd
}

func saveCorrectionTask(t *testing.T, db *sql.DB, id string, cmd *service.UsageBillingCommand) OpenAIConsumptionEvidence {
	t.Helper()
	body, err := json.Marshal(&service.ImageTaskUsage{Command: cmd})
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO image_task_completions(task_id,task,usage,expires_at) VALUES($1,'{}',$2,now()+interval '1 day')`, id, string(body))
	require.NoError(t, err)
	return OpenAIConsumptionEvidence{Source: "frozen-image-task:" + id, Command: *cmd}
}

func correctionOptions(cmd *service.UsageBillingCommand) OpenAIConsumptionCorrection {
	return OpenAIConsumptionCorrection{AccountID: cmd.AccountID, From: cmd.OpenAIConsumption.CompletedAt.Add(-time.Hour), Through: cmd.OpenAIConsumption.CompletedAt.Add(time.Hour)}
}

func TestOpenAIConsumptionCorrectionEvidenceSources(t *testing.T) {
	cmd := correctionCommand("archive")
	path := filepath.Join(t.TempDir(), "command.json")
	body, err := json.Marshal(cmd)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, body, 0600))
	source := fmt.Sprintf("file:%s#sha256=%x", path, sha256.Sum256(body))
	evidence := OpenAIConsumptionEvidence{Source: source, Command: *cmd}
	require.NoError(t, verifyHistoricalEvidence(evidence, nil))
	for _, badSource := range []string{"", "operator says verified", "https://example.test/history", "frozen-image-task:missing", "file:relative.json#sha256=" + fmt.Sprintf("%x", sha256.Sum256(body)), source + "0", source[:len(source)-64] + fmt.Sprintf("%064d", 0)} {
		t.Run(badSource, func(t *testing.T) {
			copy := evidence
			copy.Source = badSource
			require.Error(t, verifyHistoricalEvidence(copy, nil))
		})
	}
	evidence.Command.AccountID++
	require.ErrorContains(t, verifyHistoricalEvidence(evidence, nil), "differs")
	evidence.Command = *cmd
	require.NoError(t, os.WriteFile(path, append(body, []byte(" ")...), 0600))
	require.ErrorContains(t, verifyHistoricalEvidence(evidence, nil), "SHA-256")
}

func TestOpenAIConsumptionCorrectionRequiresRawBuckets(t *testing.T) {
	for _, body := range []string{
		`{"OpenAIConsumption":{"parts":[{"usage":{"input_tokens":10}}]}}`,
		`{"OpenAIConsumption":{"parts":[{"usage":{"output_tokens":10}}]}}`,
		`{"OpenAIConsumption":{"parts":[{"usage":{"input_tokens":10,"output_tokens":null}}]}}`,
		`{"OpenAIConsumption":{"parts":[{"usage":{"input_tokens":null,"output_tokens":10}}]}}`,
	} {
		var command service.UsageBillingCommand
		require.ErrorContains(t, decodeHistoricalJSON([]byte(body), &command), "explicit")
	}
	var command service.UsageBillingCommand
	require.NoError(t, decodeHistoricalJSON([]byte(`{"OpenAIConsumption":{"parts":[{"usage":{"input_tokens":0,"output_tokens":10}}]}}`), &command))
}

func TestOpenAIConsumptionCorrectionPreviewCoverage(t *testing.T) {
	db := correctionTestDB(t)
	cmd := correctionCommand("history")
	options := correctionOptions(cmd)
	subscriptionID := int64(7)
	cmd.SubscriptionID = &subscriptionID
	cmd.SubscriptionCost, cmd.APIKeyQuotaCost, cmd.APIKeyRateLimitCost, cmd.AccountQuotaCost = 4, 5, 6, 7
	evidence := saveCorrectionTask(t, db, "history", cmd)
	options.Evidence = []OpenAIConsumptionEvidence{evidence, evidence}
	_, err := db.Exec(`INSERT INTO usage_logs(request_id,api_key_id,account_id,created_at,actual_cost,total_cost) VALUES($1,2,3,$2,12,15),('missing',2,3,$2,13,16)`, cmd.RequestID, cmd.OpenAIConsumption.CompletedAt)
	require.NoError(t, err)
	// Receipt creation and actual completion lie on opposite sides of the bound.
	outside := correctionCommand("outside")
	outside.OpenAIConsumption.CompletedAt = options.Through
	outside.OpenAIConsumption.PricingAt = options.Through.Add(-time.Minute)
	saveCorrectionTask(t, db, "outside", outside)
	_, err = db.Exec(`INSERT INTO usage_logs(request_id,api_key_id,account_id,created_at) VALUES('outside',2,3,$1)`, options.From)
	require.NoError(t, err)
	_, err = db.Exec(`CREATE TABLE api_keys(id bigint PRIMARY KEY, quota_used numeric); INSERT INTO api_keys VALUES(2,7);
		CREATE TABLE user_subscriptions(id bigint PRIMARY KEY, used numeric); INSERT INTO user_subscriptions VALUES(7,8);
		CREATE FUNCTION reject_customer_change() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'customer state cannot change'; END $$;
		CREATE TRIGGER reject_customer_change BEFORE INSERT OR UPDATE OR DELETE ON users FOR EACH ROW EXECUTE FUNCTION reject_customer_change();
		CREATE TRIGGER reject_customer_change BEFORE INSERT OR UPDATE OR DELETE ON api_keys FOR EACH ROW EXECUTE FUNCTION reject_customer_change();
		CREATE TRIGGER reject_customer_change BEFORE INSERT OR UPDATE OR DELETE ON user_subscriptions FOR EACH ROW EXECUTE FUNCTION reject_customer_change();
		CREATE TRIGGER reject_customer_change BEFORE INSERT OR UPDATE OR DELETE ON usage_logs FOR EACH ROW EXECUTE FUNCTION reject_customer_change();
		CREATE TRIGGER reject_customer_change BEFORE INSERT OR UPDATE OR DELETE ON usage_billing_dedup FOR EACH ROW EXECUTE FUNCTION reject_customer_change()`)
	require.NoError(t, err)
	preview, err := CorrectOpenAIConsumption(t.Context(), db, options)
	require.NoError(t, err)
	require.False(t, preview.Applied)
	require.Equal(t, int64(3), preview.ExistingLogs)
	require.Equal(t, int64(1), preview.EligibleLogs)
	require.Equal(t, int64(1), preview.UnverifiableLogs)
	require.Equal(t, int64(1), preview.OutsideIntervalLogs)
	require.Equal(t, int64(1), preview.EligibleCalls)
	require.Equal(t, .001, preview.EligibleCostUSD)
	var rows int
	require.NoError(t, db.QueryRow(`SELECT (SELECT count(*) FROM openai_consumption)+(SELECT count(*) FROM openai_consumption_prices)+(SELECT count(*) FROM openai_consumption_claims)`).Scan(&rows))
	require.Zero(t, rows)
	options.Apply = true
	applied, err := CorrectOpenAIConsumption(t.Context(), db, options)
	require.NoError(t, err)
	require.True(t, applied.Applied)
	require.Equal(t, preview.EligibleCalls, applied.RecordedCalls)
	require.Equal(t, preview.EligibleLogs, applied.EligibleLogs)
	require.Equal(t, preview.EligibleCostUSD, applied.EligibleCostUSD)
	replay, err := CorrectOpenAIConsumption(t.Context(), db, options)
	require.NoError(t, err)
	require.Zero(t, replay.RecordedCalls)
	require.Zero(t, replay.EligibleCostUSD)
	require.Equal(t, int64(1), replay.AlreadyRecorded)
	var balance, actual, total float64
	require.NoError(t, db.QueryRow(`SELECT (SELECT balance FROM users WHERE id=1),SUM(actual_cost),SUM(total_cost) FROM usage_logs`).Scan(&balance, &actual, &total))
	require.Equal(t, 100.0, balance)
	require.Equal(t, 25.0, actual)
	require.Equal(t, 31.0, total)
}

func TestOpenAIConsumptionCorrectionLoglessAndSameInvocation(t *testing.T) {
	db := correctionTestDB(t)
	first := correctionCommand("first-receipt")
	first.OpenAIConsumption.InvocationID = "one-invocation"
	saveCorrectionTask(t, db, "first", first)
	second := *first
	second.RequestID = "second-receipt"
	saveCorrectionTask(t, db, "second", &second)
	options := correctionOptions(first)
	for _, apply := range []bool{false, true} {
		options.Apply = apply
		report, err := CorrectOpenAIConsumption(t.Context(), db, options)
		require.NoError(t, err)
		require.Zero(t, report.ExistingLogs)
		require.Zero(t, report.UnverifiableLogs)
		require.Equal(t, int64(1), report.EligibleCalls)
		require.Equal(t, .001, report.EligibleCostUSD)
		require.Equal(t, "duplicate_evidence", report.Rows[1].Status)
		require.Zero(t, report.Rows[1].CostUSD)
	}
}

func TestOpenAIConsumptionCorrectionConflictingEvidence(t *testing.T) {
	for _, conflict := range []string{"member", "invocation", "price", "retained-price", "receipt-account", "invocation-account"} {
		t.Run(conflict, func(t *testing.T) {
			db := correctionTestDB(t)
			first, second := correctionCommand("first"), correctionCommand("second")
			second.OpenAIConsumption.PricingAt, second.OpenAIConsumption.CompletedAt = first.OpenAIConsumption.PricingAt, first.OpenAIConsumption.CompletedAt
			switch conflict {
			case "member":
				second.RequestID = first.RequestID
				second.OpenAIConsumption.MemberIdentity = "other"
			case "invocation":
				first.OpenAIConsumption.InvocationID, second.OpenAIConsumption.InvocationID = "same-call", "same-call"
				second.OpenAIConsumption.Parts[0].Usage.InputTokens++
			case "price":
				*second.OpenAIConsumption.Parts[0].Price.Rates[0].Input = 11
			case "retained-price":
				body, err := json.Marshal(first.OpenAIConsumption.Parts[0].Price)
				require.NoError(t, err)
				_, err = db.Exec(`INSERT INTO openai_consumption_prices VALUES('version','model',$1)`, string(body))
				require.NoError(t, err)
				*first.OpenAIConsumption.Parts[0].Price.Rates[0].Input = 11
			case "receipt-account":
				_, err := db.Exec(`INSERT INTO usage_logs(request_id,api_key_id,account_id,created_at) VALUES('first',2,99,now())`)
				require.NoError(t, err)
			case "invocation-account":
				first.OpenAIConsumption.InvocationID = "wrong-account"
				require.NoError(t, (&usageLogRepository{sql: db}).BeginOpenAIConsumption(t.Context(), "wrong-account", 99, "member", "main", first.OpenAIConsumption.PricingAt))
			}
			saveCorrectionTask(t, db, "first", first)
			if conflict == "member" || conflict == "invocation" || conflict == "price" {
				saveCorrectionTask(t, db, "second", second)
			}
			options := correctionOptions(first)
			for _, apply := range []bool{false, true} {
				options.Apply = apply
				report, err := CorrectOpenAIConsumption(t.Context(), db, options)
				require.NoError(t, err)
				require.Zero(t, report.EligibleCalls)
				for _, row := range report.Rows {
					require.Equal(t, "unverifiable", row.Status)
				}
			}
			var rows int
			require.NoError(t, db.QueryRow(`SELECT count(*) FROM openai_consumption`).Scan(&rows))
			require.Zero(t, rows)
		})
	}
}

func TestOpenAIConsumptionCorrectionPriceFallbackContext(t *testing.T) {
	for _, mode := range []string{"batch", "retained-reason", "retained-canonical", "same-invocation"} {
		t.Run(mode, func(t *testing.T) {
			db := correctionTestDB(t)
			first, second := correctionCommand("first"), correctionCommand("second")
			second.OpenAIConsumption.PricingAt, second.OpenAIConsumption.CompletedAt = first.OpenAIConsumption.PricingAt, first.OpenAIConsumption.CompletedAt
			firstPrice, secondPrice := first.OpenAIConsumption.Parts[0].Price, second.OpenAIConsumption.Parts[0].Price
			firstPrice.Source, secondPrice.Source = "upstream_builtin", "upstream_builtin"
			firstPrice.FallbackReason = "official_catalog_unavailable"
			secondPrice.FallbackReason = "model_not_in_official_catalog"
			if mode == "retained-reason" || mode == "retained-canonical" {
				retained := firstPrice
				if mode == "retained-canonical" {
					retained = canonicalOpenAIConsumptionPrice(retained)
				}
				body, err := json.Marshal(retained)
				require.NoError(t, err)
				_, err = db.Exec(`INSERT INTO openai_consumption_prices(version,model,price) VALUES($1,$2,$3)`, retained.Version, retained.Model, string(body))
				require.NoError(t, err)
			}
			wantCalls := int64(2)
			if mode == "same-invocation" {
				first.OpenAIConsumption.InvocationID, second.OpenAIConsumption.InvocationID = "same-call", "same-call"
				wantCalls = 1
			}
			saveCorrectionTask(t, db, "first", first)
			saveCorrectionTask(t, db, "second", second)
			options := correctionOptions(first)
			for _, apply := range []bool{false, true} {
				options.Apply = apply
				report, err := CorrectOpenAIConsumption(t.Context(), db, options)
				require.NoError(t, err)
				require.Equal(t, wantCalls, report.EligibleCalls)
				require.InDelta(t, float64(wantCalls)*.001, report.EligibleCostUSD, 1e-10)
				if apply {
					require.Equal(t, wantCalls, report.RecordedCalls)
				}
				if mode == "same-invocation" {
					require.Equal(t, "duplicate_evidence", report.Rows[1].Status)
				}
			}
			canonical, err := json.Marshal(canonicalOpenAIConsumptionPrice(firstPrice))
			require.NoError(t, err)
			var count int
			var matches, hasReason bool
			require.NoError(t, db.QueryRow(`SELECT count(*),bool_and(price-'fallback_reason'=$1::jsonb),bool_or(price ? 'fallback_reason') FROM openai_consumption_prices`, string(canonical)).Scan(&count, &matches, &hasReason))
			require.Equal(t, 1, count)
			require.True(t, matches)
			require.Equal(t, mode == "retained-reason", hasReason)
			require.Equal(t, "official_catalog_unavailable", firstPrice.FallbackReason)
			require.Equal(t, "model_not_in_official_catalog", secondPrice.FallbackReason)
			var balance float64
			require.NoError(t, db.QueryRow(`SELECT balance FROM users WHERE id=1`).Scan(&balance))
			require.Equal(t, 100.0, balance)
		})
	}
}

func TestOpenAIConsumptionCorrectionPriceContentConflict(t *testing.T) {
	for _, retained := range []bool{false, true} {
		for _, changed := range []string{"rate", "rule"} {
			t.Run(fmt.Sprintf("retained=%t/%s", retained, changed), func(t *testing.T) {
				db := correctionTestDB(t)
				first, second := correctionCommand("first"), correctionCommand("second")
				firstPrice, secondPrice := first.OpenAIConsumption.Parts[0].Price, second.OpenAIConsumption.Parts[0].Price
				firstPrice.Source, secondPrice.Source = "upstream_builtin", "upstream_builtin"
				firstPrice.FallbackReason, secondPrice.FallbackReason = "official_catalog_unavailable", "model_not_in_official_catalog"
				if changed == "rate" {
					*secondPrice.Rates[0].Input = 11
				} else {
					secondPrice.Rates[0].CacheReadEndpoints = []string{"/v1/responses"}
				}
				if retained {
					body, err := json.Marshal(firstPrice)
					require.NoError(t, err)
					_, err = db.Exec(`INSERT INTO openai_consumption_prices(version,model,price) VALUES($1,$2,$3)`, firstPrice.Version, firstPrice.Model, string(body))
					require.NoError(t, err)
				} else {
					saveCorrectionTask(t, db, "first", first)
				}
				saveCorrectionTask(t, db, "second", second)
				options := correctionOptions(first)
				for _, apply := range []bool{false, true} {
					options.Apply = apply
					report, err := CorrectOpenAIConsumption(t.Context(), db, options)
					require.NoError(t, err)
					require.Zero(t, report.EligibleCalls)
					require.Zero(t, report.RecordedCalls)
					for _, row := range report.Rows {
						require.Equal(t, "unverifiable", row.Status)
					}
				}
				var prices, ledger int
				require.NoError(t, db.QueryRow(`SELECT (SELECT count(*) FROM openai_consumption_prices),(SELECT count(*) FROM openai_consumption)`).Scan(&prices, &ledger))
				if retained {
					require.Equal(t, 1, prices)
				} else {
					require.Zero(t, prices)
				}
				require.Zero(t, ledger)
			})
		}
	}
}

func TestOpenAIConsumptionCorrectionPriceBatchOrder(t *testing.T) {
	db := correctionTestDB(t)
	var first *service.UsageBillingCommand
	for i, key := range []struct{ version, model string }{{"version-z", "model-a"}, {"version-a", "model-z"}, {"version-a", "model-a"}, {"version-0", "model-rejected"}} {
		command := correctionCommand(fmt.Sprint(i))
		command.OpenAIConsumption.MemberIdentity = fmt.Sprintf("member-%d", 3-i)
		part := &command.OpenAIConsumption.Parts[0]
		part.Model, part.PriceVersion, part.Price.Model, part.Price.Version = key.model, key.version, key.model, key.version
		if i == 0 {
			first = command
		}
		saveCorrectionTask(t, db, command.RequestID, command)
		if i == 3 {
			_, err := db.Exec(`INSERT INTO usage_logs(request_id,api_key_id,account_id,created_at) VALUES($1,2,99,now())`, command.RequestID)
			require.NoError(t, err)
		}
	}
	_, err := db.Exec(`CREATE TABLE correction_price_insert_order(position bigserial,version text,model text);
		CREATE FUNCTION capture_correction_price_order() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		 INSERT INTO correction_price_insert_order(version,model) VALUES(NEW.version,NEW.model); RETURN NEW; END $$;
		CREATE TRIGGER capture_correction_price_order AFTER INSERT ON openai_consumption_prices FOR EACH ROW EXECUTE FUNCTION capture_correction_price_order();
		CREATE FUNCTION require_correction_batch_prices() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		 IF (SELECT count(*) FROM openai_consumption_prices)<>3 THEN RAISE EXCEPTION 'all verified batch prices must precede statistics'; END IF; RETURN NEW; END $$;
		CREATE TRIGGER require_correction_batch_prices BEFORE INSERT ON openai_consumption FOR EACH ROW EXECUTE FUNCTION require_correction_batch_prices()`)
	require.NoError(t, err)
	options := correctionOptions(first)
	options.Apply = true
	report, err := CorrectOpenAIConsumption(t.Context(), db, options)
	require.NoError(t, err)
	require.Equal(t, int64(3), report.RecordedCalls)
	require.Equal(t, "unverifiable", report.Rows[3].Status)
	var order string
	require.NoError(t, db.QueryRow(`SELECT string_agg(version || '/' || model,',' ORDER BY position) FROM correction_price_insert_order`).Scan(&order))
	require.Equal(t, "version-a/model-a,version-a/model-z,version-z/model-a", order)
}

func TestOpenAIConsumptionCorrectionPriceConcurrentFallbackContext(t *testing.T) {
	db := correctionTestDB(t)
	first, second := correctionCommand("first"), correctionCommand("second")
	second.AccountID = 4
	second.OpenAIConsumption.MemberIdentity = "another-member"
	first.OpenAIConsumption.Parts[0].Price.Source, second.OpenAIConsumption.Parts[0].Price.Source = "upstream_builtin", "upstream_builtin"
	first.OpenAIConsumption.Parts[0].Price.FallbackReason = "official_catalog_unavailable"
	second.OpenAIConsumption.Parts[0].Price.FallbackReason = "model_not_in_official_catalog"
	saveCorrectionTask(t, db, "first", first)
	saveCorrectionTask(t, db, "second", second)
	start := make(chan struct{})
	type outcome struct {
		report *OpenAIConsumptionCorrectionReport
		err    error
	}
	results := make(chan outcome, 2)
	for _, command := range []*service.UsageBillingCommand{first, second} {
		options := correctionOptions(command)
		options.Apply = true
		go func() {
			<-start
			report, err := CorrectOpenAIConsumption(t.Context(), db, options)
			results <- outcome{report, err}
		}()
	}
	close(start)
	completed := make([]outcome, 0, 2)
	for range 2 {
		completed = append(completed, <-results)
	}
	for _, result := range completed {
		require.NoError(t, result.err)
		require.Equal(t, int64(1), result.report.RecordedCalls)
	}
	var prices, calls int
	var cost float64
	require.NoError(t, db.QueryRow(`SELECT (SELECT count(*) FROM openai_consumption_prices),SUM(requests),SUM(cost_usd) FROM openai_consumption_daily`).Scan(&prices, &calls, &cost))
	require.Equal(t, 1, prices)
	require.Equal(t, 2, calls)
	require.Equal(t, .002, cost)
}

func TestOpenAIConsumptionCorrectionAtomicConcurrentAndCancelled(t *testing.T) {
	db := correctionTestDB(t)
	cmd := correctionCommand("atomic")
	saveCorrectionTask(t, db, "atomic", cmd)
	options := correctionOptions(cmd)
	options.Apply = true
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := CorrectOpenAIConsumption(cancelled, db, options)
	require.ErrorIs(t, err, context.Canceled)
	_, err = db.Exec(`CREATE FUNCTION reject_correction() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'statistics unavailable'; END $$;
		CREATE TRIGGER reject_correction BEFORE INSERT ON openai_consumption_daily FOR EACH ROW EXECUTE FUNCTION reject_correction()`)
	require.NoError(t, err)
	_, err = CorrectOpenAIConsumption(t.Context(), db, options)
	require.ErrorContains(t, err, "statistics unavailable")
	var count int
	require.NoError(t, db.QueryRow(`SELECT (SELECT count(*) FROM openai_consumption)+(SELECT count(*) FROM openai_consumption_claims)+(SELECT count(*) FROM openai_consumption_prices)`).Scan(&count))
	require.Zero(t, count, "the entire statistical transaction must roll back")
	_, err = db.Exec(`DROP TRIGGER reject_correction ON openai_consumption_daily; DROP FUNCTION reject_correction()`)
	require.NoError(t, err)
	var wg sync.WaitGroup
	results := make(chan *OpenAIConsumptionCorrectionReport, 4)
	errors := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			report, err := CorrectOpenAIConsumption(t.Context(), db, options)
			results <- report
			errors <- err
		}()
	}
	wg.Wait()
	close(results)
	close(errors)
	for err := range errors {
		require.NoError(t, err)
	}
	var recorded int64
	for report := range results {
		recorded += report.RecordedCalls
	}
	require.Equal(t, int64(1), recorded)
	var balance, cost float64
	require.NoError(t, db.QueryRow(`SELECT (SELECT balance FROM users WHERE id=1),SUM(cost_usd),SUM(requests) FROM openai_consumption_daily`).Scan(&balance, &cost, &count))
	require.Equal(t, 100.0, balance)
	require.Equal(t, .001, cost)
	require.Equal(t, 1, count)
}

func TestOpenAIConsumptionCorrectionRecoveryInvocationIdentity(t *testing.T) {
	for _, recoveryFirst := range []bool{true, false} {
		t.Run(fmt.Sprint(recoveryFirst), func(t *testing.T) {
			db := correctionTestDB(t)
			usage := &usageLogRepository{sql: db}
			cmd := correctionCommand("customer-request")
			entry := cmd.OpenAIConsumption
			entry.InvocationID = "actual-call"
			require.NoError(t, usage.BeginOpenAIConsumption(t.Context(), entry.InvocationID, cmd.AccountID, entry.MemberIdentity, entry.Pool, entry.PricingAt))
			require.NoError(t, usage.FinishOpenAIConsumption(t.Context(), entry.InvocationID, entry.Pool, "awaiting", entry.CompletedAt, entry))
			saveCorrectionTask(t, db, "customer", cmd)
			_, err := db.Exec(`INSERT INTO usage_logs(request_id,api_key_id,account_id,created_at) VALUES($1,$2,$3,$4)`, cmd.RequestID, cmd.APIKeyID, cmd.AccountID, entry.CompletedAt)
			require.NoError(t, err)
			if recoveryFirst {
				require.NoError(t, recoverOpenAIConsumption(t.Context(), db))
			}
			options := correctionOptions(cmd)
			preview, err := CorrectOpenAIConsumption(t.Context(), db, options)
			require.NoError(t, err)
			if recoveryFirst {
				require.Equal(t, "already_recorded", preview.Rows[0].Status)
				require.Equal(t, int64(1), preview.AlreadyRecorded)
				require.Zero(t, preview.EligibleCalls)
			} else {
				require.Equal(t, int64(1), preview.EligibleCalls)
			}
			options.Apply = true
			_, err = CorrectOpenAIConsumption(t.Context(), db, options)
			require.NoError(t, err)
			require.NoError(t, recoverOpenAIConsumption(t.Context(), db))
			var balance float64
			require.NoError(t, db.QueryRow(`SELECT balance FROM users WHERE id=1`).Scan(&balance))
			require.Equal(t, 100.0, balance, "statistics must never settle the customer command")
			for range 2 {
				_, err = NewUsageBillingRepository(nil, db).Apply(t.Context(), cmd)
				require.NoError(t, err)
			}
			require.NoError(t, db.QueryRow(`SELECT balance FROM users WHERE id=1`).Scan(&balance))
			require.Equal(t, 98.0, balance, "normal customer settlement remains exactly once")
			stats, err := usage.GetOpenAIConsumptionStats(t.Context(), 3)
			require.NoError(t, err)
			require.Equal(t, int64(1), stats.Requests)
			require.Equal(t, .001, stats.CostUSD)
			// Permanent invocation claims still prevent reimport after both detailed
			// consumption and invocation lifecycle rows have passed retention.
			_, err = db.Exec(`DELETE FROM openai_consumption; DELETE FROM openai_consumption_invocations`)
			require.NoError(t, err)
			for range 2 {
				replayed, err := CorrectOpenAIConsumption(t.Context(), db, options)
				require.NoError(t, err)
				require.Zero(t, replayed.RecordedCalls)
				require.Equal(t, "already_recorded", replayed.Rows[0].Status)
			}
			afterPrune, err := usage.GetOpenAIConsumptionStats(t.Context(), 3)
			require.NoError(t, err)
			require.Equal(t, stats, afterPrune)
		})
	}
}
