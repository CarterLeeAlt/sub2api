//go:build unit

package repository

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/stretchr/testify/require"
)

func TestReqClientPool_DisablesCookieJarAndIsolatesByAccountAndScope(t *testing.T) {
	p1, err := CreatePrivacyReqClient("")
	require.NoError(t, err)
	require.Nil(t, p1.GetClient().Jar, "shared privacy client must disable CookieJar to prevent cross-account cookie leakage")

	a1, err := CreatePrivacyReqClientForAccount(101, "")
	require.NoError(t, err)
	a1Again, err := CreatePrivacyReqClientForScope("acct:101", "")
	require.NoError(t, err)
	a2, err := CreatePrivacyReqClientForAccount(102, "")
	require.NoError(t, err)
	require.Nil(t, a1.GetClient().Jar)
	require.Nil(t, a2.GetClient().Jar)
	require.Same(t, a1, a1Again, "same account scope should reuse its isolated client")
	require.NotSame(t, a1, a2, "distinct accounts must get isolated privacy req clients")

	// Ephemeral scopes (e.g. first-time OAuth login before DB account ID exists)
	// must never be cached or collide across concurrent logins.
	e1, err := CreatePrivacyReqClientForScope("ephemeral:login-1", "")
	require.NoError(t, err)
	e2, err := CreatePrivacyReqClientForScope("ephemeral:login-1", "")
	require.NoError(t, err)
	require.Nil(t, e1.GetClient().Jar)
	require.Nil(t, e2.GetClient().Jar)
	require.NotSame(t, e1, e2, "ephemeral scopes must create fresh uncached clients")
	require.NotSame(t, e1, p1)

	// OAuth token refresh client must isolate by context scope, and default to
	// ephemeral uncached clients whenever no explicit scope is provided.
	ctx1 := openai.WithOAuthClientScope(context.Background(), "acct:101")
	ctx2 := openai.WithOAuthClientScope(context.Background(), "acct:102")
	o1, err := createOpenAIReqClient(ctx1, "", false)
	require.NoError(t, err)
	o1Again, err := createOpenAIReqClient(ctx1, "", false)
	require.NoError(t, err)
	o2, err := createOpenAIReqClient(ctx2, "", false)
	require.NoError(t, err)
	oEph1, err := createOpenAIReqClient(context.Background(), "", true)
	require.NoError(t, err)
	oEph2, err := createOpenAIReqClient(context.Background(), "", true)
	require.NoError(t, err)
	require.Nil(t, o1.GetClient().Jar)
	require.Nil(t, o2.GetClient().Jar)
	require.Nil(t, oEph1.GetClient().Jar)
	require.Same(t, o1, o1Again)
	require.NotSame(t, o1, o2, "distinct OAuth refresh scopes must get isolated clients")
	require.NotSame(t, oEph1, oEph2, "ephemeral OAuth login/unscoped refresh clients must never be shared")

	q1, err := CreateOpenAICodexQuotaReqClient(101, "")
	require.NoError(t, err)
	q1Again, err := CreateOpenAICodexQuotaReqClient(101, "")
	require.NoError(t, err)
	q2, err := CreateOpenAICodexQuotaReqClient(102, "")
	require.NoError(t, err)
	require.Nil(t, q1.GetClient().Jar)
	require.Same(t, q1, q1Again)
	require.NotSame(t, q1, q2, "distinct accounts must get isolated WHAM quota clients")
	require.NotSame(t, a1, q1, "WHAM Go TLS client must stay separate from Firefox impersonated privacy client")
}
