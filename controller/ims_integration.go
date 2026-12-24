package controller

import (
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"github.com/go-fuego/fuego"
)

type IMSLanePricing struct {
	Model                      string   `json:"model"`
	BillingModel               string   `json:"billing_model"`
	QuotaPerUnit               float64  `json:"quota_per_unit"`
	BillingMode                string   `json:"billing_mode"`
	ModelRatio                 *float64 `json:"model_ratio"`
	ModelRatioConfigured       bool     `json:"model_ratio_configured"`
	CompletionRatio            *float64 `json:"completion_ratio"`
	CompletionRatioLocked      bool     `json:"completion_ratio_locked"`
	CacheRatio                 *float64 `json:"cache_ratio"`
	CacheRatioConfigured       bool     `json:"cache_ratio_configured"`
	CreateCacheRatio           *float64 `json:"create_cache_ratio"`
	CreateCacheRatioConfigured bool     `json:"create_cache_ratio_configured"`
	FixedPrice                 *float64 `json:"fixed_price"`
	GroupRatio                 *float64 `json:"group_ratio"`
	GroupRatioConfigured       bool     `json:"group_ratio_configured"`
	HasGroupOverride           bool     `json:"has_group_override"`
	Eligible                   bool     `json:"eligible"`
	Reason                     *string  `json:"reason"`
}

// GetIMSLanePricing is structural planning/readback, never permission to enable a channel.
func GetIMSLanePricing(c fuego.ContextNoBody) (*dto.Response[IMSLanePricing], error) {
	query := c.Request().URL.Query()
	if len(query) != 2 || len(query["model"]) != 1 || len(query["group"]) != 1 {
		return dto.Fail[IMSLanePricing]("Invalid parameters")
	}
	name, group := query.Get("model"), query.Get("group")
	if !validIMSLaneIdentifier(name, 128, true) || !validIMSLaneIdentifier(group, 64, false) || strings.EqualFold(group, "auto") || strings.EqualFold(group, "all") {
		return dto.Fail[IMSLanePricing]("Invalid parameters")
	}
	result := IMSLanePricing{Model: name}
	err := model.ReadOptionState(func() error {
		result.BillingModel = helper.ResolveBillingModelName(name)
		billingModel := result.BillingModel
		result.BillingMode = billing_setting.GetBillingMode(billingModel)
		result.QuotaPerUnit = common.QuotaPerUnit
		invalid := result.QuotaPerUnit <= 0 || math.IsNaN(result.QuotaPerUnit) || math.IsInf(result.QuotaPerUnit, 0)
		if invalid {
			result.QuotaPerUnit = 0
		}
		modelRatio, _, matched := ratio_setting.GetModelRatio(billingModel)
		result.ModelRatioConfigured = ratio_setting.HasConfiguredModelRatio(billingModel)
		if result.ModelRatioConfigured {
			result.ModelRatio = &modelRatio
		}
		completion := ratio_setting.GetCompletionRatioInfo(billingModel)
		result.CompletionRatioLocked = completion.Locked
		var configuredCompletion map[string]float64
		if err := common.UnmarshalJsonStr(ratio_setting.CompletionRatio2JSONString(), &configuredCompletion); err != nil {
			return err
		}
		_, completionConfigured := configuredCompletion[ratio_setting.FormatMatchingModelName(billingModel)]
		if completionConfigured || completion.Locked || result.ModelRatioConfigured {
			result.CompletionRatio = &completion.Ratio
		}
		cache, configured := ratio_setting.GetCacheRatio(billingModel)
		result.CacheRatioConfigured = configured
		if configured || helper.HasPriceOrRatioEntry(billingModel) {
			result.CacheRatio = &cache
		}
		creation, configured := ratio_setting.GetCreateCacheRatio(billingModel)
		result.CreateCacheRatioConfigured = configured
		if configured || helper.HasPriceOrRatioEntry(billingModel) {
			result.CreateCacheRatio = &creation
		}
		if fixed, configured := ratio_setting.GetModelPrice(billingModel, false); configured {
			result.FixedPrice = &fixed
		}
		result.GroupRatioConfigured = ratio_setting.ContainsGroupRatio(group)
		if result.GroupRatioConfigured {
			ratio := ratio_setting.GetGroupRatio(group)
			result.GroupRatio = &ratio
		}
		for _, groups := range ratio_setting.GetGroupRatioSetting().GroupGroupRatio.ReadAll() {
			if _, exists := groups[group]; exists {
				result.HasGroupOverride = true
				break
			}
		}
		for _, value := range []*float64{result.ModelRatio, result.CompletionRatio, result.CacheRatio, result.CreateCacheRatio, result.FixedPrice, result.GroupRatio} {
			if value != nil && (*value < 0 || math.IsNaN(*value) || math.IsInf(*value, 0)) {
				invalid = true
			}
		}
		reason := ""
		switch {
		case invalid:
			reason = "invalid_pricing"
			for _, field := range []**float64{&result.ModelRatio, &result.CompletionRatio, &result.CacheRatio, &result.CreateCacheRatio, &result.FixedPrice, &result.GroupRatio} {
				if *field != nil && (**field < 0 || math.IsNaN(**field) || math.IsInf(**field, 0)) {
					*field = nil
				}
			}
		case billingModel != name || matched != billingModel || ratio_setting.FormatMatchingModelName(billingModel) != billingModel:
			reason = "billing_model_alias"
		case result.BillingMode == billing_setting.BillingModeTieredExpr:
			reason = "tiered_billing"
		case result.BillingMode != billing_setting.BillingModeRatio:
			reason = "unsupported_billing_mode"
		case result.FixedPrice != nil:
			reason = "fixed_price"
		case result.HasGroupOverride:
			reason = "group_override"
		default:
			var err error
			reason, err = model.LaneCachePricingReason(billingModel, group)
			if err != nil {
				return err
			}
		}
		result.Eligible = reason == ""
		if reason != "" {
			result.Reason = &reason
		}
		return nil
	})
	if err != nil {
		return dto.Fail[IMSLanePricing]("Failed to read option")
	}
	return dto.Ok(result)
}

