package controller

import (
	"cmp"
	"math"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
)

type publicPricingView struct {
	ratios        map[string]float64
	usable        map[string]string
	tiers         map[string]ratio_setting.GroupTierEntry
	updatedAt     string
	usdPerMillion float64
}

func newPublicPricingView(ratios map[string]float64, usable map[string]string) publicPricingView {
	return publicPricingView{
		ratios: ratios, usable: usable, tiers: ratio_setting.GetGroupTiersCopy(),
		updatedAt: model.PublicPriceUpdatedAt(), usdPerMillion: 1_000_000 / common.QuotaPerUnit,
	}
}

// Quote each reserved pool independently, even when a cheaper legacy offer shares its badge.
func (view publicPricingView) autoPrices(m model.Pricing) map[string]dto.PublicPriceOffer {
	if !m.Online {
		return nil
	}
	var prices map[string]dto.PublicPriceOffer
	for group, route := range m.PublicPriceRoutes {
		ratio, priced := view.ratios[group]
		_, usable := view.usable[group]
		if !priced || !usable || !route.FlatRate || !ratio_setting.ValidAutoTier(group, view.tiers[group], ratio) {
			continue
		}
		var offer dto.PublicPriceOffer
		if ratio == 0 {
			if !strings.HasSuffix(m.ModelName, ":free") {
				continue
			}
			offer.Tier = "free"
		} else {
			single := view
			single.ratios = map[string]float64{group: ratio}
			price, _ := single.offers(m)
			if price == nil {
				continue
			}
			offer = *price
		}
		if prices == nil {
			prices = make(map[string]dto.PublicPriceOffer)
		}
		prices[group] = offer
	}
	return prices
}

// offers quotes only rates proven to apply to every live route in a group.
func (view publicPricingView) offers(m model.Pricing) (*dto.PublicPriceOffer, []dto.PublicPriceOffer) {
	if !m.Online || len(m.PublicPriceRoutes) == 0 || len(m.GridPricing) > 0 {
		return nil, nil
	}

	base, unit := view.baseRates(m)
	if unit == "" {
		return nil, nil
	}
	best := make(map[ratio_setting.GroupTier]dto.PublicPriceOffer, 4)
	wildcard, servesAll := m.PublicPriceRoutes["all"]
	evaluateGroup := func(group string, ratio float64, route model.PublicPriceRoute, servesGroup bool) {
		entry, explicit := view.tiers[group]
		if !explicit {
			entry.Public = true
			switch {
			case ratio <= 0.20:
				entry.Tier = ratio_setting.TierTemp
			case ratio <= 0.60:
				entry.Tier = ratio_setting.TierDiscount
			case ratio <= 0.90:
				entry.Tier = ratio_setting.TierRelay
			default:
				entry.Tier = ratio_setting.TierDefault
			}
		}
		if group == "all" || group == "auto" || !entry.Public {
			return
		}
		switch entry.Tier {
		case ratio_setting.TierDefault, ratio_setting.TierDiscount, ratio_setting.TierRelay, ratio_setting.TierTemp:
		default:
			return
		}
		_, usable := view.usable[group]
		if !usable || ratio <= 0 || math.IsNaN(ratio) || math.IsInf(ratio, 0) ||
			(!servesGroup && !servesAll) || (servesGroup && !route.FlatRate) || (servesAll && !wildcard.FlatRate) {
			return
		}
		training := route.TrainingPolicy
		if !servesGroup {
			training = wildcard.TrainingPolicy
		} else if servesAll {
			training = model.MergePublicTrainingPolicies(training, wildcard.TrainingPolicy)
		}

		rates := dto.PublicPriceRates{}
		if unit == "usd_per_million_tokens" {
			rates.Input = scaledPublicRate(base.Input, ratio)
			rates.Output = scaledPublicRate(base.Output, ratio)
			if rates.Input == nil || rates.Output == nil {
				return
			}
			rates.CacheRead = scaledPublicRate(base.CacheRead, ratio)
			rates.CacheWrite = scaledPublicRate(base.CacheWrite, ratio)
		} else {
			rates.Fixed = scaledPublicRate(base.Fixed, ratio)
			if rates.Fixed == nil {
				return
			}
		}
		offer, seen := best[entry.Tier]
		if !seen || ratio < offer.Ratio {
			best[entry.Tier] = dto.PublicPriceOffer{
				Tier: string(entry.Tier), Ratio: ratio, Unit: unit, Rates: rates, TrainingPolicy: training, PriceUpdatedAt: view.updatedAt,
			}
		} else if ratio == offer.Ratio {
			offer.TrainingPolicy = model.MergePublicTrainingPolicies(offer.TrainingPolicy, training)
			best[entry.Tier] = offer
		}
	}
	if servesAll {
		for group, ratio := range view.ratios {
			route, servesGroup := m.PublicPriceRoutes[group]
			evaluateGroup(group, ratio, route, servesGroup)
		}
	} else {
		for group, route := range m.PublicPriceRoutes {
			if ratio, ok := view.ratios[group]; ok {
				evaluateGroup(group, ratio, route, true)
			}
		}
	}

	if len(best) == 0 {
		return nil, nil
	}
	offers := make([]dto.PublicPriceOffer, 0, len(best))
	official, officialKnown := ratio_setting.GetOfficialModelPrice(m.ModelName)
	for _, tier := range []ratio_setting.GroupTier{ratio_setting.TierDefault, ratio_setting.TierDiscount, ratio_setting.TierRelay, ratio_setting.TierTemp} {
		if offer, exists := best[tier]; exists {
			if officialKnown && ratio_setting.ValidOfficialPriceSource(official.SourceURL) && officialComparisonApplies(offer, official) {
				offer.Comparison = &dto.PublicPriceComparison{
					Kind: "provider_official", Rates: dto.PublicPriceRates{Input: official.Input, Output: official.Output, CacheRead: official.CacheRead, CacheWrite: official.CacheWrite, Fixed: official.Fixed},
					SourceURL: official.SourceURL, SourceCheckedAt: official.SourceCheckedAt,
				}
			}
			offers = append(offers, offer)
		}
	}
	slices.SortStableFunc(offers, func(a, b dto.PublicPriceOffer) int { return cmp.Compare(a.Ratio, b.Ratio) })
	return &offers[0], offers
}

