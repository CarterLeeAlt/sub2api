package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

type AsyncImageHandler struct {
	tasks      *service.ImageTaskService
	openAI     *OpenAIGatewayHandler
	execute    func(platform string, c *gin.Context)
	settlement *service.ImageTaskSettlementService
	mu         sync.Mutex
	stopping   bool
	jobs       map[*asyncImageJob]struct{}
	idle       chan struct{}
}

type asyncImageJob struct {
	id     string
	cancel context.CancelFunc
}

func (h *AsyncImageHandler) SetSettlementService(s *service.ImageTaskSettlementService) {
	h.settlement = s
}

func (h *AsyncImageHandler) register(job *asyncImageJob) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopping {
		return false
	}
	if len(h.jobs) == 0 {
		h.idle = make(chan struct{})
	}
	if h.jobs == nil {
		h.jobs = make(map[*asyncImageJob]struct{})
	}
	h.jobs[job] = struct{}{}
	return true
}

func (h *AsyncImageHandler) unregister(job *asyncImageJob) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.jobs, job)
	if len(h.jobs) == 0 {
		close(h.idle)
	}
}

// Stop interrupts accepted jobs. Completion commits and interruption commits
// race in durable storage; a completed result can never be overwritten.
func (h *AsyncImageHandler) Stop(ctx context.Context) error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	h.stopping = true
	idle := h.idle
	var ids []string
	for job := range h.jobs {
		job.cancel()
		if job.id != "" {
			ids = append(ids, job.id)
		}
	}
	h.mu.Unlock()
	var failures []error
	for _, id := range ids {
		if err := h.tasks.Fail(ctx, id, http.StatusServiceUnavailable, imageTaskErrorPayload("interrupted_error", "image generation was interrupted by a server restart")); err != nil {
			failures = append(failures, err)
		}
	}
	if idle != nil {
		select {
		case <-idle:
		case <-ctx.Done():
			failures = append(failures, ctx.Err())
		}
	}
	return errors.Join(failures...)
}

func NewAsyncImageHandler(tasks *service.ImageTaskService, openAI *OpenAIGatewayHandler) *AsyncImageHandler {
	h := &AsyncImageHandler{tasks: tasks, openAI: openAI}
	h.execute = h.executeWithGateway
	return h
}

// Existing tasks stay readable after an administrator disables new submissions.
func (h *AsyncImageHandler) pollable() bool {
	return h != nil && h.tasks != nil && h.tasks.Pollable()
}

