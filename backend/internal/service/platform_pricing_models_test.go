//go:build unit

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

type pricingModelAccounts struct {
	AccountRepository
	accounts []Account
	err      error
}

func (r *pricingModelAccounts) ListModelAvailabilityCandidates(_ context.Context, groupID *int64, platforms []string, includeGrouped bool) ([]Account, error) {
	if groupID != nil || len(platforms) != 1 || platforms[0] != PlatformOpenAI || !includeGrouped {
		return nil, errors.New("incorrect availability scope")
	}
	return r.accounts, r.err
}

type pricingModelGroups struct {
	GroupRepository
	groups []Group
	err    error
}

func (r *pricingModelGroups) ListActive(context.Context) ([]Group, error) { return r.groups, r.err }

type pricingModelUsage struct {
	usageBatchLogRepoStub
	models map[int64][]OpenAIUsedModel
	ids    []int64
	err    error
}

func (r *pricingModelUsage) ListOpenAIUsedModels(_ context.Context, ids []int64) (map[int64][]OpenAIUsedModel, error) {
	r.ids = ids
	return r.models, r.err
}

type pricingModelRoutes struct {
	CompositeModelRouteRepository
	routes []CompositeModelRoute
}

func (r *pricingModelRoutes) ListByGroup(context.Context, int64, bool) ([]CompositeModelRoute, error) {
	return r.routes, nil
}

func pricingCatalogFixture() (*ChannelService, *pricingModelAccounts, *pricingModelUsage) {
	pricing := NewPricingService(nil, nil)
	pricing.openAIPrices.models = map[string]PlatformModelPrice{
		"gpt-6-astra":            {Model: "gpt-6-astra", Source: "openai_official", Kind: "chat", Rates: []PlatformPriceRate{}},
		"gpt-image-2.5-sunburst": {Model: "gpt-image-2.5-sunburst", Source: "openai_official", Kind: "image", Rates: []PlatformPriceRate{}},
		"unused-official":        {Model: "unused-official", Source: "openai_official"},
	}
	pricing.openAIPrices.snapshot.Version = "current-price-snapshot"
	pricing.openAIPrices.snapshot.UpdatedAt = time.Now().UTC()
	groups := &pricingModelGroups{groups: []Group{{ID: 10, Platform: PlatformOpenAI, Status: StatusActive, AllowImageGeneration: true}}}
	svc := &ChannelService{pricingService: pricing, groupRepo: groups}
	cache := newEmptyChannelCache()
	cache.loadedAt = time.Now()
	svc.cache.Store(cache)
	accounts := &pricingModelAccounts{accounts: []Account{{ID: 1, Name: "enabled", Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, GroupIDs: []int64{10}, Credentials: map[string]any{}}}}
	usage := &pricingModelUsage{models: map[int64][]OpenAIUsedModel{}}
	return svc, accounts, usage
}

func pricingModelNames(view PlatformPricingView) []string {
	names := []string{}
	for _, model := range view.Models {
		names = append(names, model.Model)
	}
	return names
}

