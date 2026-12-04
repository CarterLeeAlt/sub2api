package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
	"github.com/Wei-Shaw/sub2api/resources"
	"github.com/stretchr/testify/require"
)

func TestPricingFollowsUpstreamAndRestartsOffline(t *testing.T) {
	cfg := &config.Config{Pricing: config.PricingConfig{
		DataDir: t.TempDir(), RemoteURL: "https://example.com/prices.json",
		HashURL: "https://example.com/prices.sha256", HashCheckIntervalMinutes: 10,
	}}
	synctest.Test(t, func(t *testing.T) {
		remote := &stubPricingRemoteClient{body: hotReloadCatalogJSON}
		remote.hash = fmt.Sprintf("%x", sha256.Sum256([]byte(remote.body)))
		svc := NewPricingService(cfg, remote)
		require.NoError(t, svc.Initialize())
		defer svc.Stop()
		synctest.Wait()
		require.Equal(t, 1e-6, svc.GetIdentifiedModelPricing("remote-model").InputCostPerToken)

		remote.body = `{` + hotReloadModelJSON("remote-model", 3e-6, 6e-6) + `}`
		remote.hash = fmt.Sprintf("%x", sha256.Sum256([]byte(remote.body)))
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		require.Equal(t, 3e-6, svc.GetIdentifiedModelPricing("remote-model").InputCostPerToken)
		require.Equal(t, 2, remote.downloads)
	})

	offline := &failingHashRemoteClient{}
	restarted := NewPricingService(cfg, offline)
	require.NoError(t, restarted.Initialize())
	require.Eventually(t, func() bool {
		hashCalls, _ := offline.counts()
		return hashCalls == 1
	}, time.Second, time.Millisecond)
	restarted.Stop()
	require.Equal(t, 3e-6, restarted.GetIdentifiedModelPricing("remote-model").InputCostPerToken)
	hashCalls, downloads := offline.counts()
	require.Equal(t, 1, hashCalls)
	require.Zero(t, downloads)
}

type pricingProbeTestRemote struct {
	stubPricingRemoteClient
	hashErr   error
	hashCalls int
	bodyErr   error
}

func (c *pricingProbeTestRemote) FetchHashText(ctx context.Context, url string) (string, error) {
	c.hashCalls++
	if c.hashErr != nil {
		return "", c.hashErr
	}
	return c.stubPricingRemoteClient.FetchHashText(ctx, url)
}

func (c *pricingProbeTestRemote) FetchPricingJSON(ctx context.Context, url string) ([]byte, error) {
	if c.bodyErr != nil {
		c.downloads++
		return nil, c.bodyErr
	}
	return c.stubPricingRemoteClient.FetchPricingJSON(ctx, url)
}

func TestPricingCatalogProbeWithoutHashKeepsManualDownloadAvailable(t *testing.T) {
	now := time.Now()
	remote := &pricingProbeTestRemote{bodyErr: context.DeadlineExceeded}
	svc := NewPricingService(&config.Config{Pricing: config.PricingConfig{
		DataDir: t.TempDir(), RemoteURL: "https://example.com/prices.json",
	}}, remote)
	svc.egress.now = func() time.Time { return now }
	require.NoError(t, svc.syncWithRemote())
	require.NoError(t, svc.syncWithRemote())
	require.Equal(t, 1, remote.downloads)
	require.ErrorIs(t, svc.ForceUpdate(), remote.bodyErr)
	require.Equal(t, 2, remote.downloads)
	now = now.Add(10 * time.Minute)
	remote.bodyErr = nil
	remote.body = hotReloadCatalogJSON
	require.NoError(t, svc.syncWithRemote())
	require.Equal(t, 3, remote.downloads)
	require.Zero(t, remote.hashCalls)
	require.Empty(t, svc.egress.exits)
	require.InDelta(t, 1e-6, svc.GetIdentifiedModelPricing("remote-model").InputCostPerToken, 1e-12)
}

