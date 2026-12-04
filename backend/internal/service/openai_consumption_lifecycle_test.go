//go:build unit

package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type consumptionLifecycleStub struct {
	UsageLogRepository
	err            error
	started        []string
	finished       map[string]string
	frozen         map[string]*OpenAIConsumption
	finishFailures int
	finishCalls    int
}

func (r *consumptionLifecycleStub) BeginOpenAIConsumption(_ context.Context, id string, _ int64, _, _ string, _ time.Time) error {
	if r.err != nil {
		return r.err
	}
	r.started = append(r.started, id)
	return nil
}

func (r *consumptionLifecycleStub) FinishOpenAIConsumption(_ context.Context, id, _, status string, _ time.Time, entry *OpenAIConsumption) error {
	r.finishCalls++
	if r.finishFailures > 0 {
		r.finishFailures--
		return errors.New("completion database unavailable")
	}
	if r.finished == nil {
		r.finished = map[string]string{}
		r.frozen = map[string]*OpenAIConsumption{}
	}
	r.finished[id] = status
	r.frozen[id] = entry
	return nil
}

type consumptionOwnerStub struct {
	consumptionLifecycleStub
	owner    *OpenAIConsumptionOwner
	ownerErr error
}

func (r *consumptionOwnerStub) AcquireOpenAIConsumptionOwner(context.Context) (*OpenAIConsumptionOwner, error) {
	return r.owner, r.ownerErr
}

func (r *consumptionOwnerStub) BeginOwnedOpenAIConsumption(ctx context.Context, id string, accountID int64, member, pool string, at time.Time, owner string) error {
	if owner != r.owner.ID {
		return errors.New("wrong owner")
	}
	return r.BeginOpenAIConsumption(ctx, id, accountID, member, pool, at)
}

func TestOpenAIConsumptionLifecycleOwnerCancellation(t *testing.T) {
	for _, loseOwner := range []bool{false, true} {
		t.Run(fmt.Sprintf("owner_loss_%t", loseOwner), func(t *testing.T) {
			client, cancelClient := context.WithCancel(t.Context())
			defer cancelClient()
			ownerCtx, cancelOwner := context.WithCancel(t.Context())
			defer cancelOwner()
			releases := 0
			repo := &consumptionOwnerStub{owner: &OpenAIConsumptionOwner{ID: "owner", Context: ownerCtx, Release: func() { releases++ }}}
			gateway := &OpenAIGatewayService{usageLogRepo: repo}
			account := &Account{Platform: PlatformOpenAI}
			ctx, release, err := gateway.openAIConsumptionContext(client, account)
			require.NoError(t, err)
			defer release()
			upstream, done := httputil.NewUpstreamAttemptContext(httputil.DetachUpstreamContext(ctx), time.Hour)
			defer done()
			if loseOwner {
				cancelOwner()
				select {
				case <-upstream.Done():
				case <-time.After(time.Second):
					t.Fatal("owner loss detached from upstream")
				}
			} else {
				cancelClient()
				require.Error(t, ctx.Err(), "admission still observes client cancellation")
				require.NoError(t, upstream.Err(), "downstream disconnect preserves the bounded billing drain")
			}
			release()
			release()
			require.Equal(t, 1, releases)
			select {
			case <-upstream.Done():
			case <-time.After(time.Second):
				t.Fatal("lifecycle release left the upstream active")
			}
			require.Error(t, upstream.Err())
		})
	}
}

