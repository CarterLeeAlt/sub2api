package dto

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/xai"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

func TestAccountQuotaSummaryFromService_RedactsSensitiveFields(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	resetAt := now.Add(2 * time.Hour)
	notes := "买自某号商 微信 secret-wx 密码123456"

	acc := &service.Account{
		ID:           42,
		Name:         "主力-alice.wang@gmail.com 13812345678 sk-proj-AbCdEf1234567890 org_9xK2mNpQ8rSt user-123 https://relay.secret.io/v1",
		Notes:        &notes,
		Platform:     service.PlatformOpenAI,
		Type:         service.AccountTypeOAuth,
		Status:       service.StatusActive,
		Schedulable:  true,
		GroupIDs:     []int64{1, 2, 3},
		ErrorMessage: "upstream rejected owner@internal.corp with token xyz",
		Credentials: map[string]any{
			"email":              "alice.wang@gmail.com",
			"access_token":       "secret-access-token",
			"refresh_token":      "secret-refresh-token",
			"chatgpt_account_id": "acct_secret123456",
			"chatgpt_user_id":    "user_secret987654",
			"base_url":           "https://private-proxy.internal",
		},
		Extra: map[string]any{
			"email":            "alice.wang@gmail.com",
			"secret_extra_key": "must-never-leak",
		},
	}

	usage := &service.UsageInfo{
		UpdatedAt: &now,
		FiveHour:  &service.UsageProgress{Utilization: 32.5, ResetsAt: &resetAt},
		SevenDay:  &service.UsageProgress{Utilization: 18.0, ResetsAt: &resetAt},
		Error:     "raw upstream error with secret@example.com",
	}

	summary := AccountQuotaSummaryFromService(AccountQuotaSummaryInput{
		Account:     acc,
		GroupIDs:    []int64{1, 3}, // 仅暴露授权分组
		Usage:       usage,
		Spend:       &service.WindowStats{Requests: 15, Tokens: 64000, Cost: 1.23456},
		SpendWindow: "today",
		Now:         now,
	})

	if summary == nil {
		t.Fatal("expected non-nil summary")
	}
	if summary.Email != "al***ng@gmail.com" {
		t.Fatalf("Email = %q, want al***ng@gmail.com", summary.Email)
	}
	if !summary.Available {
		t.Fatal("expected account to be available")
	}
	if len(summary.GroupIDs) != 2 || summary.GroupIDs[0] != 1 || summary.GroupIDs[1] != 3 {
		t.Fatalf("GroupIDs = %v, want [1 3]", summary.GroupIDs)
	}
	if len(summary.Quota.Windows) != 2 {
		t.Fatalf("Quota.Windows len = %d, want 2", len(summary.Quota.Windows))
	}
	if summary.Quota.Windows[0].RemainingPercent != 67.5 {
		t.Fatalf("5h remaining = %v, want 67.5", summary.Quota.Windows[0].RemainingPercent)
	}
	if summary.Spend.CostUSD != 1.2346 {
		t.Fatalf("Spend.CostUSD = %v, want 1.2346", summary.Spend.CostUSD)
	}

	rawJSON, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	body := string(rawJSON)
	for _, forbidden := range []string{
		"alice.wang@gmail.com",
		"13812345678",
		"sk-proj-AbCdEf1234567890",
		"org_9xK2mNpQ8rSt",
		"user-123",
		"relay.secret.io",
		"secret-access-token",
		"secret-refresh-token",
		"acct_secret123456",
		"user_secret987654",
		"private-proxy.internal",
		"must-never-leak",
		"secret-wx",
		"owner@internal.corp",
		"secret@example.com",
	} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("summary JSON leaked forbidden substring %q: %s", forbidden, body)
		}
	}
}

