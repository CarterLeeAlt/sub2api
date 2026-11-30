package repository

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

type OpenAIConsumptionCorrection struct {
	AccountID     int64
	From, Through time.Time
	Apply         bool
	Evidence      []OpenAIConsumptionEvidence
}

type OpenAIConsumptionEvidence struct {
	Source  string                      `json:"source"`
	Command service.UsageBillingCommand `json:"command"`
}

type OpenAIConsumptionCorrectionRow struct {
	RequestID    string   `json:"request_id"`
	InvocationID string   `json:"invocation_id,omitempty"`
	APIKeyID     int64    `json:"api_key_id"`
	AccountID    int64    `json:"account_id"`
	Source       string   `json:"source"`
	Status       string   `json:"status"`
	CostUSD      float64  `json:"cost_usd"`
	KnownCostUSD *float64 `json:"known_cost_usd,omitempty"`
	Reason       string   `json:"reason,omitempty"`
}

type OpenAIConsumptionCorrectionReport struct {
	Applied             bool                             `json:"applied"`
	ExistingLogs        int64                            `json:"existing_logs"`
	AlreadyRecorded     int64                            `json:"already_recorded"`
	UnverifiableLogs    int64                            `json:"unverifiable_logs"`
	EligibleLogs        int64                            `json:"eligible_logs"`
	OutsideIntervalLogs int64                            `json:"outside_interval_logs"`
	EligibleCalls       int64                            `json:"eligible_calls"`
	RecordedCalls       int64                            `json:"recorded_calls"`
	EligibleCostUSD     float64                          `json:"eligible_cost_usd"`
	LogTimeBasis        string                           `json:"log_time_basis"`
	Rows                []OpenAIConsumptionCorrectionRow `json:"rows"`
	Limitation          string                           `json:"limitation"`
}