func TestPricingHashProbeKeepsCatalogAndUsesTenMinuteSchedule(t *testing.T) {
	dir := t.TempDir()
	logs, restore := captureStructuredLog(t)
	defer restore()
	synctest.Test(t, func(t *testing.T) {
		cfg := &config.Config{Pricing: config.PricingConfig{
			DataDir: dir, RemoteURL: "https://example.com/prices.json",
			HashURL: "https://example.com/prices.sha256", HashCheckIntervalMinutes: 30,
		}}
		remote := &pricingProbeTestRemote{hashErr: &net.DNSError{Err: "no such host", Name: "example.com"}}
		svc := NewPricingService(cfg, remote)
		require.NoError(t, os.WriteFile(svc.getPricingFilePath(), []byte(hotReloadCatalogJSON), 0644))
		require.NoError(t, svc.checkAndUpdatePricing())
		svc.startUpdateScheduler()
		defer svc.Stop()
		synctest.Wait()
		require.Equal(t, 1, remote.hashCalls)
		require.True(t, logs.ContainsMessageAtLevel("egress_probe_failed", "warn"))
		require.False(t, logs.ContainsMessage("Failed to fetch remote hash on startup"))
		require.InDelta(t, 1e-6, svc.GetIdentifiedModelPricing("remote-model").InputCostPerToken, 1e-12)

		time.Sleep(9 * time.Minute)
		require.NoError(t, svc.syncWithRemote())
		require.Equal(t, 1, remote.hashCalls)
		time.Sleep(time.Minute)
		synctest.Wait()
		require.Equal(t, 2, remote.hashCalls)
		require.False(t, logs.ContainsMessage("egress_probe_still_failing"))
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		require.Equal(t, 3, remote.hashCalls)
		require.True(t, logs.ContainsMessageAtLevel("egress_probe_still_failing", "warn"))

		remote.hashErr = &httpclient.HTTPStatusError{StatusCode: http.StatusForbidden}
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		require.Equal(t, 4, remote.hashCalls)
		require.True(t, logs.ContainsMessage("Failed to fetch remote hash: HTTP 403"))
		require.Empty(t, svc.egress.exits)
		require.True(t, logs.ContainsMessageAtLevel("egress_probe_recovered", "info"))
		remote.hashErr = nil
		remote.body = `{` + hotReloadModelJSON("remote-model", 3e-6, 6e-6) + `}`
		remote.hash = fmt.Sprintf("%x", sha256.Sum256([]byte(remote.body)))
		require.NoError(t, svc.syncWithRemote())
		require.Equal(t, 5, remote.hashCalls, "download reuses the successful probe's hash")
		require.Equal(t, 1, remote.downloads)
		require.InDelta(t, 3e-6, svc.GetIdentifiedModelPricing("remote-model").InputCostPerToken, 1e-12)
		require.True(t, logs.ContainsMessageAtLevel("egress_probe_recovered", "info"))
	})
}

type pricingHTTPTestClient struct{ client *http.Client }

func (c pricingHTTPTestClient) FetchPricingJSON(ctx context.Context, endpoint string) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	response, err := c.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	return io.ReadAll(response.Body)
}

func (c pricingHTTPTestClient) FetchHashText(ctx context.Context, endpoint string) (string, error) {
	body, err := c.FetchPricingJSON(ctx, endpoint)
	return string(body), err
}

func TestPricingStopCancelsRemoteRequests(t *testing.T) {
	for _, endpoint := range []string{"/pricing.json", "/pricing.sha256"} {
		t.Run(endpoint, func(t *testing.T) {
			started, canceled, release := make(chan string, 1), make(chan error, 1), make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
				started <- request.URL.Path
				select {
				case <-request.Context().Done():
					canceled <- request.Context().Err()
				case <-release:
				}
			}))
			defer server.Close()
			defer close(release)
			cfg := &config.Config{Pricing: config.PricingConfig{DataDir: t.TempDir(), RemoteURL: server.URL + "/pricing.json"}}
			cfg.Security.URLAllowlist.AllowInsecureHTTP = true
			if endpoint == "/pricing.sha256" {
				cfg.Pricing.HashURL = server.URL + endpoint
			}
			svc := NewPricingService(cfg, pricingHTTPTestClient{server.Client()})
			require.NoError(t, svc.Initialize())
			select {
			case path := <-started:
				require.Equal(t, endpoint, path)
			case <-time.After(5 * time.Second):
				t.Fatal("remote request did not reach the server")
			}
			stopped := make(chan struct{})
			go func() { svc.Stop(); close(stopped) }()
			select {
			case <-stopped:
			case <-time.After(2 * time.Second):
				t.Fatal("Stop did not finish while the remote response was blocked")
			}
			select {
			case err := <-canceled:
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(2 * time.Second):
				t.Fatal("the remote request was not canceled")
			}
		})
	}
}

