package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/google/uuid"
)

const openAIResetFenceScope = "openai_reset_account_fence"
const openAIResetReceiptScope = "openai_reset_member_receipt"
const openAIResetRetention = 365 * 24 * time.Hour

type openAIResetFence struct {
	AccountID      int64                   `json:"account_id,omitempty"`
	MemberIdentity string                  `json:"member_identity,omitempty"`
	Operation      string                  `json:"operation"`
	CreditID       string                  `json:"credit_id,omitempty"`
	ResetWindows   string                  `json:"reset_windows,omitempty"`
	ReceiptPending bool                    `json:"receipt_pending,omitempty"`
	Result         *OpenAIQuotaResetResult `json:"result,omitempty"`
}

type openAIResetReceipt struct {
	AccountID      int64  `json:"account_id,omitempty"`
	MemberIdentity string `json:"member_identity,omitempty"`
	RedeemedAt     string `json:"redeemed_at,omitempty"`
	WindowsReset   int    `json:"windows_reset,omitempty"`
	ResetWindows   string `json:"reset_windows,omitempty"`
}

func openAIResetIdentity(fedRAMP bool, workspace string) string {
	return HashIdempotencyKey(fmt.Sprintf("%t:%s", fedRAMP, workspace))
}

func openAIResetReceiptKey(memberIdentity string, accountID int64) string {
	if strings.TrimSpace(memberIdentity) != "" {
		return HashIdempotencyKey("member:" + memberIdentity)
	}
	return HashIdempotencyKey(fmt.Sprintf("account:%d", accountID))
}

// inferResetWindowsFromPreResetSnapshot derives which main window(s) a reset
// credit cleared from the pre-reset snapshot and upstream windows_reset count.
func inferResetWindowsFromPreResetSnapshot(account *Account, windowsReset int) string {
	if windowsReset <= 0 {
		return ""
	}
	if account == nil || len(account.Extra) == 0 {
		if windowsReset >= 2 {
			return "5h,7d"
		}
		return ""
	}
	has5h, known5h := codexWhamWindowPresence(account.Extra, "5h")
	has7d, known7d := codexWhamWindowPresence(account.Extra, "7d")
	if !known5h {
		_, has5h = resolveAccountExtraNumber(account.Extra, codexWham5hUsedPercentKey)
		if !has5h {
			_, has5h = resolveAccountExtraNumber(account.Extra, "codex_5h_used_percent")
		}
	}
	if !known7d {
		_, has7d = resolveAccountExtraNumber(account.Extra, codexWham7dUsedPercentKey)
		if !has7d {
			_, has7d = resolveAccountExtraNumber(account.Extra, "codex_7d_used_percent")
		}
	}
	if windowsReset >= 2 && has5h && has7d {
		return "5h,7d"
	}
	if !has5h && has7d {
		return "7d"
	}
	if has5h && !has7d {
		return "5h"
	}
	if windowsReset == 1 && has5h && has7d {
		u5, ok5 := resolveAccountExtraNumber(account.Extra, codexWham5hUsedPercentKey)
		if !ok5 {
			u5, ok5 = resolveAccountExtraNumber(account.Extra, "codex_5h_used_percent")
		}
		u7, ok7 := resolveAccountExtraNumber(account.Extra, codexWham7dUsedPercentKey)
		if !ok7 {
			u7, ok7 = resolveAccountExtraNumber(account.Extra, "codex_7d_used_percent")
		}
		if ok5 && ok7 {
			if u5 == 0 && u7 > 0 {
				return "7d"
			}
			if u5 > 0 && u7 == 0 {
				return "5h"
			}
		}
	}
	return ""
}