func TestOpenAIConsumptionLifecycleStopsDetachedUpstreamOnServerShutdown(t *testing.T) {
	shutdown, cancelShutdown := context.WithCancel(t.Context())
	defer cancelShutdown()
	client, cancelClient := context.WithCancel(httputil.WithUpstreamExecutionContext(shutdown, shutdown))
	defer cancelClient()
	repo := &consumptionOwnerStub{owner: &OpenAIConsumptionOwner{ID: "owner", Context: t.Context(), Release: func() {}}}
	gateway := &OpenAIGatewayService{usageLogRepo: repo}
	ctx, release, err := gateway.openAIConsumptionContext(client, &Account{Platform: PlatformOpenAI})
	require.NoError(t, err)
	defer release()
	upstream, done := httputil.NewUpstreamAttemptContext(httputil.DetachUpstreamContext(ctx), time.Hour)
	defer done()
	cancelClient()
	require.NoError(t, upstream.Err(), "client disconnection permits the billing drain")
	cancelShutdown()
	select {
	case <-upstream.Done():
		require.ErrorIs(t, upstream.Err(), context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("server shutdown did not stop the detached upstream")
	}
}

func TestOpenAIConsumptionLifecycleRetriesTerminal(t *testing.T) {
	repo := &consumptionLifecycleStub{finishFailures: 2}
	gateway := &OpenAIGatewayService{usageLogRepo: repo}
	gateway.finishOpenAIConsumption("retry", nil, true)
	require.Equal(t, 3, repo.finishCalls)
	require.Equal(t, "unmetered", repo.finished["retry"])
	require.Nil(t, repo.frozen["retry"])
}

func TestOpenAIConsumptionLifecycleAccountLongContextAndRevalue(t *testing.T) {
	for _, transport := range []string{"http", "ws"} {
		for _, enabled := range []bool{false, true} {
			for _, model := range []string{"gpt-6-astra", "gpt-6.1-sol"} {
				t.Run(fmt.Sprintf("%s/%t/%s", transport, enabled, model), func(t *testing.T) {
					billing, _ := consumptionPriceFixture(t)
					repo := &consumptionLifecycleStub{}
					account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
						Credentials: map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member"},
						Extra:       map[string]any{openAILongContextBillingEnabledKey: enabled}}
					gateway := &OpenAIGatewayService{billingService: billing, usageLogRepo: repo}
					result := &OpenAIForwardResult{Model: model, UpstreamEndpoint: "/v1/responses", Usage: OpenAIUsage{InputTokens: 300000, OutputTokens: 100}}
					if transport == "http" {
						_, finish, err := gateway.captureOpenAIUsage(t.Context(), nil, account)
						require.NoError(t, err)
						result.UsageCompletedAt = time.Now()
						finish(result)
					} else {
						_, hooks, release, err := gateway.openAIConsumptionHooks(t.Context(), account, nil)
						require.NoError(t, err)
						defer release()
						result.UsageCompletedAt = time.Now()
						hooks.AfterTurn(1, result, nil)
					}
					require.Len(t, repo.started, 1)
					entry := repo.frozen[repo.started[0]]
					require.NotNil(t, entry)
					require.Equal(t, "complete", entry.Status)
					ctx := withUpstreamPriceContext(t.Context(), PlatformOpenAI, result.UpstreamEndpoint, result.PriceCapturedAt, result.PriceSnapshot)
					cost, err := billing.CalculateCostUnified(CostInput{Ctx: ctx, Model: model, Tokens: result.Usage.billingUsageTokens(), RateMultiplier: 1,
						LongContextBillingEnabled: &enabled, DisableModelLongContextPricing: !enabled && model == "gpt-6.1-sol"})
					require.NoError(t, err)
					require.InDelta(t, cost.TotalCost, entry.CostUSD, 1e-8)
					account.Extra[openAILongContextBillingEnabledKey] = !enabled
					revalued, err := RevalueOpenAIConsumption(entry)
					require.NoError(t, err)
					require.Equal(t, entry.CostUSD, revalued.CostUSD, "historical recalculation retains the captured account exemption")
					price := result.PriceSnapshot.Model(model)
					require.Equal(t, price.Rates, entry.Parts[0].Price.Rates, "frozen price table must stay immutable across accounts sharing the same version")
					require.Equal(t, !enabled, entry.Parts[0].LongContextExempt)
					require.NotNil(t, price.rate("standard", "text", 300000, result.PriceCapturedAt), "freezing effective cells must not mutate shared snapshot")
				})
			}
		}
	}
}

