package setting

import (
	"fmt"
	"slices"
	"strconv"
	"sync/atomic"

	"github.com/QuantumNous/new-api/common"
)

const DefaultMaxTokenAutoGroups = 5

var autoGroups atomic.Value

var DefaultUseAutoGroup = false

var maxTokenAutoGroups atomic.Int64

func init() {
	autoGroups.Store([]string{"default"})
	maxTokenAutoGroups.Store(DefaultMaxTokenAutoGroups)
}

func ContainsAutoGroup(group string) bool {
	return slices.Contains(autoGroups.Load().([]string), group)
}

func parseAutoGroups(jsonString string) ([]string, error) {
	var items []*string
	if err := common.UnmarshalJsonStr(jsonString, &items); err != nil {
		return nil, err
	}
	if items == nil {
		return nil, fmt.Errorf("AutoGroups must be a JSON array of strings")
	}
	groups := make([]string, len(items))
	for i, item := range items {
		if item == nil {
			return nil, fmt.Errorf("AutoGroups must be a JSON array of strings")
		}
		groups[i] = *item
	}
	return groups, nil
}

func ValidateAutoGroupsJsonString(jsonString string) error {
	_, err := parseAutoGroups(jsonString)
	return err
}

func UpdateAutoGroupsByJsonString(jsonString string) error {
	groups, err := parseAutoGroups(jsonString)
	if err != nil {
		return err
	}
	autoGroups.Store(groups)
	return nil
}

func AutoGroups2JsonString() string {
	jsonBytes, err := common.Marshal(autoGroups.Load().([]string))
	if err != nil {
		return "[]"
	}
	return string(jsonBytes)
}

func GetAutoGroups() []string {
	return slices.Clone(autoGroups.Load().([]string))
}

func GetMaxTokenAutoGroups() int {
	return int(maxTokenAutoGroups.Load())
}

func ValidateMaxTokenAutoGroups(value string) error {
	maxCount, err := strconv.Atoi(value)
	if err != nil || maxCount <= 0 {
		return fmt.Errorf("MaxTokenAutoGroups must be a positive integer")
	}
	return nil
}

func UpdateMaxTokenAutoGroups(value string) error {
	if err := ValidateMaxTokenAutoGroups(value); err != nil {
		return err
	}
	maxCount, _ := strconv.Atoi(value)
	maxTokenAutoGroups.Store(int64(maxCount))
	return nil
}
