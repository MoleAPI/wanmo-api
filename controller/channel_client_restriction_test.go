package controller

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relaydto "github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChannelClientRestrictionAutoAnchorAndExplicit403(t *testing.T) {
	setupModelHealthTest(t, false)
	savedMaxRatio := common.AutoGroupFailoverMaxRatio
	savedAutoGroups := setting.AutoGroups2JsonString()
	savedUsable := setting.UserUsableGroups2JSONString()
	savedGroupRatio := ratio_setting.GroupRatio2JSONString()
	t.Cleanup(func() {
		common.AutoGroupFailoverMaxRatio = savedMaxRatio
		_ = setting.UpdateAutoGroupsByJsonString(savedAutoGroups)
		_ = setting.UpdateUserUsableGroupsByJSONString(savedUsable)
		_ = ratio_setting.UpdateGroupRatioByJSONString(savedGroupRatio)
	})

	common.AutoGroupFailoverMaxRatio = 3
	const modelName = "claude-sonnet-4-6"

	restrictedCh := modelHealthChannel(t, "lane-cc-only", modelName, "s01-g1-claude", "https://cc.example.com")
	restrictedCh.SetSetting(relaydto.ChannelSettings{
		AllowedClients: []string{"claude_code"},
		RequireStream:  true,
	})
	require.NoError(t, model.DB.Model(restrictedCh).Update("setting", restrictedCh.Setting).Error)

	generalCh := modelHealthChannel(t, "lane-general", modelName, "s02-g1-claude", "https://gen.example.com")
	fallbackCh := modelHealthChannel(t, "lane-fallback", modelName, "s03-g1-claude", "https://fb.example.com")
	model.InitChannelCache()

	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["s01-g1-claude","s02-g1-claude","s03-g1-claude"]`))
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{
		"s01-g1-claude": "claude restricted lane",
		"s02-g1-claude": "claude general lane",
		"s03-g1-claude": "claude fallback lane"
	}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{
		"s01-g1-claude": 0.1,
		"s02-g1-claude": 1.0,
		"s03-g1-claude": 2.0
	}`))

	nextUserID := 500
	runDistribute := func(path, body, tokenGroup, xGroup string, headers map[string]string) (*httptest.ResponseRecorder, *gin.Context, int) {
		nextUserID++
		uid := nextUserID
		gin.SetMode(gin.TestMode)
		rec := httptest.NewRecorder()
		var capturedCtx *gin.Context
		selectedChannelID := 0

		router := gin.New()
		router.POST(path, func(c *gin.Context) {
			c.Set("id", uid)
			c.Set("token_id", uid+100)
			common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
			common.SetContextKey(c, constant.ContextKeyUsingGroup, tokenGroup)
			common.SetContextKey(c, constant.ContextKeyTokenCrossGroupRetry, true)
			c.Next()
		}, middleware.Distribute(), func(c *gin.Context) {
			capturedCtx = c
			selectedChannelID = c.GetInt("channel_id")
			c.Status(http.StatusOK)
		})

		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		if xGroup != "" {
			req.Header.Set("X-Group", xGroup)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		router.ServeHTTP(rec, req)
		return rec, capturedCtx, selectedChannelID
	}

	t.Run("auto mode transparently skips restricted cheap lane without locking anchor at 0.1", func(t *testing.T) {
		rec, ctx, selectedID := runDistribute(
			"/v1/messages",
			`{"model":"claude-sonnet-4-6","stream":false}`,
			"auto",
			"",
			map[string]string{"User-Agent": "python-sdk/1.0"},
		)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, generalCh.Id, selectedID)

		anchor, ok := common.GetContextKey(ctx, constant.ContextKeyAutoGroupAnchorRatio)
		require.True(t, ok)
		assert.InDelta(t, 1.0, anchor.(float64), 1e-9, "anchor must be general lane 1.0, not restricted lane 0.1")

		// Failover to s03-g1-claude (2.0 <= 1.0 * 3) must remain reachable.
		retry := 0
		retryParam := &service.RetryParam{Ctx: ctx, TokenGroup: "auto", ModelName: modelName, Retry: &retry}
		nextCh, nextGroup, err := service.CacheGetRandomSatisfiedChannel(retryParam, map[int]bool{generalCh.Id: true})
		require.NoError(t, err)
		require.NotNil(t, nextCh)
		assert.Equal(t, fallbackCh.Id, nextCh.Id)
		assert.Equal(t, "s03-g1-claude", nextGroup)
	})

	t.Run("official Claude Code stream hits cheap restricted lane in auto mode", func(t *testing.T) {
		rec, _, selectedID := runDistribute(
			"/v1/messages",
			`{"model":"claude-sonnet-4-6","stream":true}`,
			"auto",
			"",
			map[string]string{
				"User-Agent":        "claude-cli/2.1.0",
				"x-app":             "cli",
				"anthropic-version": "2023-06-01",
			},
		)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, restrictedCh.Id, selectedID)
	})

	t.Run("count_tokens is stream-exempt for official Claude Code", func(t *testing.T) {
		rec, _, selectedID := runDistribute(
			"/v1/messages/count_tokens",
			`{"model":"claude-sonnet-4-6","stream":false}`,
			"s01-g1-claude",
			"",
			map[string]string{
				"User-Agent":     "claude-cli/2.1.0",
				"x-app":          "cli",
				"anthropic-beta": "prompt-caching-2024-07-31",
			},
		)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, restrictedCh.Id, selectedID)
	})

	t.Run("explicit X-Group on restricted lane returns 403 client_not_allowed", func(t *testing.T) {
		rec, _, _ := runDistribute(
			"/v1/messages",
			`{"model":"claude-sonnet-4-6","stream":true}`,
			"auto",
			"s01-g1-claude",
			map[string]string{"User-Agent": "curl/8.0"},
		)
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		var body struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		assert.Equal(t, "client_not_allowed", body.Error.Code)
		assert.Contains(t, body.Error.Message, dto.ClientNotAllowedMessage)
		assert.NotContains(t, body.Error.Message, "lane-cc-only")
	})

	t.Run("token pinned to restricted lane returns 403 when stream is false", func(t *testing.T) {
		rec, _, _ := runDistribute(
			"/v1/messages",
			`{"model":"claude-sonnet-4-6","stream":false}`,
			"s01-g1-claude",
			"",
			map[string]string{
				"User-Agent":        "claude-cli/2.1.0",
				"x-app":             "cli",
				"anthropic-version": "2023-06-01",
			},
		)
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		var body struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		assert.Equal(t, "client_not_allowed", body.Error.Code)
		assert.Contains(t, body.Error.Message, dto.ClientNotAllowedMessage)
	})
}

