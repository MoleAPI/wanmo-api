package controller

import (
	"cmp"
	"math"
	"slices"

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

// offers quotes only rates proven to apply to every live route in a group.
func (view publicPricingView) offers(m model.Pricing) (*dto.PublicPriceOffer, []dto.PublicPriceOffer) {
	if !m.Online || len(m.PublicPriceRoutes) == 0 || len(m.GridPricing) > 0 {
		return nil, nil
	}

	base, unit := view.baseRates(m)
	if unit == "" {
		return nil, nil
	}
	paid := (base.Input != nil && *base.Input > 0) || (base.Output != nil && *base.Output > 0) ||
		(base.Fixed != nil && *base.Fixed > 0) || (base.CacheRead != nil && *base.CacheRead > 0) ||
		(base.CacheWrite != nil && *base.CacheWrite > 0)

	best := make(map[ratio_setting.GroupTier]dto.PublicPriceOffer, 4)
	var standard *dto.PublicPriceComparison
	wildcard, servesAll := m.PublicPriceRoutes["all"]
	for group, ratio := range view.ratios {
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
			continue
		}
		switch entry.Tier {
		case ratio_setting.TierDefault, ratio_setting.TierDiscount, ratio_setting.TierRelay, ratio_setting.TierTemp:
		default:
			continue
		}
		_, usable := view.usable[group]
		route, servesGroup := m.PublicPriceRoutes[group]
		if !usable || ratio <= 0 || math.IsNaN(ratio) || math.IsInf(ratio, 0) ||
			(!servesGroup && !servesAll) || (servesGroup && !route.FlatRate) || (servesAll && !wildcard.FlatRate) {
			continue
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
				continue
			}
			rates.CacheRead = scaledPublicRate(base.CacheRead, ratio)
			rates.CacheWrite = scaledPublicRate(base.CacheWrite, ratio)
		} else {
			rates.Fixed = scaledPublicRate(base.Fixed, ratio)
			if rates.Fixed == nil {
				continue
			}
		}
		if explicit && entry.Tier == ratio_setting.TierDefault && ratio == 1 && paid && !ratio_setting.IsFreeModelName(m.ModelName) {
			standard = &dto.PublicPriceComparison{Kind: "wanmo_standard", Rates: rates}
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

	if len(best) == 0 {
		return nil, nil
	}
	offers := make([]dto.PublicPriceOffer, 0, len(best))
	official, officialKnown := ratio_setting.GetOfficialModelPrice(m.ModelName)
	for _, tier := range []ratio_setting.GroupTier{ratio_setting.TierDefault, ratio_setting.TierDiscount, ratio_setting.TierRelay, ratio_setting.TierTemp} {
		if offer, exists := best[tier]; exists {
			if officialKnown && ratio_setting.ValidOfficialPriceSource(official.SourceURL) && officialComparisonApplies(offer, official) {
				offer.Comparison = &dto.PublicPriceComparison{
					Kind: "provider_official", Rates: dto.PublicPriceRates{Input: official.Input, Output: official.Output, CacheRead: official.CacheRead, Fixed: official.Fixed},
					SourceURL: official.SourceURL, SourceCheckedAt: official.SourceCheckedAt,
				}
			} else if offer.Ratio < 1 {
				offer.Comparison = standard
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
	} else if official.Fixed == nil || official.Input != nil || official.Output != nil || official.CacheRead != nil {
		return false
	}
	cheaper := false
	for _, pair := range [][2]*float64{{offer.Rates.Input, official.Input}, {offer.Rates.Output, official.Output}, {offer.Rates.CacheRead, official.CacheRead}, {offer.Rates.Fixed, official.Fixed}} {
		if pair[0] == nil {
			continue
		}
		if pair[1] == nil || *pair[0] > *pair[1] {
			return false
		}
		cheaper = cheaper || *pair[0] < *pair[1]
	}
	// The official registry cannot establish a cache-write reference price.
	if offer.Rates.CacheWrite != nil {
		return false
	}
	return cheaper || offer.Ratio < 1
}

func (view publicPricingView) baseRates(m model.Pricing) (rates dto.PublicPriceRates, unit string) {
	if m.BillingMode == billing_setting.BillingModeTieredExpr {
		price, ok := billingexpr.QuoteFlatPrice(m.BillingExpr)
		if !ok || (price.PerImage && !m.PublicPerImage) {
			return rates, ""
		}
		if price.Fixed != nil {
			if price.PerImage {
				return dto.PublicPriceRates{Fixed: price.Fixed}, "usd_per_image"
			}
			return dto.PublicPriceRates{Fixed: price.Fixed}, "usd_per_call"
		}
		input, output := price.Tokens["p"], price.Tokens["c"]
		cacheRead, readKnown := price.Tokens["cr"]
		cacheWrite, writeKnown := price.Tokens["cc"]
		return dto.PublicPriceRates{
			Input: &input, Output: &output,
			CacheRead: optionalFloat(cacheRead, readKnown), CacheWrite: optionalFloat(cacheWrite, writeKnown),
		}, "usd_per_million_tokens"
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
