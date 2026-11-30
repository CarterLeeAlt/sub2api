package repository

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"
)

type OpenAIConsumptionLegacyRecovery struct {
	AccountID              int64     `json:"account_id"`
	Through                time.Time `json:"legacy_before"`
	Apply                  bool      `json:"apply"`
	AllLegacyOwnersStopped bool      `json:"all_legacy_owners_stopped"`
	Evidence               string    `json:"evidence"`
}

func (o OpenAIConsumptionLegacyRecovery) Validate() error {
	if o.AccountID <= 0 || o.Through.IsZero() || o.Through.Year() < 1 || !o.Through.Before(time.Now()) {
		return fmt.Errorf("a positive account ID and verified past legacy cutoff are required")
	}
	if o.Apply && (!o.AllLegacyOwnersStopped || strings.TrimSpace(o.Evidence) == "") {
		return fmt.Errorf("apply requires --confirm-all-legacy-owners-stopped and --evidence proving every relevant old instance exited; a local restart is insufficient")
	}
	return nil
}

type OpenAIConsumptionLegacyRow struct {
	InvocationID         string     `json:"invocation_id"`
	AccountID            int64      `json:"account_id"`
	MemberIdentity       string     `json:"member_identity"`
	Pool                 string     `json:"pool"`
	Status               string     `json:"status"`
	StartedAt            time.Time  `json:"started_at"`
	FinishedAt           *time.Time `json:"finished_at"`
	OwnerID              *string    `json:"owner_id"`
	Frozen               bool       `json:"frozen"`
	Action               string     `json:"action"`
	ResultStatus         string     `json:"result_status"`
	ResultPool           string     `json:"result_pool"`
	UnknownRequestsDelta int64      `json:"unknown_requests_delta"`
}

type OpenAIConsumptionLegacyReport struct {
	Options OpenAIConsumptionLegacyRecovery `json:"options"`
	Applied bool                            `json:"applied"`
	Changed int                             `json:"changed"`
	Rows    []OpenAIConsumptionLegacyRow    `json:"rows"`
}

// RecoverLegacyOpenAIConsumption is separate from automatic owner recovery.
// Applying it requires externally verified shutdown evidence for every old
// instance which could own this account's legacy calls, including replicas.
func RecoverLegacyOpenAIConsumption(ctx context.Context, db *sql.DB, options OpenAIConsumptionLegacyRecovery) (*OpenAIConsumptionLegacyReport, error) {
	if err := options.Validate(); err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: !options.Apply})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if options.Apply {
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT member_identity FROM openai_consumption_invocations WHERE account_id=$1 AND status IN ('pending','awaiting')`, options.AccountID)
		if err != nil {
			return nil, err
		}
		var members []string
		for rows.Next() {
			var member string
			if err := rows.Scan(&member); err != nil {
				_ = rows.Close()
				return nil, err
			}
			members = append(members, member)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		sort.Strings(members)
		for _, member := range members {
			if err := lockOpenAIConsumptionMember(ctx, tx, member); err != nil {
				return nil, err
			}
		}
	}
	query := `SELECT id,account_id,member_identity,pool,status,started_at,finished_at,owner_id,consumption IS NOT NULL
	 FROM openai_consumption_invocations WHERE account_id=$1 AND status IN ('pending','awaiting') ORDER BY started_at,id`
	if options.Apply {
		query += " FOR UPDATE"
	}
	rows, err := tx.QueryContext(ctx, query, options.AccountID)
	if err != nil {
		return nil, err
	}
	report := &OpenAIConsumptionLegacyReport{Options: options, Rows: []OpenAIConsumptionLegacyRow{}}
	for rows.Next() {
		var item OpenAIConsumptionLegacyRow
		if err := rows.Scan(&item.InvocationID, &item.AccountID, &item.MemberIdentity, &item.Pool, &item.Status, &item.StartedAt, &item.FinishedAt, &item.OwnerID, &item.Frozen); err != nil {
			_ = rows.Close()
			return nil, err
		}
		item.Action, item.ResultStatus = "close_unknown", "unmetered"
		item.ResultPool, item.UnknownRequestsDelta = "all", 1
		switch {
		case item.OwnerID != nil:
			item.Action = "retain_owned"
		case !item.StartedAt.Before(options.Through):
			item.Action = "retain_after_cutoff"
		case item.Frozen:
			item.Action = "retain_frozen_usage"
		}
		if item.Action != "close_unknown" {
			item.ResultStatus = item.Status
			item.ResultPool, item.UnknownRequestsDelta = item.Pool, 0
		}
		report.Rows = append(report.Rows, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if options.Apply {
		repo := &usageLogRepository{sql: tx}
		for _, item := range report.Rows {
			if item.Action != "close_unknown" {
				continue
			}
			var finished time.Time
			if err := tx.QueryRowContext(ctx, `UPDATE openai_consumption_invocations SET status='pending',finished_at=COALESCE(finished_at,clock_timestamp()) WHERE id=$1 RETURNING finished_at`, item.InvocationID).Scan(&finished); err != nil {
				return nil, err
			}
			if err := repo.FinishOpenAIConsumption(ctx, item.InvocationID, "all", "unmetered", finished, nil); err != nil {
				return nil, err
			}
			report.Changed++
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	report.Applied = options.Apply
	return report, nil
}
