package service

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/config"
)

type OpenAIUsedModel struct {
	Model    string
	ViaModel string
}

type OpenAIUsedModelsReader interface {
	ListOpenAIUsedModels(context.Context, []int64) (map[int64][]OpenAIUsedModel, error)
}

// InUseOpenAIPricing combines current explicit configuration with retained usage
// evidence. The default protocol/pricing catalogs are never enumeration seeds.
func (s *ChannelService) InUseOpenAIPricing(ctx context.Context, accountsRepo AccountRepository, usageRepo UsageLogRepository, routes *CompositeRouteResolver) (PlatformPricingView, error) {
	accounts, err := accountsRepo.ListModelAvailabilityCandidates(ctx, nil, []string{PlatformOpenAI}, true)
	if err != nil {
		return PlatformPricingView{}, err
	}
	groups, err := s.groupRepo.ListActive(ctx)
	if err != nil {
		return PlatformPricingView{}, err
	}
	activeGroups := make(map[int64]*Group)
	for i := range groups {
		group := &groups[i]
		if group.IsActive() && (group.Platform == PlatformOpenAI || group.Platform == PlatformComposite) {
			activeGroups[group.ID] = group
		}
	}
	ids := make([]int64, 0, len(accounts))
	for _, account := range accounts {
		if account.Platform == PlatformOpenAI && account.IsActive() && account.Schedulable {
			ids = append(ids, account.ID)
		}
	}
	reader, ok := usageRepo.(OpenAIUsedModelsReader)
	if !ok {
		return PlatformPricingView{}, fmt.Errorf("retained OpenAI model reader is unavailable")
	}
	used, err := reader.ListOpenAIUsedModels(ctx, ids)
	if err != nil {
		return PlatformPricingView{}, err
	}
	aliases := make(map[string]map[string]bool)
	gaps := []PlatformPricingCoverageGap{}
	add := func(model, alias string) {
		if !concretePricingModel(model) {
			return
		}
		if aliases[model] == nil {
			aliases[model] = make(map[string]bool)
		}
		if alias != model {
			aliases[model][alias] = true
		}
	}
	simple := s.pricingService.cfg != nil && s.pricingService.cfg.RunMode == config.RunModeSimple
	for i := range accounts {
		account := &accounts[i]
		if account.Platform != PlatformOpenAI || !account.IsActive() || !account.Schedulable {
			continue
		}
		contexts := []*Group{}
		if simple || len(account.GroupIDs) == 0 {
			contexts = append(contexts, nil)
		} else {
			for _, id := range account.GroupIDs {
				if group := activeGroups[id]; group != nil {
					contexts = append(contexts, group)
				}
			}
		}
		if len(contexts) == 0 {
			continue
		}
		if account.ModelCatalogPending() {
			gaps = append(gaps, PlatformPricingCoverageGap{account.ID, account.Name, "catalog_pending"})
			continue
		}
		mapping := account.GetModelMapping()
		passthrough := account.IsOpenAIPassthroughEnabled() && !account.IsOpenAIPassthroughModelFilterEnabled()
		open := len(mapping) == 0 || passthrough
		for from := range mapping {
			open = open || !concretePricingModel(from)
		}
		if open {
			gaps = append(gaps, PlatformPricingCoverageGap{account.ID, account.Name, "open_model_set"})
		}
		for _, group := range contexts {
			candidates := make(map[string]bool)
			candidateAliases := make(map[string]string)
			seed := func(model string) {
				if model = strings.TrimSpace(model); concretePricingModel(model) {
					candidates[model] = true
				}
			}
			seedMapping := func(from, to string) {
				seed(from)
				if strings.HasSuffix(from, "*") && concretePricingModel(to) {
					// A concrete target is configured even when its public alias is
					// a prefix rule. Check an admitted request against the real routing
					// chain; expose the configured pattern, not this probe identifier.
					request := strings.TrimSuffix(from, "*") + to
					seed(request)
					candidateAliases[request] = from
				}
			}
			if !passthrough {
				for from, to := range mapping {
					seedMapping(from, to)
				}
			}
			for _, model := range used[account.ID] {
				seed(model.ViaModel)
			}
			var lookup *channelLookup
			if group != nil {
				if group.ModelAllowlist.Enabled {
					for _, model := range group.ModelAllowlist.Models {
						seed(model)
					}
				}
				lookup, err = s.lookupGroupChannel(ctx, group.ID)
				if err != nil {
					return PlatformPricingView{}, err
				}
				if lookup != nil {
					lookup.platform = PlatformOpenAI
					for from, to := range lookup.channel.ModelMapping[PlatformOpenAI] {
						seedMapping(from, to)
					}
					if lookup.channel.RestrictModels {
						for _, price := range lookup.channel.ModelPricing {
							if price.Platform == PlatformOpenAI {
								for _, model := range price.Models {
									seed(model)
								}
							}
						}
					}
				}
				if group.Platform == PlatformComposite {
					if routes == nil {
						return PlatformPricingView{}, fmt.Errorf("composite model resolver is unavailable")
					}
					models, err := routes.ListExactPublicModels(ctx, group.ID, "")
					if err != nil {
						return PlatformPricingView{}, err
					}
					for _, model := range models {
						seed(model)
					}
				}
			}
			for requested := range candidates {
				if group != nil && !group.ModelAllowlist.Allows(requested) {
					continue
				}
				// Endpoint-specific composite routes can expose different upstreams.
				endpoints := []string{CompositeRouteEndpointResponses}
				if group != nil && group.Platform == PlatformComposite {
					endpoints = []string{CompositeRouteEndpointResponses, CompositeRouteEndpointChatCompletions, CompositeRouteEndpointImages, CompositeRouteEndpointEmbeddings}
				}
				for _, endpoint := range endpoints {
					mapped := requested
					if group != nil && group.Platform == PlatformComposite {
						decision, err := routes.Resolve(ctx, group.ID, requested, endpoint)
						if err != nil {
							return PlatformPricingView{}, err
						}
						if !decision.Matched || decision.TargetPlatform != PlatformOpenAI {
							continue
						}
						mapped = decision.UpstreamModel
					}
					channelMapping := ChannelMappingResult{MappedModel: mapped}
					if lookup != nil {
						channelMapping = resolveMapping(lookup, group.ID, mapped)
						billingModel := billingModelForRestriction(channelMapping.BillingModelSource, requested, channelMapping.MappedModel)
						if billingModel != "" && checkRestricted(lookup, group.ID, billingModel) {
							continue
						}
					}
					mapped = channelMapping.MappedModel
					if !account.IsModelSupported(mapped) {
						continue
					}
					upstream := resolveOpenAIAccountUpstreamModelForRequest(account, mapped, false)
					if lookup != nil && channelMapping.BillingModelSource == BillingModelSourceUpstream && checkRestricted(lookup, group.ID, upstream) {
						continue
					}
					if IsGPTImageGenerationModel(upstream) && group != nil && !group.AllowImageGeneration {
						continue
					}
					alias := requested
					if configured := candidateAliases[requested]; configured != "" {
						alias = configured
					}
					add(upstream, alias)
					// Tool valuation models are admitted through their invoking model,
					// rather than being mistaken for a native /images route or alias.
					for _, historical := range used[account.ID] {
						if historical.ViaModel == upstream && historical.Model != upstream && (group == nil || group.AllowImageGeneration) {
							add(historical.Model, "")
						}
					}
				}
			}
		}
	}
	models := make([]string, 0, len(aliases))
	for model := range aliases {
		models = append(models, model)
	}
	view, err := s.pricingService.PlatformPricingForModels(PlatformOpenAI, models)
	if err != nil {
		return PlatformPricingView{}, err
	}
	view.UsageCoverage = gaps
	for i := range view.Models {
		for alias := range aliases[view.Models[i].Model] {
			if alias != "" {
				view.Models[i].Aliases = append(view.Models[i].Aliases, alias)
			}
		}
		sort.Strings(view.Models[i].Aliases)
	}
	return view, nil
}

func concretePricingModel(model string) bool {
	return strings.TrimSpace(model) != "" && !strings.ContainsAny(model, "*?")
}
