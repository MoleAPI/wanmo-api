package ratio_setting

import (
	"errors"
	"math"
	"net/url"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/types"
)

const OfficialModelPricingOptionKey = "OfficialModelPricing"

// Rates use USD per million tokens, or USD per image/call for fixed pricing.
type OfficialModelPriceEntry struct {
	Input           *float64 `json:"input,omitempty"`
	Output          *float64 `json:"output,omitempty"`
	CacheRead       *float64 `json:"cache_read,omitempty"`
	CacheWrite      *float64 `json:"cache_write,omitempty"`
	Fixed           *float64 `json:"fixed,omitempty"`
	SourceURL       string   `json:"source_url"`
	SourceCheckedAt string   `json:"source_checked_at"`
}

var officialModelPricing = types.NewRWMap[string, OfficialModelPriceEntry]()

func ValidOfficialPriceSource(source string) bool {
	u, err := url.Parse(source)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil
}

func ParseOfficialModelPricing(value string) (map[string]OfficialModelPriceEntry, error) {
	var entries map[string]OfficialModelPriceEntry
	if !strings.HasPrefix(strings.TrimSpace(value), "{") {
		return nil, errors.New("official model pricing must be a JSON object")
	}
	if err := common.UnmarshalJsonStr(value, &entries); err != nil {
		return nil, errors.New("invalid official model pricing JSON")
	}
	for name, entry := range entries {
		if strings.TrimSpace(name) == "" || (entry.SourceURL != "" && !ValidOfficialPriceSource(entry.SourceURL)) {
			return nil, errors.New("official model pricing requires model names and HTTP(S) source URLs")
		}
		for _, rate := range []*float64{entry.Input, entry.Output, entry.CacheRead, entry.CacheWrite, entry.Fixed} {
			if rate != nil && (*rate < 0 || math.IsNaN(*rate) || math.IsInf(*rate, 0)) {
				return nil, errors.New("official model rates must be finite and non-negative")
			}
		}
	}
	return entries, nil
}

func UpdateOfficialModelPricing(value string) error {
	_, err := ParseOfficialModelPricing(value)
	if err != nil {
		return err
	}
	return types.LoadFromJsonStringWithCallback(officialModelPricing, value, nil)
}

func OfficialModelPricingJSON() string {
	encoded, _ := common.Marshal(officialModelPricing.ReadAll())
	return string(encoded)
}

func GetOfficialModelPrice(name string) (OfficialModelPriceEntry, bool) {
	return officialModelPricing.Get(name)
}
