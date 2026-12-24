package controller

import (
	"bytes"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func preserveLanePricingConfig(t *testing.T) {
	t.Helper()
	saved := config.GlobalConfig.ExportAllConfigs()
	t.Cleanup(func() { require.NoError(t, config.GlobalConfig.LoadFromDB(saved)); model.InvalidatePricingCache() })
}

func TestIMSLanePricingPreflight(t *testing.T) {
	preserveLanePricingConfig(t)
	db := modelManagementDB(t, "sqlite", "")
	engine := atomicOptionRouter(true)
	for _, tc := range []struct {
		name, modelName, group, reason string
		change                         func(*testing.T)
	}{
		{name: "ordinary configured text"},
		{name: "unconfigured candidate", modelName: "new-text", group: "new-group"},
		{name: "defaults remain marked unconfigured", change: func(t *testing.T) {
			require.NoError(t, ratio_setting.UpdateCacheRatioByJSONString("{}"))
			require.NoError(t, ratio_setting.UpdateCreateCacheRatioByJSONString("{}"))
		}},
		{name: "explicit zero", change: func(t *testing.T) {
			require.NoError(t, ratio_setting.UpdateCacheRatioByJSONString(`{"lane-text":0}`))
			require.NoError(t, ratio_setting.UpdateCreateCacheRatioByJSONString(`{"lane-text":0}`))
		}},
		{name: "billing alias", modelName: "lane-text@thinking:on", reason: "billing_model_alias"},
		{name: "locked completion", modelName: "claude-sonnet-4-5-20250929", change: func(t *testing.T) {
			require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"claude-sonnet-4-5-20250929":2}`))
			require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(`{"claude-sonnet-4-5-20250929":99}`))
		}},
		{name: "qualified claude uses configured completion", modelName: "vendor/claude-sonnet-4-5-20250929", change: func(t *testing.T) {
			require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"vendor/claude-sonnet-4-5-20250929":2}`))
			require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(`{"vendor/claude-sonnet-4-5-20250929":3}`))
		}},
		{name: "fixed zero is still per call", reason: "fixed_price", change: func(t *testing.T) { require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"lane-text":0}`)) }},
		{name: "tiered excluded", reason: "tiered_billing", change: func(t *testing.T) {
			require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{"billing_setting.billing_mode": `{"lane-text":"tiered_expr"}`}))
		}},
		{name: "unknown mode excluded", reason: "unsupported_billing_mode", change: func(t *testing.T) {
			require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{"billing_setting.billing_mode": `{"lane-text":"future"}`}))
		}},
		{name: "override of unrelated user group including zero", reason: "group_override", change: func(t *testing.T) {
			require.NoError(t, model.UpdateOption("GroupGroupRatio", `{"private-member":{"lane-target":0}}`))
		}},
		{name: "dotted override alias", reason: "group_override", change: func(t *testing.T) {
			require.NoError(t, model.UpdateOption("group_ratio_setting.group_group_ratio", `{"private-member":{"lane-target":0.2}}`))
		}},
		{name: "negative cache", reason: "invalid_pricing", change: func(t *testing.T) { require.NoError(t, ratio_setting.UpdateCacheRatioByJSONString(`{"lane-text":-1}`)) }},
		{name: "nonfinite group", reason: "invalid_pricing", change: func(t *testing.T) { ratio_setting.GetGroupRatioSetting().GroupRatio.Set("lane-target", math.Inf(1)) }},
		{name: "self use default is not configured", modelName: "new-text", change: func(t *testing.T) { operation_setting.SelfUseModeEnabled = true }},
		{name: "media name", modelName: "synthetic-video", reason: "unsupported_model_type"},
		{name: "audio metering", reason: "complex_metering", change: func(t *testing.T) { require.NoError(t, ratio_setting.UpdateAudioRatioByJSONString(`{"lane-text":2}`)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previousSelfUse := operation_setting.SelfUseModeEnabled
			t.Cleanup(func() { operation_setting.SelfUseModeEnabled = previousSelfUse })
			operation_setting.SelfUseModeEnabled = false
			require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
				"group_ratio_setting.group_ratio": `{"lane-target":0.4}`, "group_ratio_setting.group_group_ratio": "{}", "billing_setting.billing_mode": "{}",
			}))
			for _, item := range []struct {
				value string
				load  func(string) error
			}{
				{`{"lane-text":2}`, ratio_setting.UpdateModelRatioByJSONString}, {`{"lane-text":3}`, ratio_setting.UpdateCompletionRatioByJSONString},
				{"{}", ratio_setting.UpdateModelPriceByJSONString}, {`{"lane-text":0.1}`, ratio_setting.UpdateCacheRatioByJSONString}, {`{"lane-text":1.25}`, ratio_setting.UpdateCreateCacheRatioByJSONString},
				{"{}", ratio_setting.UpdateAudioRatioByJSONString}, {"{}", ratio_setting.UpdateAudioCompletionRatioByJSONString}, {"{}", ratio_setting.UpdateImageRatioByJSONString},
			} {
				require.NoError(t, item.load(item.value))
			}
			if tc.change != nil {
				tc.change(t)
			}
			name, group := tc.modelName, tc.group
			if name == "" {
				name = "lane-text"
			}
			if group == "" {
				group = "lane-target"
			}
			response := httptest.NewRecorder()
			engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/ims/v1/lane-pricing?model="+name+"&group="+group, nil))
			var shape struct {
				Success bool           `json:"success"`
				Data    map[string]any `json:"data"`
			}
			require.NoError(t, common.Unmarshal(response.Body.Bytes(), &shape))
			require.True(t, shape.Success, response.Body.String())
			assert.Len(t, shape.Data, 18, "response must not grow new contract fields")
			for _, key := range []string{"model", "billing_model", "quota_per_unit", "billing_mode", "model_ratio", "model_ratio_configured", "completion_ratio", "completion_ratio_locked", "cache_ratio", "cache_ratio_configured", "create_cache_ratio", "create_cache_ratio_configured", "fixed_price", "group_ratio", "group_ratio_configured", "has_group_override", "eligible", "reason"} {
				assert.Contains(t, shape.Data, key)
			}
			assert.NotContains(t, response.Body.String(), "private-member")
			var result dto.Response[IMSLanePricing]
			require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
			assert.Equal(t, tc.reason == "", result.Data.Eligible)
			if tc.reason == "" {
				assert.Nil(t, result.Data.Reason)
			} else {
				require.NotNil(t, result.Data.Reason)
				assert.Equal(t, tc.reason, *result.Data.Reason)
			}
			switch tc.name {
			case "unconfigured candidate", "self use default is not configured":
				assert.False(t, result.Data.ModelRatioConfigured)
				assert.Nil(t, result.Data.ModelRatio)
				assert.Nil(t, result.Data.CacheRatio)
				assert.Nil(t, result.Data.CreateCacheRatio)
			case "defaults remain marked unconfigured":
				assert.Equal(t, 1.0, *result.Data.CacheRatio)
				assert.Equal(t, 1.25, *result.Data.CreateCacheRatio)
				assert.False(t, result.Data.CacheRatioConfigured || result.Data.CreateCacheRatioConfigured)
			case "explicit zero":
				assert.Zero(t, *result.Data.CacheRatio)
				assert.Zero(t, *result.Data.CreateCacheRatio)
			case "locked completion":
				assert.True(t, result.Data.CompletionRatioLocked)
				assert.Equal(t, 5.0, *result.Data.CompletionRatio)
				assert.NotEqual(t, 3.0, *result.Data.CompletionRatio, "eligible alone must not authorize a plan with a different output/input basis")
			case "qualified claude uses configured completion":
				assert.False(t, result.Data.CompletionRatioLocked)
				assert.Equal(t, 3.0, *result.Data.CompletionRatio)
			case "billing alias":
				assert.Equal(t, "lane-text", result.Data.BillingModel)
			case "nonfinite group":
				assert.Nil(t, result.Data.GroupRatio)
			}
			if result.Data.ModelRatioConfigured && (result.Data.Eligible || tc.name == "billing alias") {
				ctx := newPinRetryContext()
				info := &relaycommon.RelayInfo{OriginModelName: name, UsingGroup: group, UserGroup: "synthetic-member"}
				price, err := helper.ModelPriceHelper(ctx, info, 10, &types.TokenCountMeta{})
				require.NoError(t, err)
				assert.Equal(t, info.GetBillingModelName(), result.Data.BillingModel)
				assert.Equal(t, price.ModelRatio, *result.Data.ModelRatio)
				assert.Equal(t, price.CompletionRatio, *result.Data.CompletionRatio)
			}
		})
	}
	for _, query := range []string{"model=lane-text", "model=lane-text&group=auto", "model=lane-text&group=all", "model=lane-text&group=lane-target&group=other", "model=lane-text&model=other&group=lane-target", "model=../bad&group=lane-target", "model=" + strings.Repeat("x", 129) + "&group=lane-target", "model=lane-text&group=" + strings.Repeat("x", 65), "model=lane-text&group=lane-target&extra=1"} {
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/ims/v1/lane-pricing?"+query, nil))
		assert.Contains(t, response.Body.String(), `"success":false`, query)
	}
	var count int64
	require.NoError(t, db.Model(&model.Channel{}).Count(&count).Error)
	assert.Zero(t, count, "preflight never creates or enables channels")
}

func TestIMSLanePricingRouteSafety(t *testing.T) {
	for _, tc := range []struct {
		name, group, setting, mapping, endpoints, reason, requested string
		kind                                                        int
	}{
		{name: "ordinary", kind: constant.ChannelTypeOpenAI},
		{name: "separator routing alias", kind: constant.ChannelTypeOpenAI, requested: "lane.text", reason: "billing_model_alias"},
		{name: "dynamic cost floor", kind: constant.ChannelTypeOpenAI, setting: `{"upstream_cost_markup":1.2}`, reason: "non_static_route"},
		{name: "malformed setting", kind: constant.ChannelTypeOpenAI, setting: `{`, reason: "non_static_route"},
		{name: "other group isolated", group: "other-group", kind: constant.ChannelTypeOpenAI, setting: `{"upstream_cost_markup":1.2}`},
		{name: "wildcard all group", group: "all", kind: constant.ChannelTypeOpenAI, setting: `{"upstream_cost_markup":1.2}`, reason: "non_static_route"},
		{name: "unknown route kind", kind: 999, reason: "ambiguous_route"},
		{name: "custom ambiguous", kind: constant.ChannelTypeCustom, reason: "ambiguous_route"},
		{name: "known video route", kind: constant.ChannelTypeSora, reason: "unsupported_model_type"},
		{name: "ordinary metadata", kind: constant.ChannelTypeOpenAI, endpoints: `["openai","openai-response"]`},
		{name: "media metadata", kind: constant.ChannelTypeOpenAI, endpoints: `["image-generation"]`, reason: "unsupported_model_type"},
		{name: "bad metadata", kind: constant.ChannelTypeOpenAI, endpoints: `{`, reason: "ambiguous_route"},
		{name: "mapping hides image", kind: constant.ChannelTypeOpenAI, mapping: `{"lane-text":"gpt-image-synthetic"}`, reason: "unsupported_model_type"},
		{name: "mapping cycle", kind: constant.ChannelTypeOpenAI, mapping: `{"lane-text":"cycle-target","cycle-target":"lane-text"}`, reason: "ambiguous_route"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			preserveLanePricingConfig(t)
			db := modelManagementDB(t, "sqlite", "")
			require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{"group_ratio_setting.group_group_ratio": "{}", "billing_setting.billing_mode": "{}"}))
			group := tc.group
			if group == "" {
				group = "lane-target"
			}
			channel := model.Channel{Name: "synthetic-route", Type: tc.kind, Status: common.ChannelStatusEnabled, Models: "lane-text", Group: group, Key: "synthetic-test-key"}
			if tc.setting != "" {
				channel.Setting = &tc.setting
			}
			if tc.mapping != "" {
				channel.ModelMapping = &tc.mapping
			}
			require.NoError(t, db.Create(&channel).Error)
			require.NoError(t, channel.AddAbilities(db))
			if tc.endpoints != "" {
				require.NoError(t, db.Create(&model.Model{ModelName: "lane-text", Endpoints: tc.endpoints, Status: 1}).Error)
			}
			requested := tc.requested
			if requested == "" {
				requested = "lane-text"
			}
			result := readIMSLanePricing(t, atomicOptionRouter(true), requested, "lane-target")
			assert.Equal(t, tc.reason == "", result.Eligible)
			if tc.reason != "" {
				require.NotNil(t, result.Reason)
				assert.Equal(t, tc.reason, *result.Reason)
			}
		})
	}
}

func TestIMSLanePricingUsesExistingSyncAuth(t *testing.T) {
	rule, found := middleware.AccessTokenRouteRule("GET /api/ims/v1/lane-pricing")
	require.True(t, found)
	assert.Equal(t, "session", rule.Kind())
	_, engine, _ := setupIMSIntegrationTest(t, map[string]string{"group_ratio_setting.group_group_ratio": "{}"})
	t.Setenv("SYNC_SERVICE_TOKEN", "synthetic-lane-service-token")
	group := engine.Group("/api/lane-auth", middleware.SyncAuth(common.RoleAdminUser), middleware.NoPAT())
	dto.Get(dto.NewRouter(nil, group, "IMS"), "/", GetIMSLanePricing)
	for _, token := range []string{"", "invalid-synthetic-token", "synthetic-lane-service-token"} {
		req := httptest.NewRequest(http.MethodGet, "/api/lane-auth/?model=synthetic-text&group=synthetic-group", nil)
		req.RemoteAddr = "127.0.0.1:12345"
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, req)
		var result map[string]any
		require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
		assert.Equal(t, token == "synthetic-lane-service-token", result["success"], response.Body.String())
	}
}

// setupIMSIntegrationTest opens the test database (SQLite unless
// TEST_CHANNEL_SQL_DSN names MySQL or PostgreSQL) with no cache, no Redis and
// the option values the case sets, and returns an engine that serves the IMS
// routes as the given admin.
func setupIMSIntegrationTest(t *testing.T, options map[string]string) (*gorm.DB, *gin.Engine, *model.User) {
	t.Helper()
	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousType, previousLogType := common.MainDatabaseType(), common.LogDatabaseType()
	previousMaster, previousCache, previousRedis, previousSQLite := common.IsMasterNode, common.MemoryCacheEnabled, common.RedisEnabled, common.SQLitePath
	saved := map[string]string{}
	require.NoError(t, config.GlobalConfig.SaveToDB(func(key, value string) error {
		saved[key] = value
		return nil
	}))
	t.Cleanup(func() {
		require.NoError(t, config.GlobalConfig.LoadFromDB(saved))
		model.InvalidatePricingCache()
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.SetDatabaseTypes(previousType, previousLogType)
		common.IsMasterNode, common.MemoryCacheEnabled, common.RedisEnabled, common.SQLitePath = previousMaster, previousCache, previousRedis, previousSQLite
	})
	t.Setenv("SQL_DSN", os.Getenv("TEST_CHANNEL_SQL_DSN"))
	t.Setenv("LOG_SQL_DSN", "")
	common.IsMasterNode, common.MemoryCacheEnabled, common.RedisEnabled = false, false, false
	common.SQLitePath = filepath.Join(t.TempDir(), "ims.db") + "?_pragma=busy_timeout(30000)&_pragma=journal_mode(WAL)&_txlock=immediate"
	require.NoError(t, model.InitDB())
	database := model.DB
	sqlDB, err := database.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	model.LOG_DB = database
	common.SetLogDatabaseType(common.MainDatabaseType())
	require.NoError(t, database.AutoMigrate(&model.Channel{}, &model.Ability{}, &model.User{}, &model.Log{}, &model.AuditLog{}, &model.Model{}, &model.Vendor{}, &model.Option{}, &model.SystemTask{}, &model.PerfMetric{}, &model.ModelStatusComponent{}, &model.ChannelDiagnostic{}))
	for _, table := range []string{"abilities", "channels", "audit_logs", "models", "vendors"} {
		require.NoError(t, database.Exec("DELETE FROM "+table).Error)
	}
	require.NoError(t, config.GlobalConfig.LoadFromDB(options))
	model.InvalidatePricingCache()

	admin := &model.User{Username: "ims-admin-" + filepath.Base(t.TempDir()), Role: common.RoleAdminUser, Status: common.UserStatusEnabled}
	require.NoError(t, database.Create(admin).Error)
	t.Cleanup(func() { require.NoError(t, database.Unscoped().Delete(admin).Error) })

	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set("id", admin.Id)
		c.Set("username", admin.Username)
		c.Set("role", admin.Role)
		c.Next()
	})
	dto.PostB(dto.NewRouter(nil, engine.Group("/api/channel"), "Channel"), "/:id/status", SetChannelStatus)
	engine.PUT("/api/channel/", fuegoWithBody(UpdateChannel))
	engine.GET("/api/ims/v1/capabilities", fuegoNoBody(GetIMSCapabilities))
	engine.GET("/api/ims/v1/group-tiers", fuegoNoBody(GetIMSGroupTiers))
	engine.GET("/api/pricing/model-groups", fuegoNoBody(GetPricingModelGroups))
	engine.GET("/api/pricing/catalog/model", fuegoNoBody(GetPricingCatalogModel))
	return database, engine, admin
}

func serveIMSRequest(t *testing.T, engine *gin.Engine, method, path string, body any) map[string]any {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		encoded, err := common.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(encoded)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, req)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	var response map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response), recorder.Body.String())
	return response
}

// POST /api/channel/:id/status is the MoleAPI route IMS switches channels
// with: {status: 1|2} answers {success, data: {id, status}} with the stored
// status. It writes the status and its reason only and leaves an audit row; a
// channel edit that omits the status keeps it.
func TestSetChannelStatusContract(t *testing.T) {
	database, engine, admin := setupIMSIntegrationTest(t, nil)
	priority := int64(7)
	channel := &model.Channel{Name: "ims-status", Type: 1, Key: "sk-ims", Status: common.ChannelStatusEnabled, Models: "ims-model", Group: "default", Priority: &priority}
	channel.SetOtherInfo(map[string]any{"source": "ims"})
	require.NoError(t, channel.Insert())

	path := "/api/channel/" + common.Interface2String(channel.Id) + "/status"
	for _, step := range []struct {
		status          int
		wantAbilitiesOn bool
	}{
		{status: common.ChannelStatusManuallyDisabled},
		{status: common.ChannelStatusManuallyDisabled},
		{status: common.ChannelStatusEnabled, wantAbilitiesOn: true},
	} {
		response := serveIMSRequest(t, engine, http.MethodPost, path, map[string]any{"status": step.status})
		assert.Equal(t, true, response["success"], response)
		assert.Equal(t, map[string]any{"id": float64(channel.Id), "status": float64(step.status)}, response["data"])

		stored, err := model.GetChannelById(channel.Id, true)
		require.NoError(t, err)
		assert.Equal(t, step.status, stored.Status)
		assert.Equal(t, "ims-model", stored.Models)
		assert.Equal(t, "default", stored.Group)
		assert.Equal(t, "sk-ims", stored.Key)
		require.NotNil(t, stored.Priority)
		assert.Equal(t, priority, *stored.Priority)
		info := stored.GetOtherInfo()
		assert.Equal(t, "ims", info["source"])
		assert.Equal(t, "manual:"+admin.Username, info["status_reason"])
		var abilities []model.Ability
		require.NoError(t, database.Where("channel_id = ?", channel.Id).Find(&abilities).Error)
		require.NotEmpty(t, abilities)
		for _, ability := range abilities {
			assert.Equal(t, step.wantAbilitiesOn, ability.Enabled)
		}
	}
	var audits []model.AuditLog
	require.NoError(t, database.Where("action = ?", "channel.status_api").Find(&audits).Error)
	assert.Len(t, audits, 3)

	// IMS updates a channel it manages without sending the status.
	serveIMSRequest(t, engine, http.MethodPost, path, map[string]any{"status": common.ChannelStatusManuallyDisabled})
	current, err := model.GetChannelById(channel.Id, true)
	require.NoError(t, err)
	encoded, err := common.Marshal(current)
	require.NoError(t, err)
	edit := map[string]any{}
	require.NoError(t, common.Unmarshal(encoded, &edit))
	delete(edit, "status")
	delete(edit, "key")
	edit["models"] = "ims-model,ims-model-2"
	response := serveIMSRequest(t, engine, http.MethodPut, "/api/channel/", edit)
	require.Equal(t, true, response["success"], response)
	stored, err := model.GetChannelById(channel.Id, true)
	require.NoError(t, err)
	assert.Equal(t, common.ChannelStatusManuallyDisabled, stored.Status)
	assert.Equal(t, "ims-model,ims-model-2", stored.Models)

	for _, tc := range []struct {
		name string
		path string
		body map[string]any
	}{
		{name: "auto disabled is not settable", path: path, body: map[string]any{"status": common.ChannelStatusAutoDisabled}},
		{name: "missing status", path: path, body: map[string]any{}},
		{name: "unknown channel", path: "/api/channel/999999/status", body: map[string]any{"status": common.ChannelStatusEnabled}},
		{name: "malformed id", path: "/api/channel/abc/status", body: map[string]any{"status": common.ChannelStatusEnabled}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := serveIMSRequest(t, engine, http.MethodPost, tc.path, tc.body)
			assert.Equal(t, false, response["success"], response)
			stored, err := model.GetChannelById(channel.Id, true)
			require.NoError(t, err)
			assert.Equal(t, common.ChannelStatusManuallyDisabled, stored.Status)
		})
	}
}

// IMS reads the features it may rely on and the group tier registry with the
// ratio, usability and liveness of each registered group.
func TestIMSGroupTiersContract(t *testing.T) {
	_, engine, _ := setupIMSIntegrationTest(t, map[string]string{
		"group_ratio_setting.group_ratio": `{"default": 1, "temp": 0.1, "free": 0, "lane-x": 2}`,
		ratio_setting.GroupTierOptionKey: `{
			"temp":    {"tier": "temp", "public": true, "display_order": 3},
			"free":    {"tier": "free", "public": true, "ims_managed": true, "display_order": 4},
			"default": {"tier": "default", "public": true, "display_order": 0}
		}`,
	})
	usable := setting.UserUsableGroups2JSONString()
	t.Cleanup(func() { require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(usable)) })
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default": "Standard", "temp": "Promotion"}`))
	channel := &model.Channel{Name: "ims-temp", Type: 1, Key: "sk-temp", Status: common.ChannelStatusEnabled, Models: "temp-model", Group: "temp"}
	require.NoError(t, channel.Insert())

	capabilities := serveIMSRequest(t, engine, http.MethodGet, "/api/ims/v1/capabilities", nil)
	assert.Equal(t, map[string]any{"success": true, "message": "", "data": map[string]any{
		"api_version": "1",
		"features":    []any{"atomic_option_batch", "channel_status_route", "group_tiers", "free_tier_invariant", "lane_cache_pricing_v1", "model_metadata_only_cas_v1", "model_metadata_ensure_v1", "model_metadata_description_v1", "option_batch_guards"},

		"channel_status_cas": true,
	}}, capabilities)

	response := serveIMSRequest(t, engine, http.MethodGet, "/api/ims/v1/group-tiers", nil)
	require.Equal(t, true, response["success"], response)
	data := response["data"].(map[string]any)
	assert.Equal(t, ratio_setting.TiersVersion(), data["version"])
	assert.Equal(t, []any{
		map[string]any{"group": "default", "tier": "default", "ratio": float64(1), "public": true, "ims_managed": false, "usable": true, "online": false, "display_order": float64(0)},
		map[string]any{"group": "temp", "tier": "temp", "ratio": 0.1, "public": true, "ims_managed": false, "usable": true, "online": true, "display_order": float64(3)},
		map[string]any{"group": "free", "tier": "free", "ratio": float64(0), "public": true, "ims_managed": true, "usable": false, "online": false, "display_order": float64(4)},
	}, data["tiers"])
}