// latestQuotaRedemption reads the member-scoped receipt and legacy workspace
// fence for the same member, returning whichever has the newer RedeemedAt so a
// partial write failure on the member receipt cannot hide a fresher redemption.
func (s *OpenAIQuotaService) latestQuotaRedemption(ctx context.Context, accountID int64, identity, memberIdentity string) (string, int, string, error) {
	if s.resetIdempotency == nil || s.resetIdempotency.repo == nil || strings.TrimSpace(memberIdentity) == "" {
		return "", 0, "", nil
	}
	var (
		bestAt      time.Time
		bestRaw     string
		bestCount   int
		bestWindows string
	)
	consider := func(rawAt string, count int, windows string) {
		rawAt = strings.TrimSpace(rawAt)
		if rawAt == "" || count <= 0 {
			return
		}
		parsed, err := parseOpenAIResetCreditTimestamp(rawAt)
		if err != nil {
			if bestRaw == "" {
				bestRaw, bestCount, bestWindows = rawAt, count, strings.TrimSpace(windows)
			}
			return
		}
		if bestRaw == "" || parsed.After(bestAt) {
			bestAt, bestRaw, bestCount, bestWindows = parsed, rawAt, count, strings.TrimSpace(windows)
		}
	}

	receiptRecord, err := s.resetIdempotency.repo.GetByScopeAndKeyHash(ctx, openAIResetReceiptScope, openAIResetReceiptKey(memberIdentity, accountID))
	if err != nil {
		return "", 0, "", err
	}
	if receiptRecord != nil && receiptRecord.ResponseBody != nil {
		var receipt openAIResetReceipt
		if err := json.Unmarshal([]byte(*receiptRecord.ResponseBody), &receipt); err != nil {
			return "", 0, "", err
		}
		if receipt.MemberIdentity == memberIdentity {
			consider(receipt.RedeemedAt, receipt.WindowsReset, receipt.ResetWindows)
		}
	}
	record, err := s.resetIdempotency.repo.GetByScopeAndKeyHash(ctx, openAIResetFenceScope, identity)
	if err != nil {
		return "", 0, "", err
	}
	if record != nil && record.ResponseBody != nil {
		var fence openAIResetFence
		if err := json.Unmarshal([]byte(*record.ResponseBody), &fence); err != nil {
			return "", 0, "", err
		}
		if fence.MemberIdentity == memberIdentity && fence.Result != nil && fence.Result.Code == "reset" && fence.Result.WindowsReset > 0 && fence.Result.Credit != nil {
			consider(fence.Result.Credit.RedeemedAt, fence.Result.WindowsReset, fence.ResetWindows)
		}
	}
	return bestRaw, bestCount, bestWindows, nil
}

func (s *OpenAIQuotaService) persistMemberQuotaRedemptionReceipt(ctx context.Context, accountID int64, memberIdentity string, out *OpenAIQuotaResetResult) error {
	if s.resetIdempotency == nil || s.resetIdempotency.repo == nil || out == nil ||
		out.Code != "reset" || out.WindowsReset <= 0 || out.Credit == nil || strings.TrimSpace(out.Credit.RedeemedAt) == "" ||
		strings.TrimSpace(memberIdentity) == "" {
		return nil
	}
	repo := s.resetIdempotency.repo
	keyHash := openAIResetReceiptKey(memberIdentity, accountID)
	record, err := repo.GetByScopeAndKeyHash(ctx, openAIResetReceiptScope, keyHash)
	if err != nil {
		return err
	}
	if record == nil {
		row := &IdempotencyRecord{
			Scope:              openAIResetReceiptScope,
			IdempotencyKeyHash: keyHash,
			RequestFingerprint: keyHash,
			Status:             IdempotencyStatusProcessing,
			ExpiresAt:          time.Now().Add(openAIResetRetention),
		}
		if _, err = repo.CreateProcessing(ctx, row); err != nil {
			return err
		}
		record, err = repo.GetByScopeAndKeyHash(ctx, openAIResetReceiptScope, keyHash)
		if err != nil || record == nil {
			return err
		}
	}
	incomingAt := strings.TrimSpace(out.Credit.RedeemedAt)
	if record.ResponseBody != nil {
		var existing openAIResetReceipt
		if json.Unmarshal([]byte(*record.ResponseBody), &existing) == nil && existing.MemberIdentity == memberIdentity {
			if existingTs, err1 := parseOpenAIResetCreditTimestamp(existing.RedeemedAt); err1 == nil {
				if incomingTs, err2 := parseOpenAIResetCreditTimestamp(incomingAt); err2 == nil && incomingTs.Before(existingTs) {
					// 单调性保护：绝不用更旧的回执覆盖已持久化的更新回执。
					return nil
				}
			}
		}
	}
	receipt := openAIResetReceipt{
		AccountID:      accountID,
		MemberIdentity: memberIdentity,
		RedeemedAt:     incomingAt,
		WindowsReset:   out.WindowsReset,
		ResetWindows:   strings.TrimSpace(out.resetWindows),
	}
	body, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	return repo.MarkSucceeded(ctx, record.ID, http.StatusOK, string(body), time.Now().Add(openAIResetRetention))
}