func TestPricingHashAndCatalogShareEgressProbe(t *testing.T) {
	now := time.Now()
	remote := &pricingProbeTestRemote{bodyErr: context.DeadlineExceeded}
	remote.hash = fmt.Sprintf("%x", sha256.Sum256([]byte(hotReloadCatalogJSON)))
	svc := NewPricingService(&config.Config{Pricing: config.PricingConfig{
		DataDir: t.TempDir(), RemoteURL: "https://example.com/prices.json", HashURL: "https://example.com/prices.sha256",
	}}, remote)
	t.Cleanup(svc.Stop)
	svc.egress.now = func() time.Time { return now }
	logs, restore := captureStructuredLog(t)
	defer restore()

	require.NoError(t, svc.syncWithRemote())
	require.NoError(t, svc.syncWithRemote())
	require.Equal(t, 1, remote.hashCalls)
	require.Equal(t, 1, remote.downloads)
	now = now.Add(pricingProbeInterval)
	require.NoError(t, svc.syncWithRemote())
	require.True(t, svc.egress.isFaulted(pricingRemoteCatalogKey))
	require.False(t, svc.egress.isFaulted(pricingOpenAIOfficialKey))
	require.False(t, logs.ContainsMessage("egress_probe_recovered"))
	require.Equal(t, 2, remote.hashCalls)
	require.Equal(t, 2, remote.downloads)

	now = now.Add(pricingProbeInterval)
	remote.bodyErr = nil
	remote.body = hotReloadCatalogJSON
	require.NoError(t, svc.syncWithRemote())
	require.False(t, svc.egress.isFaulted(pricingRemoteCatalogKey))
	require.True(t, logs.ContainsMessageAtLevel("egress_probe_recovered", "info"))
	require.Equal(t, 3, remote.hashCalls)
	require.Equal(t, 3, remote.downloads)
}

func TestPricingDownloadLogOnlyIncludesOrigin(t *testing.T) {
	logs, restore := captureStructuredLog(t)
	defer restore()
	svc := NewPricingService(&config.Config{Pricing: config.PricingConfig{
		DataDir: t.TempDir(), RemoteURL: "https://user:password@example.com/secret-path/pricing.json?token=secret#private",
	}}, &stubPricingRemoteClient{body: hotReloadCatalogJSON})
	require.NoError(t, svc.ForceUpdate())
	require.True(t, logs.ContainsMessage("Downloaded from https://example.com"))
	for _, secret := range []string{"user:", "password", "pricing.json", "token=", "secret", "private"} {
		require.False(t, logs.ContainsMessage(secret))
	}
}

func TestPricingStartupEmbeddedCatalogWithoutNetwork(t *testing.T) {
	for _, corruptCache := range []bool{false, true} {
		t.Run(fmt.Sprintf("corrupt_cache_%t", corruptCache), func(t *testing.T) {
			dir := t.TempDir()
			svc := NewPricingService(&config.Config{Pricing: config.PricingConfig{
				DataDir: dir, OverrideFile: filepath.Join(dir, "overrides.json"),
			}}, nil)
			if corruptCache {
				require.NoError(t, os.WriteFile(svc.getPricingFilePath(), []byte("{"), 0644))
			}
			require.NoError(t, svc.Initialize())
			t.Cleanup(svc.Stop)
			price := svc.GetIdentifiedModelPricing("gpt-6.1-terra")
			require.NotNil(t, price)
			require.Equal(t, 1e-6, price.InputCostPerToken)
			require.Equal(t, 5e-6, price.OutputCostPerToken)
			require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(resources.ModelPricing)), svc.localHash)
			require.NoError(t, os.WriteFile(svc.cfg.Pricing.OverrideFile, []byte(`{"gpt-6.1-terra":{"input_cost_per_token":0}}`), 0644))
			svc.reloadIfCustomFilesChanged()
			require.Zero(t, svc.GetIdentifiedModelPricing("gpt-6.1-terra").InputCostPerToken)
			require.NoError(t, os.Remove(svc.cfg.Pricing.OverrideFile))
			svc.reloadIfCustomFilesChanged()
			require.Equal(t, 1e-6, svc.GetIdentifiedModelPricing("gpt-6.1-terra").InputCostPerToken)
		})
	}
}