// The pricing panels carry group_tiers for the model's public registered
// groups only, and omit the key when there are none, so older clients see the
// shape they know.
func TestPricingGroupTiersField(t *testing.T) {
	for _, tc := range []struct {
		name  string
		tiers string
		want  any
	}{
		{name: "empty registry", tiers: `{}`},
		{name: "only private tiers", tiers: `{"temp": {"tier": "temp"}}`},
		{name: "public tier", tiers: `{"temp": {"tier": "temp", "public": true}, "other": {"tier": "relay", "public": true}}`, want: map[string]any{"temp": "temp"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, engine, _ := setupIMSIntegrationTest(t, map[string]string{
				"group_ratio_setting.group_ratio": `{"default": 1, "temp": 0.1, "other": 1.5}`,
				ratio_setting.GroupTierOptionKey:  tc.tiers,
				"ModelRatio":                      `{"tier-field-model": 2}`,
			})
			channel := &model.Channel{Name: "tier-field", Type: 1, Key: "sk-tier", Status: common.ChannelStatusEnabled, Models: "tier-field-model", Group: "default,temp"}
			require.NoError(t, channel.Insert())
			model.InvalidatePricingCache()

			response := serveIMSRequest(t, engine, http.MethodGet, "/api/pricing/model-groups?model=tier-field-model", nil)
			groupTiers, present := response["group_tiers"]
			assert.Equal(t, tc.want != nil, present, response)
			if tc.want != nil {
				assert.Equal(t, tc.want, groupTiers)
			}
			assert.ElementsMatch(t, []any{"default", "temp"}, response["enable_groups"])
		})
	}
}

