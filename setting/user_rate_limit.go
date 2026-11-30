package setting

import (
	"errors"
	"github.com/QuantumNous/new-api/common"
	"sync"
)

const UserRateLimitTiersOption = "UserRateLimitTiersJSON"

type UserRateLimitTier struct {
	RPM         int64 `json:"rpm"`
	TPM         int64 `json:"tpm"`
	Concurrency int64 `json:"concurrency"`
}

var userRateTiers = struct {
	sync.RWMutex
	tiers map[string]UserRateLimitTier
}{tiers: map[string]UserRateLimitTier{
	"free":         {RPM: 10, TPM: 20000, Concurrency: 2},
	"payg":         {RPM: 60, TPM: 200000, Concurrency: 8},
	"subscription": {RPM: 120, TPM: 500000, Concurrency: 16},
}}

func ParseUserRateLimitTiers(value string) (map[string]UserRateLimitTier, error) {
	var tiers map[string]UserRateLimitTier
	if err := common.UnmarshalJsonStr(value, &tiers); err != nil {
		return nil, errors.New("invalid user rate limit tiers JSON")
	}
	for _, key := range []string{"free", "payg", "subscription"} {
		if _, ok := tiers[key]; !ok {
			return nil, errors.New("free, payg and subscription tiers are required")
		}
	}
	for key, tier := range tiers {
		if key == "" || tier.RPM < 1 || tier.RPM > 1000000 || tier.TPM < 1 || tier.TPM > 1000000000000 || tier.Concurrency < 1 || tier.Concurrency > 100000 {
			return nil, errors.New("user rate limit thresholds must be positive and bounded")
		}
	}
	return tiers, nil
}

func UpdateUserRateLimitTiers(value string) error {
	tiers, err := ParseUserRateLimitTiers(value)
	if err != nil {
		return err
	}
	userRateTiers.Lock()
	defer userRateTiers.Unlock()
	userRateTiers.tiers = tiers
	return nil
}

func UserRateLimitTiersJSON() string {
	userRateTiers.RLock()
	defer userRateTiers.RUnlock()
	data, _ := common.Marshal(userRateTiers.tiers)
	return string(data)
}

func GetUserRateLimitTier(key string) UserRateLimitTier {
	userRateTiers.RLock()
	defer userRateTiers.RUnlock()
	if tier, ok := userRateTiers.tiers[key]; ok {
		return tier
	}
	return userRateTiers.tiers["subscription"]
}

func FindUserRateLimitTier(key string) (UserRateLimitTier, bool) {
	userRateTiers.RLock()
	defer userRateTiers.RUnlock()
	tier, ok := userRateTiers.tiers[key]
	return tier, ok
}
