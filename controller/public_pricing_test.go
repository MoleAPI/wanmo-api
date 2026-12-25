package controller

import (
	"bytes"
	"log"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm/logger"
)

func TestPublicPricingDynamicLanes(t *testing.T) {
	view := publicPricingView{ratios: map[string]float64{}, usable: map[string]string{}, tiers: map[string]ratio_setting.GroupTierEntry{}, usdPerMillion: 2}
	m := model.Pricing{ModelName: "dynamic-test", Online: true, HasPublicBaseRate: true, ModelRatio: 2, CompletionRatio: 3, PublicPriceRoutes: map[string]model.PublicPriceRoute{}}
	for group, ratio := range map[string]float64{"temp": .2, "discount": .6, "relay": .9, "default": 1, "cheaper-temp": .1, "cheaper-discount": .3, "cheaper-relay": .7, "cheaper-default": .95, "offline": .01, "unusable": .02, "variable": .03, "zero": 0, "nan": math.NaN(), "inf": math.Inf(1), "negative": -1, "hidden": .01, "custom": .01} {
		view.ratios[group] = ratio
		view.usable[group] = group
		m.PublicPriceRoutes[group] = model.PublicPriceRoute{FlatRate: true, TrainingPolicy: "no_training"}
	}
	delete(m.PublicPriceRoutes, "offline")
	delete(view.usable, "unusable")
	m.PublicPriceRoutes["variable"] = model.PublicPriceRoute{FlatRate: false}
	view.tiers["hidden"] = ratio_setting.GroupTierEntry{Tier: ratio_setting.TierDiscount}
	view.tiers["custom"] = ratio_setting.GroupTierEntry{Tier: ratio_setting.TierCustom, Public: true}
	cheapest, offers := view.offers(m)
	require.NotNil(t, cheapest)
	require.Len(t, offers, 4)
	for i, want := range []struct {
		tier  string
		ratio float64
	}{{"temp", .1}, {"discount", .3}, {"relay", .7}, {"default", .95}} {
		assert.Equal(t, want.tier, offers[i].Tier)
		assert.Equal(t, want.ratio, offers[i].Ratio)
		assert.InDelta(t, 4*want.ratio, *offers[i].Rates.Input, 1e-12)
		assert.Nil(t, offers[i].Comparison, "an inferred default lane is not a verified standard")
	}
	assert.Equal(t, "temp", cheapest.Tier)
	for _, tc := range []struct {
		ratio float64
		tier  string
	}{{.2, "temp"}, {.20001, "discount"}, {.6, "discount"}, {.60001, "relay"}, {.9, "relay"}, {.90001, "default"}} {
		view.ratios = map[string]float64{"temp": tc.ratio}
		_, got := view.offers(m)
		require.Len(t, got, 1)
		assert.Equal(t, tc.tier, got[0].Tier)
	}
	m.Online = false
	got, _ := view.offers(m)
	assert.Nil(t, got)
}