// Submit accepts the same payload as the synchronous Images endpoint and
// returns before the upstream image generation begins.
func (h *AsyncImageHandler) Submit(c *gin.Context) {
	var tasks *service.ImageTaskService
	if h != nil {
		tasks = h.tasks
	}
	uploader, enabled := tasks.SubmissionStorage()
	if !enabled {
		imageTaskJSONError(c, http.StatusNotFound, "not_found_error", "async image tasks are not enabled")
		return
	}
	apiKey, ok := middleware2.GetAPIKeyFromContext(c)
	if !ok || apiKey == nil || apiKey.UserID <= 0 || apiKey.ID <= 0 {
		imageTaskError(c, service.ErrImageTaskForbidden)
		return
	}
	platform := ""
	if apiKey.Group != nil {
		platform = apiKey.Group.Platform
	}
	if platform != service.PlatformOpenAI && platform != service.PlatformGrok {
		imageTaskJSONError(c, http.StatusNotFound, "not_found_error", "Images API is not supported for this platform")
		return
	}
	if !service.GroupAllowsImageGeneration(apiKey.Group) {
		imageTaskJSONError(c, http.StatusForbidden, "permission_error", service.ImageGenerationPermissionMessage())
		return
	}
	if h == nil || h.tasks == nil || h.execute == nil {
		imageTaskError(c, service.ErrImageTaskUnavailable)
		return
	}

	body, err := pkghttputil.ReadRequestBodyWithPrealloc(c.Request)
	if err != nil {
		bodyLog := requestLogger(c, "handler.image_task.create")
		if handleRequestBodyReadError(c, bodyLog, err) {
			return
		}
		status, message := requestBodyReadFailure(bodyLog, c.Request, err)
		imageTaskJSONError(c, status, "invalid_request_error", message)
		return
	}
	if len(body) == 0 {
		imageTaskJSONError(c, http.StatusBadRequest, "invalid_request_error", "Request body is empty")
		return
	}
	if err := h.validateRequest(c, platform, body); err != nil {
		imageTaskJSONError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	if asyncImageRequestStreams(c.GetHeader("Content-Type"), body) {
		imageTaskJSONError(c, http.StatusBadRequest, "invalid_request_error", "streaming image requests cannot be submitted as asynchronous tasks")
		return
	}
	if !h.checkSecurityAuditBeforeSubmit(c, apiKey, platform, body) {
		return
	}

	taskCtx, recorder, cancel, err := newAsyncImageContext(c, body, h.tasks.ExecutionTimeout())
	if err != nil {
		if !middleware2.RejectRequestBodyMemoryOverload(c, err) {
			imageTaskError(c, service.ErrImageTaskUnavailable)
		}
		return
	}
	executionCtx, stopExecution := context.WithCancel(taskCtx.Request.Context())
	taskCtx.Request = taskCtx.Request.WithContext(executionCtx)
	job := &asyncImageJob{cancel: stopExecution}
	if !h.register(job) {
		stopExecution()
		cancel()
		imageTaskJSONError(c, http.StatusServiceUnavailable, "server_shutting_down", "server is shutting down")
		return
	}
	launched := false
	defer func() {
		if !launched {
			h.unregister(job)
			stopExecution()
			cancel()
		}
	}()
	task, err := h.tasks.Create(c.Request.Context(), service.ImageTaskOwner{UserID: apiKey.UserID, APIKeyID: apiKey.ID})
	if err != nil {
		cancel()
		imageTaskError(c, err)
		return
	}
	h.mu.Lock()
	job.id = task.ID
	stopping := h.stopping
	h.mu.Unlock()
	if stopping {
		h.failTask(task.ID, http.StatusServiceUnavailable, imageTaskErrorPayload("interrupted_error", "image generation was interrupted by a server restart"))
		imageTaskJSONError(c, http.StatusServiceUnavailable, "server_shutting_down", "server is shutting down")
		return
	}

	pollURL := imageTaskPollURL(c.Request.URL.Path, task.ID)
	c.Header("Cache-Control", "no-store")
	c.Header("Location", pollURL)
	c.Header("Retry-After", "3")
	c.JSON(http.StatusAccepted, gin.H{
		"id":         task.ID,
		"task_id":    task.TaskID,
		"object":     task.Object,
		"status":     task.Status,
		"created_at": task.CreatedAt,
		"expires_at": task.ExpiresAt,
		"poll_url":   pollURL,
	})

	launched = true
	go func() {
		defer h.unregister(job)
		defer stopExecution()
		h.run(task.ID, platform, taskCtx, recorder, cancel, uploader)
	}()
}

func (h *AsyncImageHandler) checkSecurityAuditBeforeSubmit(c *gin.Context, apiKey *service.APIKey, platform string, body []byte) bool {
	if h == nil || h.openAI == nil {
		return true
	}
	subject, ok := middleware2.GetAuthSubjectFromContext(c)
	if !ok {
		imageTaskJSONError(c, http.StatusInternalServerError, "api_error", "User context not found")
		return false
	}
	model := ""
	moderationBody := body
	if platform == service.PlatformGrok {
		parsed := service.ParseGrokMediaRequest(c.GetHeader("Content-Type"), body)
		model, moderationBody = parsed.Model, parsed.ModerationBody()
	} else if h.openAI.gatewayService != nil {
		parsed, err := h.openAI.gatewayService.ParseOpenAIImagesRequest(c, body)
		if err != nil {
			imageTaskJSONError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
			return false
		}
		model, moderationBody = parsed.Model, parsed.ModerationBody()
	}
	if len(moderationBody) == 0 {
		c.Set(securityAuditCompletedContextKey, true)
		return true
	}
	reqLog := requestLogger(c, "handler.async_image.security_audit",
		zap.Int64("user_id", subject.UserID), zap.Int64("api_key_id", apiKey.ID), zap.String("model", model))
	decision := h.openAI.checkSecurityAudit(c, reqLog, apiKey, subject, service.ContentModerationProtocolOpenAIImages, model, moderationBody)
	if decision != nil && !decision.AllowNextStage {
		h.openAI.openAISecurityAuditError(c, decision)
		return false
	}
	return true
}

func (h *AsyncImageHandler) Get(c *gin.Context) {
	// Polling deliberately does not require the feature to be enabled, only that
	// the task store is reachable. Turning the switch off in the admin UI must not
	// strand tasks that were already accepted and remain in the task stores.
	if !h.pollable() {
		imageTaskJSONError(c, http.StatusNotFound, "not_found_error", "async image tasks are not enabled")
		return
	}
	apiKey, ok := middleware2.GetAPIKeyFromContext(c)
	if !ok || apiKey == nil || apiKey.UserID <= 0 || apiKey.ID <= 0 {
		imageTaskError(c, service.ErrImageTaskForbidden)
		return
	}
	task, err := h.tasks.Get(c.Request.Context(), service.ImageTaskOwner{UserID: apiKey.UserID, APIKeyID: apiKey.ID}, c.Param("task_id"))
	if err != nil {
		imageTaskError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	if task.Status == service.ImageTaskStatusProcessing {
		c.Header("Retry-After", "3")
	}
	c.JSON(http.StatusOK, task)
}

func (h *AsyncImageHandler) validateRequest(c *gin.Context, platform string, body []byte) error {
	if h.openAI == nil || h.openAI.gatewayService == nil {
		return nil
	}
	if platform == service.PlatformGrok {
		parsed := service.ParseGrokMediaRequest(c.GetHeader("Content-Type"), body)
		if strings.TrimSpace(parsed.Model) == "" {
			return errors.New("model is required")
		}
		return nil
	}
	parsed, err := h.openAI.gatewayService.ParseOpenAIImagesRequest(c, body)
	if err != nil {
		return err
	}
	if parsed.Stream {
		return errors.New("streaming image requests cannot be submitted as asynchronous tasks")
	}
	return nil
}

func (h *AsyncImageHandler) executeWithGateway(platform string, c *gin.Context) {
	if h.openAI == nil {
		imageTaskJSONError(c, http.StatusServiceUnavailable, "api_error", "image gateway is unavailable")
		return
	}
	if platform == service.PlatformGrok {
		h.openAI.GrokImages(c)
		return
	}
	h.openAI.Images(c)
}

const asyncImageDeliveryKey = "async_image_delivery"

func getAsyncImageDelivery(c *gin.Context) (func(*service.OpenAIRecordUsageInput) bool, bool) {
	value, exists := c.Get(asyncImageDeliveryKey)
	if !exists {
		return nil, false
	}
	deliver, ok := value.(func(*service.OpenAIRecordUsageInput) bool)
	if !ok {
		panic("invalid asynchronous image delivery callback")
	}
	return deliver, true
}

func (h *AsyncImageHandler) run(taskID, platform string, taskCtx *gin.Context, recorder *httptest.ResponseRecorder, cancel context.CancelFunc, uploader *service.ImageResultUploader) {
	defer cancel()
	defer func() {
		if recovered := recover(); recovered != nil {
			logger.L().Error("image_task.execution_panicked", zap.String("task_id", taskID), zap.Any("panic", recovered))
			h.failTask(taskID, http.StatusInternalServerError, imageTaskErrorPayload("api_error", "image generation task panicked"))
		}
	}()

	var once sync.Once
	var delivered bool
	deliver := func(input *service.OpenAIRecordUsageInput) bool {
		once.Do(func() { delivered = h.finishResponse(taskID, taskCtx, recorder, uploader, input) })
		return delivered
	}
	taskCtx.Set(asyncImageDeliveryKey, deliver)
	h.execute(platform, taskCtx)
	deliver(nil)
}

func (h *AsyncImageHandler) finishResponse(taskID string, taskCtx *gin.Context, recorder *httptest.ResponseRecorder, uploader *service.ImageResultUploader, input *service.OpenAIRecordUsageInput) bool {
	body := bytes.TrimSpace(recorder.Body.Bytes())
	if err := taskCtx.Request.Context().Err(); err != nil && input == nil {
		h.failTask(taskID, http.StatusServiceUnavailable, imageTaskErrorPayload("interrupted_error", "image generation task was interrupted"))
		return false
	}
	statusCode := recorder.Code
	if statusCode == 0 {
		statusCode = http.StatusOK
	}
	if input != nil || (statusCode >= http.StatusOK && statusCode < http.StatusMultipleChoices) {
		if input == nil && (len(body) == 0 || !json.Valid(body)) {
			h.failTask(taskID, http.StatusBadGateway, imageTaskErrorPayload("api_error", "upstream returned an invalid image response"))
			return false
		}
		var prepare func(context.Context, bool) (*service.ImageTaskUsage, error)
		if input != nil {
			h.settlement.RetainReservation(taskID, service.InflightReservationFromContext(taskCtx.Request.Context()))
			if input.PricingAt.IsZero() {
				input.PricingAt = time.Now()
			}
			prepare = func(ctx context.Context, success bool) (*service.ImageTaskUsage, error) {
				return h.openAI.gatewayService.PrepareImageTaskUsage(ctx, taskID, input, success)
			}
		}
		delivered, err := h.tasks.DeliverWithUsage(taskCtx.Request.Context(), taskID, statusCode, json.RawMessage(body), uploader, prepare)
		if err != nil {
			logger.L().Error("image_task.complete_store_failed", zap.String("task_id", taskID), zap.Error(err))
			h.failTask(taskID, http.StatusServiceUnavailable, imageTaskErrorPayload("api_error", "failed to persist image result and settlement"))
			var uncertain *service.ImageTaskCommitError
			var failure *service.ImageTaskCompletion
			if errors.As(err, &uncertain) {
				failure = uncertain.Failed
			}
			h.settlement.ReconcileReservation(taskID, failure)
		} else if input != nil && h.settlement != nil {
			h.settlement.PublishReservation(taskID)
		}
		return delivered
	}
	h.failTask(taskID, statusCode, extractImageTaskError(body))
	return false
}

func (h *AsyncImageHandler) failTask(taskID string, statusCode int, taskErr json.RawMessage) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := h.tasks.Fail(ctx, taskID, statusCode, taskErr); err != nil {
		logger.L().Error("image_task.failure_store_failed", zap.String("task_id", taskID), zap.Error(err))
	}
}

func newAsyncImageContext(c *gin.Context, body []byte, timeoutDuration time.Duration) (*gin.Context, *httptest.ResponseRecorder, context.CancelFunc, error) {
	// The task keeps body after Submit returns and the ingress reservation is
	// released, so it holds the body, and whatever it buffers, on its own one.
	retained, releaseBody, err := pkghttputil.DetachRequestBodyMemory(c.Request.Context(), int64(len(body)))
	if err != nil {
		return nil, nil, nil, err
	}
	base := context.WithoutCancel(retained)
	executionCtx, cancelExecution := context.WithTimeout(base, timeoutDuration)
	executionCtx = pkghttputil.WithUpstreamCancellation(executionCtx)
	cancel := func() {
		cancelExecution()
		releaseBody()
	}
	request := c.Request.Clone(executionCtx)
	request.Body = pkghttputil.NewPrereadBody(body)
	request.GetBody = func() (io.ReadCloser, error) {
		return pkghttputil.NewPrereadBody(body), nil
	}
	request.ContentLength = int64(len(body))
	request.URL.Path = strings.TrimSuffix(request.URL.Path, "/async")

	taskCtx := c.Copy()
	recorder := httptest.NewRecorder()
	recorderCtx, _ := gin.CreateTestContext(recorder)
	taskCtx.Writer = recorderCtx.Writer
	taskCtx.Request = request
	return taskCtx, recorder, cancel, nil
}

func asyncImageRequestStreams(contentType string, body []byte) bool {
	if isMultipartImagesContentType(contentType) {
		return false
	}
	var envelope struct {
		Stream bool `json:"stream"`
	}
	return json.Unmarshal(body, &envelope) == nil && envelope.Stream
}

func imageTaskPollURL(submitPath, taskID string) string {
	if strings.HasPrefix(submitPath, "/v1/") {
		return "/v1/images/tasks/" + taskID
	}
	return "/images/tasks/" + taskID
}

func extractImageTaskError(body []byte) json.RawMessage {
	if json.Valid(body) {
		var envelope struct {
			Error json.RawMessage `json:"error"`
		}
		if json.Unmarshal(body, &envelope) == nil && len(envelope.Error) > 0 && json.Valid(envelope.Error) {
			return envelope.Error
		}
		return json.RawMessage(body)
	}
	return imageTaskErrorPayload("api_error", "image generation failed")
}

func imageTaskErrorPayload(errorType, message string) json.RawMessage {
	data, _ := json.Marshal(gin.H{"type": errorType, "message": message})
	return data
}

func imageTaskError(c *gin.Context, err error) {
	status := infraerrors.Code(err)
	code := infraerrors.Reason(err)
	message := infraerrors.Message(err)
	if status <= 0 {
		status = http.StatusInternalServerError
	}
	if strings.TrimSpace(code) == "" {
		code = "IMAGE_TASK_ERROR"
	}
	imageTaskJSONError(c, status, code, message)
}

func imageTaskJSONError(c *gin.Context, status int, code, message string) {
	c.Header("Cache-Control", "no-store")
	c.JSON(status, gin.H{"error": gin.H{"type": code, "code": code, "message": message}})
}