// CorrectOpenAIConsumption writes statistical tables only. Neither the billing
// Apply methods nor users, subscriptions, API keys, and usage_logs are mutated.
func CorrectOpenAIConsumption(ctx context.Context, db *sql.DB, options OpenAIConsumptionCorrection) (*OpenAIConsumptionCorrectionReport, error) {
	if db == nil || options.AccountID <= 0 || options.From.IsZero() || options.From.Year() < 1 || !options.Through.After(options.From) {
		return nil, fmt.Errorf("account and a nonempty time interval are required")
	}
	isolation := sql.LevelRepeatableRead
	if options.Apply {
		// Member locks precede claim checks. READ COMMITTED sees a settlement that
		// committed while we waited for its lock instead of using a stale snapshot.
		isolation = sql.LevelReadCommitted
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: !options.Apply, Isolation: isolation})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	report := &OpenAIConsumptionCorrectionReport{Rows: []OpenAIConsumptionCorrectionRow{}, LogTimeBasis: "usage_logs.created_at; evidence uses upstream completed_at", Limitation: "Deleted logs and historical records without verified member identity, completion time, complete usage buckets and historical price versions cannot be reconstructed. Log coverage counts are by receipt creation time; eligible calls and amounts are by upstream completion time. Customer charges and balances remain unchanged."}
	evidence := append([]OpenAIConsumptionEvidence(nil), options.Evidence...)
	frozen := map[string]json.RawMessage{}
	rows, err := tx.QueryContext(ctx, `SELECT task_id,usage FROM image_task_completions WHERE usage IS NOT NULL AND usage->'Command'->>'AccountID'=$1 ORDER BY task_id`, fmt.Sprint(options.AccountID))
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id string
		var body []byte
		if err := rows.Scan(&id, &body); err != nil {
			_ = rows.Close()
			return nil, err
		}
		var usage service.ImageTaskUsage
		if err := json.Unmarshal(body, &usage); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if usage.Command != nil {
			source := "frozen-image-task:" + id
			var original struct{ Command json.RawMessage }
			if err := json.Unmarshal(body, &original); err != nil {
				_ = rows.Close()
				return nil, err
			}
			frozen[source] = original.Command
			evidence = append(evidence, OpenAIConsumptionEvidence{Source: source, Command: *usage.Command})
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	type candidate struct {
		command     service.UsageBillingCommand
		row         OpenAIConsumptionCorrectionRow
		key         string
		fingerprint string
	}
	var candidates []candidate
	members := map[string]bool{}
	for _, item := range evidence {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		command := item.Command
		entry := command.OpenAIConsumption
		key := fmt.Sprintf("%d:%s", command.APIKeyID, command.RequestID)
		row := OpenAIConsumptionCorrectionRow{RequestID: command.RequestID, APIKeyID: command.APIKeyID, AccountID: command.AccountID, Source: item.Source}
		if entry != nil {
			row.InvocationID = entry.InvocationID
		}
		verificationErr := verifyHistoricalEvidence(item, frozen)
		if command.AccountID != options.AccountID || command.APIKeyID <= 0 || command.RequestID == "" || command.RequestID != strings.TrimSpace(command.RequestID) || strings.IndexFunc(command.RequestID, unicode.IsControl) >= 0 {
			verificationErr = fmt.Errorf("historical request identity must match the selected account")
		}
		valued, priceErr := service.RevalueOpenAIConsumption(entry)
		if verificationErr == nil {
			verificationErr = priceErr
		}
		if verificationErr != nil {
			row.Status, row.Reason = "unverifiable", verificationErr.Error()
		} else if entry.CompletedAt.Before(options.From) || !entry.CompletedAt.Before(options.Through) {
			row.Status, row.Reason = "outside_interval", "upstream completion time is outside [from, through)"
		} else {
			row.Status, row.CostUSD = "eligible", valued.CostUSD
			members[entry.MemberIdentity] = true
		}
		// Compare the original meter and amounts with canonical price content;
		// lookup context does not distinguish an invocation or a price version.
		fingerprintEntry := entry
		if entry != nil {
			copy := *entry
			copy.Parts = append([]service.OpenAIConsumptionPart(nil), entry.Parts...)
			for i := range copy.Parts {
				copy.Parts[i].Price = canonicalOpenAIConsumptionPrice(copy.Parts[i].Price)
			}
			fingerprintEntry = &copy
		}
		fingerprint, marshalErr := json.Marshal(struct {
			AccountID int64
			Entry     *service.OpenAIConsumption
		}{command.AccountID, fingerprintEntry})
		if marshalErr != nil {
			row.Status, row.Reason = "unverifiable", marshalErr.Error()
		}
		command = service.UsageBillingCommand{RequestID: command.RequestID, APIKeyID: command.APIKeyID, AccountID: command.AccountID, OpenAIConsumption: valued}
		candidates = append(candidates, candidate{command: command, row: row, key: key, fingerprint: string(fingerprint)})
	}
	// Reject every side of a conflict before any write; input order cannot choose
	// which identity, price or meter becomes authoritative.
	groups := map[string][]int{}
	for i, item := range candidates {
		groups["request:"+item.key] = append(groups["request:"+item.key], i)
		if item.row.InvocationID != "" {
			groups["invocation:"+item.row.InvocationID] = append(groups["invocation:"+item.row.InvocationID], i)
		}
	}
	for _, indices := range groups {
		conflict := false
		for _, i := range indices {
			conflict = conflict || candidates[i].fingerprint != candidates[indices[0]].fingerprint
		}
		if conflict {
			for _, i := range indices {
				candidates[i].row.Status, candidates[i].row.Reason = "unverifiable", "conflicting evidence for the same request or invocation"
			}
		}
	}
	type priceEvidence struct {
		body     string
		indices  []int
		conflict bool
	}
	prices := map[string]*priceEvidence{}
	for i, item := range candidates {
		if item.row.Status != "eligible" {
			continue
		}
		for _, part := range item.command.OpenAIConsumption.Parts {
			key := part.PriceVersion + "\x00" + part.Model
			body, err := json.Marshal(canonicalOpenAIConsumptionPrice(part.Price))
			if err != nil {
				return nil, err
			}
			if prices[key] == nil {
				prices[key] = &priceEvidence{body: string(body)}
			}
			price := prices[key]
			price.indices = append(price.indices, i)
			price.conflict = price.conflict || price.body != string(body)
		}
	}
	for _, price := range prices {
		if price.conflict {
			for _, i := range price.indices {
				candidates[i].row.Status, candidates[i].row.Reason = "unverifiable", "conflicting price contents for the same historical version and model"
			}
		}
	}
	if options.Apply {
		ordered := make([]string, 0, len(members))
		for member := range members {
			ordered = append(ordered, member)
		}
		sort.Strings(ordered)
		for _, member := range ordered {
			if err := lockOpenAIConsumptionMember(ctx, tx, member); err != nil {
				return nil, err
			}
		}
	}
	// Log counts describe receipts, not invocations. Keep their time basis explicit
	// and count each receipt once even when several sources describe it.
	logs := map[string]string{}
	rows, err = tx.QueryContext(ctx, `SELECT l.request_id,l.api_key_id,EXISTS(SELECT 1 FROM openai_consumption_claims c WHERE c.request_id=l.request_id AND c.api_key_id=l.api_key_id) FROM usage_logs l WHERE l.account_id=$1 AND l.created_at >= $2 AND l.created_at < $3`, options.AccountID, options.From, options.Through)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var request sql.NullString
		var apiKey sql.NullInt64
		var recorded bool
		if err := rows.Scan(&request, &apiKey, &recorded); err != nil {
			_ = rows.Close()
			return nil, err
		}
		report.ExistingLogs++
		key := fmt.Sprintf("%d:%s", apiKey.Int64, request.String)
		logs[key] = "unverifiable"
		if recorded {
			logs[key] = "already_recorded"
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var pending []*service.UsageBillingCommand
	for i := range candidates {
		item := &candidates[i]
		row, command := &item.row, &item.command
		if row.Status != "eligible" {
			row.CostUSD = 0
			continue
		}
		entry := command.OpenAIConsumption
		verificationErr, err := verifyHistoricalDatabaseEvidence(ctx, tx, command)
		if err != nil {
			return nil, err
		}
		if verificationErr != nil {
			row.Status, row.Reason, row.CostUSD = "unverifiable", verificationErr.Error(), 0
			continue
		}
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM openai_consumption_claims WHERE (request_id=$1 AND api_key_id=$2) OR (invocation_id=$3 AND $3<>''))`, command.RequestID, command.APIKeyID, entry.InvocationID).Scan(&exists); err != nil {
			return nil, err
		}
		if seen["request:"+item.key] || (entry.InvocationID != "" && seen["invocation:"+entry.InvocationID]) {
			row.Status, row.CostUSD = "duplicate_evidence", 0
		} else if entry.Status != "complete" {
			// A partial meter is useful evidence, but is never an importable full
			// historical bill, even when --apply was explicitly requested.
			row.Status, row.CostUSD = "partial_preview", 0
			knownCost := entry.CostUSD
			row.KnownCostUSD = &knownCost
			row.Reason = "known components only; unknown usage remains a gap and no statistics are written"
			seen["request:"+item.key] = true
			if entry.InvocationID != "" {
				seen["invocation:"+entry.InvocationID] = true
			}
		} else if exists {
			row.Status, row.CostUSD = "already_recorded", 0
		} else {
			seen["request:"+item.key] = true
			if entry.InvocationID != "" {
				seen["invocation:"+entry.InvocationID] = true
			}
			pending = append(pending, command)
		}
	}
	if options.Apply && len(pending) > 0 {
		// All member locks and evidence checks precede price writes. Use the same
		// global (version, model) order as ordinary batch settlement.
		if err := storeOpenAIConsumptionPrices(ctx, tx, pending...); err != nil {
			return nil, err
		}
		for _, command := range pending {
			// A different member may have inserted a price while we waited for its
			// unique key. Conflicting immutable content aborts the whole transaction.
			verificationErr, err := verifyHistoricalDatabaseEvidence(ctx, tx, command)
			if err != nil {
				return nil, err
			}
			if verificationErr != nil {
				return nil, fmt.Errorf("historical evidence changed concurrently: %w", verificationErr)
			}
		}
	}
	for _, item := range candidates {
		row, command := item.row, item.command
		switch row.Status {
		case "outside_interval":
			if logs[item.key] == "unverifiable" {
				logs[item.key] = "outside_interval"
			}
		case "duplicate_evidence":
			if logs[item.key] == "unverifiable" && command.OpenAIConsumption.Status == "complete" {
				logs[item.key] = "eligible"
			}
		case "already_recorded":
			if _, ok := logs[item.key]; ok {
				logs[item.key] = "already_recorded"
			}
		case "eligible":
			entry := command.OpenAIConsumption
			if options.Apply {
				if err := recordOpenAIConsumption(ctx, tx, &command); err != nil {
					return nil, err
				}
				// A concurrent recovery can own the invocation under a synthetic key.
				var inserted bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM openai_consumption WHERE request_id=$1 AND api_key_id=$2 AND account_id=$3 AND member_identity=$4 AND invocation_id IS NOT DISTINCT FROM NULLIF($5,''))`, command.RequestID, command.APIKeyID, command.AccountID, entry.MemberIdentity, entry.InvocationID).Scan(&inserted); err != nil {
					return nil, err
				}
				if !inserted {
					row.Status, row.CostUSD = "already_recorded", 0
				} else {
					row.Status = "recorded"
					report.RecordedCalls++
				}
			}
			if row.Status == "already_recorded" {
				if _, ok := logs[item.key]; ok {
					logs[item.key] = "already_recorded"
				}
			} else {
				report.EligibleCalls++
				report.EligibleCostUSD += row.CostUSD
				if logs[item.key] == "unverifiable" {
					logs[item.key] = "eligible"
				}
			}
		}
		report.Rows = append(report.Rows, row)
	}
	for _, state := range logs {
		switch state {
		case "already_recorded":
			report.AlreadyRecorded++
		case "eligible":
			report.EligibleLogs++
		case "outside_interval":
			report.OutsideIntervalLogs++
		}
	}
	report.EligibleCostUSD = service.QuantizeUsageBillingAmount(report.EligibleCostUSD)
	report.UnverifiableLogs = report.ExistingLogs - report.AlreadyRecorded - report.EligibleLogs - report.OutsideIntervalLogs
	if options.Apply {
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		report.Applied = true
	}
	return report, nil
}

