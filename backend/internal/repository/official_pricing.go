package repository

import (
	"context"
	"fmt"
	"io"
	"net/http"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

func (c *pricingRemoteClientError) FetchOfficialPricing(context.Context, string) (service.OfficialPricingDocument, error) {
	return service.OfficialPricingDocument{}, c.err
}

func (c *pricingRemoteClient) FetchOfficialPricing(ctx context.Context, etag string) (service.OfficialPricingDocument, error) {
	// Copy the configured client so redirect restrictions do not alter shared clients.
	client := *c.httpClient
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return fmt.Errorf("too many official pricing redirects")
		}
		if req.URL.Scheme != "https" || req.URL.Host != "developers.openai.com" || req.URL.User != nil {
			return fmt.Errorf("official pricing redirected outside developers.openai.com")
		}
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, service.OpenAIOfficialPricingURL, nil)
	if err != nil {
		return service.OfficialPricingDocument{}, err
	}
	req.Header.Set("Accept", "text/markdown, text/plain")
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := client.Do(req)
	if err != nil {
		return service.OfficialPricingDocument{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotModified {
		return service.OfficialPricingDocument{NotModified: true, ETag: resp.Header.Get("ETag")}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return service.OfficialPricingDocument{}, fmt.Errorf("OpenAI official pricing: %w", &httpclient.HTTPStatusError{StatusCode: resp.StatusCode})
	}
	const maxDocumentBytes = 2 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDocumentBytes+1))
	if err != nil {
		return service.OfficialPricingDocument{}, err
	}
	if len(body) > maxDocumentBytes {
		return service.OfficialPricingDocument{}, fmt.Errorf("OpenAI official pricing document exceeds 2 MiB")
	}
	return service.OfficialPricingDocument{Body: body, ETag: resp.Header.Get("ETag")}, nil
}