func (s *OpenAIQuotaService) ConfigureRedemption(idem *IdempotencyCoordinator, locks LeaderLockCache) {
	s.resetIdempotency = idem
	s.resetLocks = locks
}

// ResetCredit binds a confirmation to its upstream account and a stable UUID.
// Unknown outcomes retain a durable fence; only the same operation may retry.
func (s *OpenAIQuotaService) ResetCredit(ctx context.Context, id int64, key string) (*OpenAIQuotaResetResult, error) {
	key, err := NormalizeIdempotencyKey(key)
	if err != nil {
		return nil, err
	}
	if key == "" {
		return nil, ErrIdempotencyKeyRequired
	}
	if s.resetIdempotency == nil || s.resetIdempotency.repo == nil || s.resetLocks == nil {
		return nil, ErrIdempotencyStoreUnavail
	}
	if err := scopedAccountIDAccess(ctx, s.accountRepo, id, "openai.quota.reset", false); err != nil {
		return nil, err
	}
	a, err := s.accountRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if a.IsShadow() {
		return nil, ErrSparkShadowResetNotSupported
	}
	if !a.IsOpenAIOAuth() {
		return nil, infraerrors.BadRequest("OPENAI_RESET_OAUTH_REQUIRED", "OpenAI OAuth account required")
	}
	upstreamID := strings.TrimSpace(a.GetCredential("chatgpt_account_id"))
	if upstreamID == "" {
		upstreamID = strings.TrimSpace(a.GetCredential("organization_id"))
	}
	if upstreamID == "" {
		return nil, infraerrors.BadRequest("OPENAI_RESET_IDENTITY_REQUIRED", "Upstream account identity is required for reset coordination")
	}
	identity := openAIResetIdentity(a.IsChatGPTAccountFedRAMP(), upstreamID)
	memberIdentity := weeklyQuotaIdentity(a, upstreamID)
	// 保持稳定的本地操作键与外层请求指纹（不含成员哈希），确保升级前后同一未确认操作仍可按原确认重试；
	// 跨成员换绑校验通过 fence.MemberIdentity 与 resetCredit 中的成员复核保证。
	operation := HashIdempotencyKey(fmt.Sprintf("openai-reset:%d:%s", id, key))
	result, err := s.resetIdempotency.Execute(ctx, IdempotencyExecuteOptions{
		Scope: "openai_reset_redeem", ActorScope: fmt.Sprintf("account:%d", id), Method: http.MethodPost, Route: "/admin/openai/accounts/:id/reset-quota",
		IdempotencyKey: operation, Payload: map[string]any{"account_id": id, "identity": identity}, TTL: openAIResetRetention, RequireKey: true, ExecutionTimeout: 60 * time.Second,
		RecoverExpiredProcessing: true,
	}, func(exec context.Context) (any, error) {
		return s.redeemResetOnce(exec, id, operation, identity, memberIdentity)
	})
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(result.Data)
	if err != nil {
		return nil, err
	}
	var out OpenAIQuotaResetResult
	if err = json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	out.Replayed = out.Replayed || result.Replayed
	// Only this execution has a credential snapshot. Durable replays carry the
	// receipt alone and must not authorize recovery of later runtime state.
	if fresh, ok := result.Data.(*OpenAIQuotaResetResult); ok {
		out.requestIdentity = fresh.requestIdentity
		out.memberIdentity = fresh.memberIdentity
		out.resetWindows = fresh.resetWindows
	}
	return &out, nil
}

