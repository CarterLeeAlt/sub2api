//go:build unit

package handler

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Run the real Images handler, scheduler, parser and forwarding service over
// HTTP with fixture authentication, an account repository and a local upstream.
type nativeImageRouteUpstream struct {
	service.HTTPUpstream
	target *url.URL
	client *http.Client
}

func (u *nativeImageRouteUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	forwarded := req.Clone(req.Context())
	forwarded.URL.Scheme = u.target.Scheme
	forwarded.URL.Host = u.target.Host
	return u.client.Do(forwarded)
}

func newNativeImageRoute(t *testing.T, delay time.Duration, status int) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	var calls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		require.Equal(t, http.MethodPost, r.Method)
		switch r.URL.Path {
		case "/v1/images/generations":
			body, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.Equal(t, "gpt-image-1", gjson.GetBytes(body, "model").String())
		case "/v1/images/edits":
			require.NoError(t, r.ParseMultipartForm(1<<20))
			defer func() {
				if r.MultipartForm != nil {
					_ = r.MultipartForm.RemoveAll()
				}
			}()
			require.Equal(t, "gpt-image-1", r.FormValue("model"))
			part, header, err := r.FormFile("image")
			require.NoError(t, err)
			require.Equal(t, "image/png", header.Header.Get("Content-Type"))
			_ = part.Close()
		default:
			t.Errorf("unexpected upstream path: %s", r.URL.Path)
		}
		time.Sleep(delay)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status == http.StatusOK {
			_, _ = io.WriteString(w, `{"created":1710000000,"data":[{"b64_json":"aW1hZ2U="}]}`)
		} else {
			_, _ = io.WriteString(w, `{"error":{"type":"invalid_request_error","code":"native_route_rejected","message":"delayed image rejection"}}`)
		}
	}))
	t.Cleanup(upstream.Close)
	handler := nativeImageTestGateway(t, upstream, nil)
	router := gin.New()
	router.Use(nativeImageTestIdentity)
	router.POST("/v1/images/generations", handler.Images)
	router.POST("/v1/images/edits", handler.Images)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	return server, &calls
}

func nativeImageTestGateway(t *testing.T, upstream *httptest.Server, logs service.UsageLogRepository) *OpenAIGatewayHandler {
	t.Helper()
	target, err := url.Parse(upstream.URL)
	require.NoError(t, err)
	cfg := &config.Config{RunMode: config.RunModeSimple}
	cfg.Gateway.ImageNonstreamKeepaliveInterval = 1
	repo := openAIImagesFailoverAccountRepo{accounts: []service.Account{{ID: 1, Name: "fixture", Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true, Credentials: map[string]any{"api_key": "fixture-key", "base_url": "https://fixture.example/v1"}}}}
	transport := &nativeImageRouteUpstream{target: target, client: upstream.Client()}
	deferred := service.NewDeferredService(repo, nil, time.Minute)
	gateway := service.NewOpenAIGatewayService(repo, logs, nil, nil, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil), nil, nil, transport, deferred, nil, nil, nil, nil, nil, nil, nil)
	if logs != nil {
		gateway.SetImageTaskUsageRepository(&imageTaskReceiptRepository{logs: logs, applied: make(map[string]bool)})
	}
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	return NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing, service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
}

func nativeImageTestIdentity(c *gin.Context) {
	groupID := int64(1)
	price := 0.25
	group := &service.Group{ID: groupID, Platform: service.PlatformOpenAI, AllowImageGeneration: true, ImageCountBilling: true, ImagePrice2K: &price, RateMultiplier: 1}
	c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 1, UserID: 1, GroupID: &groupID, Group: group, User: &service.User{ID: 1}})
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 1})
}

type rejectedImageUpload struct{}

func (rejectedImageUpload) Save(context.Context, string, string, []byte) (string, error) {
	return "", errors.New("upload failed")
}