func validIMSLaneIdentifier(value string, limit int, modelName bool) bool {
	if len(value) == 0 || len(value) > limit {
		return false
	}
	for i, c := range value {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
			continue
		}
		if i == 0 || !strings.ContainsRune("_.:-", c) && !(modelName && strings.ContainsRune("/@+", c)) {
			return false
		}
	}
	for part := range strings.SplitSeq(value, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

// IMSAPIVersion is the version of the read-only /api/ims/v1 contract.
const IMSAPIVersion = "1"

// Features this gateway offers IMS. IMS refuses a write whose feature is
// missing, so only what is implemented is listed.
const (
	IMSFeatureAtomicOptionBatch          = "atomic_option_batch"
	IMSFeatureOptionBatchGuards          = "option_batch_guards"
	IMSFeatureChannelStatusRoute         = "channel_status_route"
	IMSFeatureGroupTiers                 = "group_tiers"
	IMSFeatureFreeTierInvariant          = "free_tier_invariant"
	IMSFeatureLaneCachePricingV1         = "lane_cache_pricing_v1"
	IMSFeatureModelMetadataOnlyCASV1     = "model_metadata_only_cas_v1"
	IMSFeatureModelMetadataEnsureV1      = "model_metadata_ensure_v1"
	IMSFeatureModelMetadataDescriptionV1 = "model_metadata_description_v1"
)

type IMSCapabilities struct {
	APIVersion string   `json:"api_version"`
	Features   []string `json:"features"`
	// ChannelStatusCAS reports that the channel status route takes
	// expected_version and operation_id.
	ChannelStatusCAS bool `json:"channel_status_cas"`
}

type IMSGroupTier struct {
	Group        string  `json:"group"`
	Tier         string  `json:"tier"`
	Ratio        float64 `json:"ratio"`
	Public       bool    `json:"public"`
	ImsManaged   bool    `json:"ims_managed"`
	Usable       bool    `json:"usable"`
	Online       bool    `json:"online"`
	DisplayOrder int     `json:"display_order"`
}

type IMSGroupTiers struct {
	Version string         `json:"version"`
	Tiers   []IMSGroupTier `json:"tiers"`
}

// GetIMSCapabilities lists what IMS may rely on from this gateway.
func GetIMSCapabilities(c fuego.ContextNoBody) (*dto.Response[IMSCapabilities], error) {
	return dto.Ok(IMSCapabilities{
		APIVersion: IMSAPIVersion,
		Features:   []string{IMSFeatureAtomicOptionBatch, IMSFeatureChannelStatusRoute, IMSFeatureGroupTiers, IMSFeatureFreeTierInvariant, IMSFeatureLaneCachePricingV1, IMSFeatureModelMetadataOnlyCASV1, IMSFeatureModelMetadataEnsureV1, IMSFeatureModelMetadataDescriptionV1, IMSFeatureOptionBatchGuards},

		ChannelStatusCAS: true,
	})
}

// GetIMSGroupTiers returns the group tier registry with the ratio each group
// bills at, whether users may pick it and whether a channel serves it. Groups
// are ordered by display order, then name.
func GetIMSGroupTiers(c fuego.ContextNoBody) (*dto.Response[IMSGroupTiers], error) {
	live, err := model.GroupsWithEnabledChannel()
	if err != nil {
		return dto.Fail[IMSGroupTiers](err.Error())
	}
	version := ratio_setting.TiersVersion()
	registry := ratio_setting.GetGroupTiersCopy()
	ratios := ratio_setting.GetGroupRatioCopy()
	usable := setting.GetUserUsableGroupsCopy()
	tiers := make([]IMSGroupTier, 0, len(registry))
	for _, group := range slices.Sorted(maps.Keys(registry)) {
		entry := registry[group]
		ratio, ok := ratios[group]
		if !ok {
			ratio = 1
		}
		_, isUsable := usable[group]
		tiers = append(tiers, IMSGroupTier{
			Group:        group,
			Tier:         string(entry.Tier),
			Ratio:        ratio,
			Public:       entry.Public,
			ImsManaged:   entry.ImsManaged,
			Usable:       isUsable,
			Online:       live[group],
			DisplayOrder: entry.DisplayOrder,
		})
	}
	slices.SortStableFunc(tiers, func(a, b IMSGroupTier) int { return a.DisplayOrder - b.DisplayOrder })
	return dto.Ok(IMSGroupTiers{Version: version, Tiers: tiers})
}