func TestPublicPricingOfficialComparisonAndExplicitTiers(t *testing.T) {
	saved := ratio_setting.OfficialModelPricingJSON()
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateOfficialModelPricing(saved)) })
	view := publicPricingView{ratios: map[string]float64{"legacy-temp": .5, "standard": 1}, usable: map[string]string{"legacy-temp": "Temp", "standard": "Default"}, tiers: map[string]ratio_setting.GroupTierEntry{"legacy-temp": {Tier: ratio_setting.TierTemp, Public: true}, "standard": {Tier: ratio_setting.TierDefault, Public: true}}, usdPerMillion: 2}
	m := model.Pricing{ModelName: "official-test", Online: true, HasPublicBaseRate: true, ModelRatio: 2, CompletionRatio: 3, PublicPriceRoutes: map[string]model.PublicPriceRoute{"legacy-temp": {FlatRate: true}, "standard": {FlatRate: true}}}
	for _, tc := range []struct{ name, pricing, kind string }{
		{"verified", `{"official-test":{"input":4,"output":12,"source_url":"https://maker.example/pricing","source_checked_at":"2026-11-29"}}`, "provider_official"},
		{"missing source", `{"official-test":{"input":4,"output":12}}`, ""},
		{"wrong units", `{"official-test":{"fixed":4,"source_url":"https://maker.example/pricing"}}`, ""},
		{"incomplete rates", `{"official-test":{"input":4,"source_url":"https://maker.example/pricing"}}`, ""},
		{"more expensive than maker", `{"official-test":{"input":1,"output":1,"source_url":"https://maker.example/pricing"}}`, ""},
		{"no official entry", `{}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, ratio_setting.UpdateOfficialModelPricing(tc.pricing))
			cheapest, offers := view.offers(m)
			require.NotNil(t, cheapest)
			require.Len(t, offers, 2)
			assert.Equal(t, "temp", cheapest.Tier, "explicit tier takes precedence over inferred band")
			if tc.kind == "" {
				assert.Nil(t, cheapest.Comparison)
				return
			}
			require.NotNil(t, cheapest.Comparison)
			assert.Equal(t, tc.kind, cheapest.Comparison.Kind)
			if tc.kind == "provider_official" {
				assert.Equal(t, "https://maker.example/pricing", cheapest.Comparison.SourceURL)
				assert.Equal(t, "2026-11-29", cheapest.Comparison.SourceCheckedAt)
				assert.Equal(t, 4.0, *cheapest.Comparison.Rates.Input)
				assert.Equal(t, 12.0, *cheapest.Comparison.Rates.Output)
			}
		})
	}
	delete(view.tiers, "standard")
	cheapest, _ := view.offers(m)
	assert.Nil(t, cheapest.Comparison)
	view.tiers["standard"] = ratio_setting.GroupTierEntry{Tier: ratio_setting.TierDefault, Public: true}
	delete(m.PublicPriceRoutes, "standard")
	cheapest, _ = view.offers(m)
	assert.Nil(t, cheapest.Comparison, "a reference must have a live route")
	input, output, cache, fixed := 4.0, 12.0, .4, .5
	assert.True(t, officialComparisonApplies(dto.PublicPriceOffer{Unit: "usd_per_call", Ratio: .5, Rates: dto.PublicPriceRates{Fixed: &cache}}, ratio_setting.OfficialModelPriceEntry{Fixed: &fixed}))
	assert.False(t, officialComparisonApplies(dto.PublicPriceOffer{Unit: "usd_per_million_tokens", Ratio: .5, Rates: dto.PublicPriceRates{Input: &input, Output: &output, CacheRead: &cache}}, ratio_setting.OfficialModelPriceEntry{Input: &input, Output: &output, CacheRead: &cache}))
	assert.False(t, officialComparisonApplies(dto.PublicPriceOffer{Unit: "usd_per_million_tokens", Ratio: 1, Rates: dto.PublicPriceRates{Input: &input, Output: &output}}, ratio_setting.OfficialModelPriceEntry{Input: &input, Output: &output}))
}

func TestOfficialPricingOptionsPersistenceSyncAndRedaction(t *testing.T) {
	for _, dialect := range []struct{ kind, env string }{{"sqlite", ""}, {"mysql", "TEST_MYSQL_DSN"}, {"postgres", "TEST_POSTGRES_DSN"}} {
		t.Run(dialect.kind, func(t *testing.T) {
			if dialect.env != "" && os.Getenv(dialect.env) == "" {
				t.Skip("test database is not configured")
			}
			db := modelManagementDB(t, dialect.kind, os.Getenv(dialect.env))
			saved := ratio_setting.OfficialModelPricingJSON()
			t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateOfficialModelPricing(saved)) })
			const key = ratio_setting.OfficialModelPricingOptionKey
			const value = `{"maker":{"input":0,"output":2,"source_url":"https://maker.example/prices"}}`
			require.NoError(t, model.UpdateOption(key, value))
			var stored model.Option
			require.NoError(t, db.Where(&model.Option{Key: key}).Take(&stored).Error)
			assert.Equal(t, value, stored.Value)
			require.NoError(t, ratio_setting.UpdateOfficialModelPricing(`{}`))
			require.NoError(t, model.LoadOptionsFromDatabase())
			entry, ok := ratio_setting.GetOfficialModelPrice("maker")
			require.True(t, ok)
			require.NotNil(t, entry.Input)
			assert.Zero(t, *entry.Input)
			for _, invalid := range []string{`null`, `[]`, `{"x":{"input":-1}}`, `{"x":{"input":1e999}}`, `{"x":{"source_url":"file:///secret"}}`, `{"x":{"source_url":"https://"}}`, `{"x":{"source_url":"https://user:secret@maker.example"}}`} {
				require.Error(t, model.UpdateOption(key, invalid), invalid)
				assert.Equal(t, value, common.OptionMap[key])
			}
			var sqlLog bytes.Buffer
			db.Logger = logger.New(log.New(&sqlLog, "", 0), logger.Config{LogLevel: logger.Info})
			require.NoError(t, model.UpdateOption(operation_setting.IMSWebhookSecretOptionKey, "single-write-secret"))
			require.NoError(t, model.UpdateOptionsBulk(map[string]string{operation_setting.IMSWebhookURLOptionKey: "http://ims:3001/events", operation_setting.IMSWebhookSecretOptionKey: "never-echo-this-secret"}))
			assert.NotContains(t, sqlLog.String(), "single-write-secret")
			assert.NotContains(t, sqlLog.String(), "never-echo-this-secret")
			recorder := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(recorder)
			ctx.Request = httptest.NewRequest(http.MethodGet, "/api/option/", nil)
			fuegoNoBody(GetOptions)(ctx)
			require.Equal(t, http.StatusOK, recorder.Code)
			assert.NotContains(t, recorder.Body.String(), "never-echo-this-secret")
			assert.NotContains(t, recorder.Body.String(), operation_setting.IMSWebhookSecretOptionKey)
			assert.Contains(t, recorder.Body.String(), "http://ims:3001/events")
			assert.Contains(t, recorder.Body.String(), key)
		})
	}
}

func TestOfficialCacheWriteComparison(t *testing.T) {
	saved := ratio_setting.OfficialModelPricingJSON()
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateOfficialModelPricing(saved)) })
	require.NoError(t, ratio_setting.UpdateOfficialModelPricing(`{"cache-write-copy":{"input":4,"output":12,"cache_write":6,"source_url":"https://maker.example/pricing"}}`))
	cacheRatio := 2.5
	view := publicPricingView{ratios: map[string]float64{"default": .5}, usable: map[string]string{"default": "Default"}, usdPerMillion: 2}
	best, _ := view.offers(model.Pricing{ModelName: "cache-write-copy", Online: true, HasPublicBaseRate: true, ModelRatio: 2, CompletionRatio: 3, CreateCacheRatio: &cacheRatio, PublicPriceRoutes: map[string]model.PublicPriceRoute{"default": {FlatRate: true}}})
	require.NotNil(t, best)
	require.NotNil(t, best.Comparison)
	assert.Equal(t, "provider_official", best.Comparison.Kind)
	require.NotNil(t, best.Comparison.Rates.CacheWrite)
	assert.Equal(t, 6.0, *best.Comparison.Rates.CacheWrite)

	input, output, cheap, write, high := 4.0, 12.0, 2.0, 5.0, 6.0
	offer := dto.PublicPriceOffer{Unit: "usd_per_million_tokens", Ratio: 0.5, Rates: dto.PublicPriceRates{Input: &cheap, Output: &output, CacheWrite: &write}}
	official := ratio_setting.OfficialModelPriceEntry{Input: &input, Output: &output, CacheWrite: &high}
	assert.True(t, officialComparisonApplies(offer, official))
	official.CacheWrite = nil
	assert.True(t, officialComparisonApplies(offer, official))
	official.CacheWrite = &cheap
	assert.False(t, officialComparisonApplies(offer, official))
	official.CacheWrite = &write
	assert.True(t, officialComparisonApplies(offer, official))
	_, err := ratio_setting.ParseOfficialModelPricing(`{"x":{"cache_write":-1}}`)
	require.Error(t, err)
	_, err = ratio_setting.ParseOfficialModelPricing(`{"x":{"cache_write":0}}`)
	require.NoError(t, err)
}

// The bytes were recorded before branching expressions gained a public price.
func TestFlatExpressionPublicPriceBytes(t *testing.T) {
	view := publicPricingView{ratios: map[string]float64{"default": .5}, usable: map[string]string{"default": "Default"}, usdPerMillion: 2}
	for expression, want := range map[string]string{
		`tier("base", p * 2.5 + c * 15 + cr * 0.25 + cc * 3.125)`: `[{"tier":"discount","ratio":0.5,"unit":"usd_per_million_tokens","rates":{"input":1.25,"output":7.5,"cache_read":0.125,"cache_write":1.5625}}]`,
		`v1:p * 2 + 3 * c`:                                        `[{"tier":"discount","ratio":0.5,"unit":"usd_per_million_tokens","rates":{"input":1,"output":1.5}}]`,
		`tier("request", fixed(0.00075))`:                         `[{"tier":"discount","ratio":0.5,"unit":"usd_per_call","rates":{"fixed":0.000375}}]`,
		`tier("base", p * 2 + c * 4) * (hour("UTC") > 8 ? 2 : 1)`: `null`,
	} {
		best, offers := view.offers(model.Pricing{ModelName: "flat-bytes", Online: true, BillingMode: "tiered_expr", BillingExpr: expression, PublicPriceRoutes: map[string]model.PublicPriceRoute{"default": {FlatRate: true}}})
		got, err := common.Marshal(offers)
		require.NoError(t, err)
		assert.Equal(t, want, string(got), expression)
		assert.Equal(t, want == "null", best == nil)
	}
}

func TestExpressionPublicPriceMatchesRatioPricing(t *testing.T) {
	saved := ratio_setting.OfficialModelPricingJSON()
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateOfficialModelPricing(saved)) })
	require.NoError(t, ratio_setting.UpdateOfficialModelPricing(`{"cache-hour":{"input":4,"output":20,"cache_read":0.4,"cache_write":5,"source_url":"https://maker.example/pricing"}}`))
	view := publicPricingView{ratios: map[string]float64{"default": .5}, usable: map[string]string{"default": "Default"}, usdPerMillion: 2}
	routes := map[string]model.PublicPriceRoute{"default": {FlatRate: true}}
	read, write := .05, 1.25
	ratio, _ := view.offers(model.Pricing{ModelName: "cache-hour", Online: true, HasPublicBaseRate: true, ModelRatio: 2, CompletionRatio: 5, CacheRatio: &read, CreateCacheRatio: &write, PublicPriceRoutes: routes})
	expression := model.Pricing{ModelName: "cache-hour", Online: true, BillingMode: "tiered_expr", BillingExpr: `tier("base", p * 4 + c * 20 + cr * 0.2 + cc * 5 + cc1h * 8)`, PublicPriceRoutes: routes}
	quoted, _ := view.offers(expression)
	require.NotNil(t, quoted)
	require.NotNil(t, quoted.Comparison)
	assert.Equal(t, ratio, quoted)
	assert.Nil(t, publicPriceTiers(expression))

	expression.BillingExpr = `tier("image", p * 5 + img_o * 40)`
	quoted, _ = view.offers(expression)
	assert.Nil(t, quoted)
}

func TestReservedAutoQuotes(t *testing.T) {
	view := publicPricingView{ratios: map[string]float64{"legacy": .1, "auto-economy": .2, "auto-standard": .8, "auto-official": 1, "auto-free": 0}, usable: map[string]string{}, tiers: map[string]ratio_setting.GroupTierEntry{}, usdPerMillion: 2}
	m := model.Pricing{ModelName: "pool-demo", Online: true, HasPublicBaseRate: true, ModelRatio: 2, CompletionRatio: 3, PublicPriceRoutes: map[string]model.PublicPriceRoute{}}
	for g := range view.ratios {
		view.usable[g] = g
		tier, _, _ := ratio_setting.AutoTier(g)
		view.tiers[g] = ratio_setting.GroupTierEntry{Tier: tier, Public: true}
		m.PublicPriceRoutes[g] = model.PublicPriceRoute{FlatRate: true}
	}
	prices := view.autoPrices(m)
	require.Len(t, prices, 3)
	for g, p := range prices {
		require.InDelta(t, 4*view.ratios[g], *p.Rates.Input, 1e-9)
	}
	delete(view.usable, "auto-official")
	view.ratios["auto-standard"] = .9
	m.PublicPriceRoutes["auto-economy"] = model.PublicPriceRoute{}
	require.Empty(t, view.autoPrices(m))
	m.ModelName += ":free"
	require.Contains(t, view.autoPrices(m), "auto-free")
}