func TestAsyncImageLedgerMatchesPollResult(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.Equal(t, "gpt-image-2.6-sunburst", gjson.GetBytes(body, "model").String())
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"b64_json":"AA=="}],"usage":{"input_tokens":4,"output_tokens":8}}`)
	}))
	t.Cleanup(upstream.Close)
	for _, tc := range []struct {
		name    string
		storage service.ImageStorage
		status  string
		count   int
	}{
		{"delivered", noopImageStorage{}, service.ImageTaskStatusCompleted, 1},
		{"storage_failed", rejectedImageUpload{}, service.ImageTaskStatusFailed, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := &openAIWSUsageHandlerUsageLogRepoStub{created: make(chan *service.UsageLog, 2)}
			store := &asyncImageMemoryStore{tasks: make(map[string]*service.ImageTaskRecord)}
			tasks := service.NewImageTaskServiceWithUploader(store, service.NewImageResultUploader(tc.storage, "images/", 0, nil), time.Hour, time.Minute)
			completions := newImageCompletionMemory()
			tasks.SetCompletionRepository(completions)
			gateway := nativeImageTestGateway(t, upstream, logs)
			h := NewAsyncImageHandler(tasks, gateway)
			settlement := service.NewImageTaskSettlementService(completions, gateway.gatewayService, gateway.apiKeyService)
			settlement.Start()
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				require.NoError(t, settlement.Stop(ctx))
			})
			h.SetSettlementService(settlement)
			router := gin.New()
			router.Use(nativeImageTestIdentity)
			router.POST("/v1/images/generations/async", h.Submit)
			router.POST("/v1/images/edits/async", h.Submit)
			router.GET("/v1/images/tasks/:task_id", h.Get)
			for _, path := range []string{"/v1/images/generations/async", "/v1/images/edits/async"} {
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"prompt":"draw","stream":true}`))
				req.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()
				router.ServeHTTP(response, req)
				require.Equal(t, http.StatusBadRequest, response.Code)
				require.Equal(t, "model is required", gjson.Get(response.Body.String(), "error.message").String())
			}
			require.Empty(t, store.tasks)
			req := httptest.NewRequest(http.MethodPost, "/v1/images/generations/async", strings.NewReader(`{"model":"gpt-image-2.6-sunburst","prompt":"draw","n":3}`))
			req.Header.Set("Content-Type", "application/json")
			accepted := httptest.NewRecorder()
			router.ServeHTTP(accepted, req)
			require.Equal(t, 202, accepted.Code)
			select {
			case log := <-logs.created:
				require.Equal(t, "gpt-image-2.6-sunburst", log.Model)
				require.Equal(t, tc.count, log.ImageCount)
				require.Equal(t, 4, log.InputTokens)
				require.Equal(t, 8, log.OutputTokens)
				require.Equal(t, 0.25*float64(tc.count), log.ActualCost)
			case <-time.After(5 * time.Second):
				t.Fatal("no usage row after completing image task")
			}
			for range 2 {
				poll := httptest.NewRecorder()
				router.ServeHTTP(poll, httptest.NewRequest(http.MethodGet, gjson.Get(accepted.Body.String(), "poll_url").String(), nil))
				require.Equal(t, tc.status, gjson.Get(poll.Body.String(), "status").String())
				require.Equal(t, tc.count, len(gjson.Get(poll.Body.String(), "result.data").Array()))
			}
			require.Empty(t, logs.created)
		})
	}
}

func openAIImageTestPNG(t *testing.T) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+aZ1sAAAAASUVORK5CYII=")
	require.NoError(t, err)
	return data
}

func nativeImageRequest(t *testing.T, endpoint string, native bool) *http.Request {
	t.Helper()
	var body bytes.Buffer
	contentType := "application/json"
	if strings.HasSuffix(endpoint, "/edits") {
		writer := multipart.NewWriter(&body)
		require.NoError(t, writer.WriteField("model", "gpt-image-1"))
		require.NoError(t, writer.WriteField("prompt", "edit fixture"))
		part, err := writer.CreateFormFile("image", "input.png")
		require.NoError(t, err)
		_, err = part.Write(openAIImageTestPNG(t))
		require.NoError(t, err)
		require.NoError(t, writer.Close())
		contentType = writer.FormDataContentType()
	} else {
		_, _ = body.WriteString(`{"model":"gpt-image-1","prompt":"fixture"}`)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, endpoint, &body)
	require.NoError(t, err)
	req.Header.Set("Content-Type", contentType)
	if native {
		req.Header.Set("X-Codex-Image-Turn-Id", "fixture-turn")
	}
	return req
}

