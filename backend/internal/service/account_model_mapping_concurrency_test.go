//go:build unit

package service

import (
	"fmt"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/xai"
	"github.com/stretchr/testify/require"
)

func TestAccountModelMappingConcurrentSharedAccount(t *testing.T) {
	options := xai.RuntimeModelMappingOptions()
	t.Cleanup(func() { xai.SetRuntimeModelMappingOptions(options) })
	for _, platform := range []string{PlatformOpenAI, PlatformAntigravity} {
		for _, state := range []string{"cold", "prepared", "replaced credentials", "runtime invalidated"} {
			t.Run(platform+"/"+state, func(t *testing.T) {
				const requested = "public-model"
				mapped := "gemini-2.5-flash"
				if platform == PlatformOpenAI {
					mapped = "gpt-5.4"
				}
				account := &Account{Platform: platform, Type: AccountTypeAPIKey,
					Credentials: map[string]any{"model_mapping": map[string]any{"public-*": mapped}},
				}
				if state != "cold" {
					account.PrepareSharedSnapshot()
				}
				if state == "replaced credentials" {
					// Change input before publication; readers never mutate credentials.
					account.Credentials = map[string]any{"model_mapping": map[string]any{requested: mapped}}
				}
				if state == "runtime invalidated" {
					xai.SetRuntimeModelMappingOptions(options)
				}
				channel := Channel{ID: 1, GroupIDs: []int64{10}, Status: StatusActive, RestrictModels: true, BillingModelSource: BillingModelSourceUpstream,
					ModelPricing: []ChannelModelPricing{{Platform: platform, Models: []string{mapped}}},
				}
				channels := newTestChannelService(makeStandardRepo(channel, map[int64]string{10: platform}))
				gateway := &GatewayService{channelService: channels}
				openai := &OpenAIGatewayService{channelService: channels}
				start := make(chan struct{})
				failures := make(chan error, 32)
				var workers sync.WaitGroup
				for range 32 {
					workers.Go(func() {
						<-start
						for range 100 {
							resolved, matched := account.ResolveMappedModel(requested)
							if !matched || resolved != mapped {
								failures <- fmt.Errorf("mapped=%q matched=%t", resolved, matched)
								return
							}
							var restricted bool
							if platform == PlatformOpenAI {
								restricted = openai.isUpstreamModelRestrictedByChannel(t.Context(), 10, account, requested, false)
							} else {
								restricted = gateway.isUpstreamModelRestrictedByChannel(t.Context(), 10, account, requested)
							}
							if restricted {
								failures <- fmt.Errorf("allowed upstream model was restricted")
								return
							}
							_ = account.SharedSnapshotCurrent()
						}
					})
				}
				close(start)
				workers.Wait()
				close(failures)
				for err := range failures {
					require.NoError(t, err)
				}
				require.Equal(t, mapped, account.GetMappedModel(requested))
			})
		}
	}
}
