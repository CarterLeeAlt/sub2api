//go:build unit

package service

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/stretchr/testify/require"
)

type geminiCatalogAccountRepo struct{ modelsListAccountRepoStub }

func (r *geminiCatalogAccountRepo) ListSchedulableByGroupIDAndPlatform(ctx context.Context, id int64, platform string) ([]Account, error) {
	accounts, err := r.ListSchedulableByGroupID(ctx, id)
	var filtered []Account
	for _, account := range accounts {
		if account.Platform == platform {
			filtered = append(filtered, account)
		}
	}
	return filtered, err
}

func TestAntigravityGeminiCatalogChannelAvailability(t *testing.T) {
	for _, source := range []string{BillingModelSourceRequested, BillingModelSourceChannelMapped, BillingModelSourceUpstream} {
		for _, route := range []string{"antigravity", "composite", "forced"} {
			for _, wildcard := range []bool{false, true} {
				for _, wildcardPrice := range []bool{false, true} {
					for _, allowlist := range []string{"off", "exact", "wildcard", "denied"} {
						t.Run(fmt.Sprintf("%s/%s/mapping_wildcard=%t/pricing_wildcard=%t/allowlist_%s", source, route, wildcard, wildcardPrice, allowlist), func(t *testing.T) {
							group := &Group{ID: 10, Platform: PlatformAntigravity, Status: StatusActive, Hydrated: true}
							if route != "antigravity" {
								group.Platform = PlatformComposite
							}
							const public = "public-gemini"
							mappingKey, accountKey := public, "channel-flash"
							if wildcard {
								mappingKey, accountKey = "public-*", "channel-*"
							}
							priced := map[string]string{BillingModelSourceRequested: public, BillingModelSourceChannelMapped: "channel-flash", BillingModelSourceUpstream: "gemini-2.5-flash"}[source]
							if wildcardPrice {
								priced += "*"
							}
							channel := Channel{ID: 1, Status: StatusActive, GroupIDs: []int64{group.ID}, RestrictModels: true, BillingModelSource: source,
								ModelMapping: map[string]map[string]string{PlatformAntigravity: {mappingKey: "channel-flash", "channel-flash": "second-channel-map"}, PlatformOpenAI: {public: "gpt-other"}},
								ModelPricing: []ChannelModelPricing{{Platform: PlatformAntigravity, Models: []string{priced}}, {Platform: PlatformOpenAI, Models: []string{"*"}}},
							}
							account := Account{ID: 1, Platform: PlatformAntigravity, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true,
								Credentials: map[string]any{"model_mapping": map[string]any{accountKey: "gemini-2.5-flash", "gemini-2.5-pro": "gemini-2.5-pro"}},
							}
							repo := &geminiCatalogAccountRepo{modelsListAccountRepoStub{byGroup: map[int64][]Account{group.ID: {account}}}}
							svc := &GatewayService{cfg: &config.Config{}, accountRepo: repo, channelService: newTestChannelService(makeStandardRepo(channel, map[int64]string{group.ID: group.Platform}))}
							// Exact composite candidates also exercise a channel wildcard alias.
							target := PlatformAntigravity
							if route == "forced" {
								target = PlatformOpenAI
							}
							svc.compositeResolver = NewCompositeRouteResolver(&compositeRouteRepoStub{routes: []CompositeModelRoute{{ID: 1, GroupID: group.ID, Enabled: true, PublicModel: public, UpstreamModel: public, TargetPlatform: target, MatchType: CompositeRouteMatchExact, Endpoint: CompositeRouteEndpointGemini}}})
							switch allowlist {
							case "exact":
								group.ModelAllowlist = GroupModelAllowlist{Enabled: true, Models: []string{public}}
							case "wildcard":
								group.ModelAllowlist = GroupModelAllowlist{Enabled: true, Models: []string{"public-*"}}
							case "denied":
								group.ModelAllowlist = GroupModelAllowlist{Enabled: true, Models: []string{"different"}}
							}
							forced := route == "forced"
							models, err := svc.GetAntigravityGeminiModels(t.Context(), group, "", forced)
							require.NoError(t, err)
							var names []string
							for _, model := range models {
								names = append(names, model.Name)
							}
							want := allowlist != "denied"
							if !want {
								require.Empty(t, names)
							} else if !wildcard || allowlist == "exact" || route == "composite" {
								require.Contains(t, names, "models/"+public)
							}
							require.NotContains(t, names, "models/gemini-2.5-pro")
							for _, candidate := range []string{public, "gemini-2.5-pro", "not-supported"} {
								detail, err := svc.GetAntigravityGeminiModels(t.Context(), group, candidate, forced)
								require.NoError(t, err)
								available := candidate == public && want
								require.Equal(t, available, len(detail) == 1, candidate)
								// The HTTP allowlist runs before scheduling; model mapping then
								// follows the same channel -> account path as the Gemini handler.
								if !group.ModelAllowlist.Allows(candidate) {
									continue
								}
								ctx := svc.withGroupContext(t.Context(), group)
								ctx = WithResolvedTargetPlatform(ctx, PlatformAntigravity)
								if forced {
									ctx = context.WithValue(ctx, ctxkey.ForcePlatform, PlatformAntigravity)
								}
								mapping, _ := svc.ResolveChannelMappingAndRestrict(ctx, &group.ID, candidate)
								ctx = WithChannelMappingForScheduling(ctx, group.ID, candidate, mapping)
								selected, err := svc.SelectAccountForModel(ctx, &group.ID, "", mapping.MappedModel)
								if available {
									require.NoError(t, err)
									require.Equal(t, account.ID, selected.ID)
								} else {
									require.Error(t, err)
									require.Nil(t, selected)
								}
							}
						})
					}
				}
			}
		}
	}
}

