package repository

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/proxyurl"
	"github.com/Wei-Shaw/sub2api/internal/pkg/servertiming"

	"github.com/imroc/req/v3"
)

// reqClientOptions 定义 req 客户端的构建参数
type reqClientOptions struct {
	ProxyURL    string        // 代理 URL（支持 http/https/socks5）
	Timeout     time.Duration // 请求超时时间
	Impersonate bool          // 是否模拟浏览器指纹（当前为 Firefox，Chrome 伪装会被 chatgpt.com 的 Cloudflare 质询）
	ForceHTTP2  bool          // 是否强制使用 HTTP/2
	Scope       string        // 可选隔离作用域（如 "acct:<id>" 按账号隔离；"ephemeral:<uuid>" 构建一次性非缓存客户端）
}

// sharedReqClients 存储按配置参数缓存的 req 客户端实例
//
// 使用 sync.Map 缓存客户端：
// 1. 相同配置（代理+超时+模拟设置+隔离作用域）复用同一客户端
// 2. 复用底层连接池，减少 TLS 握手开销
// 3. 禁用共享 CookieJar，防止跨账号泄漏上游 Set-Cookie（如 oai-did / __cf_bm）
var (
	sharedReqClients     sync.Map
	sharedReqClientCount sync.Mutex
	sharedReqClientKeys  = make(map[string]struct{})
	maxSharedReqClients  = 2048
)

func buildNewReqClient(opts reqClientOptions) (*req.Client, error) {
	client := req.C().SetTimeout(opts.Timeout).SetCookieJar(nil).SetRedirectPolicy(req.NoRedirectPolicy())
	if opts.ForceHTTP2 {
		client = client.EnableForceHTTP2()
	}
	if opts.Impersonate {
		// chatgpt.com 的 Cloudflare 会对 req 内置的 Chrome 伪装（UA 固定为 Chrome/120，
		// 与 sec-ch-ua 等 Client Hints 一起已明显过时）直接返回 403 cf-mitigated=challenge，
		// 导致 accounts/check、subscriptions、隐私设置等 backend-api 调用全部失败，
		// 订阅到期时间因此长期不更新（见 issue #4825）。Firefox 伪装的 UA/头部组合
		// 在同一出口 IP 下稳定通过，故改用 Firefox 指纹。
		client = client.ImpersonateFirefox()
		// imroc/req 的 ImpersonateFirefox() 硬编码了 zh-CN/zh-TW/zh-HK 语言头，
		// 显式覆写为英文版 Firefox 默认值，避免向 chatgpt.com 主动暴露 CN 地域标识。
		client = client.SetCommonHeader("accept-language", "en-US,en;q=0.5")
		// ImpersonateFirefox 不应恢复共享 CookieJar，再次显式置 nil 防止跨账号 Cookie 污染。
		client = client.SetCookieJar(nil)
	}
	trimmed, _, err := proxyurl.Parse(opts.ProxyURL)
	if err != nil {
		return nil, err
	}
	if trimmed != "" {
		client.SetProxyURL(trimmed)
	} else {
		client.SetProxy(nil)
	}
	return instrumentReqClient(client), nil
}

// getSharedReqClient 获取共享的 req 客户端实例
// 性能优化：相同配置复用同一客户端，避免重复创建；ephemeral:* 作用域返回独立非缓存客户端。
func getSharedReqClient(opts reqClientOptions) (*req.Client, error) {
	scope := strings.TrimSpace(opts.Scope)
	if strings.HasPrefix(scope, "ephemeral:") {
		return buildNewReqClient(opts)
	}

	key := buildReqClientKey(opts)
	if cached, ok := sharedReqClients.Load(key); ok {
		if c, ok := cached.(*req.Client); ok {
			return c, nil
		}
	}

	client, err := buildNewReqClient(opts)
	if err != nil {
		return nil, err
	}

	sharedReqClientCount.Lock()
	if len(sharedReqClientKeys) >= maxSharedReqClients {
		for k := range sharedReqClientKeys {
			if prev, ok := sharedReqClients.LoadAndDelete(k); ok {
				if prevClient, ok := prev.(*req.Client); ok && prevClient != nil {
					prevClient.CloseIdleConnections()
				}
			}
			delete(sharedReqClientKeys, k)
		}
	}
	actual, loaded := sharedReqClients.LoadOrStore(key, client)
	if !loaded {
		sharedReqClientKeys[key] = struct{}{}
	}
	sharedReqClientCount.Unlock()
	if c, ok := actual.(*req.Client); ok {
		return c, nil
	}
	return client, nil
}

func instrumentReqClient(client *req.Client) *req.Client {
	if client == nil {
		return nil
	}
	client.GetTransport().WrapRoundTripFunc(func(rt http.RoundTripper) req.HttpRoundTripFunc {
		timed := servertiming.WrapRoundTripper(rt)
		return timed.RoundTrip
	})
	return client
}

func buildReqClientKey(opts reqClientOptions) string {
	base := fmt.Sprintf("%s|%s|%t|%t",
		strings.TrimSpace(opts.ProxyURL),
		opts.Timeout.String(),
		opts.Impersonate,
		opts.ForceHTTP2,
	)
	if scope := strings.TrimSpace(opts.Scope); scope != "" {
		return base + "|" + scope
	}
	return base
}

// CreatePrivacyReqClient creates an HTTP client for OpenAI privacy/web API calls
// (accounts/check, subscriptions, settings/account_user_setting).
// CookieJar is disabled to prevent cross-account cookie contamination.
func CreatePrivacyReqClient(proxyURL string) (*req.Client, error) {
	return getSharedReqClient(reqClientOptions{
		ProxyURL:    proxyURL,
		Timeout:     30 * time.Second,
		Impersonate: true, // Enable browser TLS fingerprint impersonation (Firefox, see getSharedReqClient)
	})
}

// CreatePrivacyReqClientForScope creates a scope-isolated privacy/web API client.
// Use "acct:<id>" for persisted accounts and "ephemeral:<uuid>" for one-shot logins.
func CreatePrivacyReqClientForScope(scope, proxyURL string) (*req.Client, error) {
	return getSharedReqClient(reqClientOptions{
		ProxyURL:    proxyURL,
		Timeout:     30 * time.Second,
		Impersonate: true,
		Scope:       strings.TrimSpace(scope),
	})
}

// CreatePrivacyReqClientForAccount creates a per-account isolated privacy/web API client.
func CreatePrivacyReqClientForAccount(accountID int64, proxyURL string) (*req.Client, error) {
	scope := ""
	if accountID > 0 {
		scope = fmt.Sprintf("acct:%d", accountID)
	}
	return CreatePrivacyReqClientForScope(scope, proxyURL)
}

// CreateOpenAICodexQuotaReqClient creates a per-account isolated standard Go TLS
// HTTP/2 client for /backend-api/wham/* quota endpoints, matching the main Codex
// CLI inference transport without browser TLS impersonation or shared cookies.
func CreateOpenAICodexQuotaReqClient(accountID int64, proxyURL string) (*req.Client, error) {
	scope := ""
	if accountID > 0 {
		scope = fmt.Sprintf("acct:%d", accountID)
	}
	return getSharedReqClient(reqClientOptions{
		ProxyURL:    proxyURL,
		Timeout:     30 * time.Second,
		Impersonate: false,
		Scope:       scope,
	})
}
