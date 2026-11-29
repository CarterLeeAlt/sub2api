package service

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/Wei-Shaw/sub2api/internal/util/urlvalidator"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// forwardGeminiProxy forwards the native protocol to an Antigravity API Key relay.
func (s *AntigravityGatewayService) forwardGeminiProxy(ctx context.Context, c *gin.Context, account *Account, originalModel, action string, stream bool, body []byte) (*ForwardResult, error) {
	if err := ValidateAccountPlatform(account.Platform); err != nil {
		return nil, err
	}
	start := time.Now()
	beginUpstreamResponseModelObservation(c)
	beginGeminiImageOutputObservation(c)
	if strings.TrimSpace(originalModel) == "" || len(body) == 0 {
		return nil, s.writeGoogleError(c, http.StatusBadRequest, "Model and request body are required")
	}
	switch action {
	case "generateContent", "streamGenerateContent", "countTokens":
	default:
		return nil, s.writeGoogleError(c, http.StatusNotFound, "Unsupported action: "+action)
	}
	if filtered, err := filterEmptyPartsFromGeminiRequest(body); err == nil {
		body = filtered
	}
	body = ensureGeminiFunctionCallThoughtSignatures(body)
	mappedModel := account.GetMappedModel(originalModel)
	// 中转站可使用自定义 Gemini 模型名；仅拒绝明确属于 Claude 的目标。
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(mappedModel)), "claude-") {
		return nil, s.writeGoogleError(c, http.StatusBadRequest, "Model does not support the Gemini protocol")
	}
	if action != "countTokens" && geminiImageGenerationDenied(c, body, originalModel, mappedModel) {
		return nil, s.writeGoogleError(c, http.StatusBadRequest, ImageGenerationPermissionMessage())
	}
	apiKey := strings.TrimSpace(account.GetCredential("api_key"))
	baseURL := strings.TrimSpace(account.GetCredential("base_url"))
	if apiKey == "" || baseURL == "" {
		return nil, s.writeGoogleError(c, http.StatusBadGateway, "Antigravity relay requires base_url and api_key")
	}
	var cfg *config.Config
	if s.settingService != nil {
		cfg = s.settingService.cfg
	}
	baseURL = strings.TrimRight(baseURL, "/") + "/antigravity"
	var err error
	if cfg != nil && !cfg.Security.URLAllowlist.Enabled {
		baseURL, err = urlvalidator.ValidateURLFormat(baseURL, cfg.Security.URLAllowlist.AllowInsecureHTTP)
	} else {
		options := urlvalidator.ValidationOptions{RequireAllowlist: true}
		if cfg != nil {
			options.AllowedHosts = cfg.Security.URLAllowlist.UpstreamHosts
			options.AllowPrivate = cfg.Security.URLAllowlist.AllowPrivateHosts
		}
		baseURL, err = urlvalidator.ValidateHTTPSURL(baseURL, options)
	}
	if err != nil {
		return nil, s.writeGoogleError(c, http.StatusBadGateway, "Invalid Antigravity relay URL")
	}
	fullURL, err := buildGeminiModelActionURL(baseURL, mappedModel, action, stream)
	if err != nil {
		return nil, s.writeGoogleError(c, http.StatusBadRequest, err.Error())
	}
	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}
	estimateCountTokens := func() (*ForwardResult, error) {
		MarkResponseCommitted(c)
		c.JSON(http.StatusOK, gin.H{"totalTokens": estimateGeminiCountTokens(body)})
		return &ForwardResult{Model: originalModel, UpstreamModel: mappedModel, Duration: time.Since(start)}, nil
	}
	maxAttempts := 5
	if cfg != nil {
		maxAttempts = cfg.Gateway.MaxSameAccountRetriesGemini + 1
	}
	var resp *http.Response
	var responseBody []byte
	var policy ErrorPolicyResult
	for attempt := 1; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-goog-api-key", apiKey)
		resp, err = s.httpUpstream.Do(req, proxyURL, account.ID, account.Concurrency)
		if err != nil {
			transportErr := s.handleUpstreamTransportError(ctx, c, account, err)
			var failoverErr *UpstreamFailoverError
			if action == "countTokens" && errors.As(transportErr, &failoverErr) {
				return estimateCountTokens()
			}
			return nil, transportErr
		}
		if resp.StatusCode < 400 {
			break
		}
		responseBody = s.readUpstreamErrorBody(resp)
		_ = resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(responseBody))
		policy = s.checkErrorPolicy(ctx, account, resp.StatusCode, responseBody, mappedModel)
		if policy != ErrorPolicyNone {
			break
		}
		retryable := resp.StatusCode == 429 || resp.StatusCode == 500 || resp.StatusCode == 502 ||
			resp.StatusCode == 503 || resp.StatusCode == 504 || resp.StatusCode == 529
		if !retryable {
			break
		}
		if attempt >= maxAttempts {
			if action == "countTokens" {
				_ = resp.Body.Close()
				return estimateCountTokens()
			}
			break
		}
		if resp.StatusCode == 429 && s.rateLimitService != nil {
			s.rateLimitService.HandleUpstreamError(ctx, account, resp.StatusCode, resp.Header, responseBody)
		}
		requestID := resp.Header.Get("x-request-id")
		if requestID == "" {
			requestID = resp.Header.Get("x-goog-request-id")
		}
		appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
			ProxyID: opsUpstreamProxyID(account), ProxyName: opsUpstreamProxyName(account),
			Platform: account.Platform, AccountID: account.ID, AccountName: account.Name,
			UpstreamStatusCode: resp.StatusCode, UpstreamRequestID: requestID, Kind: "retry",
			Message: sanitizeUpstreamErrorMessage(strings.TrimSpace(extractUpstreamErrorMessage(responseBody))),
			Detail:  s.getUpstreamErrorDetail(responseBody),
		})
		_ = resp.Body.Close()
		if !sleepAntigravityBackoffWithContext(ctx, attempt) {
			return nil, ctx.Err()
		}
	}
	defer func() { _ = resp.Body.Close() }()
	requestID := resp.Header.Get("x-request-id")
	if requestID == "" {
		requestID = resp.Header.Get("x-goog-request-id")
	}
	if requestID != "" {
		c.Header("x-request-id", requestID)
	}
	if resp.StatusCode >= 400 {
		message := sanitizeUpstreamErrorMessage(strings.TrimSpace(extractUpstreamErrorMessage(responseBody)))
		detail := s.getUpstreamErrorDetail(responseBody)
		setOpsUpstreamError(c, resp.StatusCode, message, detail)
		failover := policy == ErrorPolicyMatched || policy == ErrorPolicyTempUnscheduled
		if policy == ErrorPolicyNone || policy == ErrorPolicySkipped {
			failover = resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode == 429 || resp.StatusCode >= 500
		}
		if (policy == ErrorPolicyNone || policy == ErrorPolicyMatched) && s.rateLimitService != nil {
			s.rateLimitService.HandleUpstreamError(ctx, account, resp.StatusCode, resp.Header, responseBody)
		}
		projectConfigFailure := policy == ErrorPolicyNone && resp.StatusCode == http.StatusBadRequest &&
			isGoogleProjectConfigError(strings.ToLower(message))
		failover = failover || projectConfigFailure
		kind := "http_error"
		if failover {
			kind = "failover"
		}
		appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
			ProxyID: opsUpstreamProxyID(account), ProxyName: opsUpstreamProxyName(account),
			Platform: account.Platform, AccountID: account.ID, AccountName: account.Name,
			UpstreamStatusCode: resp.StatusCode, UpstreamRequestID: requestID,
			Kind: kind, Message: message, Detail: detail,
		})
		if failover {
			return nil, &UpstreamFailoverError{StatusCode: resp.StatusCode, ResponseBody: responseBody,
				RetryableOnSameAccount: projectConfigFailure || (account.IsPoolMode() && account.IsPoolModeRetryableStatus(resp.StatusCode))}
		}
		if policy == ErrorPolicySkipped && account.IsCustomErrorCodesEnabled() {
			return nil, s.writeGoogleError(c, http.StatusInternalServerError, "Upstream gateway error")
		}
		responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, compileResponseHeaderFilter(cfg))
		MarkResponseCommitted(c)
		c.Data(resp.StatusCode, "application/json", responseBody)
		return nil, fmt.Errorf("antigravity relay returned status %d: %s", resp.StatusCode, message)
	}
	responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, compileResponseHeaderFilter(cfg))
	usage := &ClaudeUsage{}
	var firstTokenMs *int
	clientDisconnect := false
	var forwardErr error
	observeJSONBody := func(payload []byte, delivered bool) {
		if !gjson.ValidBytes(payload) {
			return
		}
		observe := func(raw []byte) {
			if parsed := extractGeminiUsage(raw); parsed != nil {
				usage = parsed
			}
			upstreamResponseModelObserverFromContext(c).ObserveGemini(raw)
			if delivered {
				observeGeminiImageOutputs(c, raw)
			}
		}
		root := gjson.ParseBytes(payload)
		if root.IsArray() {
			root.ForEach(func(_, item gjson.Result) bool { observe([]byte(item.Raw)); return true })
		} else {
			observe(payload)
		}
	}
	responseReader := io.Reader(resp.Body)
	parseSSE := stream
	if stream && strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "application/json") {
		// Some relays return JSON for a streaming request, including large images.
		// Sniff without consuming bytes: a mislabeled SSE body still uses the SSE path.
		buffered := bufio.NewReader(resp.Body)
		responseReader = buffered
		for length := 1; length <= buffered.Size(); length++ {
			prefix, _ := buffered.Peek(length)
			if len(prefix) < length {
				break
			}
			first := prefix[length-1]
			if first == ' ' || first == '\t' || first == '\r' || first == '\n' {
				continue
			}
			parseSSE = first != '{' && first != '['
			break
		}
	}
	if parseSSE {
		c.Status(resp.StatusCode)
		c.Header("Content-Type", "text/event-stream; charset=utf-8")
		c.Header("Cache-Control", "no-cache")
		c.Header("Connection", "keep-alive")
		c.Header("X-Accel-Buffering", "no")
		flusher, ok := c.Writer.(http.Flusher)
		if !ok {
			return nil, errors.New("streaming not supported")
		}
		reader := newBoundedSSELineReader(responseReader, cfg)
		var best geminiResponseSignal
		var completion geminiStreamCompletion
		sawData := false
		fallback := &geminiSSEFallbackBody{}
		for {
			line, readErr := reader.ReadLineString()
			if len(line) > 0 && (readErr == nil || errors.Is(readErr, io.EOF)) {
				var deliveredPayload []byte
				trimmed := strings.TrimRight(line, "\r\n")
				if strings.HasPrefix(trimmed, "data:") {
					payload := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
					if payload == "[DONE]" {
						completion.done = true
					}
					if payload != "" && payload != "[DONE]" {
						raw := []byte(payload)
						sawData = true
						if signal, ok := detectGeminiResponseSignal(raw); ok && signal.Kind > best.Kind {
							best = signal
						}
						if gjson.ValidBytes(raw) {
							if parsedUsage := extractGeminiUsage(raw); parsedUsage != nil {
								usage = parsedUsage
							}
						} else {
							forwardErr = errors.New("invalid Gemini stream event")
						}
						completion.observe(raw)
						upstreamResponseModelObserverFromContext(c).ObserveGemini(raw)
						deliveredPayload = raw
						if firstTokenMs == nil {
							ms := int(time.Since(start).Milliseconds())
							firstTokenMs = &ms
						}
					}
				} else if !sawData {
					fallback.AddLine(trimmed)
				}
				MarkResponseCommitted(c)
				if _, writeErr := io.WriteString(c.Writer, line); writeErr != nil {
					clientDisconnect = true
					forwardErr = writeErr
					break
				}
				if deliveredPayload != nil {
					observeGeminiImageOutputs(c, deliveredPayload)
				}
				flusher.Flush()
			}
			if errors.Is(readErr, io.EOF) {
				break
			}
			if readErr != nil {
				forwardErr = readErr
				clientDisconnect = geminiStreamClientDisconnected(c, readErr)
				break
			}
		}
		// A supported relay can answer the streaming endpoint with a JSON body.
		// It has already been delivered; collect its actual images and usage too.
		if !sawData && !clientDisconnect && !fallback.Truncated() {
			observeJSONBody(fallback.Bytes(), true)
		}
		if forwardErr == nil && sawData && !completion.complete() {
			forwardErr = io.ErrUnexpectedEOF
		}
		if forwardErr != nil && !clientDisconnect && best.Kind < geminiSignalAbnormalStop {
			best = geminiResponseSignal{
				Kind: geminiSignalAbnormalStop, Reason: "INCOMPLETE_STREAM", Status: http.StatusBadGateway,
				Message: "Gemini upstream stream interrupted: " + sanitizeUpstreamErrorMessage(forwardErr.Error()),
			}
		}
		if !clientDisconnect || best.Kind != geminiSignalNone {
			s.finalizeGeminiSSESignal(c, account, true, requestID, best, sawData, fallback)
		}
	} else {
		responseBody, err := ReadUpstreamResponseBody(responseReader, cfg, c, openAITooLargeError)
		if err != nil {
			return nil, err
		}
		if signal, ok := detectGeminiResponseSignalInBody(responseBody); ok {
			s.markGeminiResponseSignal(c, account, signal, stream, requestID)
		} else if isGeminiEmptyResponseBody(responseBody) {
			s.markGeminiEmptyResponse(c, account, stream, requestID)
		}
		MarkResponseCommitted(c)
		c.Header("Content-Type", "application/json")
		c.Status(resp.StatusCode)
		_, forwardErr = c.Writer.Write(responseBody)
		clientDisconnect = forwardErr != nil
		observeJSONBody(responseBody, forwardErr == nil)
	}
	imageInputSize := s.extractImageInputSize(body)
	imageCount := observedGeminiImageOutputs(c)
	if forwardErr != nil && !usage.hasObservedTokens() && imageCount == 0 {
		return nil, forwardErr
	}
	return &ForwardResult{
		RequestID: requestID, UpstreamHeaders: resp.Header, Usage: *usage,
		Model: originalModel, UpstreamModel: mappedModel, Stream: stream,
		UpstreamResponseModel:         observedUpstreamResponseModel(c),
		UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
		Duration:                      time.Since(start), FirstTokenMs: firstTokenMs, ClientDisconnect: clientDisconnect,
		ReasoningEffort: extractGeminiReasoningEffortFromBody(body), ImageEndpoint: imageCount > 0 || isGeminiImageGenerationIntent(body, originalModel, mappedModel),
		ImageCount: imageCount, ImageSize: normalizeOpenAIImageSizeTier(imageInputSize), ImageInputSize: imageInputSize,
	}, forwardErr
}