func TestPlatformPricingInUseConfigurationAndRetainedUsage(t *testing.T) {
	for _, scenario := range []string{"explicit", "open", "wildcard", "wildcard_alias", "wildcard_alias_blocked", "passthrough", "passthrough_filtered", "unknown", "no_usage", "removed", "disabled_account", "scheduling_disabled", "wrong_platform", "disabled_group", "group_blocked", "group_alias", "temporary_block", "catalog_pending", "image_tool", "images_disabled", "simple_mode"} {
		t.Run(scenario, func(t *testing.T) {
			svc, accounts, usage := pricingCatalogFixture()
			account := &accounts.accounts[0]
			groups, ok := svc.groupRepo.(*pricingModelGroups)
			require.True(t, ok)
			group := &groups.groups[0]
			usage.models[1] = []OpenAIUsedModel{{Model: "gpt-6-astra", ViaModel: "gpt-6-astra"}}
			want := []string{"gpt-6-astra"}
			switch scenario {
			case "explicit":
				account.Credentials["model_mapping"] = map[string]any{"team": "gpt-6-astra", "backup": "gpt-6.1-terra"}
				usage.models = nil
				want = []string{"gpt-6-astra", "gpt-6.1-terra"}
			case "wildcard":
				account.Credentials["model_mapping"] = map[string]any{"gpt-*": "gpt-6-astra"}
			case "wildcard_alias", "wildcard_alias_blocked":
				account.Credentials["model_mapping"] = map[string]any{"team-*": "gpt-6-astra"}
				group.ModelAllowlist = GroupModelAllowlist{Enabled: true, Models: []string{"team-*"}}
				if scenario == "wildcard_alias_blocked" {
					group.ModelAllowlist.Models = []string{"other-*"}
					want = []string{}
				}
			case "passthrough", "passthrough_filtered":
				account.Credentials["model_mapping"] = map[string]any{"stale-alias": "unused-official"}
				account.Extra = map[string]any{"openai_passthrough": true}
				if scenario == "passthrough_filtered" {
					account.Extra["openai_passthrough_model_filter"] = true
					want = []string{"stale-alias"}
				}
			case "unknown":
				account.Credentials["model_mapping"] = map[string]any{"gpt-6-astra-unknown": "gpt-6-astra-unknown"}
				want = []string{"gpt-6-astra-unknown"}
			case "no_usage":
				usage.models = nil
				want = []string{}
			case "removed":
				account.Credentials["model_mapping"] = map[string]any{"new": "gpt-6.1-terra"}
				want = []string{"gpt-6.1-terra"}
			case "disabled_account":
				account.Status = "disabled"
				want = []string{}
			case "scheduling_disabled":
				account.Schedulable = false
				want = []string{}
			case "wrong_platform":
				account.Platform = PlatformAnthropic
				want = []string{}
			case "disabled_group":
				group.Status = "disabled"
				want = []string{}
			case "group_blocked":
				group.ModelAllowlist = GroupModelAllowlist{Enabled: true, Models: []string{"other-*"}}
				want = []string{}
			case "group_alias":
				group.ModelAllowlist = GroupModelAllowlist{Enabled: true, Models: []string{"team"}}
				account.Credentials["model_mapping"] = map[string]any{"team": "gpt-6-astra", "excluded": "unused-official"}
			case "temporary_block":
				until := time.Now().Add(time.Hour)
				account.TempUnschedulableUntil = &until
				account.RateLimitResetAt = &until
			case "catalog_pending":
				account.Type = AccountTypeOAuth
				account.Extra = map[string]any{AccountModelCatalogExtraKey: map[string]any{"source": "upstream", "ready": false}}
				want = []string{}
			case "image_tool", "images_disabled":
				account.Credentials["model_mapping"] = map[string]any{"team": "gpt-6-astra"}
				usage.models[1] = append(usage.models[1], OpenAIUsedModel{Model: "gpt-image-2.5-sunburst", ViaModel: "gpt-6-astra"})
				if scenario == "image_tool" {
					want = append(want, "gpt-image-2.5-sunburst")
				} else {
					group.AllowImageGeneration = false
				}
			case "simple_mode":
				svc.pricingService.cfg = &config.Config{RunMode: config.RunModeSimple}
				group.Status = "disabled"
			}
			view, err := svc.InUseOpenAIPricing(t.Context(), accounts, usage, nil)
			require.NoError(t, err)
			require.Equal(t, want, pricingModelNames(view))
			require.Equal(t, "current-price-snapshot", view.Version)
			for _, model := range view.Models {
				switch model.Model {
				case "gpt-6-astra", "gpt-image-2.5-sunburst":
					require.Equal(t, "openai_official", model.Source)
				case "gpt-6.1-terra":
					require.Equal(t, "upstream_builtin", model.Source)
				default:
					require.Equal(t, "unpriced", model.Source)
					require.Empty(t, model.Rates)
				}
			}
			if scenario == "group_alias" || scenario == "image_tool" {
				require.Equal(t, []string{"team"}, view.Models[0].Aliases)
			}
			if scenario == "wildcard_alias" {
				require.Equal(t, []string{"team-*"}, view.Models[0].Aliases)
			}
			if scenario == "catalog_pending" {
				require.Equal(t, "catalog_pending", view.UsageCoverage[0].Reason)
			}
			if scenario == "no_usage" || scenario == "open" {
				require.Equal(t, "open_model_set", view.UsageCoverage[0].Reason)
			}
			if scenario == "disabled_account" || scenario == "scheduling_disabled" || scenario == "wrong_platform" {
				require.Empty(t, usage.ids)
			}
		})
	}
}

