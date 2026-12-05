package controller

import (
	"maps"
	"slices"

	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"github.com/go-fuego/fuego"
)

// IMSAPIVersion is the version of the read-only /api/ims/v1 contract.
const IMSAPIVersion = "1"

// Features this gateway offers IMS. IMS refuses a write whose feature is
// missing, so only what is implemented is listed.
const (
	IMSFeatureAtomicOptionBatch  = "atomic_option_batch"
	IMSFeatureChannelStatusRoute = "channel_status_route"
	IMSFeatureGroupTiers         = "group_tiers"
	IMSFeatureFreeTierInvariant  = "free_tier_invariant"
)

type IMSCapabilities struct {
	APIVersion string   `json:"api_version"`
	Features   []string `json:"features"`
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
		Features:   []string{IMSFeatureAtomicOptionBatch, IMSFeatureChannelStatusRoute, IMSFeatureGroupTiers, IMSFeatureFreeTierInvariant},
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
