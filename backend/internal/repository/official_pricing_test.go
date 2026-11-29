package repository

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

type officialPriceTransport func(*http.Request) (*http.Response, error)

func (f officialPriceTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestOfficialPricingHTTPContract(t *testing.T) {
	for _, status := range []int{200, 304, 403, 500} {
		client := &pricingRemoteClient{httpClient: &http.Client{Transport: officialPriceTransport(func(r *http.Request) (*http.Response, error) {
			require.Equal(t, service.OpenAIOfficialPricingURL, r.URL.String())
			require.Equal(t, `"cached"`, r.Header.Get("If-None-Match"))
			return &http.Response{StatusCode: status, Header: http.Header{"Etag": {`"new"`}}, Body: io.NopCloser(strings.NewReader("# Pricing\n")), Request: r}, nil
		})}}
		doc, err := client.FetchOfficialPricing(context.Background(), `"cached"`)
		if status >= 400 {
			require.Error(t, err)
			continue
		}
		require.NoError(t, err)
		require.Equal(t, status == 304, doc.NotModified)
		require.Equal(t, `"new"`, doc.ETag)
		if status == 200 {
			require.Equal(t, "# Pricing\n", string(doc.Body))
		}
	}
}

func TestOfficialPricingHTTPRejectsRedirectsAndOversize(t *testing.T) {
	for _, location := range []string{"https://untrusted.example/pricing", "http://developers.openai.com/pricing", "https://developers.openai.com:8443/pricing", "https://user:password@developers.openai.com/pricing"} {
		calls := 0
		client := &pricingRemoteClient{httpClient: &http.Client{Transport: officialPriceTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: 302, Header: http.Header{"Location": {location}}, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
		})}}
		_, err := client.FetchOfficialPricing(context.Background(), "")
		require.Error(t, err)
		require.Equal(t, 1, calls, "must block before sending redirected request")
	}
	client := &pricingRemoteClient{httpClient: &http.Client{Transport: officialPriceTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(strings.Repeat("x", (2<<20)+1))), Request: r}, nil
	})}}
	_, err := client.FetchOfficialPricing(context.Background(), "")
	require.ErrorContains(t, err, "exceeds")
}