func TestGetChannelPerUserConcurrencySkipsBusyLaneWithoutCooldown(t *testing.T) {
	setupModelHealthTest(t, false)
	savedAutoGroups := setting.AutoGroups2JsonString()
	savedUsable := setting.UserUsableGroups2JSONString()
	savedGroupRatio := ratio_setting.GroupRatio2JSONString()
	t.Cleanup(func() {
		_ = setting.UpdateAutoGroupsByJsonString(savedAutoGroups)
		_ = setting.UpdateUserUsableGroupsByJSONString(savedUsable)
		_ = ratio_setting.UpdateGroupRatioByJSONString(savedGroupRatio)
	})

	const modelName = "conc-guard-model"
	ch1 := modelHealthChannel(t, "lane-capped", modelName, "s01-conc", "https://c1.example.com")
	ch1.SetSetting(relaydto.ChannelSettings{MaxUserConcurrency: 1})
	require.NoError(t, model.DB.Model(ch1).Update("setting", ch1.Setting).Error)

	ch2 := modelHealthChannel(t, "lane-backup", modelName, "s02-conc", "https://c2.example.com")
	model.InitChannelCache()

	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["s01-conc","s02-conc"]`))
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"s01-conc":"capped","s02-conc":"backup"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"s01-conc":0.5,"s02-conc":1.0}`))

	// Occupy user 9001's only slot on ch1.
	require.True(t, service.TryAcquireLaneForUser(ch1, 9001))
	t.Cleanup(func() { service.ReleaseLaneForUser(ch1, 9001) })

	// User 9001's second concurrent request starts with distributor's pick = ch1;
	// getChannel must transparently skip saturated ch1 and pick ch2 without cooling ch1.
	ctx := newPinRetryContext()
	ctx.Set("id", 9001)
	ctx.Set("channel_id", ch1.Id)
	ctx.Set("channel_type", ch1.Type)
	ctx.Set("channel_name", ch1.Name)
	common.SetContextKey(ctx, constant.ContextKeyUserGroup, "default")
	common.SetContextKey(ctx, constant.ContextKeyAutoGroup, "s01-conc")
	common.SetContextKey(ctx, constant.ContextKeyTokenCrossGroupRetry, true)

	retry := 0
	retryParam := &service.RetryParam{Ctx: ctx, TokenGroup: "auto", ModelName: modelName, Retry: &retry}
	info := &relaycommon.RelayInfo{OriginModelName: modelName, UsingGroup: "s01-conc", TokenGroup: "auto"}
	selected, apiErr := getChannel(ctx, info, retryParam)
	require.Nil(t, apiErr)
	require.NotNil(t, selected)
	assert.Equal(t, ch2.Id, selected.Id)
	assert.False(t, service.LaneCooled(ch1.Id), "per-user saturation must not cool or fault the channel")
	service.ReleaseLaneForUser(selected, 9001)
}