func TestOpenAIConsumptionLifecycleOwnerLossReachesHTTP(t *testing.T) {
	ownerCtx, cancelOwner := context.WithCancel(t.Context())
	defer cancelOwner()
	released := false
	repo := &consumptionOwnerStub{owner: &OpenAIConsumptionOwner{ID: "http-owner", Context: ownerCtx, Release: func() { released = true }}}
	upstream := &httpUpstreamRecorder{onRequest: func(req *http.Request) (*http.Response, error) {
		cancelOwner()
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-time.After(time.Second):
			t.Error("actual HTTP request ignored owner cancellation")
			return nil, errors.New("owner cancellation missing")
		}
	}}
	gateway := newOpenAIImageGenerationControlTestService(upstream)
	gateway.usageLogRepo = repo
	c, _ := newOpenAIImageGenerationControlTestContext(true, "owner-loss")
	_, err := gateway.Forward(t.Context(), c, newOpenAIImageGenerationControlTestAccount(), []byte(`{"model":"gpt-5.4","input":"hello"}`))
	require.Error(t, err)
	require.True(t, released)
	require.Len(t, repo.started, 1)
	require.Equal(t, "unmetered", repo.finished[repo.started[0]])
}

func TestOpenAIConsumptionLifecycleHTTPRejectionWithoutUsageIsIgnored(t *testing.T) {
	for _, tc := range []struct {
		name        string
		passthrough bool
		status      int
		body        string
	}{
		{"normal_429_rate_limit", false, http.StatusTooManyRequests, `{"error":{"type":"rate_limit_error","message":"usage limit reached"}}`},
		{"passthrough_429_rate_limit", true, http.StatusTooManyRequests, `{"error":{"type":"rate_limit_error","message":"usage limit reached"}}`},
		{"normal_400_bad_request", false, http.StatusBadRequest, `{"error":{"type":"invalid_request_error","message":"bad input"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &consumptionLifecycleStub{}
			upstream := &httpUpstreamRecorder{onRequest: func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: tc.status,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(tc.body)),
				}, nil
			}}
			gateway := newOpenAIImageGenerationControlTestService(upstream)
			gateway.usageLogRepo = repo
			account := newOpenAIImageGenerationControlTestAccount()
			account.Extra = map[string]any{"openai_passthrough": tc.passthrough}
			c, _ := newOpenAIImageGenerationControlTestContext(true, tc.name)
			_, err := gateway.Forward(t.Context(), c, account, []byte(`{"model":"gpt-5.4","input":"hello"}`))
			require.Error(t, err)
			require.Len(t, repo.started, 1)
			require.Equal(t, "ignored", repo.finished[repo.started[0]], "upstream zero-usage HTTP rejection must not pollute unmetered/incomplete quota observations")
		})
	}
}

func TestOpenAIConsumptionLifecycleOwnerLossReachesWS(t *testing.T) {
	for _, mode := range []string{"http_ws", "ingress_pool", "ingress_passthrough"} {
		t.Run(mode, func(t *testing.T) {
			ownerCtx, cancelOwner := context.WithCancel(t.Context())
			defer cancelOwner()
			repo := &consumptionOwnerStub{owner: &OpenAIConsumptionOwner{ID: "ws-owner", Context: ownerCtx, Release: func() {}}}
			upstream := newStagedPassthroughConn()
			defer func() { _ = upstream.Close() }()
			cfg := passthroughLifecycleConfig()
			cfg.Gateway.OpenAIWS.ReadTimeoutSeconds = 30
			svc := newPassthroughLifecycleService(cfg, upstream)
			svc.usageLogRepo = repo
			account := passthroughLifecycleAccount()
			if mode != "ingress_passthrough" {
				account.Extra["openai_apikey_responses_websockets_v2_mode"] = OpenAIWSIngressModeCtxPool
				pool := newOpenAIWSConnPool(cfg)
				pool.setClientDialerForTest(&stagedPassthroughDialer{conn: upstream})
				svc.openaiWSPool = pool
				defer pool.Close()
			}
			if mode == "http_ws" {
				writer := &usageCompletionWriter{ResponseRecorder: httptest.NewRecorder(), beforeWrite: cancelOwner}
				c, _ := gin.CreateTestContext(writer)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				upstream.Send(`{"type":"response.output_text.delta","delta":"partial"}`)
				done := make(chan error, 1)
				go func() {
					_, err := svc.Forward(t.Context(), c, account, []byte(`{"model":"gpt-5.5","stream":true,"input":"hello"}`))
					done <- err
				}()
				select {
				case err := <-done:
					t.Logf("HTTP WS stopped after owner loss: %v", err)
				case <-time.After(2 * time.Second):
					t.Fatal("HTTP WS drain ignored owner loss")
				}
			} else {
				server, serverErr := startPassthroughHookRecordingServer(t, t.Context(), svc, account, nil)
				defer server.Close()
				client := dialPassthroughLifecycleClient(t, server)
				defer func() { _ = client.CloseNow() }()
				upstream.Send(`{"type":"response.output_text.delta","delta":"partial"}`)
				_, err := readPassthroughLifecycleFrame(t, client, 2*time.Second)
				require.NoError(t, err)
				cancelOwner()
				select {
				case <-upstream.closed:
				case <-time.After(time.Second):
					t.Fatal("owner loss left the upstream socket active")
				}
				// Complete the downstream close handshake after checking the
				// upstream fence, so its grace period cannot mask that check.
				_ = client.CloseNow()
				select {
				case err := <-serverErr:
					t.Logf("ingress WS stopped after owner loss: %v", err)
				case <-time.After(2 * time.Second):
					t.Fatal("ingress WS drain ignored owner loss")
				}
			}
			select {
			case <-upstream.closed:
			case <-time.After(time.Second):
				t.Fatal("owner loss left the upstream socket active")
			}
		})
	}
}

func TestOpenAIConsumptionLifecycleBeforeForwardAndFreeze(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "freeze", true: "database_unavailable"}[fail], func(t *testing.T) {
			calls := 0
			upstream := &httpUpstreamRecorder{onRequest: func(*http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: 500, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"error":{"message":"failed"},"usage":{"input_tokens":100,"output_tokens":20}}`))}, nil
			}}
			gateway := newOpenAIImageGenerationControlTestService(upstream)
			repo := &consumptionLifecycleStub{}
			if fail {
				repo.err = errors.New("database unavailable")
			}
			gateway.usageLogRepo = repo
			c, _ := newOpenAIImageGenerationControlTestContext(true, "freeze")
			result, err := gateway.Forward(t.Context(), c, newOpenAIImageGenerationControlTestAccount(), []byte(`{"model":"gpt-5.4","input":"hello"}`))
			require.Error(t, err)
			if fail {
				require.Zero(t, calls)
				require.Nil(t, result)
				require.ErrorContains(t, err, "database unavailable")
				return
			}
			require.Equal(t, 1, calls)
			require.Len(t, repo.started, 1)
			require.NotEmpty(t, result.UsageInvocationID)
			entry := repo.frozen[result.UsageInvocationID]
			require.NotNil(t, entry)
			require.Positive(t, entry.CostUSD)
			require.Equal(t, result.UsageInvocationID, entry.InvocationID)
			require.Equal(t, "awaiting", repo.finished[result.UsageInvocationID])
		})
	}
}

