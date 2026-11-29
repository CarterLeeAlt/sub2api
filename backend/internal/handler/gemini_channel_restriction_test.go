//go:build unit

package handler

import (
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestGeminiV1BetaModels_ChannelRestrictionUsesRequestModel(t *testing.T) {
	for _, source := range []string{service.BillingModelSourceRequested, service.BillingModelSourceChannelMapped, service.BillingModelSourceUpstream} {
		for _, allowed := range []bool{false, true} {
			name := source + "/denied"
			if allowed {
				name = source + "/allowed"
			}
			t.Run(name, func(t *testing.T) {
				f := newGeminiClientCancelFixture(t)
				account := f.schedulerCache.accounts[0]
				account.Credentials["model_mapping"] = map[string]any{"channel-model": "gemini-2.5-flash"}
				pricingModel := "unavailable"
				if allowed {
					pricingModel = map[string]string{service.BillingModelSourceRequested: "public-model", service.BillingModelSourceChannelMapped: "channel-model", service.BillingModelSourceUpstream: "gemini-2.5-flash"}[source]
				}
				channel := service.Channel{ID: 1, Status: service.StatusActive, GroupIDs: []int64{f.group.ID}, RestrictModels: true, BillingModelSource: source,
					ModelMapping: map[string]map[string]string{service.PlatformAntigravity: {"public-model": "channel-model", "channel-model": "second-channel-map"}},
					ModelPricing: []service.ChannelModelPricing{{Platform: service.PlatformAntigravity, Models: []string{pricingModel}}},
				}
				channelSvc := service.NewChannelService(&openAIWSUsageHandlerChannelRepoStub{channels: []service.Channel{channel}, groupPlatforms: map[int64]string{f.group.ID: f.group.Platform}}, nil, nil, nil, nil)
				f.handler.gatewayService = service.NewGatewayService(
					nil, &fakeGroupRepo{group: f.group}, nil, nil, nil, nil, nil, nil, nil,
					service.NewSchedulerSnapshotService(f.schedulerCache, nil, nil, nil, nil),
					nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, channelSvc, nil, nil, nil, nil,
				)
				rec, _ := f.serve(t, "/v1beta/models/*modelAction", "/v1beta/models/public-model:generateContent",
					`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, f.handler.GeminiV1BetaModels)
				if allowed {
					require.Equal(t, int32(1), f.upstream.calls.Load(), rec.Body.String())
					require.Equal(t, statusClientClosedRequest, rec.Code)
					require.Equal(t, "https://relay.example.com/antigravity/v1beta/models/gemini-2.5-flash:generateContent", f.upstream.lastURL)
				} else {
					require.Zero(t, f.upstream.calls.Load())
					require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
				}
			})
		}
	}
}
