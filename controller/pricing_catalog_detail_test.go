package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPublicPricingContract(t *testing.T) {
	for _, dialect := range []struct{ kind, env string }{{"sqlite", ""}, {"mysql", "TEST_MYSQL_DSN"}, {"postgres", "TEST_POSTGRES_DSN"}} {
		t.Run(dialect.kind, func(t *testing.T) {
			if dialect.env != "" && os.Getenv(dialect.env) == "" {
				t.Skipf("%s is not set", dialect.env)
			}
			db := modelManagementDB(t, dialect.kind, os.Getenv(dialect.env))
			require.NoError(t, db.AutoMigrate(&model.Log{}, &model.PerfMetric{}, &model.ModelStatusComponent{}, &model.SystemTask{}, &model.QuotaData{}))
			savedConfig := config.GlobalConfig.ExportAllConfigs()
			savedUsable := setting.UserUsableGroups2JSONString()
			t.Cleanup(func() {
				require.NoError(t, config.GlobalConfig.LoadFromDB(savedConfig))
				require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(savedUsable))
				model.InvalidatePricingCache()
			})
			const groupRatios = `{"default":1,"discount":0.5,"temp":0.25,"relay":1.2,"hidden":0.1,"inactive":0.05,"free":0,"custom":0.02}`
			const groupTiers = `{
				"default":{"tier":"default","public":true},
				"discount":{"tier":"discount","public":true},
				"temp":{"tier":"temp","public":true},
				"relay":{"tier":"relay","public":true},
				"hidden":{"tier":"discount"},
				"inactive":{"tier":"temp","public":true},
				"free":{"tier":"free","public":true},
				"custom":{"tier":"custom","public":true},
				"unpriced":{"tier":"relay","public":true}
			}`
			require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
				"group_ratio_setting.group_ratio":                groupRatios,
				"group_ratio_setting.group_group_ratio":          `{"vip":{"discount":0.75,"temp":0}}`,
				"group_ratio_setting.group_special_usable_group": `{"vip":{"+:relay":"Relay"}}`,
				ratio_setting.GroupTierOptionKey:                 groupTiers,
				"billing_setting.billing_mode": `{
					"contract-expr":"tiered_expr","contract-expr-flat":"tiered_expr",
					"contract-expr-call":"tiered_expr","dall-e-contract-expr":"tiered_expr",
					"contract-expr-context":"tiered_expr","contract-expr-time":"tiered_expr","contract-expr-unreadable":"tiered_expr"
				}`,
				"billing_setting.billing_expr": `{
					"contract-expr":"len < 100 ? p * 2 : p * 3",
					"contract-expr-flat":"tier(\"base\", p * 2 + 3 * c + cr * 0)",
					"contract-expr-call":"tier(\"call\", fixed(0.5))",
					"dall-e-contract-expr":"tier(\"image\", fixed(0.25)) * image_count",
					"contract-expr-context":"len <= 272000 ? tier(\"standard\", p * 8 + c * 40 + cr * 0.4 + cc * 10 + cc12h * 20) : tier(\"long_context\", p * 16 + c * 60 + cr * 0.8 + cc * 20 + cc12h * 40)",
					"contract-expr-time":"weekday(\"Asia/Shanghai\") >= 1 && hour(\"Asia/Shanghai\") >= 9 ? tier(\"peak\", p * 1.32 + c * 3.96) : tier(\"off_peak\", p * 0.66 + c * 1.98)",
					"contract-expr-unreadable":"p < 100 ? tier(\"small\", p * 2 + c * 4) : tier(\"large\", p * 3 + c * 6)"
				}`,
			}))
			require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Standard","discount":"Discount","temp":"Temp","hidden":"Hidden","inactive":"Inactive","unpriced":"Unpriced","custom":"Custom","free":"Free"}`))
			require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"contract-text":2,"contract-expr":2,"contract-no-baseline":2,"contract-wildcard":2,"contract-offline":2,"contract-floor":2,"contract-plugin":2,"contract-policy":2,"contract-expr-context":3,"contract-expr-unreadable":3}`))
			require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(`{"contract-text":3}`))
			require.NoError(t, ratio_setting.UpdateCacheRatioByJSONString(`{"contract-no-baseline":0}`))
			require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"dall-e-contract":0.25,"contract-fixed":0.125}`))
			const floor = `{"upstream_cost_markup":1.1}`
			for _, channel := range []*model.Channel{
				{Name: "contract-text", Models: "contract-text,contract-expr", Group: "default,discount,temp,relay,hidden,unpriced,custom"},
				{Name: "contract-nobase", Models: "contract-no-baseline", Group: "discount"},
				{Name: "contract-free", Models: "contract-text:free", Group: "free,discount,default"},
				{Name: "contract-fixed", Models: "dall-e-contract,contract-fixed,contract-expr-flat,contract-expr-call,dall-e-contract-expr,contract-expr-context,contract-expr-time,contract-expr-unreadable", Group: "default,temp"},
				{Name: "contract-wildcard", Models: "contract-wildcard", Group: "all"},
				{Name: "contract-floor", Models: "contract-floor", Group: "discount", Setting: new(floor)},
				{Name: "contract-floor-standard", Models: "contract-floor", Group: "default"},
				{Name: "contract-plugin", Models: "contract-plugin", Group: "discount", Type: constant.ChannelTypeTaskPlugin},
				{Name: "contract-plugin-standard", Models: "contract-plugin", Group: "default"},
				{Name: "contract-no-training", Models: "contract-policy", Group: "default", Setting: new(`{"data_policy":{"prompts":"none"}}`)},
				{Name: "contract-may-train", Models: "contract-policy", Group: "discount", Setting: new(`{"data_policy":{"prompts":"trains"}}`)},
				{Name: "contract-policy-unknown", Models: "contract-policy", Group: "discount,temp"},
				{Name: "contract-disabled", Models: "contract-text,contract-offline", Group: "inactive", Status: common.ChannelStatusManuallyDisabled},
			} {
				channel.Key = "test"
				if channel.Type == 0 {
					channel.Type = constant.ChannelTypeOpenAI
				}
				if channel.Status == 0 {
					channel.Status = common.ChannelStatusEnabled
				}
				require.NoError(t, channel.Insert())
			}
			model.InvalidatePricingCache()
			user := model.User{Username: "contract-user", Group: "vip", Status: common.UserStatusEnabled}
			require.NoError(t, db.Create(&user).Error)

			engine := gin.New()
			engine.Use(middleware.PublicPricingCache(60), func(c *gin.Context) {
				if c.GetHeader("Authorization") != "" {
					c.Set("id", user.Id)
				}
				c.Next()
			})
			engine.GET("/api/pricing", fuegoNoBody(GetPricing))
			engine.GET("/api/pricing/catalog", fuegoNoBody(GetPricingCatalog))
			engine.GET("/api/pricing/catalog/model", fuegoNoBody(GetPricingCatalogModel))
			fetch := func(path string, loggedIn bool) map[string]any {
				t.Helper()
				req := httptest.NewRequest(http.MethodGet, path, nil)
				if loggedIn {
					req.Header.Set("Authorization", "Bearer test")
				}
				rec := httptest.NewRecorder()
				engine.ServeHTTP(rec, req)
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				assert.Contains(t, rec.Header().Values("Vary"), "Authorization")
				if loggedIn {
					assert.Equal(t, "private, no-store", rec.Header().Get("Cache-Control"))
					assert.Empty(t, rec.Header().Get("CDN-Cache-Control"))
				} else {
					assert.Contains(t, rec.Header().Get("CDN-Cache-Control"), "public")
				}
				var payload map[string]any
				require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &payload))
				return payload
			}
			find := func(payload map[string]any, field, name string) map[string]any {
				t.Helper()
				for _, raw := range payload[field].([]any) {
					row := raw.(map[string]any)
					if row["model_name"] == name {
						return row
					}
				}
				t.Fatalf("missing %s in %s", name, field)
				return nil
			}
			detail := func(name string, loggedIn bool) map[string]any {
				return fetch("/api/pricing/catalog/model?model="+url.QueryEscape(name), loggedIn)
			}
			checkSurfaces := func(loggedIn bool, wantTier string, wantRatio float64) {
				t.Helper()
				row := detail("contract-text", loggedIn)
				offers := row["public_offers"].([]any)
				assert.Len(t, offers, 3)
				price := row["public_price"].(map[string]any)
				assert.Equal(t, offers[0], price)
				assert.Equal(t, wantTier, price["tier"])
				assert.Equal(t, wantRatio, price["ratio"])
				assert.Equal(t, "usd_per_million_tokens", price["unit"])
				assert.Equal(t, map[string]any{"input": 4 * wantRatio, "output": 12 * wantRatio}, price["rates"])
				assert.Nil(t, price["comparison"])
				for _, field := range []string{"training_policy", "price_updated_at", "ends_at"} {
					assert.NotContains(t, price, field)
				}
				legacy := find(fetch("/api/pricing", loggedIn), "data", "contract-text")
				assert.Equal(t, loggedIn, legacy["is_free"])
				assert.Equal(t, 2.0, legacy["model_ratio"])
				assert.Contains(t, legacy["enable_groups"], "default")
				for _, listed := range []map[string]any{
					legacy,
					find(fetch("/api/pricing/catalog", loggedIn), "models", "contract-text"),
					find(fetch("/api/pricing/catalog?full=1&include_offline=1", loggedIn), "models", "contract-text"),
				} {
					assert.Equal(t, price, listed["public_price"])
					assert.Equal(t, offers, listed["public_offers"])
				}
				var tiers []any
				for _, offer := range offers {
					tiers = append(tiers, offer.(map[string]any)["tier"])
				}
				if loggedIn {
					assert.Equal(t, []any{"discount", "default", "relay"}, tiers)
				} else {
					assert.Equal(t, []any{"temp", "discount", "default"}, tiers)
				}
			}
			checkSurfaces(false, "temp", 0.25)
			checkSurfaces(true, "discount", 0.75)
			checkSurfaces(false, "temp", 0.25)

			for _, tt := range []struct {
				name, unit string
				fixed      float64
			}{
				{"dall-e-contract", "usd_per_image", 0.0625}, {"contract-fixed", "usd_per_call", 0.03125},
				{"dall-e-contract-expr", "usd_per_image", 0.0625}, {"contract-expr-call", "usd_per_call", 0.125},
			} {
				price := detail(tt.name, false)["public_price"].(map[string]any)
				assert.Equal(t, tt.unit, price["unit"])
				assert.Equal(t, map[string]any{"fixed": tt.fixed}, price["rates"])
			}
			flatExpr := detail("contract-expr-flat", false)["public_price"].(map[string]any)
			assert.Equal(t, map[string]any{"input": 0.5, "output": 0.75, "cache_read": 0.0}, flatExpr["rates"])
			free := detail("contract-text:free", false)
			assert.Equal(t, true, free["is_free"])
			assert.NotContains(t, free["public_price"], "comparison")
			noBaseline := detail("contract-no-baseline", false)["public_price"].(map[string]any)
			assert.NotContains(t, noBaseline, "comparison")
			assert.Equal(t, 0.0, noBaseline["rates"].(map[string]any)["cache_read"])
			assert.Equal(t, "temp", detail("contract-wildcard", false)["public_price"].(map[string]any)["tier"])
			assert.Equal(t, "default", detail("contract-floor", false)["public_price"].(map[string]any)["tier"])
			assert.Equal(t, "default", detail("contract-plugin", false)["public_price"].(map[string]any)["tier"])
			policies := detail("contract-policy", false)["public_offers"].([]any)
			assert.NotContains(t, policies[0], "training_policy")
			assert.Equal(t, "may_train", policies[1].(map[string]any)["training_policy"])
			assert.Equal(t, "no_training", policies[2].(map[string]any)["training_policy"])
			for _, name := range []string{"contract-expr-unreadable", "contract-offline"} {
				row := detail(name, false)
				assert.NotContains(t, row, "public_price")
				assert.NotContains(t, row, "public_offers")
			}

			assert.Equal(t, map[string]any{"input": 0.5, "output": 0.0}, detail("contract-expr", false)["public_price"].(map[string]any)["rates"])
			savedOriginal, savedOfficial := operation_setting.ShowOriginalPriceEnabled, ratio_setting.OfficialModelPricingJSON()
			operation_setting.ShowOriginalPriceEnabled = true
			t.Cleanup(func() {
				operation_setting.ShowOriginalPriceEnabled = savedOriginal
				require.NoError(t, ratio_setting.UpdateOfficialModelPricing(savedOfficial))
			})
			require.NoError(t, ratio_setting.UpdateOfficialModelPricing(`{"contract-expr-context":{"input":8,"output":40,"cache_read":0.4,"cache_write":10,"source_url":"https://maker.example/pricing"}}`))
			model.InvalidatePricingCache()
			contextTiers := []any{
				map[string]any{"label": "standard", "max_len": 272000.0, "time_based": false, "standard": true, "rates": map[string]any{"input": 8.0, "output": 40.0, "cache_read": 0.4, "cache_write": 10.0}},
				map[string]any{"label": "long_context", "min_len": 272000.0, "time_based": false, "standard": false, "rates": map[string]any{"input": 16.0, "output": 60.0, "cache_read": 0.8, "cache_write": 20.0}},
			}
			timeTiers := []any{
				map[string]any{"label": "peak", "time_based": true, "standard": true, "rates": map[string]any{"input": 1.32, "output": 3.96}},
				map[string]any{"label": "off_peak", "time_based": true, "standard": false, "rates": map[string]any{"input": 0.66, "output": 1.98}},
			}
			for _, tt := range []struct {
				name          string
				input, output float64
				tiers         []any
			}{
				{"contract-expr-context", 8, 40, contextTiers},
				{"contract-expr-time", 1.32, 3.96, timeTiers},
				{"contract-expr-flat", 2, 3, nil},
				{"contract-expr-unreadable", 0, 0, nil},
				{"contract-expr-call", 0, 0, nil},
				{"contract-text", 4, 12, nil},
			} {
				t.Run("tiers "+tt.name, func(t *testing.T) {
					legacy := find(fetch("/api/pricing", false), "data", tt.name)
					listed := find(fetch("/api/pricing/catalog", false), "models", tt.name)
					single := detail(tt.name, false)
					assert.Equal(t, tt.name != "contract-text", single["is_tiered"])
					if tt.name == "contract-text" {
						assert.NotContains(t, listed, "is_tiered")
					} else {
						assert.Equal(t, true, listed["is_tiered"])
					}
					for _, row := range []map[string]any{legacy, listed, single} {
						if tt.tiers == nil {
							assert.NotContains(t, row, "public_tiers")
						} else {
							assert.Equal(t, tt.tiers, row["public_tiers"])
						}
						assert.Equal(t, single["public_price"], row["public_price"])
						assert.Equal(t, false, row["is_free"])
					}
					ratio := 0.25
					if tt.name == "contract-text" {
						ratio = 0.02 // its cheapest group
					}
					for _, row := range []map[string]any{listed, single} {
						assert.InDelta(t, tt.input*ratio, row["input_price"], 1e-12)
						assert.InDelta(t, tt.output*ratio, row["output_price"], 1e-12)
						if tt.input == 0 {
							assert.NotContains(t, row, "original_input_price")
							assert.NotContains(t, row, "original_output_price")
						} else {
							assert.Equal(t, tt.input, row["original_input_price"])
							assert.Equal(t, tt.output, row["original_output_price"])
						}
					}
				})
			}
			contextPrice := detail("contract-expr-context", false)["public_price"].(map[string]any)
			assert.Equal(t, map[string]any{"input": 2.0, "output": 10.0, "cache_read": 0.1, "cache_write": 2.5}, contextPrice["rates"])
			assert.Equal(t, map[string]any{"input": 8.0, "output": 40.0, "cache_read": 0.4, "cache_write": 10.0}, contextPrice["comparison"].(map[string]any)["rates"])

			start := time.Now().UTC()
			require.NoError(t, model.UpdateModelPricing([]model.ModelPricingChange{{
				ModelName: "contract-text", ExpectedVersion: model.ModelPricingVersion(model.PricingValues{}),
				Pricing: model.PricingValues{"ModelRatio": 2.0, "CompletionRatio": 3.0},
			}}))
			first := model.PublicPriceUpdatedAt()
			stamp, err := time.Parse(time.RFC3339, first)
			require.NoError(t, err)
			assert.False(t, stamp.Before(start))
			assert.Equal(t, time.UTC, stamp.Location())
			const timestampKey = "pricing.public_price_updated_at"
			stored := model.Option{}
			require.NoError(t, db.Take(&stored, &model.Option{Key: timestampKey}).Error)
			assert.Equal(t, first, stored.Value)
			assert.Equal(t, first, detail("contract-text", false)["public_price"].(map[string]any)["price_updated_at"])
			draft := model.PricingValues{"ModelRatio": 2.0, "CompletionRatio": 3.0}
			require.NoError(t, model.UpdateModelPricing([]model.ModelPricingChange{{
				ModelName: "contract-text", ExpectedVersion: model.ModelPricingVersion(draft), Pricing: draft,
			}}))
			assert.Equal(t, first, model.PublicPriceUpdatedAt(), "saving the same model price does not update the timestamp")

			require.NoError(t, model.UpdateOption("GroupRatio", groupRatios))
			assert.Equal(t, first, model.PublicPriceUpdatedAt(), "saving the same rates does not update the timestamp")
			require.NoError(t, model.UpdateOption("group_ratio_setting.group_ratio", `{"default":1,"temp":0.125,"discount":0.5}`))
			second := model.PublicPriceUpdatedAt()
			require.NotEqual(t, first, second)
			assert.Equal(t, second, detail("contract-text", false)["public_price"].(map[string]any)["price_updated_at"])
			assert.Equal(t, 0.125, detail("contract-text", false)["public_price"].(map[string]any)["ratio"])
			require.NoError(t, model.UpdateOptionsBulk(map[string]string{
				ratio_setting.GroupTierOptionKey: `{"default":{"tier":"default","public":true},"discount":{"tier":"discount","public":true}}`,
			}))
			third := model.PublicPriceUpdatedAt()
			require.NotEqual(t, second, third)
			require.NoError(t, model.LoadOptionsFromDatabase())
			assert.Equal(t, third, model.PublicPriceUpdatedAt())
			assert.Equal(t, "temp", detail("contract-text", false)["public_price"].(map[string]any)["tier"], "an unregistered live lane is bucketed dynamically")
			assert.Equal(t, 0.125, detail("contract-text", false)["public_price"].(map[string]any)["ratio"])
			require.Error(t, model.UpdateOption(timestampKey, "2025-01-01T00:00:00Z"))
			require.Error(t, model.UpdateOption("GroupGroupRatio", "{"))
			assert.Equal(t, third, model.PublicPriceUpdatedAt())
			require.NoError(t, model.UpdateOption("GroupGroupRatio", `{"vip":{"discount":0.75}}`))
			require.NotEqual(t, third, model.PublicPriceUpdatedAt())
			require.NoError(t, db.Model(&stored).Update("value", "invalid timestamp").Error)
			require.NoError(t, model.LoadOptionsFromDatabase())
			assert.Empty(t, model.PublicPriceUpdatedAt())
			assert.NotContains(t, detail("contract-text", false)["public_price"], "price_updated_at")
		})
	}
}

