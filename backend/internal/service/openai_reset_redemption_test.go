package service

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/stretchr/testify/require"
)

func TestOpenAIResetRetryAndReplayConsumeOnce(t *testing.T) {
	a := &Account{ID: 100, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Credentials: map[string]any{"access_token": "fake-token", "chatgpt_account_id": "upstream-account", "chatgpt_user_id": "upstream-member"}}
	repo := &stubQuotaAccountRepo{accounts: map[int64]*Account{100: a, 101: {ID: 101, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: a.Credentials}}}
	cache := &stubQuotaTokenCache{tokens: map[string]string{OpenAITokenCacheKey(a): "fake-token"}}
	ids := []string{}
	creditIDs := []string{}
	lookups := 0
	consumed := map[string]bool{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			lookups++
			w.Header().Set("Content-Type", "application/json")
			if lookups == 1 {
				_, _ = w.Write([]byte(`{"credits":[{"creditId":"first-credit","expiresAt":"2026-12-10T00:00:00Z"}]}`))
			} else {
				_, _ = w.Write([]byte(`{"credits":[{"creditId":"different-credit","expiresAt":"2026-12-01T00:00:00Z"}]}`))
			}
			return
		}
		var body map[string]string
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		id := body["redeem_request_id"]
		ids = append(ids, id)
		creditIDs = append(creditIDs, body["credit_id"])
		consumed[id] = true
		if len(ids) == 1 {
			hijacker, ok := w.(http.Hijacker)
			require.True(t, ok)
			conn, _, err := hijacker.Hijack()
			require.NoError(t, err)
			_ = conn.Close()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":"reset","windows_reset":2,"credit":{"redeemed_at":"2026-11-28T01:00:00Z"}}`))
	}))
	defer server.Close()
	svc := NewOpenAIQuotaService(repo, nil, NewOpenAITokenProvider(repo, cache, nil), newQuotaRedirectingFactory(server), nil)
	cfg := DefaultIdempotencyConfig()
	cfg.FailedRetryBackoff = 0
	svc.ConfigureRedemption(NewIdempotencyCoordinator(newInMemoryIdempotencyRepo(), cfg), &redeemLeaseStub{})
	_, err := svc.ResetCredit(context.Background(), 100, "")
	require.ErrorIs(t, err, ErrIdempotencyKeyRequired)
	_, err = svc.ResetCredit(context.Background(), 100, "confirmation")
	require.Equal(t, "OPENAI_RESET_UNCONFIRMED", infraerrors.Reason(err))
	_, err = svc.ResetCredit(context.Background(), 101, "different-confirmation")
	require.Equal(t, "OPENAI_RESET_UNRESOLVED", infraerrors.Reason(err))
	require.Len(t, ids, 1)
	out, err := svc.ResetCredit(context.Background(), 100, "confirmation")
	require.NoError(t, err)
	require.Equal(t, 2, out.WindowsReset)
	replay, err := svc.ResetCredit(context.Background(), 100, "confirmation")
	require.NoError(t, err)
	require.True(t, replay.Replayed)
	require.Len(t, ids, 2)
	require.Equal(t, ids[0], ids[1])
	require.Equal(t, []string{"first-credit", "first-credit"}, creditIDs)
	require.Equal(t, 1, lookups, "an unconfirmed consume and its durable replay must not reselect a credit")
	require.Len(t, consumed, 1)
	// 同成员副本（101）共享成员级回执；同工作区其他成员（102）隔离且不会覆盖 100 的回执。
	memberA := weeklyQuotaIdentity(a, "upstream-account")
	otherMemberAcc := &Account{ID: 102, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"access_token": "fake-token", "chatgpt_account_id": "upstream-account", "chatgpt_user_id": "other-member"}}
	memberB := weeklyQuotaIdentity(otherMemberAcc, "upstream-account")
	for _, tc := range []struct {
		id     int64
		member string
		want   string
		win    int
	}{
		{100, memberA, "2026-11-28T01:00:00Z", 2},
		{101, memberA, "2026-11-28T01:00:00Z", 2},
		{102, memberB, "", 0},
	} {
		got, windows, _, err := svc.latestQuotaRedemption(t.Context(), tc.id, openAIResetIdentity(false, "upstream-account"), tc.member)
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
		require.Equal(t, tc.win, windows)
	}
	// 其他成员在同工作区触发重置不会覆盖 memberA 的成员级回执。
	repo.accounts[102] = otherMemberAcc
	cache.tokens[OpenAITokenCacheKey(otherMemberAcc)] = "fake-token"
	_, err = svc.ResetCredit(context.Background(), 102, "member-b-confirmation")
	require.NoError(t, err)
	require.Equal(t, 2, lookups)
	require.Equal(t, "different-credit", creditIDs[2])
	gotA, winA, _, err := svc.latestQuotaRedemption(t.Context(), 100, openAIResetIdentity(false, "upstream-account"), memberA)
	require.NoError(t, err)
	require.Equal(t, "2026-11-28T01:00:00Z", gotA)
	require.Equal(t, 2, winA)
}