func (s *OpenAIQuotaService) redeemResetOnce(ctx context.Context, id int64, operation, identity, memberIdentity string) (*OpenAIQuotaResetResult, error) {
	lockKey := "openai:reset-credit:" + identity
	owner := uuid.NewString()
	acquired, err := s.resetLocks.TryAcquireLeaderLock(ctx, lockKey, owner, 90*time.Second)
	if err != nil {
		return nil, ErrIdempotencyStoreUnavail
	}
	if !acquired {
		return nil, infraerrors.Conflict("OPENAI_RESET_BUSY", "Another reset is in progress")
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.resetLocks.ReleaseLeaderLock(cleanup, lockKey, owner)
	}()
	repo := s.resetIdempotency.repo
	fence, err := repo.GetByScopeAndKeyHash(ctx, openAIResetFenceScope, identity)
	if err != nil {
		return nil, ErrIdempotencyStoreUnavail
	}
	if fence == nil {
		row := &IdempotencyRecord{Scope: openAIResetFenceScope, IdempotencyKeyHash: identity, RequestFingerprint: identity, Status: IdempotencyStatusProcessing, ExpiresAt: time.Now().Add(openAIResetRetention)}
		if _, err = repo.CreateProcessing(ctx, row); err != nil {
			return nil, ErrIdempotencyStoreUnavail
		}
		fence, err = repo.GetByScopeAndKeyHash(ctx, openAIResetFenceScope, identity)
		if err != nil || fence == nil {
			return nil, ErrIdempotencyStoreUnavail
		}
	}
	var previous openAIResetFence
	if fence.ResponseBody != nil {
		if json.Unmarshal([]byte(*fence.ResponseBody), &previous) != nil || previous.Operation == "" {
			return nil, ErrIdempotencyStoreUnavail
		}
		if previous.Operation == operation {
			if previous.MemberIdentity != "" && memberIdentity != "" && previous.MemberIdentity != memberIdentity {
				return nil, infraerrors.Conflict("OPENAI_CREDENTIALS_CHANGED", "Account member identity changed for this reset confirmation")
			}
			if previous.Result != nil {
				out := *previous.Result
				out.Replayed = true
				out.memberIdentity = previous.MemberIdentity
				out.resetWindows = previous.ResetWindows
				if previous.ReceiptPending {
					// 补写待落盘的成员回执并清除 pending 标记，保证补写成功前不会被其他操作覆盖。
					cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
					err := s.persistMemberQuotaRedemptionReceipt(cleanup, id, previous.MemberIdentity, &out)
					if err == nil {
						previous.ReceiptPending = false
						if body, mErr := json.Marshal(previous); mErr == nil {
							err = repo.MarkSucceeded(cleanup, fence.ID, http.StatusOK, string(body), time.Now().Add(openAIResetRetention))
						}
					}
					cancel()
					if err != nil {
						return nil, ErrIdempotencyStoreUnavail
					}
				}
				return &out, nil
			}
		}
		if previous.Operation != operation && (previous.Result == nil || previous.ReceiptPending) {
			return nil, infraerrors.Conflict("OPENAI_RESET_UNRESOLVED", "Previous reset is unconfirmed; retry its original confirmation")
		}
	}
	marker := openAIResetFence{AccountID: id, MemberIdentity: memberIdentity, Operation: operation}
	selection := openAIManualResetSelection{accountIdentity: identity, memberIdentity: memberIdentity}
	if previous.Operation == operation {
		// Confirmations started without a credit ID keep their untargeted POST.
		marker = previous
		selection.creditID = previous.CreditID
	} else {
		selection.persist = func(creditID string) error {
			marker.CreditID = creditID
			body, marshalErr := json.Marshal(marker)
			if marshalErr != nil {
				return marshalErr
			}
			if err := repo.MarkSucceeded(ctx, fence.ID, http.StatusOK, string(body), time.Now().Add(openAIResetRetention)); err != nil {
				return ErrIdempotencyStoreUnavail
			}
			return nil
		}
	}
	redeemID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(operation)).String()
	out, err := s.resetCredit(ctx, id, redeemID, selection)
	if err != nil {
		if errors.Is(err, ErrIdempotencyStoreUnavail) {
			return nil, err
		}
		return nil, infraerrors.New(http.StatusBadGateway, "OPENAI_RESET_UNCONFIRMED", "Reset outcome is unconfirmed; retry the same confirmation: "+err.Error())
	}
	marker.Result = out
	marker.MemberIdentity = out.memberIdentity
	marker.ResetWindows = out.resetWindows
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	receiptErr := s.persistMemberQuotaRedemptionReceipt(cleanup, id, out.memberIdentity, out)
	marker.ReceiptPending = receiptErr != nil
	body, err := json.Marshal(marker)
	if err != nil {
		return nil, err
	}
	if err = repo.MarkSucceeded(cleanup, fence.ID, http.StatusOK, string(body), time.Now().Add(openAIResetRetention)); err != nil {
		return nil, ErrIdempotencyStoreUnavail
	}
	if receiptErr != nil {
		return nil, ErrIdempotencyStoreUnavail
	}
	return out, nil
}
