//go:build unit

package service

import (
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
)

// pathResponseUpstream returns fixture responses by URL path and records requests.
type pathResponseUpstream struct {
	mu        sync.Mutex
	responses map[string]pathResponse
	requests  []*http.Request
}

type pathResponse struct {
	status int
	body   string
}

func (u *pathResponseUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	u.mu.Lock()
	u.requests = append(u.requests, req)
	u.mu.Unlock()
	resp, ok := u.responses[req.URL.Path]
	if !ok {
		resp = pathResponse{status: http.StatusNotFound, body: `{"error":"not found"}`}
	}
	return &http.Response{
		StatusCode: resp.status, Body: io.NopCloser(strings.NewReader(resp.body)),
		Header: make(http.Header), Request: req,
	}, nil
}

func (u *pathResponseUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, concurrency)
}