func TestOpenAIResetKeepsUntargetedSelectionOnRetry(t *testing.T) {
	account := &Account{ID: 100, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"access_token": "token", "chatgpt_account_id": "upstream"}}
	accounts := &stubQuotaAccountRepo{accounts: map[int64]*Account{account.ID: account}}
	lookups := 0
	var consumes []map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			lookups++
			if lookups == 1 {
				_, _ = w.Write([]byte(`{"available_count":1}`))
			} else {
				_, _ = w.Write([]byte(`{"credits":[{"id":"later-discovered-credit","expires_at":"2026-12-10T00:00:00Z"}]}`))
			}
			return
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		consumes = append(consumes, body)
		if len(consumes) == 1 {
			_, _ = w.Write([]byte(`{"code":"reset"}`)) // The consume result cannot be confirmed.
			return
		}
		_, _ = w.Write([]byte(`{"code":"reset","windows_reset":1}`))
	}))
	defer server.Close()
	svc := NewOpenAIQuotaService(accounts, nil, NewOpenAITokenProvider(accounts, nil, nil), newQuotaRedirectingFactory(server), nil)
	cfg := DefaultIdempotencyConfig()
	cfg.FailedRetryBackoff = 0
	svc.ConfigureRedemption(NewIdempotencyCoordinator(newInMemoryIdempotencyRepo(), cfg), &redeemLeaseStub{})
	_, err := svc.ResetCredit(t.Context(), account.ID, "confirmation")
	require.Equal(t, "OPENAI_RESET_UNCONFIRMED", infraerrors.Reason(err))
	_, err = svc.ResetCredit(t.Context(), account.ID, "confirmation")
	require.NoError(t, err)
	require.Equal(t, 1, lookups)
	require.Len(t, consumes, 2)
	require.NotContains(t, consumes[0], "credit_id")
	require.NotEmpty(t, consumes[0]["redeem_request_id"])
	require.Equal(t, consumes[0], consumes[1])
}

func TestOpenAIResetRejectsUnconfirmedSuccessResponse(t *testing.T) {
	for _, body := range []string{`{}`, `null`, `{"code":"reset"}`, `{"code":"reset","windows_reset":null}`, `{"code":"reset","windows_reset":-1}`, `{"code":"unknown","windows_reset":1}`} {
		t.Run(body, func(t *testing.T) {
			a := &Account{ID: 100, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"access_token": "token", "chatgpt_account_id": "upstream"}}
			accounts := &stubQuotaAccountRepo{accounts: map[int64]*Account{100: a}}
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					http.NotFound(w, r)
					return
				}
				posts.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(body))
			}))
			defer server.Close()
			svc := NewOpenAIQuotaService(accounts, nil, NewOpenAITokenProvider(accounts, nil, nil), newQuotaRedirectingFactory(server), nil)
			cfg := DefaultIdempotencyConfig()
			cfg.FailedRetryBackoff = 0
			svc.ConfigureRedemption(NewIdempotencyCoordinator(newInMemoryIdempotencyRepo(), cfg), &redeemLeaseStub{})
			out, err := svc.ResetCredit(context.Background(), 100, "first")
			require.Nil(t, out)
			require.Equal(t, "OPENAI_RESET_UNCONFIRMED", infraerrors.Reason(err))
			_, err = svc.ResetCredit(context.Background(), 100, "second")
			require.Equal(t, "OPENAI_RESET_UNRESOLVED", infraerrors.Reason(err))
			require.Equal(t, int32(1), posts.Load())
		})
	}
}

