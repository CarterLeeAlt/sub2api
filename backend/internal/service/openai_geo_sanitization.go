package service

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"golang.org/x/net/idna"
)

const openAIToolSearchOutputItemType = "tool_search_output"

var openAIGeoSensitiveHeaders = [...]string{
	"accept-language",
	"x-forwarded-for",
	"x-real-ip",
	"cf-ipcountry",
	"true-client-ip",
	"forwarded",
}

func normalizeOfficialOpenAIHost(host string) string {
	h := strings.TrimSpace(host)
	if h == "" {
		return ""
	}
	if parsedHost, _, err := net.SplitHostPort(h); err == nil {
		h = parsedHost
	}
	h = strings.Trim(h, "[]")
	if ascii, err := idna.Lookup.ToASCII(h); err == nil && ascii != "" {
		h = ascii
	}
	return strings.ToLower(strings.TrimSuffix(h, "."))
}

func isOfficialOpenAIHost(host string) bool {
	h := normalizeOfficialOpenAIHost(host)
	if h == "" {
		return false
	}
	switch h {
	case "chatgpt.com", "api.openai.com", "auth.openai.com":
		return true
	default:
		return strings.HasSuffix(h, ".openai.com") || strings.HasSuffix(h, ".chatgpt.com")
	}
}

func isOfficialOpenAIURL(rawURL string) bool {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed == nil {
		return false
	}
	return isOfficialOpenAIHost(parsed.Host)
}

func isOfficialOpenAIRequest(req *http.Request) bool {
	return req != nil && req.URL != nil && isOfficialOpenAIHost(req.URL.Host)
}

// isOfficialOpenAIResponsesAccount reports whether a Responses HTTP/WS account
// targets an official OpenAI/ChatGPT endpoint rather than a third-party or custom relay.
func isOfficialOpenAIResponsesAccount(account *Account) bool {
	if account == nil || !account.IsOpenAI() {
		return false
	}
	if account.UsesOpenAICodexProtocol() || account.IsOpenAIOAuthLike() {
		return true
	}
	if account.Type == AccountTypeAPIKey {
		baseURL := strings.TrimSpace(account.GetOpenAIBaseURL())
		if account.UsesNativeCNResponses() && account.IsAdaptiveAPIProtocol() {
			baseURL = strings.TrimSpace(account.GetCNProtocolBaseURL(APIProtocolResponses))
		}
		if baseURL == "" {
			return true
		}
		return isOfficialOpenAIURL(baseURL)
	}
	return true
}

// stripOpenAIGeoHeaders deletes locale and client-origin geo headers case-insensitively
// across all map keys (including non-canonical wire-cased keys written by passthrough
// or account header overrides).
func stripOpenAIGeoHeaders(h http.Header) {
	if len(h) == 0 {
		return
	}
	for existing := range h {
		for _, blocked := range openAIGeoSensitiveHeaders {
			if strings.EqualFold(existing, blocked) {
				delete(h, existing)
				break
			}
		}
	}
}

func sanitizeOfficialOpenAIRequestHeaders(req *http.Request) {
	if req == nil || !isOfficialOpenAIRequest(req) {
		return
	}
	stripOpenAIGeoHeaders(req.Header)
}

func sanitizeOfficialOpenAIHeadersForURL(targetURL string, h http.Header) {
	if !isOfficialOpenAIURL(targetURL) {
		return
	}
	stripOpenAIGeoHeaders(h)
}

func effectiveURLPort(u *url.URL) string {
	if u == nil {
		return ""
	}
	if port := strings.TrimSpace(u.Port()); port != "" {
		return port
	}
	switch strings.ToLower(strings.TrimSpace(u.Scheme)) {
	case "https", "wss":
		return "443"
	case "http", "ws":
		return "80"
	default:
		return ""
	}
}

func sameOfficialOpenAIOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(a.Scheme), strings.TrimSpace(b.Scheme)) &&
		normalizeOfficialOpenAIHost(a.Hostname()) == normalizeOfficialOpenAIHost(b.Hostname()) &&
		effectiveURLPort(a) == effectiveURLPort(b)
}

