package model

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var optionMutationMu sync.Mutex

// ReadOptionState keeps related runtime getters on one published option revision.
func ReadOptionState(read func() error) error {
	optionMutationMu.Lock()
	defer optionMutationMu.Unlock()
	return read()
}

const optionWriteLockKey = "internal.option_write_lock"

// The write precedes reads, including on SQLite. A permanent row also locks
// absent keys, where SELECT FOR UPDATE alone cannot serialize first inserts.
func lockOptionWrites(tx *gorm.DB) error {
	row := Option{Key: optionWriteLockKey}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
		return err
	}
	return tx.Model(&row).Update("value", gorm.Expr("value")).Error
}

type OptionConflictError struct {
	Key     string
	Current *string
}

func (e *OptionConflictError) Error() string { return "option changed; reload before saving" }

// EffectiveOptionValue matches the strings exposed by GET /api/option/.
func EffectiveOptionValue(key string) (string, bool) {
	var values map[string]string
	switch key {
	case "billing_setting.billing_mode":
		values = billing_setting.GetBillingModeCopy()
	case "billing_setting.billing_expr":
		values = billing_setting.GetBillingExprCopy()
	default:
		common.OptionMapRWMutex.RLock()
		defer common.OptionMapRWMutex.RUnlock()
		value, found := common.OptionMap[key]
		return value, found
	}
	encoded, _ := common.Marshal(values)
	return string(encoded), true
}

// OptionSnapshot waits until a local writer has finished publishing its commit.
func OptionSnapshot() map[string]string {
	optionMutationMu.Lock()
	defer optionMutationMu.Unlock()
	common.OptionMapRWMutex.RLock()
	options := maps.Clone(common.OptionMap)
	common.OptionMapRWMutex.RUnlock()
	if options == nil {
		options = make(map[string]string)
	}
	for _, key := range []string{"billing_setting.billing_mode", "billing_setting.billing_expr"} {
		options[key], _ = EffectiveOptionValue(key)
	}
	return options
}

func UpdateOptionsAtomic(values map[string]string, expected map[string]json.RawMessage, validate func() error) error {
	return updateOptionsBulk(values, func(tx *gorm.DB) error {
		if validate != nil {
			if err := validate(); err != nil {
				return err
			}
		}
		for _, key := range slices.Sorted(maps.Keys(expected)) {
			raw := bytes.TrimSpace(expected[key])
			row := Option{Key: key}
			err := tx.Where(&Option{Key: key}).Take(&row).Error
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			current, found := row.Value, err == nil
			if key == "billing_setting.billing_mode" || key == "billing_setting.billing_expr" {
				// GET overlays built-in defaults on these two maps, stored or not.
				// The overlay depends on prices another instance may have just saved.
				stored := make(map[string]string)
				if found {
					if err := common.UnmarshalJsonStr(current, &stored); err != nil {
						return err
					}
				}
				pricing, _, _, err := readModelPricingMaps(tx)
				if err != nil {
					return err
				}
				for name, expression := range billing_setting.GetBuiltinBillingExprCopy() {
					mode, configured := pricing["billing_setting.billing_mode"][name]
					if !configured {
						alias := ratio_setting.FormatMatchingModelName(name)
						_, ratio := pricing["ModelRatio"][alias]
						_, price := pricing["ModelPrice"][alias]
						if ratio || price {
							continue
						}
						mode = billing_setting.BillingModeTieredExpr
					}
					if mode != billing_setting.BillingModeTieredExpr {
						continue
					}
					if _, configured := stored[name]; !configured {
						if key == "billing_setting.billing_expr" {
							stored[name] = expression
						} else {
							stored[name] = billing_setting.BillingModeTieredExpr
						}
					}
				}
				encoded, err := common.Marshal(stored)
				if err != nil {
					return err
				}
				current, found = string(encoded), true
			} else if !found {
				current, found = EffectiveOptionValue(key)
			}
			matches := !found && bytes.Equal(raw, []byte("null"))
			if found && !bytes.Equal(raw, []byte("null")) {
				var wanted string
				if raw[0] == '"' {
					matches = common.Unmarshal(raw, &wanted) == nil && wanted == current
				} else {
					matches = optionJSONEqual(raw, []byte(current))
				}
			}
			if !matches {
				conflict := &OptionConflictError{Key: key}
				if found && !IsSensitiveOptionKey(key) {
					conflict.Current = &current
				}
				return conflict
			}
		}
		return nil
	})
}

func optionJSONEqual(a, b json.RawMessage) bool {
	if common.GetJsonType(a) != common.GetJsonType(b) {
		return false
	}
	switch common.GetJsonType(a) {
	case "object":
		var left, right map[string]json.RawMessage
		if common.Unmarshal(a, &left) != nil || common.Unmarshal(b, &right) != nil || len(left) != len(right) {
			return false
		}
		for key, value := range left {
			if !optionJSONEqual(value, right[key]) {
				return false
			}
		}
		return true
	case "array":
		var left, right []json.RawMessage
		if common.Unmarshal(a, &left) != nil || common.Unmarshal(b, &right) != nil || len(left) != len(right) {
			return false
		}
		for i := range left {
			if !optionJSONEqual(left[i], right[i]) {
				return false
			}
		}
		return true
	case "string":
		var left, right string
		return common.Unmarshal(a, &left) == nil && common.Unmarshal(b, &right) == nil && left == right
	case "number":
		precision := uint(max(len(a), len(b))*4 + 64)
		left, _, err := big.ParseFloat(string(bytes.TrimSpace(a)), 10, precision, big.ToNearestEven)
		right, _, otherErr := big.ParseFloat(string(bytes.TrimSpace(b)), 10, precision, big.ToNearestEven)
		return err == nil && otherErr == nil && left.Cmp(right) == 0
	default:
		return bytes.Equal(bytes.TrimSpace(a), bytes.TrimSpace(b))
	}
}