func TestAntigravityGeminiCatalogUpstreamVariantAndPlatformIsolation(t *testing.T) {
	group := &Group{ID: 10, Platform: PlatformComposite, Status: StatusActive}
	account := Account{ID: 1, Platform: PlatformAntigravity, Type: AccountTypeOAuth, Credentials: map[string]any{"model_mapping": map[string]any{"gemini-3.8-flash-high": "gemini-3.8-flash-high"}}}
	channel := Channel{ID: 1, Status: StatusActive, GroupIDs: []int64{10}, RestrictModels: true, BillingModelSource: BillingModelSourceUpstream,
		ModelMapping: map[string]map[string]string{PlatformAntigravity: {"public-gemini": "gemini-3.8-flash"}},
		ModelPricing: []ChannelModelPricing{{Platform: PlatformAntigravity, Models: []string{"gemini-3.8-flash-high"}}},
	}
	svc := &GatewayService{accountRepo: &modelsListAccountRepoStub{byGroup: map[int64][]Account{10: {account}}}, channelService: newTestChannelService(makeStandardRepo(channel, map[int64]string{10: group.Platform}))}
	models, err := svc.GetAntigravityGeminiModels(t.Context(), group, "public-gemini", false)
	require.NoError(t, err)
	require.Len(t, models, 1)
	require.True(t, svc.isModelSupportedByAccountWithContext(t.Context(), &account, "gemini-3.8-flash"))
	for _, platform := range []string{PlatformOpenAI, PlatformAnthropic} {
		channel.ModelPricing[0].Platform = platform
		svc.channelService = newTestChannelService(makeStandardRepo(channel, map[int64]string{10: group.Platform}))
		models, err = svc.GetAntigravityGeminiModels(t.Context(), group, "public-gemini", false)
		require.NoError(t, err)
		require.Empty(t, models, platform+" pricing must not allow Antigravity")
	}
}

func TestAntigravityGeminiCatalogCompositeTargetAndForcedOverride(t *testing.T) {
	group := &Group{ID: 10, Platform: PlatformComposite}
	account := Account{Platform: PlatformAntigravity, Type: AccountTypeAPIKey, Credentials: map[string]any{"model_mapping": map[string]any{"public-gemini": "gemini-2.5-flash"}}}
	svc := &GatewayService{accountRepo: &modelsListAccountRepoStub{byGroup: map[int64][]Account{10: {account}}}, compositeResolver: NewCompositeRouteResolver(&compositeRouteRepoStub{routes: []CompositeModelRoute{{ID: 1, GroupID: group.ID, Enabled: true, PublicModel: "public-gemini", TargetPlatform: PlatformOpenAI, MatchType: CompositeRouteMatchExact}}})}
	for _, forced := range []bool{false, true} {
		models, err := svc.GetAntigravityGeminiModels(t.Context(), group, "public-gemini", forced)
		require.NoError(t, err)
		require.Equal(t, forced, len(models) == 1)
	}
}

func TestAntigravityGeminiCatalogEveryListedModelHasDetail(t *testing.T) {
	group := &Group{ID: 10, Platform: PlatformAntigravity}
	account := Account{Platform: PlatformAntigravity, Type: AccountTypeAPIKey, Credentials: map[string]any{"model_mapping": map[string]any{"gemini-*": "gemini-2.5-flash"}}}
	svc := &GatewayService{accountRepo: &modelsListAccountRepoStub{byGroup: map[int64][]Account{10: {account}}}}
	models, err := svc.GetAntigravityGeminiModels(t.Context(), group, "", false)
	require.NoError(t, err)
	require.NotEmpty(t, models)
	for _, model := range models {
		detail, err := svc.GetAntigravityGeminiModels(t.Context(), group, strings.TrimPrefix(model.Name, "models/"), false)
		require.NoError(t, err)
		require.Equal(t, models, detail)
	}
}