// ValidateAndSanitizeOfficialOpenAIRedirectRequest enforces strict redirect
// boundaries for official OpenAI endpoints (same-origin HTTPS only so Bearer
// tokens and replayable 307/308 bodies cannot be redirected to another host or
// downgraded to plaintext) and strips geo headers/fields on allowed hops.
func ValidateAndSanitizeOfficialOpenAIRedirectRequest(req *http.Request, via []*http.Request) error {
	if len(via) > 0 && req != nil && req.URL != nil {
		prev := via[len(via)-1]
		if prev != nil && isOfficialOpenAIRequest(prev) {
			if !strings.EqualFold(req.URL.Scheme, "https") || !sameOfficialOpenAIOrigin(prev.URL, req.URL) {
				return errors.New("refused cross-origin or insecure redirect from official OpenAI endpoint")
			}
		} else if via[0] != nil && isOfficialOpenAIRequest(via[0]) {
			if !strings.EqualFold(req.URL.Scheme, "https") || !sameOfficialOpenAIOrigin(via[0].URL, req.URL) {
				return errors.New("refused cross-origin or insecure redirect from official OpenAI endpoint")
			}
		} else if isOfficialOpenAIRequest(req) && req.Method != http.MethodGet && req.Method != http.MethodHead {
			return errors.New("refused cross-boundary non-idempotent redirect to official OpenAI endpoint")
		}
	}
	return SanitizeOfficialOpenAIRedirectRequest(req)
}

// SanitizeOfficialOpenAIRedirectRequest strips geo headers (and replayed JSON
// geo fields on body-preserving redirects such as 307/308) whenever an HTTP
// redirect lands on an official OpenAI/ChatGPT host.
func SanitizeOfficialOpenAIRedirectRequest(req *http.Request) error {
	if !isOfficialOpenAIRequest(req) {
		return nil
	}
	stripOpenAIGeoHeaders(req.Header)
	if req.Body == nil || req.Body == http.NoBody {
		return nil
	}
	contentType := strings.ToLower(strings.TrimSpace(req.Header.Get("Content-Type")))
	if strings.HasPrefix(contentType, "multipart/form-data") {
		return nil
	}
	raw, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	if err != nil {
		return err
	}
	var sanitized []byte
	var changed bool
	if strings.Contains(strings.ToLower(req.URL.Path), "/alpha/search") {
		sanitized, changed, err = sanitizeOfficialOpenAIAlphaSearchBody(raw)
	} else {
		sanitized, changed, err = sanitizeOfficialOpenAIBody(raw)
	}
	if err != nil {
		return err
	}
	if !changed {
		sanitized = raw
	}
	saved := append([]byte(nil), sanitized...)
	req.Body = io.NopCloser(bytes.NewReader(saved))
	req.ContentLength = int64(len(saved))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(saved)), nil
	}
	return nil
}

func isOpenAIWebSearchToolMap(tool map[string]any) bool {
	if tool == nil {
		return false
	}
	toolType, _ := tool["type"].(string)
	return isOpenAIWebSearchToolType(toolType)
}

func mayContainOpenAIGeoJSONField(body []byte) bool {
	return len(body) > 0 && (bytes.Contains(body, []byte("request_country")) ||
		bytes.Contains(body, []byte("user_location")) ||
		bytes.Contains(body, []byte(`\u`)))
}

// sanitizeOfficialOpenAIBody removes structured country/location fields from
// official OpenAI Responses, Chat Completions, Count Tokens, Images/Embeddings
// JSON, and WebSocket payloads (including JSON unicode-escaped keys such as
// "\u0075ser_location"):
//   - top-level request_country
//   - web_search_options.user_location (Chat Completions)
//   - tools[*].user_location for web_search* tools (including namespace-nested tools)
//   - session.tools[*].user_location for WS session.update frames
//   - input[*].tools[*].user_location for additional_tools and tool_search_output items
//
// It shares the single structural rule set with sanitizeOfficialOpenAIPayloadMap,
// returns the original bytes untouched when nothing changes, and preserves user
// prompt text, non-web-search function schemas/parameters, and call IDs.
func sanitizeOfficialOpenAIBody(body []byte) ([]byte, bool, error) {
	if !mayContainOpenAIGeoJSONField(body) {
		return body, false, nil
	}
	var obj map[string]any
	if err := decodeOpenAIJSONUseNumber(body, &obj); err != nil || obj == nil {
		return body, false, nil
	}
	if !sanitizeOfficialOpenAIPayloadMap(obj) {
		return body, false, nil
	}
	out, err := marshalOpenAIUpstreamJSON(obj)
	if err != nil {
		return body, false, err
	}
	return out, true, nil
}

func sanitizeOfficialOpenAIRequestBodyForURL(targetURL string, body []byte) ([]byte, error) {
	if !isOfficialOpenAIURL(targetURL) {
		return body, nil
	}
	sanitized, _, err := sanitizeOfficialOpenAIBody(body)
	if err != nil {
		return body, err
	}
	return sanitized, nil
}

