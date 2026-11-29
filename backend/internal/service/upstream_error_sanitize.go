package service

import "regexp"

// 上游错误返回客户端前统一隐藏账号身份及凭据片段。
var (
	sensitiveQueryParamRegex = regexp.MustCompile(`(?i)([?&](?:key|client_secret|access_token|refresh_token)=)[^&"\s]+`)
	sensitiveEmailRegex      = regexp.MustCompile(`(?i)[a-z0-9._%+\-]+@[a-z0-9.\-]+\.[a-z]{2,}`)
	sensitiveUpstreamIDRegex = regexp.MustCompile(`(?i)\b(?:org|acct|usr|proj|sess)_[A-Za-z0-9]{8,}`)
	sensitiveAPIKeyRegex     = regexp.MustCompile(`(?i)\bsk-[A-Za-z0-9_\-]{16,}`)
)

func sanitizeUpstreamErrorMessage(msg string) string {
	if msg == "" {
		return msg
	}
	msg = sensitiveQueryParamRegex.ReplaceAllString(msg, `$1***`)
	msg = sensitiveUpstreamIDRegex.ReplaceAllString(msg, `***`)
	msg = sensitiveAPIKeyRegex.ReplaceAllString(msg, `sk-***`)
	return sensitiveEmailRegex.ReplaceAllString(msg, `***`)
}