// Source files are operator-supplied immutable archives, not proof of upstream
// authenticity. A readable file, its SHA-256 and an identical frozen command are
// required; a label or URL alone cannot establish historical evidence.
func verifyHistoricalEvidence(item OpenAIConsumptionEvidence, frozen map[string]json.RawMessage) error {
	var original service.UsageBillingCommand
	if command, ok := frozen[item.Source]; ok {
		if err := decodeHistoricalJSON(command, &original); err != nil {
			return fmt.Errorf("frozen task command: %w", err)
		}
	} else if strings.HasPrefix(item.Source, "file:") {
		path, digest, ok := strings.Cut(strings.TrimPrefix(item.Source, "file:"), "#sha256=")
		if !ok || !filepath.IsAbs(path) || len(digest) != 64 {
			return fmt.Errorf("source requires file:<absolute-path>#sha256=<digest>")
		}
		body, err := readHistoricalFile(path)
		if err != nil {
			return fmt.Errorf("cannot read historical source: %w", err)
		}
		if fmt.Sprintf("%x", sha256.Sum256(body)) != digest {
			return fmt.Errorf("historical source SHA-256 mismatch")
		}
		if err := decodeHistoricalJSON(body, &original); err != nil {
			return fmt.Errorf("historical source command: %w", err)
		}
	} else {
		return fmt.Errorf("source is not a retained frozen task or a hashed local command archive")
	}
	expected, err := json.Marshal(original)
	if err != nil {
		return err
	}
	actual, err := json.Marshal(item.Command)
	if err != nil {
		return err
	}
	if !bytes.Equal(expected, actual) {
		return fmt.Errorf("evidence command differs from its frozen source")
	}
	return nil
}

