package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetChannelAutoGroupFailoverCapAndCooledLaneHandling(t *testing.T) {
	setupModelHealthTest(t, false)
	savedMaxRatio := common.AutoGroupFailoverMaxRatio
	savedRetryTimes := common.RetryTimes
	savedAutoGroups := setting.AutoGroups2JsonString()
	savedUsable := setting.UserUsableGroups2JSONString()
	savedGroupRatio := ratio_setting.GroupRatio2JSONString()
	savedCooldownBase := operation_setting.GetMonitorSetting().ChannelCooldownBaseSeconds
	t.Cleanup(func() {
		common.AutoGroupFailoverMaxRatio = savedMaxRatio
		common.RetryTimes = savedRetryTimes
		_ = setting.UpdateAutoGroupsByJsonString(savedAutoGroups)
		_ = setting.UpdateUserUsableGroupsByJSONString(savedUsable)
		_ = ratio_setting.UpdateGroupRatioByJSONString(savedGroupRatio)
		operation_setting.GetMonitorSetting().ChannelCooldownBaseSeconds = savedCooldownBase
	})

	common.AutoGroupFailoverMaxRatio = 3
	common.RetryTimes = 0
	operation_setting.GetMonitorSetting().ChannelCooldownBaseSeconds = 60

	const modelName = "v6-relay-model"
	freeCh := modelHealthChannel(t, "lane-free", modelName, "s00-free-v6", "https://free.example.com")
	cheapCh := modelHealthChannel(t, "lane-cheap", modelName, "s01-g1-v6", "https://cheap.example.com")
	midCh := modelHealthChannel(t, "lane-mid", modelName, "s02-g1-v6", "https://mid.example.com")
	expensiveCh := modelHealthChannel(t, "lane-exp", modelName, "s03-g1-v6", "https://exp.example.com")
	model.InitChannelCache()

	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{
		"s00-free-v6": "v6-relay-model via s00",
		"s01-g1-v6": "v6-relay-model via s01-g1",
		"s02-g1-v6": "v6-relay-model via s02-g1",
		"s03-g1-v6": "v6-relay-model via s03-g1"
	}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{
		"s00-free-v6": 0,
		"s01-g1-v6": 0.35,
		"s02-g1-v6": 0.50,
		"s03-g1-v6": 1.20
	}`))

	t.Run("price-capped failover returns 503 with AutoGroupFailoverMaxRatio error", func(t *testing.T) {
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["s01-g1-v6","s03-g1-v6"]`))
		ctx := newPinRetryContext()
		common.SetContextKey(ctx, constant.ContextKeyUserGroup, "default")
		common.SetContextKey(ctx, constant.ContextKeyTokenCrossGroupRetry, true)

		retry := 0
		retryParam := &service.RetryParam{Ctx: ctx, TokenGroup: "auto", ModelName: modelName, Retry: &retry}
		first, grp, err := service.CacheGetRandomSatisfiedChannel(retryParam)
		require.NoError(t, err)
		require.NotNil(t, first)
		assert.Equal(t, cheapCh.Id, first.Id)
		assert.Equal(t, "s01-g1-v6", grp)

		retryParam.IncreaseRetry()
		info := &relaycommon.RelayInfo{OriginModelName: modelName, UsingGroup: "s01-g1-v6", TokenGroup: "auto", ChannelMeta: &relaycommon.ChannelMeta{}}
		selected, apiErr := getChannel(ctx, info, retryParam, map[int]bool{cheapCh.Id: true})
		assert.Nil(t, selected)
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusServiceUnavailable, apiErr.StatusCode)
		assert.Contains(t, apiErr.Error(), "more than 3 times as much")
		assert.NotEqual(t, expensiveCh.Id, 0)
	})

	t.Run("free 0-ratio anchor blocks failover to paid group with 503", func(t *testing.T) {
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["s00-free-v6","s01-g1-v6"]`))
		ctx := newPinRetryContext()
		common.SetContextKey(ctx, constant.ContextKeyUserGroup, "default")
		common.SetContextKey(ctx, constant.ContextKeyTokenCrossGroupRetry, true)

		retry := 0
		retryParam := &service.RetryParam{Ctx: ctx, TokenGroup: "auto", ModelName: modelName, Retry: &retry}
		first, _, err := service.CacheGetRandomSatisfiedChannel(retryParam)
		require.NoError(t, err)
		require.NotNil(t, first)
		assert.Equal(t, freeCh.Id, first.Id)

		retryParam.IncreaseRetry()
		info := &relaycommon.RelayInfo{OriginModelName: modelName, UsingGroup: "s00-free-v6", TokenGroup: "auto", ChannelMeta: &relaycommon.ChannelMeta{}}
		selected, apiErr := getChannel(ctx, info, retryParam, map[int]bool{freeCh.Id: true})
		assert.Nil(t, selected)
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusServiceUnavailable, apiErr.StatusCode)
		assert.Contains(t, apiErr.Error(), "nothing was charged")
	})

	t.Run("first-attempt shortcut skips lane-cooled channel without burning a relay attempt", func(t *testing.T) {
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["s01-g1-v6","s02-g1-v6"]`))
		service.CoolLaneFor(cheapCh.Id, 2*time.Minute)
		t.Cleanup(func() {
			for service.LaneStrikes(cheapCh.Id) > 0 || service.LaneCooled(cheapCh.Id) {
				service.ClearLaneCooldown(cheapCh.Id)
			}
		})
		require.True(t, service.LaneCooled(cheapCh.Id))

		ctx := newPinRetryContext()
		common.SetContextKey(ctx, constant.ContextKeyUserGroup, "default")
		common.SetContextKey(ctx, constant.ContextKeyTokenCrossGroupRetry, true)
		common.SetContextKey(ctx, constant.ContextKeyAutoGroup, "s01-g1-v6")
		common.SetContextKey(ctx, constant.ContextKeyAutoGroupAnchorRatio, 0.35)
		common.SetContextKey(ctx, constant.ContextKeyAutoGroupIndex, 1) // simulates distributor RetryTimes=0 advance
		ctx.Set("channel_id", cheapCh.Id)
		ctx.Set("channel_type", cheapCh.Type)
		ctx.Set("channel_name", cheapCh.Name)
		common.SetContextKey(ctx, constant.ContextKeyChannelBaseUrl, cheapCh.GetBaseURL())

		retry := 0
		retryParam := &service.RetryParam{Ctx: ctx, TokenGroup: "auto", ModelName: modelName, Retry: &retry}
		info := &relaycommon.RelayInfo{OriginModelName: modelName, UsingGroup: "s01-g1-v6", TokenGroup: "auto", ChannelMeta: nil}
		selected, apiErr := getChannel(ctx, info, retryParam)
		require.Nil(t, apiErr)
		require.NotNil(t, selected)
		assert.Equal(t, midCh.Id, selected.Id, "must skip cooled lane on first attempt and pick healthy lane")
		assert.Equal(t, "s02-g1-v6", common.GetContextKeyString(ctx, constant.ContextKeyAutoGroup))
		service.ReleaseLane(selected)
	})

	t.Run("single cooled lane stays usable as last resort on first attempt while host-cooled lane is never retried", func(t *testing.T) {
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["s01-g1-v6"]`))
		service.CoolLaneFor(cheapCh.Id, 2*time.Minute)
		t.Cleanup(func() {
			for service.LaneStrikes(cheapCh.Id) > 0 || service.LaneCooled(cheapCh.Id) {
				service.ClearLaneCooldown(cheapCh.Id)
			}
		})

		ctx := newPinRetryContext()
		common.SetContextKey(ctx, constant.ContextKeyUserGroup, "default")
		common.SetContextKey(ctx, constant.ContextKeyTokenCrossGroupRetry, true)
		common.SetContextKey(ctx, constant.ContextKeyAutoGroup, "s01-g1-v6")
		common.SetContextKey(ctx, constant.ContextKeyAutoGroupIndex, 1)
		ctx.Set("channel_id", cheapCh.Id)
		ctx.Set("channel_type", cheapCh.Type)
		ctx.Set("channel_name", cheapCh.Name)
		common.SetContextKey(ctx, constant.ContextKeyChannelBaseUrl, cheapCh.GetBaseURL())

		retry := 0
		retryParam := &service.RetryParam{Ctx: ctx, TokenGroup: "auto", ModelName: modelName, Retry: &retry}
		info := &relaycommon.RelayInfo{OriginModelName: modelName, UsingGroup: "s01-g1-v6", TokenGroup: "auto", ChannelMeta: nil}
		selected, apiErr := getChannel(ctx, info, retryParam)
		require.Nil(t, apiErr)
		require.NotNil(t, selected)
		assert.Equal(t, cheapCh.Id, selected.Id, "only lane exists: last-resort fallback preserves availability")
		service.ReleaseLane(selected)

		// A provider-wide host cooldown (e.g. out-of-credit / provider throttle) must never be retried.
		operation_setting.GetMonitorSetting().ProviderCooldownSeconds = 60
		service.CoolHost(service.UpstreamHostOf(cheapCh.GetBaseURL()))
		info.ChannelMeta = &relaycommon.ChannelMeta{}
		common.SetContextKey(ctx, constant.ContextKeyAutoGroupIndex, 0)
		selected, apiErr = getChannel(ctx, info, retryParam, map[int]bool{cheapCh.Id: true})
		assert.Nil(t, selected)
		require.NotNil(t, apiErr)
	})

	t.Run("more than 8 cooled lanes still reach healthy lane in one getChannel call", func(t *testing.T) {
		const manyModel = "v6-many-lanes"
		usable := map[string]string{}
		ratios := map[string]float64{}
		autoList := make([]string, 0, 11)
		cooledIDs := make([]int, 0, 10)
		for i := 1; i <= 10; i++ {
			g := fmt.Sprintf("s%02d-g1-many", i)
			ch := modelHealthChannel(t, g, manyModel, g, fmt.Sprintf("https://lane-%02d.example.com", i))
			usable[g] = fmt.Sprintf("%s via s%02d-g1", manyModel, i)
			ratios[g] = 0.30 + float64(i)*0.02
			autoList = append(autoList, g)
			cooledIDs = append(cooledIDs, ch.Id)
		}
		healthyGroup := "s11-g1-many"
		healthyCh := modelHealthChannel(t, healthyGroup, manyModel, healthyGroup, "https://lane-11.example.com")
		usable[healthyGroup] = manyModel + " via s11-g1"
		ratios[healthyGroup] = 0.60
		autoList = append(autoList, healthyGroup)
		model.InitChannelCache()

		for _, id := range cooledIDs {
			service.CoolLaneFor(id, 2*time.Minute)
		}
		t.Cleanup(func() {
			for _, id := range cooledIDs {
				for service.LaneStrikes(id) > 0 || service.LaneCooled(id) {
					service.ClearLaneCooldown(id)
				}
			}
		})

		usableJSON, _ := json.Marshal(usable)
		ratioJSON, _ := json.Marshal(ratios)
		autoJSON, _ := json.Marshal(autoList)
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(string(usableJSON)))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(string(ratioJSON)))
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(string(autoJSON)))

		ctx := newPinRetryContext()
		common.SetContextKey(ctx, constant.ContextKeyUserGroup, "default")
		common.SetContextKey(ctx, constant.ContextKeyTokenCrossGroupRetry, true)
		retry := 0
		retryParam := &service.RetryParam{Ctx: ctx, TokenGroup: "auto", ModelName: manyModel, Retry: &retry}
		info := &relaycommon.RelayInfo{OriginModelName: manyModel, UsingGroup: autoList[0], TokenGroup: "auto", ChannelMeta: &relaycommon.ChannelMeta{}}

		selected, apiErr := getChannel(ctx, info, retryParam)
		require.Nil(t, apiErr)
		require.NotNil(t, selected)
		assert.Equal(t, healthyCh.Id, selected.Id)
		assert.Equal(t, healthyGroup, common.GetContextKeyString(ctx, constant.ContextKeyAutoGroup))
		service.ReleaseLane(selected)
	})
}

func TestPerModelLaneCatalogMinGroupRatioAndHonestComparison(t *testing.T) {
	db := modelManagementDB(t, "sqlite", "")
	require.NoError(t, db.AutoMigrate(&model.Log{}, &model.PerfMetric{}, &model.ModelStatusComponent{}, &model.SystemTask{}, &model.QuotaData{}))
	savedConfig := config.GlobalConfig.ExportAllConfigs()
	savedUsable := setting.UserUsableGroups2JSONString()
	savedAuto := setting.AutoGroups2JsonString()
	savedOfficial := ratio_setting.OfficialModelPricingJSON()
	savedShowOriginal := operation_setting.ShowOriginalPriceEnabled
	t.Cleanup(func() {
		require.NoError(t, config.GlobalConfig.LoadFromDB(savedConfig))
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(savedUsable))
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(savedAuto))
		require.NoError(t, ratio_setting.UpdateOfficialModelPricing(savedOfficial))
		operation_setting.ShowOriginalPriceEnabled = savedShowOriginal
		model.InvalidatePricingCache()
	})

	operation_setting.ShowOriginalPriceEnabled = false
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"group_ratio_setting.group_ratio": `{"s01-g1-gpt-5":0.35,"s02-g1-gpt-5":0.50,"s03-g1-gpt-5":1.00}`,
		ratio_setting.GroupTierOptionKey:  `{}`,
	}))
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{
		"s01-g1-gpt-5": "gpt-5 via s01-g1",
		"s02-g1-gpt-5": "gpt-5 via s02-g1",
		"s03-g1-gpt-5": "gpt-5 via s03-g1"
	}`))
	// Deliberately out-of-order auto list to confirm AutoChain sorts cheapest first.
	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["s03-g1-gpt-5","s01-g1-gpt-5","s02-g1-gpt-5"]`))
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"gpt-5":2.5}`))
	require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(`{"gpt-5":4}`))

	for _, ch := range []*model.Channel{
		{Name: "ims-lane-s01-g1-gpt-5-c01", Models: "gpt-5", Group: "s01-g1-gpt-5", Status: common.ChannelStatusEnabled, Type: constant.ChannelTypeOpenAI},
		{Name: "ims-lane-s02-g1-gpt-5-c01", Models: "gpt-5", Group: "s02-g1-gpt-5", Status: common.ChannelStatusEnabled, Type: constant.ChannelTypeOpenAI},
		{Name: "ims-lane-s03-g1-gpt-5-c01", Models: "gpt-5", Group: "s03-g1-gpt-5", Status: common.ChannelStatusEnabled, Type: constant.ChannelTypeOpenAI},
	} {
		require.NoError(t, db.Create(ch).Error)
		require.NoError(t, db.Create(&model.Ability{Group: ch.Group, Model: "gpt-5", ChannelId: ch.Id, Enabled: true}).Error)
	}
	model.InitChannelCache()

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/api/pricing/catalog", fuegoNoBody(GetPricingCatalog))
	router.GET("/api/pricing/catalog/model", fuegoNoBody(GetPricingCatalogModel))
	router.GET("/api/pricing/model-groups", fuegoNoBody(GetPricingModelGroups))

	// 1. Without verified OfficialModelPricing: no strikethrough comparison, lowest price from 0.35x.
	require.NoError(t, ratio_setting.UpdateOfficialModelPricing(`{}`))
	model.InvalidatePricingCache()

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/pricing/catalog", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	var catalog dto.PricingCatalogData
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &catalog))
	require.Len(t, catalog.Models, 1)
	row := catalog.Models[0]
	assert.Equal(t, "gpt-5", row.ModelName)
	// Base input = 2.5 * $2 = $5/M, gpt-5 built-in completion ratio = 8 -> $40/M; cheapest lane = 0.35x -> $1.75 / $14.00
	assert.InDelta(t, 1.75, row.InputPrice, 1e-9)
	assert.InDelta(t, 14.00, row.OutputPrice, 1e-9)
	assert.Nil(t, row.OriginalInputPrice)
	assert.Nil(t, row.OriginalOutputPrice)
	require.NotNil(t, row.PublicPrice)
	assert.InDelta(t, 0.35, row.PublicPrice.Ratio, 1e-9)
	assert.Nil(t, row.PublicPrice.Comparison, "no official price -> comparison must stay nil")
	require.Len(t, row.PublicOffers, 2) // discount bucket (0.35) + default bucket (1.00)
	assert.InDelta(t, 0.35, row.PublicOffers[0].Ratio, 1e-9)
	assert.InDelta(t, 1.00, row.PublicOffers[1].Ratio, 1e-9)

	// Detail endpoint exposes all 3 desensitized groups, exact ratios, and cheapest-first AutoChain.
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/pricing/catalog/model?model="+url.QueryEscape("gpt-5"), nil))
	require.Equal(t, http.StatusOK, rec.Code)
	var detail dto.PricingCatalogDetail
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))
	assert.InDelta(t, 0.35, detail.GridMinRatio, 1e-9)
	assert.ElementsMatch(t, []string{"s01-g1-gpt-5", "s02-g1-gpt-5", "s03-g1-gpt-5"}, detail.EnableGroups)
	assert.Equal(t, map[string]float64{"s01-g1-gpt-5": 0.35, "s02-g1-gpt-5": 0.50, "s03-g1-gpt-5": 1.00}, detail.GroupRatio)
	assert.Equal(t, []string{"s01-g1-gpt-5", "s02-g1-gpt-5", "s03-g1-gpt-5"}, detail.AutoChain)

	// 2. With verified OfficialModelPricing: provider_official comparison appears ONLY on strictly cheaper offers.
	require.NoError(t, ratio_setting.UpdateOfficialModelPricing(`{
		"gpt-5": {"input": 5, "output": 40, "source_url": "https://vendor.example.com/pricing", "source_checked_at": "2026-12-17T00:00:00Z"}
	}`))
	model.InvalidatePricingCache()

	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/pricing/catalog/model?model="+url.QueryEscape("gpt-5"), nil))
	require.Equal(t, http.StatusOK, rec.Code)
	var verifiedDetail dto.PricingCatalogDetail
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &verifiedDetail))
	require.NotNil(t, verifiedDetail.PublicPrice)
	require.NotNil(t, verifiedDetail.PublicPrice.Comparison)
	assert.Equal(t, "provider_official", verifiedDetail.PublicPrice.Comparison.Kind)
	assert.Equal(t, "https://vendor.example.com/pricing", verifiedDetail.PublicPrice.Comparison.SourceURL)
	// The 1.00x offer equals official ($5/$20), so it must NOT show a discount comparison.
	require.Len(t, verifiedDetail.PublicOffers, 2)
	assert.NotNil(t, verifiedDetail.PublicOffers[0].Comparison)
	assert.Nil(t, verifiedDetail.PublicOffers[1].Comparison)
}