func TestAccountQuotaSummaryFromService_NormalizesCNAndAPIKeyBalances(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	t.Run("zhipu coding plan resets expired window to zero", func(t *testing.T) {
		acc := &service.Account{
			ID:          10,
			Name:        "智谱主力",
			Platform:    service.PlatformZhipu,
			Type:        service.AccountTypeAPIKey,
			Status:      service.StatusActive,
			Schedulable: true,
			Credentials: map[string]any{"account_mode": "coding"},
			Extra: map[string]any{
				"zhipu_5h_used_percent":     45.5,
				"zhipu_5h_reset_at":         "2026-12-01T17:00:00Z",
				"zhipu_weekly_used_percent": 80.0,
				"zhipu_weekly_reset_at":     "2026-12-01T11:00:00Z", // 已过期
				"zhipu_usage_updated_at":    "2026-12-01T11:55:00Z",
			},
		}
		got := AccountQuotaSummaryFromService(AccountQuotaSummaryInput{Account: acc, Now: now})
		if len(got.Quota.Windows) != 2 {
			t.Fatalf("windows = %+v, want 2", got.Quota.Windows)
		}
		if got.Quota.Windows[0].Name != "5h" || got.Quota.Windows[0].RemainingPercent != 54.5 {
			t.Fatalf("unexpected 5h window: %+v", got.Quota.Windows[0])
		}
		if got.Quota.Windows[1].UsedPercent != 0 || got.Quota.Windows[1].RemainingPercent != 100 {
			t.Fatalf("expected expired weekly window to zero out, got: %+v", got.Quota.Windows[1])
		}
		if got.Quota.UpdatedAt == nil {
			t.Fatal("expected updated_at to be populated")
		}
	})

	t.Run("deepseek multi-currency balance from extra marks unavailable when balance_available=false", func(t *testing.T) {
		acc := &service.Account{
			ID:          11,
			Name:        "DeepSeek主号",
			Platform:    service.PlatformDeepseek,
			Type:        service.AccountTypeAPIKey,
			Status:      service.StatusActive,
			Schedulable: true,
			Extra: map[string]any{
				"deepseek_balance_available":  false,
				"deepseek_balance_updated_at": "2026-12-01T11:50:00Z",
				"deepseek_balances": []any{
					map[string]any{"currency": "CNY", "balance": 0.0},
					map[string]any{"currency": "USD", "balance": 5.25},
				},
			},
		}
		got := AccountQuotaSummaryFromService(AccountQuotaSummaryInput{Account: acc, Now: now})
		if got.Available {
			t.Fatal("expected available=false when deepseek_balance_available=false")
		}
		if len(got.Quota.Balances) != 2 {
			t.Fatalf("balances = %+v, want 2", got.Quota.Balances)
		}
		if got.Quota.Balances[1].Currency != "USD" || *got.Quota.Balances[1].Remaining != 5.25 {
			t.Fatalf("unexpected USD balance: %+v", got.Quota.Balances[1])
		}
	})

	t.Run("apikey exceeded quota marks unavailable and respects AutoPauseOnExpired", func(t *testing.T) {
		expired := now.Add(-time.Hour)
		accExceeded := &service.Account{
			ID:                 12,
			Name:               "OpenAI Key",
			Platform:           service.PlatformOpenAI,
			Type:               service.AccountTypeAPIKey,
			Status:             service.StatusActive,
			Schedulable:        true,
			ExpiresAt:          &expired,
			AutoPauseOnExpired: false,
			Extra: map[string]any{
				"quota_limit": 100.0,
				"quota_used":  100.0,
			},
		}
		gotExceeded := AccountQuotaSummaryFromService(AccountQuotaSummaryInput{Account: accExceeded, Now: now})
		if gotExceeded.Available {
			t.Fatal("expected available=false when local quota is exceeded")
		}

		accExpiredNoPause := &service.Account{
			ID:                 13,
			Name:               "Expired Without AutoPause",
			Platform:           service.PlatformOpenAI,
			Type:               service.AccountTypeAPIKey,
			Status:             service.StatusActive,
			Schedulable:        true,
			ExpiresAt:          &expired,
			AutoPauseOnExpired: false,
		}
		gotExpiredNoPause := AccountQuotaSummaryFromService(AccountQuotaSummaryInput{Account: accExpiredNoPause, Now: now})
		if !gotExpiredNoPause.Available {
			t.Fatal("expected available=true when AutoPauseOnExpired=false")
		}

		accExpiredAutoPause := *accExpiredNoPause
		accExpiredAutoPause.AutoPauseOnExpired = true
		gotExpiredAutoPause := AccountQuotaSummaryFromService(AccountQuotaSummaryInput{Account: &accExpiredAutoPause, Now: now})
		if gotExpiredAutoPause.Available {
			t.Fatal("expected available=false when AutoPauseOnExpired=true and expired")
		}
	})

	t.Run("unknown grok remaining and monthly used are not fabricated", func(t *testing.T) {
		limit := int64(100)
		monthlyLimit := 50.0
		acc := &service.Account{
			ID:          14,
			Name:        "Grok号",
			Platform:    service.PlatformGrok,
			Type:        service.AccountTypeOAuth,
			Status:      service.StatusActive,
			Schedulable: true,
		}
		usage := &service.UsageInfo{
			UpdatedAt:        &now,
			GrokRequestQuota: &xai.QuotaWindow{Limit: &limit}, // Remaining 缺失，应跳过
			GrokBilling:      &xai.BillingSummary{MonthlyLimit: &monthlyLimit},
		}
		got := AccountQuotaSummaryFromService(AccountQuotaSummaryInput{Account: acc, Usage: usage, Now: now})
		if len(got.Quota.Windows) != 0 {
			t.Fatalf("expected 0 windows when Remaining is nil, got %+v", got.Quota.Windows)
		}
		if len(got.Quota.Balances) != 1 || got.Quota.Balances[0].Limit == nil || got.Quota.Balances[0].Used != nil {
			t.Fatalf("expected limit-only monthly balance when MonthlyUsed is nil, got %+v", got.Quota.Balances)
		}
	})

	t.Run("non-finite numbers are filtered so JSON marshaling never fails", func(t *testing.T) {
		acc := &service.Account{
			ID:          15,
			Name:        "NaN号",
			Platform:    service.PlatformOpenAI,
			Type:        service.AccountTypeAPIKey,
			Status:      service.StatusActive,
			Schedulable: true,
			Extra: map[string]any{
				"quota_limit": "100",
				"quota_used":  "NaN",
			},
		}
		usage := &service.UsageInfo{
			FiveHour: &service.UsageProgress{Utilization: math.NaN()},
		}
		got := AccountQuotaSummaryFromService(AccountQuotaSummaryInput{
			Account: acc,
			Usage:   usage,
			Spend:   &service.WindowStats{Cost: math.Inf(1)},
			Now:     now,
		})
		if _, err := json.Marshal(got); err != nil {
			t.Fatalf("json.Marshal must succeed even with NaN/Inf inputs: %v", err)
		}
		if len(got.Quota.Windows) != 0 || len(got.Quota.Balances) != 0 {
			t.Fatalf("expected non-finite items skipped, got windows=%+v balances=%+v", got.Quota.Windows, got.Quota.Balances)
		}
		if got.Spend.CostUSD != 0 {
			t.Fatalf("expected non-finite cost sanitized to 0, got %v", got.Spend.CostUSD)
		}
	})

	t.Run("unknown currency and window names are normalized safely", func(t *testing.T) {
		acc := &service.Account{
			ID:          16,
			Name:        "币种白名单测试",
			Platform:    service.PlatformDeepseek,
			Type:        service.AccountTypeAPIKey,
			Status:      service.StatusActive,
			Schedulable: true,
		}
		got := AccountQuotaSummaryFromService(AccountQuotaSummaryInput{
			Account: acc,
			CNBalance: &service.CNProviderBalanceResult{
				Provider:  service.PlatformDeepseek,
				Success:   true,
				Available: true,
				Balances: []service.CNProviderBalanceEntry{
					{Currency: "sk-12345678", Balance: 10.0},
				},
			},
			Now: now,
		})
		if len(got.Quota.Balances) != 1 || got.Quota.Balances[0].Currency != "UNKNOWN" {
			t.Fatalf("expected invalid currency normalized to UNKNOWN, got %+v", got.Quota.Balances)
		}
	})
}