func TestOpenAIConsumptionLifecycleWebSocketTurns(t *testing.T) {
	billing, _ := consumptionPriceFixture(t)
	repo := &consumptionLifecycleStub{}
	gateway := &OpenAIGatewayService{billingService: billing, usageLogRepo: repo}
	account := &Account{ID: 3, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "fixture"}}
	_, hooks, finish, err := gateway.openAIConsumptionHooks(t.Context(), account, nil)
	require.NoError(t, err)
	first := &OpenAIForwardResult{Model: "gpt-6-astra", Usage: OpenAIUsage{InputTokens: 100, OutputTokens: 20}}
	hooks.AfterTurn(1, first, nil)
	firstVersion := repo.frozen[first.UsageInvocationID].Parts[0].PriceVersion
	billing.pricingService.openAIPrices.snapshot.Version = "next"
	require.NoError(t, hooks.BeforeTurn(2))
	second := &OpenAIForwardResult{Model: "gpt-6-astra", Usage: OpenAIUsage{InputTokens: 100, OutputTokens: 20}}
	hooks.AfterTurn(2, second, nil)
	require.NotEqual(t, first.UsageInvocationID, second.UsageInvocationID)
	require.Equal(t, "fixture", firstVersion)
	require.Equal(t, "next", repo.frozen[second.UsageInvocationID].Parts[0].PriceVersion)
	require.NoError(t, hooks.BeforeTurn(3))
	finish()
	require.Equal(t, "unmetered", repo.finished[repo.started[2]])
}

