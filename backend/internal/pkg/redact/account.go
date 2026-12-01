// Package redact provides reusable display-redaction helpers for account metadata.
package redact

import (
	"net/netip"
	"regexp"
	"strings"
	"unicode"
)

var (
	urlRegex            = regexp.MustCompile(`(?i)\bhttps?://[^\s"'<>]+`)
	emailCandidateRegex = regexp.MustCompile(`(?i)[\p{L}\p{N}][\p{L}\p{N}._%+\-*]*@[a-z0-9.\-]+\.[a-z]{2,}`)
	apiKeyRegex         = regexp.MustCompile(`(?i)\bsk-[A-Za-z0-9_\-]{8,}`)
	upstreamIDRegex     = regexp.MustCompile(`(?i)\b(?:org|acct|usr|proj|sess|user)[_\-][A-Za-z0-9]{3,}`)
	ipv4PortRegex       = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}(?::\d{1,5})?\b`)
	cnMobileWithBound   = regexp.MustCompile(`(^|[^0-9])(1[3-9]\d{9})([^0-9]|$)`)
	emailDomainRegex    = regexp.MustCompile(`(?i)^[a-z0-9](?:[a-z0-9\-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9\-]*[a-z0-9])?)+$`)
	maskedLocalRegex    = regexp.MustCompile(`^[\p{L}\p{N}]{1,2}\*\*\*[\p{L}\p{N}]{0,2}$`)
	asciiEmailLocal     = regexp.MustCompile(`(?i)^[a-z0-9][a-z0-9._%+\-*]*$`)
)

// MaskEmail 对邮箱的本地部分中间打码并保留合法域名（UTF-8 rune 安全且对本函数输出幂等）。
// 若输入不是合法邮箱（如右侧不是域名），则降级为首字符加 "***"，不原样透出右侧文本。
// 示例：
//   - "alice.wang@gmail.com" -> "al***ng@gmail.com"
//   - "john@gmail.com"       -> "j***n@gmail.com"
//   - "ab@gmail.com"         -> "a***@gmail.com"
//   - "a@gmail.com"          -> "a***@gmail.com"
func MaskEmail(email string) string {
	trimmed := strings.TrimSpace(email)
	if trimmed == "" {
		return ""
	}
	local, domain, ok := strings.Cut(trimmed, "@")
	if !ok || local == "" || !emailDomainRegex.MatchString(domain) {
		runes := []rune(trimmed)
		if len(runes) == 0 {
			return ""
		}
		return string(runes[0]) + "***"
	}
	// 仅对本函数生成的合法掩码形态走幂等短路，避免含 "***" 的未脱敏文本被原样放行。
	if maskedLocalRegex.MatchString(local) {
		return local + "@" + domain
	}

	runes := []rune(local)
	switch {
	case len(runes) <= 2:
		return string(runes[0]) + "***@" + domain
	case len(runes) <= 4:
		return string(runes[0]) + "***" + string(runes[len(runes)-1]) + "@" + domain
	default:
		return string(runes[:2]) + "***" + string(runes[len(runes)-2:]) + "@" + domain
	}
}

// splitBusinessPrefixFromEmail 拆分如 "主力-alice.wang@gmail.com" 的非 ASCII 业务前缀与 ASCII 邮箱，
// 而对含连字符的 Unicode 邮箱（如 "张-三@example.com"）整体视为邮箱，防止泄露前半段。
func splitBusinessPrefixFromEmail(candidate string) (prefix, email string) {
	local, domain, ok := strings.Cut(candidate, "@")
	if !ok {
		return "", candidate
	}
	if idx := strings.LastIndexByte(local, '-'); idx > 0 && idx < len(local)-1 {
		left := local[:idx]
		right := local[idx+1:]
		if hasNonASCII(left) && asciiEmailLocal.MatchString(right) {
			return left + "-", right + "@" + domain
		}
	}
	return "", candidate
}

func hasNonASCII(s string) bool {
	for _, r := range s {
		if r > unicode.MaxASCII {
			return true
		}
	}
	return false
}

// ExtractFirstEmail 从自由文本中提取第一个邮箱地址；未找到返回空字符串。
func ExtractFirstEmail(text string) string {
	match := emailCandidateRegex.FindString(text)
	if match == "" {
		return ""
	}
	_, email := splitBusinessPrefixFromEmail(match)
	return email
}

// MaskAccountText 对账号名称等可读文本做脱敏清洗：
// 保留常规业务命名，同时打码其中内嵌的 URL、邮箱（含 UTF-8 本地部分）、API Key 片段、上游标识、IPv4 与手机号。
func MaskAccountText(text string) string {
	if text == "" {
		return ""
	}
	out := urlRegex.ReplaceAllStringFunc(text, func(raw string) string {
		if idx := strings.Index(raw, "://"); idx > 0 {
			return raw[:idx+3] + "***"
		}
		return "***"
	})
	out = emailCandidateRegex.ReplaceAllStringFunc(out, func(candidate string) string {
		prefix, email := splitBusinessPrefixFromEmail(candidate)
		return prefix + MaskEmail(email)
	})
	out = apiKeyRegex.ReplaceAllString(out, "sk-***")
	out = upstreamIDRegex.ReplaceAllString(out, "***")
	out = ipv4PortRegex.ReplaceAllStringFunc(out, func(raw string) string {
		host := raw
		if colon := strings.IndexByte(raw, ':'); colon > 0 {
			host = raw[:colon]
		}
		if addr, err := netip.ParseAddr(host); err == nil && addr.Is4() {
			return "***.***.***.***"
		}
		return raw
	})
	out = cnMobileWithBound.ReplaceAllStringFunc(out, func(match string) string {
		sub := cnMobileWithBound.FindStringSubmatch(match)
		if len(sub) != 4 {
			return match
		}
		mobile := sub[2]
		return sub[1] + mobile[:3] + "****" + mobile[7:] + sub[3]
	})
	return out
}
