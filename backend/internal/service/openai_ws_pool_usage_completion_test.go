package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestWSPoolUsageCompletionQueuedTerminalKeepsReceiveTime(t *testing.T) {
	upstream := newOpenAIWSReaderLoopFakeConn()
	conn := newOpenAIWSConn("completion-queue", 1, upstream, http.Header{})
	defer conn.close()
	lease := &openAIWSConnLease{conn: conn}
	upstream.messages <- []byte(`{"type":"response.output_text.delta","delta":"first"}`)
	_, firstAt, err := lease.ReadMessageWithReceivedAt(context.Background(), time.Second)
	require.NoError(t, err)
	require.False(t, firstAt.IsZero())

	// The turn consumer is writing the preceding frame and cannot read again.
	upstream.messages <- []byte(`{"type":"response.completed","response":{"usage":{"input_tokens":13}}}`)
	require.Eventually(t, func() bool { return len(conn.readerLoopResults) == 1 }, time.Second, time.Millisecond)
	queuedAt := time.Now()
	// A later read must not overwrite the terminal's individual timestamp.
	upstream.messages <- []byte(`{"type":"keepalive"}`)
	time.Sleep(10 * time.Millisecond)
	writeFinishedAt := time.Now()
	payload, terminalAt, err := lease.ReadMessageWithReceivedAt(context.Background(), time.Second)
	require.NoError(t, err)
	require.Contains(t, string(payload), "response.completed")
	require.False(t, terminalAt.Before(firstAt))
	require.False(t, terminalAt.After(queuedAt), "completion must come from runReaderLoop before the write finished")
	require.True(t, terminalAt.Before(writeFinishedAt))

	// Non-metering readers consume the same queue and retain their prior API.
	payload, err = lease.ReadMessageWithContextTimeout(context.Background(), time.Second)
	require.NoError(t, err)
	require.Contains(t, string(payload), "keepalive")
}

type usageCompletionReaderLoopConn struct {
	*openAIWSReaderLoopFakeConn
	once sync.Once
}

func (c *usageCompletionReaderLoopConn) WriteJSON(context.Context, any) error {
	c.once.Do(func() { c.messages <- []byte(`{"type":"response.output_text.delta","delta":"first"}`) })
	return nil
}

func TestWSPoolUsageCompletionWhilePreviousFrameWriteBlocked(t *testing.T) {
	for _, failWrite := range []bool{false, true} {
		t.Run(fmt.Sprintf("fail=%t", failWrite), func(t *testing.T) {
			cfg := newOpenAIWSExecutionScopeTestConfig()
			upstream := &usageCompletionReaderLoopConn{openAIWSReaderLoopFakeConn: newOpenAIWSReaderLoopFakeConn()}
			pool := newOpenAIWSConnPool(cfg)
			pool.setClientDialerForTest(&openAIWSSingleConnDialer{conn: upstream})
			defer pool.Close()
			svc := &OpenAIGatewayService{cfg: cfg, httpUpstream: &httpUpstreamRecorder{}, cache: &stubGatewayCache{}, openaiWSResolver: NewOpenAIWSProtocolResolver(cfg), toolCorrector: NewCodexToolCorrector(), openaiWSPool: pool}
			account := &Account{ID: 5886, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 1, Credentials: map[string]any{"api_key": "sk-test"}, Extra: map[string]any{"responses_websockets_v2_enabled": true}}
			var once sync.Once
			var queuedAt, writeReleasedAt time.Time
			writer := &usageCompletionWriter{ResponseRecorder: httptest.NewRecorder(), fail: failWrite}
			writer.beforeWrite = func() {
				once.Do(func() {
					// Forward is blocked inside the real downstream Write. The pool's
					// independent read loop can already receive and queue the terminal.
					upstream.messages <- []byte(`{"type":"response.completed","response":{"id":"resp_queued","usage":{"input_tokens":13,"output_tokens":21}}}`)
					require.Eventually(t, func() bool {
						value, ok := pool.accounts.Load(account.ID)
						if !ok {
							return false
						}
						ap, ok := value.(*openAIWSAccountPool)
						if !ok {
							return false
						}
						ap.mu.Lock()
						defer ap.mu.Unlock()
						for _, conn := range ap.conns {
							if len(conn.readerLoopResults) == 1 {
								return true
							}
						}
						return false
					}, time.Second, time.Millisecond)
					queuedAt = time.Now()
					upstream.messages <- []byte(`{"type":"keepalive"}`)
					time.Sleep(10 * time.Millisecond)
					writeReleasedAt = time.Now()
				})
			}
			c, _ := gin.CreateTestContext(writer)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			result, err := svc.Forward(context.Background(), c, account, []byte(`{"model":"gpt-5.5","stream":true,"input":"hi"}`))
			require.NoError(t, err)
			require.NotNil(t, result)
			require.False(t, result.UsageCompletionUnknown)
			require.False(t, result.UsageCompletedAt.IsZero())
			require.False(t, result.UsageCompletedAt.After(queuedAt))
			require.True(t, result.UsageCompletedAt.Before(writeReleasedAt))
			require.Equal(t, 13, result.Usage.InputTokens)
			require.Equal(t, failWrite, result.ClientDisconnect)
		})
	}
}