func verifyHistoricalDatabaseEvidence(ctx context.Context, tx *sql.Tx, command *service.UsageBillingCommand) (error, error) {
	entry := command.OpenAIConsumption
	var loggedAccount sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT account_id FROM usage_logs WHERE request_id=$1 AND api_key_id=$2`, command.RequestID, command.APIKeyID).Scan(&loggedAccount)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if err == nil && (!loggedAccount.Valid || loggedAccount.Int64 != command.AccountID) {
		return fmt.Errorf("historical account disagrees with its existing receipt"), nil
	}
	if entry.InvocationID != "" {
		var account int64
		var member, pool string
		var started time.Time
		var finished sql.NullTime
		err := tx.QueryRowContext(ctx, `SELECT account_id,member_identity,pool,started_at,finished_at FROM openai_consumption_invocations WHERE id=$1`, entry.InvocationID).Scan(&account, &member, &pool, &started, &finished)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err == nil && (account != command.AccountID || member != entry.MemberIdentity || pool != entry.Pool || !started.Equal(entry.PricingAt.Round(time.Microsecond)) || !finished.Valid || !finished.Time.Equal(entry.CompletedAt.Round(time.Microsecond))) {
			return fmt.Errorf("historical invocation identity or timestamps disagree with the retained invocation"), nil
		}
	}
	for _, part := range entry.Parts {
		body, err := json.Marshal(canonicalOpenAIConsumptionPrice(part.Price))
		if err != nil {
			return err, nil
		}
		var matches bool
		err = tx.QueryRowContext(ctx, `SELECT price-'fallback_reason'=$3::jsonb FROM openai_consumption_prices WHERE version=$1 AND model=$2`, part.PriceVersion, part.Model, string(body)).Scan(&matches)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err == nil && !matches {
			return fmt.Errorf("historical price conflicts with retained version %s/%s", part.PriceVersion, part.Model), nil
		}
	}
	return nil, nil
}

const historicalEvidenceMaxBytes = 64 << 20

func readHistoricalFile(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > historicalEvidenceMaxBytes {
		return nil, fmt.Errorf("historical evidence must be a regular file no larger than 64 MiB")
	}
	body, err := io.ReadAll(io.LimitReader(file, historicalEvidenceMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > historicalEvidenceMaxBytes {
		return nil, fmt.Errorf("historical evidence exceeds 64 MiB")
	}
	return body, nil
}

// ReadOpenAIConsumptionEvidence rejects ambiguous JSON before connecting to the
// database. The same parser protects the referenced original command files.
func ReadOpenAIConsumptionEvidence(path string) ([]OpenAIConsumptionEvidence, error) {
	body, err := readHistoricalFile(path)
	if err != nil {
		return nil, err
	}
	if trimmed := bytes.TrimSpace(body); len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, fmt.Errorf("historical evidence must be a JSON array")
	}
	var evidence []OpenAIConsumptionEvidence
	if err := decodeHistoricalJSON(body, &evidence); err != nil {
		return nil, err
	}
	for _, item := range evidence {
		if item.Source == "" || item.Command.OpenAIConsumption == nil {
			return nil, fmt.Errorf("each evidence item requires source and a frozen consumption command")
		}
	}
	return evidence, nil
}

func decodeHistoricalJSON(body []byte, target any) error {
	// encoding/json otherwise accepts duplicate (including case-folded) object
	// keys, with the last value silently overriding the archived evidence.
	check := json.NewDecoder(bytes.NewReader(body))
	check.UseNumber()
	var value func() error
	value = func() error {
		token, err := check.Token()
		if err != nil {
			return err
		}
		delim, ok := token.(json.Delim)
		if !ok {
			return nil
		}
		seen := map[string]bool{}
		for check.More() {
			if delim == '{' {
				key, err := check.Token()
				if err != nil {
					return err
				}
				name, ok := key.(string)
				if !ok {
					return fmt.Errorf("historical JSON field name must be a string")
				}
				name = strings.ToLower(name)
				if seen[name] {
					return fmt.Errorf("duplicate historical JSON field %q", key)
				}
				seen[name] = true
			}
			if err := value(); err != nil {
				return err
			}
		}
		_, err = check.Token()
		return err
	}
	if err := value(); err != nil {
		return err
	}
	if _, err := check.Token(); err != io.EOF {
		return fmt.Errorf("historical evidence must contain exactly one JSON value")
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	switch target.(type) {
	case *service.UsageBillingCommand:
		return requireHistoricalUsageTotals(body)
	case *[]OpenAIConsumptionEvidence:
		var rows []map[string]json.RawMessage
		if err := json.Unmarshal(body, &rows); err != nil {
			return err
		}
		for _, row := range rows {
			for key, command := range row {
				if strings.EqualFold(key, "command") {
					if err := requireHistoricalUsageTotals(command); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func requireHistoricalUsageTotals(body []byte) error {
	// Both totals are emitted even when zero by the frozen command writer.
	// An omitted/null total is missing evidence, not an implicit zero bucket.
	var command struct {
		OpenAIConsumption *struct {
			Parts []struct {
				Usage map[string]json.RawMessage `json:"usage"`
			} `json:"parts"`
		}
	}
	if err := json.Unmarshal(body, &command); err != nil {
		return err
	}
	if command.OpenAIConsumption == nil {
		return nil
	}
	for _, part := range command.OpenAIConsumption.Parts {
		for _, name := range []string{"input_tokens", "output_tokens"} {
			found := false
			for key, value := range part.Usage {
				if strings.EqualFold(key, name) && !bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
					found = true
				}
			}
			if !found {
				return fmt.Errorf("historical usage requires an explicit %s bucket", name)
			}
		}
	}
	return nil
}