func TestPlatformPricingInUseChannelAndCompositeMapping(t *testing.T) {
	for _, scenario := range []string{"channel", "restricted", "upstream_restricted", "composite", "composite_other_platform"} {
		t.Run(scenario, func(t *testing.T) {
			svc, accounts, usage := pricingCatalogFixture()
			groups, ok := svc.groupRepo.(*pricingModelGroups)
			require.True(t, ok)
			group := &groups.groups[0]
			group.ModelAllowlist = GroupModelAllowlist{Enabled: true, Models: []string{"public"}}
			accounts.accounts[0].Credentials["model_mapping"] = map[string]any{"provider-alias": "gpt-6-astra"}
			channel := Channel{ID: 2, Status: StatusActive, GroupIDs: []int64{10}, BillingModelSource: BillingModelSourceChannelMapped, ModelMapping: map[string]map[string]string{PlatformOpenAI: {"public": "provider-alias"}}}
			var resolver *CompositeRouteResolver
			want := []string{"gpt-6-astra"}
			if scenario == "restricted" || scenario == "upstream_restricted" {
				channel.RestrictModels = true
				channel.ModelPricing = []ChannelModelPricing{{Platform: PlatformOpenAI, Models: []string{"gpt-6-astra"}}}
				if scenario == "restricted" {
					want = []string{}
				} else {
					channel.BillingModelSource = BillingModelSourceUpstream
				}
			}
			if scenario == "composite" || scenario == "composite_other_platform" {
				group.Platform = PlatformComposite
				channel.ModelMapping = nil
				route := CompositeModelRoute{PublicModel: "public", UpstreamModel: "provider-alias", MatchType: CompositeRouteMatchExact, TargetPlatform: PlatformOpenAI, Enabled: true}
				if scenario == "composite_other_platform" {
					route.TargetPlatform = PlatformAnthropic
					want = []string{}
				}
				resolver = NewCompositeRouteResolver(&pricingModelRoutes{routes: []CompositeModelRoute{route}})
			}
			svc.cache.Store(populateChannelCache([]Channel{channel}, map[int64]string{10: group.Platform}))
			view, err := svc.InUseOpenAIPricing(t.Context(), accounts, usage, resolver)
			require.NoError(t, err)
			require.Equal(t, want, pricingModelNames(view))
			if len(want) > 0 {
				require.Equal(t, []string{"public"}, view.Models[0].Aliases)
			}
		})
	}
}

func TestPlatformPricingInUseReadFailure(t *testing.T) {
	for _, source := range []string{"accounts", "groups", "history"} {
		t.Run(source, func(t *testing.T) {
			svc, accounts, usage := pricingCatalogFixture()
			failure := errors.New("read failed")
			switch source {
			case "accounts":
				accounts.err = failure
			case "groups":
				groups, ok := svc.groupRepo.(*pricingModelGroups)
				require.True(t, ok)
				groups.err = failure
			case "history":
				usage.err = failure
			}
			_, err := svc.InUseOpenAIPricing(t.Context(), accounts, usage, nil)
			require.ErrorIs(t, err, failure)
		})
	}
}