func TestImagesRouteRejectsInvalidMultipartImageUploads(t *testing.T) {
	gateway, calls := newNativeImageRoute(t, 0, http.StatusOK)
	for _, tc := range []struct {
		field string
		data  string
		want  string
	}{
		{field: "image", want: "is empty"},
		{field: "image[]", data: "this is text", want: "unsupported image format"},
		{field: "mask", want: "is empty"},
		{field: "markup", data: "this is text", want: "unsupported image format"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			var body bytes.Buffer
			form := multipart.NewWriter(&body)
			require.NoError(t, form.WriteField("model", "gpt-image-1"))
			require.NoError(t, form.WriteField("prompt", "edit fixture"))
			if tc.field == "mask" || tc.field == "markup" {
				image, err := form.CreateFormFile("image", "source.png")
				require.NoError(t, err)
				_, err = image.Write(openAIImageTestPNG(t))
				require.NoError(t, err)
			}
			part, err := form.CreateFormFile(tc.field, "bad.png")
			require.NoError(t, err)
			_, err = io.WriteString(part, tc.data)
			require.NoError(t, err)
			require.NoError(t, form.Close())

			resp, err := gateway.Client().Post(gateway.URL+"/v1/images/edits", form.FormDataContentType(), &body)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			payload, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(payload))
			require.Equal(t, "invalid_request_error", gjson.GetBytes(payload, "error.type").String())
			message := gjson.GetBytes(payload, "error.message").String()
			require.Contains(t, message, fmt.Sprintf("multipart field %q", tc.field))
			require.Contains(t, message, "bad.png")
			require.Contains(t, message, tc.want)
			require.Zero(t, calls.Load())
		})
	}
}

func TestNativeImagesRoutesDelayedResponse(t *testing.T) {
	for _, path := range []string{"/v1/images/generations", "/v1/images/edits"} {
		for _, status := range []int{http.StatusBadRequest, http.StatusOK} {
			t.Run(fmt.Sprintf("%s/%d", path, status), func(t *testing.T) {
				gateway, calls := newNativeImageRoute(t, 1200*time.Millisecond, status)
				target, err := url.Parse(gateway.URL)
				require.NoError(t, err)
				proxy := httputil.NewSingleHostReverseProxy(target)
				baseTransport, ok := http.DefaultTransport.(*http.Transport)
				require.True(t, ok)
				transport := baseTransport.Clone()
				transport.ResponseHeaderTimeout = 3 * time.Second
				defer transport.CloseIdleConnections()
				proxy.Transport = transport
				downstream := httptest.NewServer(proxy)
				defer downstream.Close()
				started := time.Now()
				resp, err := downstream.Client().Do(nativeImageRequest(t, downstream.URL+path, true))
				require.NoError(t, err)
				defer func() { _ = resp.Body.Close() }()
				require.GreaterOrEqual(t, time.Since(started), 1200*time.Millisecond, "no heartbeat may commit early headers")
				body, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				require.Equal(t, status, resp.StatusCode, string(body))
				require.EqualValues(t, 1, calls.Load())
				require.True(t, gjson.ValidBytes(body), string(body))
				require.NotContains(t, string(body), "event:")
				if status == http.StatusOK {
					require.EqualValues(t, 1710000000, gjson.GetBytes(body, "created").Int())
					require.Equal(t, "aW1hZ2U=", gjson.GetBytes(body, "data.0.b64_json").String())
				} else {
					require.Equal(t, "native_route_rejected", gjson.GetBytes(body, "error.code").String())
					require.Equal(t, "delayed image rejection", gjson.GetBytes(body, "error.message").String())
				}
			})
		}
	}
}

// This is a real HTTP proxy header deadline. Native clients intentionally get
// no heartbeat: a deadline below image latency fails, while a sufficiently long
// deadline is covered above. Ordinary clients retain their heartbeat behavior.
func TestNativeImagesRoutesProxyTimeout(t *testing.T) {
	for _, path := range []string{"/v1/images/generations", "/v1/images/edits"} {
		for _, native := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/native=%t", path, native), func(t *testing.T) {
				gateway, calls := newNativeImageRoute(t, 1600*time.Millisecond, http.StatusOK)
				target, err := url.Parse(gateway.URL)
				require.NoError(t, err)
				proxy := httputil.NewSingleHostReverseProxy(target)
				baseTransport, ok := http.DefaultTransport.(*http.Transport)
				require.True(t, ok)
				transport := baseTransport.Clone()
				transport.ResponseHeaderTimeout = 1300 * time.Millisecond
				defer transport.CloseIdleConnections()
				proxy.Transport = transport
				proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(http.StatusGatewayTimeout) }
				downstream := httptest.NewServer(proxy)
				defer downstream.Close()
				resp, err := downstream.Client().Do(nativeImageRequest(t, downstream.URL+path, native))
				require.NoError(t, err)
				defer func() { _ = resp.Body.Close() }()
				body, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				if native {
					require.Equal(t, http.StatusGatewayTimeout, resp.StatusCode)
				} else {
					require.Equal(t, http.StatusOK, resp.StatusCode)
					require.Equal(t, "aW1hZ2U=", gjson.GetBytes(body, "data.0.b64_json").String())
				}
				require.EqualValues(t, 1, calls.Load())
			})
		}
	}
}