// A ":free" model is priced at zero: a price on it is refused, and without
// one it bills, and is listed, as free.
func TestFreeTierInvariant(t *testing.T) {
	_, engine, _ := setupIMSIntegrationTest(t, map[string]string{"group_ratio_setting.group_ratio": `{"default": 1}`})

	for _, tc := range []struct {
		name    string
		pricing model.PricingValues
		wantErr bool
	}{
		{name: "ratio", pricing: model.PricingValues{"ModelRatio": 1.0}, wantErr: true},
		{name: "per call price", pricing: model.PricingValues{"ModelPrice": 0.01}, wantErr: true},
		{name: "completion ratio", pricing: model.PricingValues{"ModelRatio": 0.0, "CompletionRatio": 4.0}, wantErr: true},
		{name: "zero prices", pricing: model.PricingValues{"ModelRatio": 0.0, "CompletionRatio": 0.0}},
		{name: "priced expression", pricing: model.PricingValues{"billing_setting.billing_mode": "tiered_expr", "billing_setting.billing_expr": `tier("base", p * 2 + c * 8)`}, wantErr: true},
		{name: "priced fixed expression", pricing: model.PricingValues{"billing_setting.billing_mode": "tiered_expr", "billing_setting.billing_expr": `tier("request", fixed(0.01))`}, wantErr: true},
		{name: "zero expression", pricing: model.PricingValues{"billing_setting.billing_mode": "tiered_expr", "billing_setting.billing_expr": `tier("base", p * 0 + c * 0)`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := model.ValidateModelPricing("glm-5:free", tc.pricing)
			if tc.wantErr {
				assert.ErrorIs(t, err, model.ErrFreeModelMustBeZero)
				return
			}
			assert.NoError(t, err)
		})
	}
	// The paid twin keeps its price.
	require.NoError(t, model.ValidateModelPricing("glm-5", model.PricingValues{"ModelRatio": 1.0}))
	err := model.UpdateModelPricing([]model.ModelPricingChange{{ModelName: "glm-5:free", ExpectedVersion: model.ModelPricingVersion(model.PricingValues{}), Pricing: model.PricingValues{"ModelRatio": 1.0}}})
	require.ErrorIs(t, err, model.ErrFreeModelMustBeZero)

	snapshot, err := model.GetModelPricingSnapshot([]string{"glm-5:free"})
	require.NoError(t, err)
	require.Len(t, snapshot.Entries, 1)
	assert.Equal(t, 0.0, snapshot.Entries[0].Effective["ModelRatio"])
	assert.Equal(t, 0.0, snapshot.Entries[0].Effective["CompletionRatio"])

	channel := &model.Channel{Name: "free-lane", Type: 1, Key: "sk-free", Status: common.ChannelStatusEnabled, Models: "glm-5:free", Group: "default"}
	require.NoError(t, channel.Insert())
	model.InvalidatePricingCache()
	response := serveIMSRequest(t, engine, http.MethodGet, "/api/pricing/catalog/model?model=glm-5:free", nil)
	assert.Equal(t, true, response["is_free"], response)
	assert.Equal(t, 0.0, response["model_ratio"])
}