// The embedded row also declares `description`, so the outer field must be the
// one that serializes: the detail carries full text, the list a 200-char blurb.
func TestDetailDescriptionWins(t *testing.T) {
	d := dto.PricingCatalogDetail{
		PricingCatalogModel: dto.PricingCatalogModel{ModelName: "m", Description: "TRUNCATED"},
		Description:         "FULL TEXT",
	}
	raw, err := json.Marshal(d)
	require.NoError(t, err)
	var back map[string]any
	require.NoError(t, json.Unmarshal(raw, &back))
	assert.Equal(t, "FULL TEXT", back["description"])
	assert.Equal(t, "m", back["model_name"], "embedded row fields stay flat")
}

// The list deliberately strips metadata unless full=true. A single-model fetch
// must NOT inherit that: the chat send path clamps output tokens on
// contextWindow/maxOutputTokens, and an empty blob silently removed the clamp.
func TestListMetadataKeepsSizingFields(t *testing.T) {
	md := dto.ModelMetadata{
		ReleaseTs:           7,
		ContextWindow:       1000000,
		MaxOutputTokens:     64000,
		SupportedParameters: []string{"temperature"},
	}
	lean := listMetadata(md)
	assert.Equal(t, 1000000, lean.ContextWindow, "list keeps sizing fields")
	assert.Equal(t, 64000, lean.MaxOutputTokens)
	assert.Nil(t, lean.SupportedParameters, "list drops parameter lists")
	assert.Equal(t, []string{"temperature"}, md.SupportedParameters,
		"listMetadata must not mutate the caller's copy: the detail route reuses it")
}

// /pricing/counts counts off model.Pricing directly while /pricing/catalog
// counts the rows it built. Both must agree, or the homepage stat row contradicts
// the model list it links to.
func TestStandaloneCountsMatchRowCounts(t *testing.T) {
	rows := []dto.PricingCatalogModel{
		{ModelName: "a", Vendor: "OpenAI", IsFree: true},
		{ModelName: "b", Vendor: "OpenAI", IsFree: false},
		{ModelName: "c", Vendor: "Unknown", IsFree: true},
		{ModelName: "d", Vendor: "Anthropic", IsFree: false},
	}
	fromRows := catalogCounts(rows)

	// Mirrors GetPricingCounts, which cannot run without gateway state.
	direct := dto.PricingCatalogCounts{Models: len(rows)}
	vendors := map[string]struct{}{}
	for _, m := range rows {
		if m.IsFree {
			direct.Free++
		}
		vendors[m.Vendor] = struct{}{}
	}
	direct.Paid = direct.Models - direct.Free
	direct.Vendors = len(vendors)

	assert.Equal(t, fromRows, direct)
	assert.Equal(t, 3, direct.Vendors, "counts vendors serving a model, not configured vendors")
}