// Match the types consumed by runtime loaders, without calling those loaders.
func validateOptionJSON(key, value string) error {
	var target any
	switch key {
	case "ModelRatio", "CompletionRatio", "ModelPrice", "ImageRatio", "AudioRatio", "AudioCompletionRatio", "CacheRatio", "CreateCacheRatio", "GroupRatio", "TopupGroupRatio", "ModelUpstreamCostMarkup":
		target = new(map[string]float64)
	case "GroupGroupRatio":
		target = new(map[string]map[string]float64)
	case "UserUsableGroups":
		target = new(map[string]string)
	case "ModelQuotaType":
		target = new(map[string]int)
	case "ModelGridPricing":
		target = new(map[string]ratio_setting.GridPricingInfo)
	case "Chats":
		target = new([]map[string]string)
	case "PayMethods":
		target = new([]map[string]string)
	case "ModelRequestRateLimitGroup":
		return setting.CheckModelRequestRateLimitGroup(value)
	case "ModelRequestRateLimitModels":
		return setting.CheckModelRequestRateLimitModels(value)
	}
	if target != nil {
		return common.UnmarshalJsonStr(value, target)
	}
	name, field, ok := strings.Cut(key, ".")
	if !ok {
		return nil
	}
	cfg := config.GlobalConfig.Get(name)
	if cfg == nil {
		return nil
	}
	typ := reflect.TypeOf(cfg)
	if typ.Kind() != reflect.Pointer || typ.Elem().Kind() != reflect.Struct {
		return nil
	}
	for i := range typ.Elem().NumField() {
		f := typ.Elem().Field(i)
		if strings.Split(f.Tag.Get("json"), ",")[0] != field {
			continue
		}
		switch f.Type.Kind() {
		case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Struct:
			return common.UnmarshalJsonStr(value, reflect.New(f.Type).Interface())
		}
	}
	return nil
}

func validatePricingOptionUpdates(tx *gorm.DB, values map[string]string) error {
	updates := make(map[string]string)
	for key, value := range values {
		if IsModelPricingOption(key) {
			updates[key] = value
		}
	}
	if len(updates) > 0 {
		pricing, _, _, err := readModelPricingMaps(tx)
		if err != nil {
			return err
		}
		if err := validateModelPricingOptions(pricing, updates); err != nil {
			return err
		}
	}
	return nil
}

func prepareRequestPolicy(tx *gorm.DB, values map[string]string) (*RequestPolicySnapshot, error) {
	updates := make(map[string]string)
	for key, value := range values {
		if IsRequestPolicyOption(key) {
			updates[key] = value
		}
	}
	if len(updates) == 0 {
		return nil, nil
	}
	keys := make([]any, 0, len(requestPolicyDefaults))
	for key := range requestPolicyDefaults {
		if IsRequestPolicyOption(key) {
			keys = append(keys, key)
		}
	}
	var rows []Option
	if err := tx.Where(clause.IN{Column: clause.Column{Name: "key"}, Values: keys}).Find(&rows).Error; err != nil {
		return nil, err
	}
	options := make(map[string]string, len(rows)+len(updates))
	for _, row := range rows {
		options[row.Key] = row.Value
	}
	maps.Copy(options, updates)
	return BuildRequestPolicy(options)
}

func saveOptionValues(tx *gorm.DB, values map[string]string) (string, error) {
	pricingChanged := false
	for _, k := range slices.Sorted(maps.Keys(values)) {
		v := values[k]
		option := Option{Key: k}
		if err := lockForUpdate(tx).FirstOrCreate(&option, Option{Key: k}).Error; err != nil {
			return "", err
		}
		snapshot := publicPricingOptionSnapshot(k)
		if snapshot != nil || IsModelPricingOption(k) {
			before := option.Value
			if before == "" {
				if snapshot != nil {
					before = snapshot()
				} else {
					encoded, err := common.Marshal(defaultPricingMaps()[k])
					if err != nil {
						return "", err
					}
					before = string(encoded)
				}
			}
			changed, err := pricingOptionChanged(k, before, v)
			if err != nil {
				return "", err
			}
			pricingChanged = pricingChanged || changed
		}
		option.Value = v
		if err := tx.Save(&option).Error; err != nil {
			return "", err
		}
	}
	if pricingChanged {
		return recordPublicPriceUpdate(tx)
	}
	return "", nil
}

func invalidateOptionPricing(values map[string]string) {
	for key := range values {
		if publicPricingOptionSnapshot(key) != nil || IsModelPricingOption(key) {
			InvalidatePricingCache()
			ratio_setting.InvalidateExposedDataCache()
			return
		}
	}
}