func TestOpenAIConsumptionLifecycleTurnAdmissionFailure(t *testing.T) {
	repo := &consumptionLifecycleStub{}
	account := &Account{ID: 3, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "fixture"}}
	gateway := &OpenAIGatewayService{usageLogRepo: repo}
	_, hooks, finish, err := gateway.openAIConsumptionHooks(t.Context(), account, &OpenAIWSIngressHooks{BeforeTurn: func(int) error { return errors.New("admission rejected") }})
	require.NoError(t, err)
	require.ErrorContains(t, hooks.BeforeTurn(1), "admission rejected")
	finish()
	require.Len(t, repo.started, 1)
	require.Equal(t, "ignored", repo.finished[repo.started[0]])
	require.Nil(t, repo.frozen[repo.started[0]])
}

func TestOpenAIConsumptionLifecycleCapturesPriceAfterTurnAdmission(t *testing.T) {
	billing, _ := consumptionPriceFixture(t)
	repo := &consumptionLifecycleStub{}
	account := &Account{ID: 3, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "fixture"}}
	gateway := &OpenAIGatewayService{billingService: billing, usageLogRepo: repo}
	var admitted time.Time
	_, hooks, finish, err := gateway.openAIConsumptionHooks(t.Context(), account, &OpenAIWSIngressHooks{BeforeTurn: func(int) error {
		billing.pricingService.openAIPrices.snapshot.Version = "after-admission"
		admitted = time.Now()
		return nil
	}})
	require.NoError(t, err)
	defer finish()
	require.NoError(t, hooks.BeforeTurn(1))
	completed := time.Now()
	result := &OpenAIForwardResult{Model: "gpt-6-astra", Usage: OpenAIUsage{InputTokens: 100, OutputTokens: 20}, UsageCompletedAt: completed}
	hooks.AfterTurn(1, result, nil)
	entry := repo.frozen[result.UsageInvocationID]
	require.NotNil(t, entry)
	require.Equal(t, "after-admission", entry.Parts[0].PriceVersion)
	require.False(t, entry.PricingAt.Before(admitted))
	require.Equal(t, completed, entry.CompletedAt)
	require.Equal(t, "complete", entry.Status)
}

func TestOpenAIConsumptionLifecyclePartialUsageKeepsKnownAmount(t *testing.T) {
	billing, ctx := consumptionPriceFixture(t)
	result := &OpenAIForwardResult{Model: "gpt-6-astra", Usage: OpenAIUsage{InputTokens: 100, OutputTokens: 20}, UsageCompletedAt: time.Now(), UsageMemberIdentity: "member", UsageCompletionUnknown: true}
	entry := (&OpenAIGatewayService{billingService: billing}).prepareOpenAIConsumption(ctx, result)
	require.Equal(t, "completion_time_unknown", entry.Status)
	require.Positive(t, entry.CostUSD)
	require.Equal(t, "complete", entry.Parts[0].Status)
}