// blockingHashRemoteClient 的 FetchHashText 一直阻塞到 release 关闭，模拟远端不可达时等满超时。
type blockingHashRemoteClient struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (c *blockingHashRemoteClient) FetchPricingJSON(context.Context, string) ([]byte, error) {
	return nil, context.DeadlineExceeded
}

func (c *blockingHashRemoteClient) FetchHashText(context.Context, string) (string, error) {
	c.once.Do(func() { close(c.started) })
	<-c.release
	return "", context.DeadlineExceeded
}

// failingHashRemoteClient 的哈希请求立即失败，下载请求只计数。
type failingHashRemoteClient struct {
	mu        sync.Mutex
	hashCalls int
	downloads int
}

func (c *failingHashRemoteClient) FetchPricingJSON(context.Context, string) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.downloads++
	return nil, errors.New("unexpected download")
}

func (c *failingHashRemoteClient) FetchHashText(context.Context, string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hashCalls++
	return "", errors.New("hash endpoint unreachable")
}

func (c *failingHashRemoteClient) counts() (hashCalls, downloads int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hashCalls, c.downloads
}

func newStartupPricingService(t *testing.T, remote PricingRemoteClient) *PricingService {
	t.Helper()
	svc := NewPricingService(&config.Config{Pricing: config.PricingConfig{
		DataDir:   t.TempDir(),
		RemoteURL: "https://example.com/pricing.json",
		HashURL:   "https://example.com/pricing.sha256",
	}}, remote)
	require.NoError(t, os.WriteFile(svc.getPricingFilePath(), []byte(hotReloadCatalogJSON), 0644))
	return svc
}

// 本地价格文件已在时，启动检查不得等远端哈希：远端不可达也要立即返回，价格表已可用。
func TestPricingStartupDoesNotWaitForRemoteHash(t *testing.T) {
	remote := &blockingHashRemoteClient{started: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(func() { close(remote.release) })
	svc := newStartupPricingService(t, remote)

	done := make(chan error, 1)
	go func() { done <- svc.checkAndUpdatePricing() }()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("startup must not block on the remote hash fetch")
	}
	require.NotNil(t, svc.GetModelPricing("remote-model"), "本地价格表启动即可用")
	select {
	case <-remote.started:
	case <-time.After(2 * time.Second):
		t.Fatal("remote hash check must still run in the background")
	}
}

// 后台哈希校验发现远端哈希不同时，仍要下载并替换价格表。
func TestPricingStartupBackgroundCheckDownloadsWhenHashDiffers(t *testing.T) {
	newBody := `{` + hotReloadModelJSON("remote-model", 3e-6, 6e-6) + `}`
	newHash := fmt.Sprintf("%x", sha256.Sum256([]byte(newBody)))
	remote := &stubPricingRemoteClient{body: newBody, hash: newHash}
	svc := newStartupPricingService(t, remote)

	require.NoError(t, svc.checkAndUpdatePricing())

	require.Eventually(t, func() bool {
		p := svc.GetModelPricing("remote-model")
		return p != nil && p.InputCostPerToken == 3e-6
	}, 2*time.Second, 10*time.Millisecond, "后台校验应下载并替换价格表")
	svc.mu.RLock()
	require.Equal(t, newHash, svc.localHash)
	svc.mu.RUnlock()
	saved, err := os.ReadFile(svc.getPricingFilePath())
	require.NoError(t, err)
	require.Equal(t, newBody, string(saved))
}

// 后台哈希获取失败时沿用已加载的本地价格表，只记日志，不触发下载。
func TestPricingStartupBackgroundCheckKeepsLocalDataWhenHashFetchFails(t *testing.T) {
	logs, restore := captureStructuredLog(t)
	defer restore()
	remote := &failingHashRemoteClient{}
	svc := newStartupPricingService(t, remote)

	require.NoError(t, svc.checkAndUpdatePricing())

	require.Eventually(t, func() bool {
		return logs.ContainsMessage("Failed to fetch remote hash on startup: hash endpoint unreachable")
	}, 2*time.Second, 10*time.Millisecond, "哈希获取失败应记日志")
	hashCalls, downloads := remote.counts()
	require.Equal(t, 1, hashCalls)
	require.Zero(t, downloads)
	p := svc.GetModelPricing("remote-model")
	require.NotNil(t, p)
	require.InDelta(t, 1e-6, p.InputCostPerToken, 1e-12)
}
