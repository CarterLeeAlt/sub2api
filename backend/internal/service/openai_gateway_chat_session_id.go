package service

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// OpenAIChatSessionIDExtraKey 是账号 extra 中的可选开关，通过 admin 账号更新 API 的 extra
// 字段设置。为 true 时，OpenAI API Key 账号的 CC 出站请求携带按 API Key 隔离的会话标识，
// 供可信的自托管上游（如 vLLM router）做会话亲和。
const OpenAIChatSessionIDExtraKey = "openai_chat_session_id"

// openAIChatSessionIDHeader 是 vLLM router 读取会话标识的请求头。
const openAIChatSessionIDHeader = "X-Session-ID"

const openAIChatSessionBodySeedKey = "openai_chat_session_body_seed"

// stageOpenAIChatSessionBodySeed retains the original request's session seed only
// for the outbound call. Protocol conversion drops these fields from the body.
func stageOpenAIChatSessionBodySeed(c *gin.Context, body []byte) func() {
	previous, _ := c.Get(openAIChatSessionBodySeedKey)
	c.Set(openAIChatSessionBodySeedKey, openAIChatSessionBodySeed(body))
	return func() { c.Set(openAIChatSessionBodySeedKey, previous) }
}

func openAIChatSessionBodySeed(body []byte) string {
	payload := openAIRequestPayloadView(body)
	if seed := sanitizeSessionID(payload.Get("prompt_cache_key").String()); seed != "" {
		return seed
	}
	return firstNonEmpty(
		sanitizeSessionID(extractClaudeCodeSessionIDFromPayload(body)),
		sanitizeSessionID(payload.Get("metadata.user_id").String()),
	)
}

// applyOpenAIChatSessionIDHeader 为开启 OpenAIChatSessionIDExtraKey 的账号写入会话头。
// 客户端会话头优先，其次是请求中的 prompt_cache_key 和 metadata.user_id。
// 出站值沿用网关的 API Key 与账号身份隔离规则。
func applyOpenAIChatSessionIDHeader(c *gin.Context, account *Account, headers http.Header, body []byte) {
	if account == nil || !account.IsOpenAIApiKey() || !account.getExtraBool(OpenAIChatSessionIDExtraKey) {
		return
	}
	var clientSessionID string
	if c != nil && c.Request != nil {
		clientSessionID = sanitizeSessionID(explicitOpenAIHeaderSessionID(c))
		if clientSessionID == "" {
			clientSessionID = ClaudeCodeSessionIDFromHeader(c)
		}
		if clientSessionID == "" {
			clientSessionID = c.GetString(openAIChatSessionBodySeedKey)
		}
	}
	if clientSessionID == "" {
		clientSessionID = openAIChatSessionBodySeed(body)
	}
	sessionID := isolateOpenAIUpstreamSessionID(getAPIKeyIDFromContext(c), codexAccountIdentitySource(c, account), clientSessionID)
	if sessionID != "" {
		headers.Set(openAIChatSessionIDHeader, sessionID)
	}
}