// sanitizeOfficialOpenAIAlphaSearchBody strips structured location/country
// metadata from an OpenAI Alpha Search payload (including unicode-escaped keys)
// before branching between native /alpha/search and the PAT hosted web_search
// fallback so neither the tool definition nor the fallback prompt carries
// settings.user_location.
func sanitizeOfficialOpenAIAlphaSearchBody(body []byte) ([]byte, bool, error) {
	if !mayContainOpenAIGeoJSONField(body) {
		return body, false, nil
	}
	var obj map[string]any
	if err := decodeOpenAIJSONUseNumber(body, &obj); err != nil || obj == nil {
		return body, false, nil
	}
	modified := false
	if _, exists := obj["request_country"]; exists {
		delete(obj, "request_country")
		modified = true
	}
	if settings, ok := obj["settings"].(map[string]any); ok && settings != nil {
		if _, exists := settings["user_location"]; exists {
			nextSettings := maps.Clone(settings)
			delete(nextSettings, "user_location")
			obj["settings"] = nextSettings
			modified = true
		}
	}
	if !modified {
		return body, false, nil
	}
	out, err := marshalOpenAIUpstreamJSON(obj)
	if err != nil {
		return body, false, err
	}
	return out, true, nil
}

func cloneSanitizedOpenAIWebSearchTools(rawTools any) (any, bool) {
	tools, ok := rawTools.([]any)
	if !ok || len(tools) == 0 {
		return rawTools, false
	}
	var cloned []any
	modified := false
	for i, rawTool := range tools {
		toolMap, ok := rawTool.(map[string]any)
		if !ok || toolMap == nil {
			continue
		}
		toolType, _ := toolMap["type"].(string)
		if isOpenAIWebSearchToolMap(toolMap) {
			if _, hasLoc := toolMap["user_location"]; hasLoc {
				if cloned == nil {
					cloned = slices.Clone(tools)
				}
				nextTool := maps.Clone(toolMap)
				delete(nextTool, "user_location")
				cloned[i] = nextTool
				modified = true
			}
		} else if strings.TrimSpace(toolType) == "namespace" {
			if nextNested, nestedChanged := cloneSanitizedOpenAIWebSearchTools(toolMap["tools"]); nestedChanged {
				if cloned == nil {
					cloned = slices.Clone(tools)
				}
				nextTool := maps.Clone(toolMap)
				nextTool["tools"] = nextNested
				cloned[i] = nextTool
				modified = true
			}
		}
	}
	if !modified {
		return rawTools, false
	}
	return cloned, true
}

// sanitizeOfficialOpenAIPayloadMap applies the canonical structural geo
// sanitization rules to a decoded map[string]any payload (copy-on-write for
// nested slices/maps so caller maps are never mutated in place).
func sanitizeOfficialOpenAIPayloadMap(payload map[string]any) bool {
	if payload == nil {
		return false
	}
	modified := false
	if _, exists := payload["request_country"]; exists {
		delete(payload, "request_country")
		modified = true
	}
	if wsOpts, ok := payload["web_search_options"].(map[string]any); ok && wsOpts != nil {
		if _, exists := wsOpts["user_location"]; exists {
			nextOpts := maps.Clone(wsOpts)
			delete(nextOpts, "user_location")
			payload["web_search_options"] = nextOpts
			modified = true
		}
	}
	if nextTools, toolsChanged := cloneSanitizedOpenAIWebSearchTools(payload["tools"]); toolsChanged {
		payload["tools"] = nextTools
		modified = true
	}
	if session, ok := payload["session"].(map[string]any); ok && session != nil {
		if nextTools, toolsChanged := cloneSanitizedOpenAIWebSearchTools(session["tools"]); toolsChanged {
			nextSession := maps.Clone(session)
			nextSession["tools"] = nextTools
			payload["session"] = nextSession
			modified = true
		}
	}
	if input, ok := payload["input"].([]any); ok && len(input) > 0 {
		var clonedInput []any
		for i, rawItem := range input {
			itemMap, ok := rawItem.(map[string]any)
			if !ok || itemMap == nil {
				continue
			}
			itemType := strings.TrimSpace(firstNonEmptyString(itemMap["type"]))
			if itemType != openAIAdditionalToolsItemType && itemType != openAIToolSearchOutputItemType {
				continue
			}
			if nextTools, toolsChanged := cloneSanitizedOpenAIWebSearchTools(itemMap["tools"]); toolsChanged {
				if clonedInput == nil {
					clonedInput = slices.Clone(input)
				}
				nextItem := maps.Clone(itemMap)
				nextItem["tools"] = nextTools
				clonedInput[i] = nextItem
				modified = true
			}
		}
		if clonedInput != nil {
			payload["input"] = clonedInput
		}
	}
	return modified
}
