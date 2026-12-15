package model

import (
	"errors"
	"math"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const publicPriceUpdatedAtKey = "pricing.public_price_updated_at"

var groupPricingOptionAliases = map[string]string{
	"GroupRatio":                            "group_ratio_setting.group_ratio",
	"group_ratio_setting.group_ratio":       "GroupRatio",
	"GroupGroupRatio":                       "group_ratio_setting.group_group_ratio",
	"group_ratio_setting.group_group_ratio": "GroupGroupRatio",
}

func PublicPriceUpdatedAt() string {
	common.OptionMapRWMutex.RLock()
	value := common.OptionMap[publicPriceUpdatedAtKey]
	common.OptionMapRWMutex.RUnlock()
	if _, err := time.Parse(time.RFC3339, value); err != nil {
		return ""
	}
	return value
}

// publicPricingOptionSnapshot returns the currently effective value of a
// pricing option that is stored outside the model pricing write path.
func publicPricingOptionSnapshot(key string) func() string {
	switch key {
	case ratio_setting.OfficialModelPricingOptionKey:
		return ratio_setting.OfficialModelPricingJSON
	case "GroupRatio", "group_ratio_setting.group_ratio":
		return ratio_setting.GroupRatio2JSONString
	case "GroupGroupRatio", "group_ratio_setting.group_group_ratio":
		return ratio_setting.GroupGroupRatio2JSONString
	case "group_ratio_setting.group_special_usable_group":
		return func() string { return ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup.MarshalJSONString() }
	case "UserUsableGroups":
		return setting.UserUsableGroups2JSONString
	case ratio_setting.GroupTierOptionKey:
		return func() string {
			encoded, _ := common.Marshal(ratio_setting.GetGroupTiersCopy())
			return string(encoded)
		}
	case "ModelQuotaType":
		return ratio_setting.ModelQuotaType2JSONString
	case "ModelGridPricing":
		return ratio_setting.ModelGridPricing2JSONString
	case "ModelUpstreamCostMarkup":
		return ratio_setting.UpstreamCostMarkup2JSONString
	case "QuotaPerUnit":
		return func() string { return strconv.FormatFloat(common.QuotaPerUnit, 'g', -1, 64) }
	default:
		return nil
	}
}

func pricingOptionChanged(key, before, after string) (bool, error) {
	if key == "QuotaPerUnit" {
		a, _ := strconv.ParseFloat(before, 64)
		b, err := strconv.ParseFloat(after, 64)
		if err != nil || b <= 0 || math.IsInf(b, 0) || math.IsNaN(b) {
			return false, errors.New("QuotaPerUnit must be a finite positive number")
		}
		return a != b, nil
	}
	if !strings.HasPrefix(strings.TrimSpace(after), "{") {
		return false, errors.New("pricing option must be a JSON object")
	}
	var oldValue, newValue any
	switch key {
	case "GroupRatio", "group_ratio_setting.group_ratio", "ModelUpstreamCostMarkup":
		oldValue, newValue = new(map[string]float64), new(map[string]float64)
	case "GroupGroupRatio", "group_ratio_setting.group_group_ratio":
		oldValue, newValue = new(map[string]map[string]float64), new(map[string]map[string]float64)
	case "group_ratio_setting.group_special_usable_group":
		oldValue, newValue = new(map[string]map[string]string), new(map[string]map[string]string)
	case "UserUsableGroups":
		oldValue, newValue = new(map[string]string), new(map[string]string)
	case ratio_setting.GroupTierOptionKey:
		oldValue, newValue = new(map[string]ratio_setting.GroupTierEntry), new(map[string]ratio_setting.GroupTierEntry)
	case "ModelQuotaType":
		oldValue, newValue = new(map[string]int), new(map[string]int)
	default:
		oldValue, newValue = new(map[string]any), new(map[string]any)
	}
	if err := common.UnmarshalJsonStr(after, newValue); err != nil {
		return false, err
	}
	if err := common.UnmarshalJsonStr(before, oldValue); err != nil {
		return true, nil
	}
	return !reflect.DeepEqual(oldValue, newValue), nil
}

func recordPublicPriceUpdate(tx *gorm.DB) (string, error) {
	row := Option{Key: publicPriceUpdatedAtKey}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
		return "", err
	}
	if err := lockForUpdate(tx).Where(&Option{Key: publicPriceUpdatedAtKey}).Take(&row).Error; err != nil {
		return "", err
	}
	timestamp := time.Now().UTC().Format(time.RFC3339Nano)
	return timestamp, tx.Model(&row).Update("value", timestamp).Error
}