type switchingResetIdentityRepo struct {
	*stubQuotaAccountRepo
	reads int
}

func (r *switchingResetIdentityRepo) GetByID(ctx context.Context, id int64) (*Account, error) {
	a, err := r.stubQuotaAccountRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	copy := *a
	copy.Credentials = maps.Clone(a.Credentials)
	r.reads++
	copy.Credentials["chatgpt_account_is_fedramp"] = r.reads > 1
	return &copy, nil
}

func TestOpenAIResetRejectsFedRAMPIdentityChange(t *testing.T) {
	a := &Account{ID: 100, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"access_token": "token", "chatgpt_account_id": "upstream"}}
	accounts := &switchingResetIdentityRepo{stubQuotaAccountRepo: &stubQuotaAccountRepo{accounts: map[int64]*Account{100: a}}}
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":"reset","windows_reset":1}`))
	}))
	defer server.Close()
	svc := NewOpenAIQuotaService(accounts, nil, NewOpenAITokenProvider(accounts, nil, nil), newQuotaRedirectingFactory(server), nil)
	svc.ConfigureRedemption(NewIdempotencyCoordinator(newInMemoryIdempotencyRepo(), DefaultIdempotencyConfig()), &redeemLeaseStub{})
	_, err := svc.ResetCredit(context.Background(), 100, "identity-change")
	require.Error(t, err)
	require.Zero(t, posts.Load(), "identity changes must be rejected before redemption reaches upstream")
}

// A crash or failed final write leaves the outer operation processing even when
// the irreversible result has already been saved in the account/org fence.
type resetCompletionFailureRepo struct {
	*inMemoryIdempotencyRepo
	failScope string
}

func (r *resetCompletionFailureRepo) MarkSucceeded(ctx context.Context, id int64, status int, body string, expires time.Time) error {
	r.mu.Lock()
	fail := false
	for _, record := range r.data {
		if record.ID == id && record.Scope == r.failScope {
			fail = true
			r.failScope = ""
			break
		}
	}
	r.mu.Unlock()
	if fail {
		return errors.New("simulated operation completion write failure")
	}
	return r.inMemoryIdempotencyRepo.MarkSucceeded(ctx, id, status, body, expires)
}

func expireResetOperationLease(repo *inMemoryIdempotencyRepo, scope string) {
	repo.mu.Lock()
	defer repo.mu.Unlock()
	for _, record := range repo.data {
		if record.Scope == scope {
			past := time.Now().Add(-time.Minute)
			record.LockedUntil = &past
		}
	}
}

func TestOpenAIResetRecoversLostOperationCompletion(t *testing.T) {
	a := &Account{ID: 100, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Credentials: map[string]any{"access_token": "fake-token", "chatgpt_account_id": "upstream-account"}}
	accounts := &stubQuotaAccountRepo{accounts: map[int64]*Account{100: a}}
	posts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.NotFound(w, r)
			return
		}
		posts++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":"reset","windows_reset":2}`))
	}))
	defer server.Close()
	repo := &resetCompletionFailureRepo{inMemoryIdempotencyRepo: newInMemoryIdempotencyRepo(), failScope: "openai_reset_redeem"}
	svc := NewOpenAIQuotaService(accounts, nil, NewOpenAITokenProvider(accounts, nil, nil), newQuotaRedirectingFactory(server), nil)
	svc.ConfigureRedemption(NewIdempotencyCoordinator(repo, DefaultIdempotencyConfig()), &redeemLeaseStub{})
	_, err := svc.ResetCredit(context.Background(), 100, "lost-completion")
	require.ErrorIs(t, err, ErrIdempotencyStoreUnavail)
	_, err = svc.ResetCredit(context.Background(), 100, "lost-completion")
	require.ErrorIs(t, err, ErrIdempotencyInProgress, "a live operation lease cannot be reclaimed")
	expireResetOperationLease(repo.inMemoryIdempotencyRepo, "openai_reset_redeem")
	out, err := svc.ResetCredit(context.Background(), 100, "lost-completion")
	require.NoError(t, err)
	require.True(t, out.Replayed)
	require.Equal(t, 2, out.WindowsReset)
	require.Equal(t, 1, posts, "recovery must read the durable fence without another redemption")
}
