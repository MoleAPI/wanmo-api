package ratio_setting

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/types"
)

// GroupTier labels what a group's ratio means. The ratio itself stays in
// GroupRatio; the tier only constrains it, so no price lives in code.
type GroupTier string

const (
	// TierDefault is the standard price baseline: ratio 1 unless
	// AllowDefaultRatioOverride is set.
	TierDefault GroupTier = "default"
	// TierDiscount is a standing discount: 0 < ratio < 1.
	TierDiscount GroupTier = "discount"
	// TierRelay isolates relay or custom routes: ratio > 0.
	TierRelay GroupTier = "relay"
	// TierTemp is a limited promotion for the models its channels list:
	// 0 < ratio < 1.
	TierTemp GroupTier = "temp"
	// TierFree carries ":free" models only: ratio 0.
	TierFree GroupTier = "free"
	// TierCustom is a group with no tier constraint. Every group missing from
	// the registry is treated as custom, so existing lane groups keep working.
	TierCustom GroupTier = "custom"
)

// GroupTierOptionKey is the option that stores the registry.
const GroupTierOptionKey = "group_tier_setting.tiers"

var validGroupTiers = []GroupTier{TierDefault, TierDiscount, TierRelay, TierTemp, TierFree, TierCustom}

// GroupTierEntry is one group's tier and how it is shown.
type GroupTierEntry struct {
	Tier         GroupTier `json:"tier"`
	DisplayOrder int       `json:"display_order"`
	// Public shows the tier badge in the public catalog. Whether users may
	// pick the group is still decided by UserUsableGroups.
	Public bool `json:"public"`
	// ImsManaged lets IMS sync rules target the group.
	ImsManaged  bool   `json:"ims_managed"`
	Description string `json:"description,omitempty"`
	// AllowDefaultRatioOverride lets a default-tier group bill at a ratio
	// other than 1.
	AllowDefaultRatioOverride bool `json:"allow_default_ratio_override,omitempty"`
}

// GroupTierSetting is the group tier registry, keyed by group name. It starts
// empty, so every group is custom until an operator registers it. The four
// paid tiers of a deployment are registered like this, with the ratios kept
// in GroupRatio:
//
//	{"default":  {"tier": "default",  "display_order": 0, "public": true},
//	 "discount": {"tier": "discount", "display_order": 1, "public": true},
//	 "relay":    {"tier": "relay",    "display_order": 2, "ims_managed": true},
//	 "temp":     {"tier": "temp",     "display_order": 3, "public": true},
//	 "free":     {"tier": "free",     "display_order": 4, "public": true, "ims_managed": true}}
type GroupTierSetting struct {
	Tiers *types.RWMap[string, GroupTierEntry] `json:"tiers"`
}

var groupTierSetting = GroupTierSetting{Tiers: types.NewRWMap[string, GroupTierEntry]()}

func init() {
	config.GlobalConfig.Register("group_tier_setting", &groupTierSetting)
}

// GetGroupTier returns the registered entry of group. An unregistered group
// reports false and is custom.
func GetGroupTier(group string) (GroupTierEntry, bool) {
	return groupTierSetting.Tiers.Get(group)
}

// GetGroupTiersCopy returns the whole registry.
func GetGroupTiersCopy() map[string]GroupTierEntry {
	return groupTierSetting.Tiers.ReadAll()
}

// TiersVersion is a digest of the registry. It changes whenever an entry
// does, so a reader such as IMS can tell that its copy is stale.
func TiersVersion() string {
	tiers := GetGroupTiersCopy()
	type namedEntry struct {
		Group string         `json:"group"`
		Entry GroupTierEntry `json:"entry"`
	}
	ordered := make([]namedEntry, 0, len(tiers))
	for _, group := range slices.Sorted(maps.Keys(tiers)) {
		ordered = append(ordered, namedEntry{Group: group, Entry: tiers[group]})
	}
	encoded, _ := common.Marshal(ordered)
	return fmt.Sprintf("%x", sha256.Sum256(encoded))
}

// PublicGroupTiers maps each of groups that is registered as public to its
// tier. It returns nil when none is, so the caller's field can be omitted.
func PublicGroupTiers(groups []string) map[string]string {
	var result map[string]string
	for _, group := range groups {
		entry, ok := GetGroupTier(group)
		if !ok || !entry.Public {
			continue
		}
		if result == nil {
			result = make(map[string]string)
		}
		result[group] = string(entry.Tier)
	}
	return result
}

// ValidateGroupTiers checks a registry against the group ratios it would
// apply to. A registered group missing from groupRatio bills at 1, the same
// fallback GetGroupRatio uses.
func ValidateGroupTiers(next map[string]GroupTierEntry, groupRatio map[string]float64) error {
	for _, group := range slices.Sorted(maps.Keys(next)) {
		entry := next[group]
		if strings.TrimSpace(group) == "" {
			return errors.New("group tier needs a group name")
		}
		if !slices.Contains(validGroupTiers, entry.Tier) {
			return fmt.Errorf("group %s: unknown tier %q", group, entry.Tier)
		}
		ratio, ok := groupRatio[group]
		if !ok {
			ratio = 1
		}
		if _, _, reserved := AutoTier(group); reserved && (!ok || !ValidAutoTier(group, entry, ratio)) {
			return fmt.Errorf("invalid price or tier for reserved group %s", group)
		}
		switch entry.Tier {
		case TierFree:
			if ratio != 0 {
				return fmt.Errorf("group %s: a free tier group must have ratio 0, got %v", group, ratio)
			}
		case TierDiscount, TierTemp:
			if ratio <= 0 || ratio >= 1 {
				return fmt.Errorf("group %s: a %s tier group must have a ratio between 0 and 1, got %v", group, entry.Tier, ratio)
			}
		case TierRelay:
			if ratio <= 0 {
				return fmt.Errorf("group %s: a relay tier group must have a ratio above 0, got %v", group, ratio)
			}
		case TierDefault:
			if ratio != 1 && !entry.AllowDefaultRatioOverride {
				return fmt.Errorf("group %s: a default tier group must have ratio 1 unless allow_default_ratio_override is set, got %v", group, ratio)
			}
		}
	}
	return nil
}

// ErrGroupTiersConflict rejects a registry write based on a version that is
// no longer current.
var ErrGroupTiersConflict = errors.New("group tiers changed; reload before saving")

// CheckGroupTiers validates a new value of GroupTierOptionKey against the
// current group ratios. A non-empty expectedVersion must equal TiersVersion,
// so a writer cannot overwrite a registry it has not seen; an empty one
// skips the check, as callers from before the version did.
func CheckGroupTiers(jsonStr string, expectedVersion string) error {
	if expectedVersion != "" && expectedVersion != TiersVersion() {
		return ErrGroupTiersConflict
	}
	next := make(map[string]GroupTierEntry)
	if err := common.UnmarshalJsonStr(jsonStr, &next); err != nil {
		return fmt.Errorf("group tier registry must be a JSON object: %w", err)
	}
	return ValidateGroupTiers(next, GetGroupRatioCopy())
}
