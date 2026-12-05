package controller

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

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
	common.SQLitePath = filepath.Join(t.TempDir(), "ims.db")
	require.NoError(t, model.InitDB())
	database := model.DB
	sqlDB, err := database.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	model.LOG_DB = database
	common.SetLogDatabaseType(common.MainDatabaseType())
	require.NoError(t, database.AutoMigrate(&model.Channel{}, &model.Ability{}, &model.User{}, &model.Log{}, &model.AuditLog{}, &model.Model{}, &model.Vendor{}, &model.Option{}, &model.SystemTask{}, &model.PerfMetric{}, &model.ModelStatusComponent{}))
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
	engine.POST("/api/channel/:id/status", fuegoWithBody(SetChannelStatus))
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
		"features":    []any{"atomic_option_batch", "channel_status_route", "group_tiers", "free_tier_invariant"},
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
