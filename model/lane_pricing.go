package model

import (
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
)

// LaneCachePricingReason checks non-secret model/route metadata, including
// disabled routes that IMS may be preparing to enable after its price readback.
func LaneCachePricingReason(name, group string) (string, error) {
	generation := jsplugin.DefaultRegistry.Generation()
	if _, task := generation.GetByModel(name); task {
		return "unsupported_model_type", nil
	}
	if _, task := ResolveTaskModelAlias(generation, name); task {
		return "unsupported_model_type", nil
	}
	if ratio_setting.ContainsAudioRatio(name) || ratio_setting.ContainsAudioCompletionRatio(name) ||
		operation_setting.GetGeminiInputAudioPricePerMillionTokens(name) > 0 || len(ratio_setting.GetGridPricingInfo(name)) > 0 {
		return "complex_metering", nil
	}
	if ratio, configured := ratio_setting.GetImageRatio(name); configured && ratio != 1 {
		return "complex_metering", nil
	}
	if quotaType, configured := ratio_setting.GetModelQuotaTypeOverride(name); configured && quotaType != 0 {
		return "complex_metering", nil
	}
	names := []string{name}
	var channels []Channel
	routeNames := []string{name, ratio_setting.RoutingMatchModelName(name), "*"}
	candidates := DB.Model(&Ability{}).Select("channel_id").Where("model IN ?", routeNames).Where(map[string]any{"group": []string{group, "all", "*"}})
	if err := DB.Select("type", "status", "models", "model_mapping", "setting").Where("id IN (?)", candidates).Find(&channels).Error; err != nil {
		return "", err
	}
	if len(channels) == 0 {
		// The distributor also accepts separator/case variants when no exact route exists.
		var alternatives []Ability
		if err := DB.Model(&Ability{}).Select("model").Distinct().Where(map[string]any{"group": []string{group, "all", "*"}}).Find(&alternatives).Error; err != nil {
			return "", err
		}
		for _, candidate := range alternatives {
			if candidate.Model != name && common.ModelNameFoldKey(candidate.Model) == common.ModelNameFoldKey(name) {
				return "billing_model_alias", nil
			}
		}
	}
	for _, channel := range channels {
		listed := channel.GetModels()
		if slices.Contains(listed, "*") {
			return "ambiguous_route", nil
		}
		if !slices.Contains(listed, name) {
			if slices.ContainsFunc(listed, func(candidate string) bool {
				return common.ModelNameFoldKey(candidate) == common.ModelNameFoldKey(name) || slices.Contains(routeNames, candidate)
			}) {
				return "billing_model_alias", nil
			}
			continue
		}
		if !publicPriceChannelRoute(channel.Type, channel.Setting).FlatRate {
			return "non_static_route", nil
		}
		switch channel.Type {
		case constant.ChannelTypeUnknown, constant.ChannelTypeCustom, constant.ChannelTypeAdvancedCustom:
			return "ambiguous_route", nil
		case constant.ChannelTypeMidjourney, constant.ChannelTypeMidjourneyPlus, constant.ChannelTypeSunoAPI,
			constant.ChannelTypeKling, constant.ChannelTypeJimeng, constant.ChannelTypeVidu, constant.ChannelTypeSubmodel,
			constant.ChannelTypeDoubaoVideo, constant.ChannelTypeSora, constant.ChannelTypeReplicate, constant.ChannelTypeTaskPlugin:
			return "unsupported_model_type", nil
		}
		if _, known := constant.ChannelTypeNames[channel.Type]; !known {
			return "ambiguous_route", nil
		}
		if channel.Type == constant.ChannelTypeOpenRouter && strings.Contains(strings.ToLower(name), "claude") {
			return "ambiguous_route", nil
		}
		upstream := name
		if channel.ModelMapping != nil && *channel.ModelMapping != "" {
			var mapping map[string]string
			if common.UnmarshalJsonStr(*channel.ModelMapping, &mapping) != nil {
				return "ambiguous_route", nil
			}
			var cycle bool
			upstream, cycle = followChannelModelMapping(mapping, name)
			if cycle {
				return "ambiguous_route", nil
			}
			if upstream != name {
				names = append(names, upstream)
			}
		}
		for _, endpoint := range common.GetEndpointTypesByChannelType(channel.Type, upstream) {
			switch endpoint {
			case constant.EndpointTypeOpenAI, constant.EndpointTypeOpenAIResponse, constant.EndpointTypeAnthropic, constant.EndpointTypeGemini:
			default:
				return "unsupported_model_type", nil
			}
		}
	}
	var metadata []Model
	if err := DB.Select("model_name", "name_rule", "endpoints").Where("model_name IN ? OR name_rule <> ?", names, NameRuleExact).Find(&metadata).Error; err != nil {
		return "", err
	}
	resolved := resolveModelMetadata(metadata, names)
	for _, candidate := range names {
		lower := strings.ToLower(candidate)
		if common.IsImageGenerationModel(candidate) {
			return "unsupported_model_type", nil
		}
		for _, marker := range []string{"audio", "realtime", "tts", "whisper", "video", "embedding", "rerank", "moderation", "sora", "suno"} {
			if strings.Contains(lower, marker) {
				return "unsupported_model_type", nil
			}
		}
		entry := resolved[candidate]
		if entry == nil || entry.Endpoints == "" {
			continue
		}
		endpoints, err := declaredEndpointNames(entry.Endpoints)
		if err != nil || len(endpoints) == 0 {
			return "ambiguous_route", nil
		}
		for _, endpoint := range endpoints {
			switch constant.EndpointType(endpoint) {
			case constant.EndpointTypeOpenAI, constant.EndpointTypeOpenAIResponse, constant.EndpointTypeAnthropic, constant.EndpointTypeGemini:
			default:
				return "unsupported_model_type", nil
			}
		}
	}
	return "", nil
}
