package service

import (
	"context"
	"sort"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/gemini"
)

// GetAntigravityGeminiModels uses the same account and composite mappings as
// forwarding. requestedModel selects a detail entry; an empty value lists IDs.
func (s *GatewayService) GetAntigravityGeminiModels(ctx context.Context, group *Group, requestedModel string, forced bool) ([]gemini.Model, error) {
	var groupID *int64
	if group != nil {
		groupID = &group.ID
	}
	if forced {
		ctx = context.WithValue(ctx, ctxkey.ForcePlatform, PlatformAntigravity)
	}
	var accounts []Account
	var err error
	if groupID != nil {
		accounts, err = s.accountRepo.ListSchedulableByGroupID(ctx, *groupID)
	} else {
		accounts, err = s.accountRepo.ListSchedulable(ctx)
	}
	if err != nil {
		return nil, err
	}
	modelSet := make(map[string]struct{})
	if groupID != nil && s.channelService != nil {
		channel, err := s.channelService.GetChannelForGroup(ctx, *groupID)
		if err != nil {
			return nil, err
		}
		if channel != nil {
			for model := range channel.ModelMapping[PlatformAntigravity] {
				modelSet[model] = struct{}{}
			}
		}
	}
	for i := range accounts {
		if accounts[i].Platform == PlatformAntigravity {
			for model := range accounts[i].GetModelMapping() {
				modelSet[model] = struct{}{}
			}
		}
	}
	composite := group != nil && group.Platform == PlatformComposite && !forced
	if composite {
		routeModels, err := s.GetCompositeRouteModels(ctx, groupID, CompositeRouteEndpointGemini)
		if err != nil {
			return nil, err
		}
		for _, model := range routeModels {
			modelSet[model] = struct{}{}
		}
	}
	models := make([]string, 0, len(modelSet))
	for model := range modelSet {
		models = append(models, model)
	}
	sort.Strings(models)
	if requestedModel != "" {
		models = []string{requestedModel}
	}
	if group != nil && group.ModelAllowlistEnabled() {
		models = group.ModelAllowlist.FilterForListing(models)
	}
	result := make([]gemini.Model, 0, len(models))
	for _, publicModel := range models {
		modelCtx := ctx
		upstreamModel := publicModel
		if composite && s.compositeResolver != nil {
			decision, err := s.compositeResolver.Resolve(ctx, group.ID, publicModel, CompositeRouteEndpointGemini)
			if err != nil {
				return nil, err
			}
			if decision.Matched {
				if decision.TargetPlatform != PlatformAntigravity {
					continue
				}
				upstreamModel = decision.UpstreamModel
				modelCtx = WithCompositeRouteDecision(modelCtx, decision)
			}
		}
		// Gemini catalogs resolve channel entries in the same concrete platform
		// context as the request router, including composite groups.
		modelCtx = WithResolvedTargetPlatform(modelCtx, PlatformAntigravity)
		if s.checkChannelPricingRestriction(modelCtx, groupID, upstreamModel) {
			continue
		}
		channelMapping, _ := s.ResolveChannelMappingAndRestrict(modelCtx, groupID, upstreamModel)
		if channelMapping.Mapped {
			upstreamModel = channelMapping.MappedModel
		}
		for i := range accounts {
			account := &accounts[i]
			if account.Platform != PlatformAntigravity {
				continue
			}
			if !s.isModelSupportedByAccountWithContext(modelCtx, account, upstreamModel) ||
				s.isStickyAccountUpstreamRestricted(modelCtx, groupID, account, upstreamModel) {
				continue
			}
			mapped := resolveAccountUpstreamModel(account, upstreamModel)
			if mapped == "" || strings.HasPrefix(strings.ToLower(strings.TrimSpace(mapped)), "claude-") ||
				(account.Type != AccountTypeAPIKey && !isAntigravityGeminiModel(mapped)) {
				continue
			}
			model := gemini.FallbackModel(mapped)
			model.Name = "models/" + strings.TrimPrefix(publicModel, "models/")
			result = append(result, model)
			break
		}
	}
	return result, nil
}