func officialComparisonApplies(offer dto.PublicPriceOffer, official ratio_setting.OfficialModelPriceEntry) bool {
	if offer.Unit == "usd_per_million_tokens" {
		if official.Input == nil || official.Output == nil || official.Fixed != nil {
			return false
		}
	} else if official.Fixed == nil || official.Input != nil || official.Output != nil || official.CacheRead != nil || official.CacheWrite != nil {
		return false
	}
	cheaper := false
	for _, pair := range [][2]*float64{{offer.Rates.Input, official.Input}, {offer.Rates.Output, official.Output}, {offer.Rates.Fixed, official.Fixed}} {
		if pair[0] == nil {
			continue
		}
		if pair[1] == nil || *pair[0] > *pair[1] {
			return false
		}
		cheaper = cheaper || *pair[0] < *pair[1]
	}
	if offer.Rates.CacheRead != nil && official.CacheRead != nil {
		if *offer.Rates.CacheRead > *official.CacheRead {
			return false
		}
		cheaper = cheaper || *offer.Rates.CacheRead < *official.CacheRead
	}
	if offer.Rates.CacheWrite != nil && official.CacheWrite != nil {
		if *offer.Rates.CacheWrite > *official.CacheWrite {
			return false
		}
		cheaper = cheaper || *offer.Rates.CacheWrite < *official.CacheWrite
	}
	return cheaper
}

func (view publicPricingView) baseRates(m model.Pricing) (rates dto.PublicPriceRates, unit string) {
	if m.BillingMode == billing_setting.BillingModeTieredExpr {
		return expressionBaseRates(m)
	}
	if !m.HasPublicBaseRate {
		return rates, ""
	}
	if isFixedPriceQuota(m.QuotaType) {
		if m.PublicPerImage {
			return dto.PublicPriceRates{Fixed: &m.ModelPrice}, "usd_per_image"
		}
		return dto.PublicPriceRates{Fixed: &m.ModelPrice}, "usd_per_call"
	}
	input := m.ModelRatio * view.usdPerMillion
	output := input * m.CompletionRatio
	return dto.PublicPriceRates{
		Input: &input, Output: &output,
		CacheRead: scaledPublicRate(m.CacheRatio, input), CacheWrite: scaledPublicRate(m.CreateCacheRatio, input),
	}, "usd_per_million_tokens"
}

// expressionBaseRates quotes a billing expression, or the standard tier of a
// branching one, before the group ratio.
func expressionBaseRates(m model.Pricing) (rates dto.PublicPriceRates, unit string) {
	price, ok := billingexpr.QuoteFlatPrice(m.BillingExpr)
	if !ok {
		tiers, _ := billingexpr.QuotePriceTiers(m.BillingExpr)
		for _, tier := range tiers {
			if tier.Standard {
				return tokenPublicRates(tier.Tokens), "usd_per_million_tokens"
			}
		}
		return rates, ""
	}
	if price.PerImage && !m.PublicPerImage {
		return rates, ""
	}
	if price.Fixed != nil {
		if price.PerImage {
			return dto.PublicPriceRates{Fixed: price.Fixed}, "usd_per_image"
		}
		return dto.PublicPriceRates{Fixed: price.Fixed}, "usd_per_call"
	}
	return tokenPublicRates(price.Tokens), "usd_per_million_tokens"
}

func tokenPublicRates(tokens map[string]float64) dto.PublicPriceRates {
	input, output := tokens["p"], tokens["c"]
	cacheRead, readKnown := tokens["cr"]
	cacheWrite, writeKnown := tokens["cc"]
	return dto.PublicPriceRates{
		Input: &input, Output: &output,
		CacheRead: optionalFloat(cacheRead, readKnown), CacheWrite: optionalFloat(cacheWrite, writeKnown),
	}
}

// isTieredPricing reports whether a model bills through an expression.
func isTieredPricing(m model.Pricing) bool {
	return m.BillingMode == billing_setting.BillingModeTieredExpr && m.BillingExpr != ""
}

// publicPriceTiers lists every tier of a branching expression, before the group
// ratio. Grid pricing replaces the expression price, so it has no tiers.
func publicPriceTiers(m model.Pricing) []dto.PublicPriceTier {
	if !isTieredPricing(m) || len(m.GridPricing) > 0 {
		return nil
	}
	tiers, _ := billingexpr.QuotePriceTiers(m.BillingExpr)
	if len(tiers) < 2 {
		return nil
	}
	out := make([]dto.PublicPriceTier, len(tiers))
	for i, tier := range tiers {
		out[i] = dto.PublicPriceTier{
			Label: tier.Label, MinLen: tier.MinLen, MaxLen: tier.MaxLen,
			TimeBased: tier.TimeBased, Standard: tier.Standard, Rates: tokenPublicRates(tier.Tokens),
		}
	}
	return out
}

func scaledPublicRate(rate *float64, ratio float64) *float64 {
	if rate == nil {
		return nil
	}
	value := *rate * ratio
	if value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
		return nil
	}
	return &value
}