func TestPricingGroupClientRestrictionsAggregation(t *testing.T) {
	setupModelHealthTest(t, false)
	savedUsable := setting.UserUsableGroups2JSONString()
	savedGroupRatio := ratio_setting.GroupRatio2JSONString()
	t.Cleanup(func() {
		_ = setting.UpdateUserUsableGroupsByJSONString(savedUsable)
		_ = ratio_setting.UpdateGroupRatioByJSONString(savedGroupRatio)
		model.InvalidatePricingCache()
	})

	const modelName = "agg-pricing-model"

	// Group A: 2 enabled channels, both restricted -> union ["claude_code", "codex"], require_stream: true
	chA1 := modelHealthChannel(t, "lane-a1", modelName, "s01-agg", "https://a1.example.com")
	chA1.SetSetting(relaydto.ChannelSettings{AllowedClients: []string{"codex"}, RequireStream: true})
	require.NoError(t, model.DB.Model(chA1).Update("setting", chA1.Setting).Error)

	chA2 := modelHealthChannel(t, "lane-a2", modelName, "s01-agg", "https://a2.example.com")
	chA2.SetSetting(relaydto.ChannelSettings{AllowedClients: []string{"claude_code"}, RequireStream: true})
	require.NoError(t, model.DB.Model(chA2).Update("setting", chA2.Setting).Error)

	// Group B: 1 restricted + 1 unrestricted enabled channel -> NOT restricted
	chB1 := modelHealthChannel(t, "lane-b1", modelName, "s02-agg", "https://b1.example.com")
	chB1.SetSetting(relaydto.ChannelSettings{AllowedClients: []string{"claude_code"}, RequireStream: true})
	require.NoError(t, model.DB.Model(chB1).Update("setting", chB1.Setting).Error)
	_ = modelHealthChannel(t, "lane-b2", modelName, "s02-agg", "https://b2.example.com")

	// Group C: 1 restricted enabled + 1 unrestricted disabled -> still restricted (disabled ignored)
	chC1 := modelHealthChannel(t, "lane-c1", modelName, "s03-agg", "https://c1.example.com")
	chC1.SetSetting(relaydto.ChannelSettings{AllowedClients: []string{"gemini_cli"}, RequireStream: false})
	require.NoError(t, model.DB.Model(chC1).Update("setting", chC1.Setting).Error)
	chC2 := modelHealthChannel(t, "lane-c2", modelName, "s03-agg", "https://c2.example.com")
	require.NoError(t, model.DB.Model(chC2).Updates(map[string]any{"status": common.ChannelStatusManuallyDisabled, "status_version": 1}).Error)

	// Group D: restricted, NOT in UserUsableGroups -> must not leak
	chD1 := modelHealthChannel(t, "lane-d1", modelName, "s04-hidden", "https://d1.example.com")
	chD1.SetSetting(relaydto.ChannelSettings{AllowedClients: []string{"claude_code"}, RequireStream: true})
	require.NoError(t, model.DB.Model(chD1).Update("setting", chD1.Setting).Error)

	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{
		"s01-agg": "restricted union",
		"s02-agg": "mixed unrestricted",
		"s03-agg": "restricted with disabled sibling"
	}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{
		"s01-agg": 0.4,
		"s02-agg": 0.8,
		"s03-agg": 0.5,
		"s04-hidden": 0.3
	}`))

	model.InitChannelCache()
	model.InvalidatePricingCache()

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/api/pricing", fuegoNoBody(GetPricing))
	router.GET("/api/pricing/catalog", fuegoNoBody(GetPricingCatalog))

	// Check GET /api/pricing
	rec1 := httptest.NewRecorder()
	router.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/api/pricing", nil))
	require.Equal(t, http.StatusOK, rec1.Code, rec1.Body.String())
	var pricingResp dto.PricingData
	require.NoError(t, json.Unmarshal(rec1.Body.Bytes(), &pricingResp))

	assert.Equal(t, map[string]dto.GroupClientRestriction{
		"s01-agg": {AllowedClients: []string{"claude_code", "codex"}, RequireStream: true},
		"s03-agg": {AllowedClients: []string{"gemini_cli"}, RequireStream: false},
	}, pricingResp.GroupClientRestrictions)

	// Check GET /api/pricing/catalog
	rec2 := httptest.NewRecorder()
	router.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/api/pricing/catalog", nil))
	require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
	var catalogResp dto.PricingCatalogData
	require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &catalogResp))

	assert.Equal(t, pricingResp.GroupClientRestrictions, catalogResp.GroupClientRestrictions)
}
