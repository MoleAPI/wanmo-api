package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func metadataOnlyRequest(engine http.Handler, id, body, token string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPut, "/api/models/"+id+"/metadata", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	return response
}

func metadataOnlyBody(t *testing.T, row model.Model, tags []string, patch map[string]any) string {
	t.Helper()
	raw, err := common.Marshal(map[string]any{"model_name": row.ModelName, "expected": map[string]string{"tags": row.Tags, "metadata": row.Metadata}, "append_tags": tags, "metadata_patch": patch})
	require.NoError(t, err)
	return string(raw)
}

func metadataDescriptionBody(t *testing.T, base, description, expected string) string {
	t.Helper()
	var body map[string]any
	require.NoError(t, common.UnmarshalJsonStr(base, &body))
	previous, ok := body["expected"].(map[string]any)
	if !ok {
		previous = map[string]any{}
		body["expected"] = previous
	}
	previous["description"] = expected
	body["description"] = description
	raw, err := common.Marshal(body)
	require.NoError(t, err)
	return string(raw)
}

func TestModelMetadataDescription(t *testing.T) {
	for _, dialect := range []struct{ name, env string }{{"sqlite", ""}, {"mysql", "TEST_MYSQL_DSN"}, {"postgres", "TEST_POSTGRES_DSN"}} {
		t.Run(dialect.name, func(t *testing.T) {
			if dialect.env != "" && os.Getenv(dialect.env) == "" {
				t.Skip("test database is not configured")
			}
			db, engine, row := setupMetadataOnlyTest(t, dialect.name, os.Getenv(dialect.env))
			engine.GET("/api/models/:id", GetModelMeta)
			saved := setting.UserUsableGroups2JSONString()
			t.Cleanup(func() { require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(saved)) })
			require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default"}`))
			id := strconv.Itoa(row.Id)
			read := func() model.Model {
				t.Helper()
				var found model.Model
				require.NoError(t, db.First(&found, row.Id).Error)
				return found
			}
			receipt := func(response *httptest.ResponseRecorder, patched bool, description string) {
				t.Helper()
				require.Equal(t, 200, response.Code, response.Body.String())
				var result map[string]any
				require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
				require.Equal(t, true, result["success"])
				data := result["data"].(map[string]any)
				for _, key := range []string{"id", "model_name", "tags", "metadata", "changed", "updated_time"} {
					assert.Contains(t, data, key)
				}
				if patched {
					assert.Len(t, data, 7)
					assert.Equal(t, description, data["description"])
					assert.Contains(t, data, "description")
				} else {
					assert.Len(t, data, 6)
					assert.NotContains(t, data, "description")
				}
			}
			// Old requests preserve arbitrary legacy text and the exact six-field receipt.
			legacy := "  legacy <manual> " + string(rune(9)) + "  "
			require.NoError(t, db.Model(&row).Update("description", legacy).Error)
			row = read()
			revision := model.PricingCacheRevision()
			response := metadataOnlyRequest(engine, id, metadataOnlyBody(t, row, []string{}, map[string]any{}), "")
			receipt(response, false, "")
			assert.Equal(t, row, read())
			assert.Equal(t, revision, model.PricingCacheRevision())
			// A description conflict must roll back accompanying tags and release dates.
			base := metadataOnlyBody(t, row, []string{"Cache"}, map[string]any{"releaseDate": "2025-01-02", "releaseTs": int64(1735776000000)})
			for _, expected := range []string{legacy, strings.TrimSpace(legacy)} {
				response = metadataOnlyRequest(engine, id, metadataDescriptionBody(t, base, "Replacement", expected), "")
				assert.Equal(t, 409, response.Code, response.Body.String())
				assert.Contains(t, response.Body.String(), "MODEL_METADATA_CONFLICT")
				assert.Equal(t, row, read())
				assert.Equal(t, revision, model.PricingCacheRevision())
			}
			require.NoError(t, db.Model(&row).Update("description", "").Error)
			row = read()
			model.InvalidatePricingCache()
			admin := httptest.NewRecorder()
			engine.ServeHTTP(admin, httptest.NewRequest(http.MethodGet, "/api/models/"+id, nil))
			var adminBody map[string]any
			require.NoError(t, common.Unmarshal(admin.Body.Bytes(), &adminBody))
			assert.Equal(t, "", adminBody["data"].(map[string]any)["description"])
			assert.Contains(t, adminBody["data"], "description")
			paths := []string{"/api/pricing/catalog", "/api/pricing/catalog?full=true", "/api/pricing/catalog/model?model=" + row.ModelName}
			// Public empty descriptions may be omitted; lean always omits them.
			before := make([]map[string]any, len(paths))
			for i, path := range paths {
				before[i] = metadataCatalogRow(t, engine, path, row.ModelName)
				assert.NotContains(t, before[i], "description")
			}
			revision = model.PricingCacheRevision()
			response = metadataOnlyRequest(engine, id, metadataDescriptionBody(t, metadataOnlyBody(t, row, []string{}, map[string]any{}), "", ""), "")
			receipt(response, true, "")
			assert.Equal(t, row, read())
			assert.Equal(t, revision, model.PricingCacheRevision())
			long := " " + strings.Repeat("Unicode display text ", 13) + strings.Repeat("界", 80) + " "
			response = metadataOnlyRequest(engine, id, metadataDescriptionBody(t, metadataOnlyBody(t, row, []string{}, map[string]any{}), long, ""), "")
			receipt(response, true, long)
			stored := read()
			assert.Equal(t, long, stored.Description)
			unchanged := stored
			unchanged.Description, unchanged.UpdatedTime = row.Description, row.UpdatedTime
			assert.Equal(t, row, unchanged)
			for i, path := range paths {
				after := metadataCatalogRow(t, engine, path, row.ModelName)
				if i == 0 {
					assert.NotContains(t, after, "description")
				} else {
					assert.Equal(t, long, after["description"])
				}
				delete(after, "description")
				assert.Equal(t, before[i], after)
			}
			admin = httptest.NewRecorder()
			engine.ServeHTTP(admin, httptest.NewRequest(http.MethodGet, "/api/models/"+id, nil))
			require.NoError(t, common.Unmarshal(admin.Body.Bytes(), &adminBody))
			assert.Equal(t, long, adminBody["data"].(map[string]any)["description"])
			revision = model.PricingCacheRevision()
			var tasks int64
			require.NoError(t, db.Model(&model.SystemTask{}).Count(&tasks).Error)
			response = metadataOnlyRequest(engine, id, metadataDescriptionBody(t, metadataOnlyBody(t, stored, []string{}, map[string]any{}), long, long), "")
			receipt(response, true, long)
			assert.Equal(t, stored, read())
			assert.Equal(t, revision, model.PricingCacheRevision())
			var afterTasks int64
			require.NoError(t, db.Model(&model.SystemTask{}).Count(&afterTasks).Error)
			assert.Equal(t, tasks, afterTasks)
			response = metadataOnlyRequest(engine, id, metadataDescriptionBody(t, metadataOnlyBody(t, stored, []string{}, map[string]any{}), long, strings.TrimSpace(long)), "")
			assert.Equal(t, 409, response.Code)
			assert.Equal(t, stored, read())
			// Both ensure wire generations remain distinct, including an explicit empty patch.
			for i, description := range []string{"", strings.Repeat("界", 600), "2 < 3 and 4 > 3"} {
				name := "gpt-description-ensure-" + strconv.Itoa(i)
				addMetadataPublicChannel(t, db, name, "default", common.ChannelStatusEnabled)
				body := metadataEnsureBody(t, name, []string{}, map[string]any{})
				response = metadataEnsureRequest(engine, metadataDescriptionBody(t, body, description, ""), "")
				receipt(response, true, description)
				var created model.Model
				require.NoError(t, db.Where("model_name = ?", name).First(&created).Error)
				assert.Equal(t, description, created.Description)
			}
			const oldName = "gpt-description-old-ensure"
			addMetadataPublicChannel(t, db, oldName, "default", common.ChannelStatusEnabled)
			receipt(metadataEnsureRequest(engine, metadataEnsureBody(t, oldName, []string{}, map[string]any{}), ""), false, "")
			// Fresh raw expectations on an empty row can commit only one description.
			require.NoError(t, db.Model(&row).Update("description", "").Error)
			row = read()
			start := make(chan struct{})
			results := make(chan int, 2)
			var wg sync.WaitGroup
			for _, description := range []string{"First description", "Second description"} {
				body := metadataDescriptionBody(t, metadataOnlyBody(t, row, []string{}, map[string]any{}), description, "")
				wg.Go(func() { <-start; results <- metadataOnlyRequest(engine, id, body, "").Code })
			}
			close(start)
			wg.Wait()
			close(results)
			var codes []int
			for code := range results {
				codes = append(codes, code)
			}
			assert.ElementsMatch(t, []int{200, 409}, codes)
		})
	}
}

func TestModelMetadataDescriptionStrictWire(t *testing.T) {
	db, engine, row := setupMetadataOnlyTest(t, "sqlite", "")
	id := strconv.Itoa(row.Id)
	base := metadataOnlyBody(t, row, []string{}, map[string]any{})
	valid := metadataDescriptionBody(t, base, "Plain text", row.Description)
	for _, body := range []string{
		strings.Replace(valid, `"description":"Plain text"`, `"description":null`, 1), strings.Replace(valid, `"description":"Plain text"`, `"description":false`, 1),
		strings.Replace(valid, `"description":"Manual description",`, "", 1),
		strings.TrimSuffix(valid, "}") + `,"description":"Duplicate"}`, strings.TrimSuffix(valid, "}") + `,"unknown":true}`,
		strings.Replace(valid, `"description":"Plain text",`, "", 1),
		strings.Replace(valid, "Plain text", string([]byte{0xff}), 1),
	} {
		response := metadataOnlyRequest(engine, id, body, "")
		assert.Equal(t, 400, response.Code, response.Body.String())
	}
	for _, description := range []string{strings.Repeat("界", 601), "<b>Text</b>", "https://example.invalid", "www.example.invalid", "example.invalid", "Line\nBreak", "Tab\tText", string(rune(0)), "Text\u200b"} {
		response := metadataOnlyRequest(engine, id, metadataDescriptionBody(t, base, description, row.Description), "")
		assert.Equal(t, 400, response.Code, response.Body.String())
		assert.Contains(t, response.Body.String(), "MODEL_METADATA_INVALID")
	}
	ensure := metadataEnsureBody(t, "gpt-description-invalid", []string{}, map[string]any{})
	validEnsure := metadataDescriptionBody(t, ensure, "Plain text", "")
	for _, body := range []string{
		strings.Replace(validEnsure, `"expected":{"description":""}`, `"expected":{"description":null}`, 1),
		strings.Replace(validEnsure, `"expected":{"description":""}`, `"expected":{"description":"","tags":""}`, 1),
		strings.Replace(validEnsure, `"expected":{"description":""}`, `"expected":{"description":"","description":""}`, 1),
		strings.Replace(validEnsure, `"expected":{"description":""},`, "", 1),
		strings.Replace(validEnsure, `"description":"Plain text",`, "", 1),
		strings.Replace(validEnsure, `"description":"Plain text"`, `"description":null`, 1),
	} {
		response := metadataEnsureRequest(engine, body, "")
		assert.Equal(t, 400, response.Code, response.Body.String())
	}
	response := metadataEnsureRequest(engine, metadataDescriptionBody(t, ensure, "Plain text", "nonempty"), "")
	assert.Equal(t, 409, response.Code)
	assert.Contains(t, response.Body.String(), "MODEL_METADATA_CONFLICT")
	var stored model.Model
	require.NoError(t, db.First(&stored, row.Id).Error)
	assert.Equal(t, row, stored)
	var tasks int64
	require.NoError(t, db.Model(&model.SystemTask{}).Count(&tasks).Error)
	assert.Zero(t, tasks)
}

func setupMetadataOnlyTest(t *testing.T, dialect, dsn string) (*gorm.DB, *gin.Engine, model.Model) {
	t.Helper()
	preserveLanePricingConfig(t)
	db := modelManagementDB(t, dialect, dsn)
	require.NoError(t, db.AutoMigrate(&model.SystemTask{}, &model.PerfMetric{}, &model.Log{}, &model.ModelStatusComponent{}, &model.QuotaData{}))
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{"group_ratio_setting.group_ratio": `{"default":1}`, ratio_setting.GroupTierOptionKey: `{"default":{"tier":"default","public":true}}`}))
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"metadata-text":2,"metadata-offline":2}`))
	row := model.Model{ModelName: "metadata-text", Tags: "Manual,Unknown,Text", Metadata: ` {"manual":{"n":9007199254740993},"contextWindow":8192,"maxOutputTokens":1024,"inputModalities":["text"],"supportsTools":true,"mode":"chat"} `, Description: "Manual description", Icon: "manual-icon", Endpoints: `{"openai":"/v1/chat/completions"}`, Status: 1, SyncOfficial: 1, UpdatedTime: 123, CreatedTime: 100}
	require.NoError(t, db.Create(&row).Error)
	offline := model.Model{ModelName: "metadata-offline", Metadata: "{}", Tags: "Manual", Status: 1, SyncOfficial: 1}
	require.NoError(t, db.Create(&offline).Error)
	for i, name := range []string{row.ModelName, offline.ModelName} {
		channel := model.Channel{Name: name, Models: name, Key: "synthetic-key", Type: constant.ChannelTypeOpenAI, Group: "default", Status: common.ChannelStatusEnabled}
		if i == 1 {
			channel.Status = common.ChannelStatusManuallyDisabled
		}
		require.NoError(t, db.Create(&channel).Error)
		require.NoError(t, channel.AddAbilities(db))
	}
	model.InvalidatePricingCache()
	t.Cleanup(model.InvalidatePricingCache)
	engine := gin.New()
	engine.PUT("/api/models/", UpdateModelMeta)
	engine.PUT("/api/models/:id/metadata", UpdateModelMetadataOnly)
	engine.POST("/api/models/metadata/ensure", EnsureModelMetadata)
	engine.POST("/api/models/", CreateModelMeta)
	engine.GET("/api/pricing/catalog", fuegoNoBody(GetPricingCatalog))
	engine.GET("/api/pricing/catalog/model", fuegoNoBody(GetPricingCatalogModel))
	return db, engine, row
}

func metadataEnsureBody(t *testing.T, name string, tags []string, patch map[string]any) string {
	t.Helper()
	raw, err := common.Marshal(map[string]any{"model_name": name, "expected_absent": true, "append_tags": tags, "metadata_patch": patch})
	require.NoError(t, err)
	return string(raw)
}

func metadataEnsureRequest(engine http.Handler, body, token string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/api/models/metadata/ensure", strings.NewReader(body))
	request.RemoteAddr = net.JoinHostPort(net.IPv6loopback.String(), "12345")
	request.Header.Set("Content-Type", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	return response
}

func metadataCatalogRow(t *testing.T, engine http.Handler, path, name string) map[string]any {
	t.Helper()
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
	require.Equal(t, 200, response.Code, response.Body.String())
	var result map[string]any
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
	if models, ok := result["models"].([]any); ok {
		for _, item := range models {
			row := item.(map[string]any)
			if row["model_name"] == name {
				return row
			}
		}
		t.Fatalf("model missing in catalog: %s", name)
	}
	return result
}

func addMetadataPublicChannel(t *testing.T, db *gorm.DB, name, group string, status int) model.Channel {
	t.Helper()
	channel := model.Channel{Name: name, Models: name, Group: group, Status: status, Type: constant.ChannelTypeOpenAI, Key: "synthetic-display-key"}
	require.NoError(t, db.Create(&channel).Error)
	require.NoError(t, channel.AddAbilities(db))
	model.InvalidatePricingCache()
	return channel
}

func TestModelMetadataEnsureDatabaseMatrix(t *testing.T) {
	for _, dialect := range []struct{ name, env string }{{"sqlite", ""}, {"mysql", "TEST_MYSQL_DSN"}, {"postgres", "TEST_POSTGRES_DSN"}} {
		t.Run(dialect.name, func(t *testing.T) {
			if dialect.env != "" && os.Getenv(dialect.env) == "" {
				t.Skip("test database is not configured")
			}
			db, engine, _ := setupMetadataOnlyTest(t, dialect.name, os.Getenv(dialect.env))
			saved := setting.UserUsableGroups2JSONString()
			t.Cleanup(func() { require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(saved)) })
			require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default"}`))
			const name = "gpt-display-synthetic"
			addMetadataPublicChannel(t, db, name, "default", common.ChannelStatusEnabled)
			require.NoError(t, db.Create(&model.Option{Key: "Notice", Value: "synthetic manual value"}).Error)
			unrelated := func() []byte {
				t.Helper()
				var options []model.Option
				var channels []model.Channel
				var abilities []model.Ability
				var vendors []model.Vendor
				require.NoError(t, db.Where(clause.Neq{Column: clause.Column{Name: "key"}, Value: "metadata_sync_lock"}).Order(clause.OrderByColumn{Column: clause.Column{Name: "key"}}).Find(&options).Error)
				require.NoError(t, db.Order("id").Find(&channels).Error)
				require.NoError(t, db.Order("channel_id").Order("model").Find(&abilities).Error)
				require.NoError(t, db.Order("id").Find(&vendors).Error)
				raw, err := common.Marshal([]any{options, channels, abilities, vendors, model.OptionSnapshot()})
				require.NoError(t, err)
				return raw
			}
			before := unrelated()
			t.Run("first transaction rollback includes anchor", func(t *testing.T) {
				revision := model.PricingCacheRevision()
				require.NoError(t, db.Callback().Create().Before("gorm:create").Register("ensure_first_failure", func(tx *gorm.DB) {
					if tx.Statement.Table == "system_tasks" {
						tx.AddError(errors.New("synthetic sync failure"))
					}
				}))
				response := metadataEnsureRequest(engine, metadataEnsureBody(t, name, []string{}, map[string]any{}), "")
				require.NoError(t, db.Callback().Create().Remove("ensure_first_failure"))
				assert.Equal(t, 500, response.Code, response.Body.String())
				var options []model.Option
				require.NoError(t, db.Find(&options).Error)
				assert.Equal(t, []model.Option{{Key: "Notice", Value: "synthetic manual value"}}, options)
				var models, tasks int64
				require.NoError(t, db.Model(&model.Model{}).Where("model_name = ?", name).Count(&models).Error)
				require.NoError(t, db.Model(&model.SystemTask{}).Count(&tasks).Error)
				assert.Zero(t, models)
				assert.Zero(t, tasks)
				assert.Equal(t, revision, model.PricingCacheRevision())
				assert.Equal(t, before, unrelated())
			})
			paths := []string{"/api/pricing/catalog", "/api/pricing/catalog?full=1&include_offline=1", "/api/pricing/catalog/model?model=" + name}
			rows := make([]map[string]any, len(paths))
			for i, path := range paths {
				rows[i] = metadataCatalogRow(t, engine, path, name)
			}
			pricing, ok := model.GetPricingByModelName(name)
			require.True(t, ok)
			limits := model.GetModelLimits(name)
			revision := model.PricingCacheRevision()
			response := metadataEnsureRequest(engine, metadataEnsureBody(t, name, []string{}, map[string]any{}), "")
			require.Equal(t, 200, response.Code, response.Body.String())
			var result struct {
				Success bool
				Message string
				Data    model.ModelMetadataOnlyResult
			}
			require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
			assert.True(t, result.Success)
			assert.Empty(t, result.Message)
			assert.True(t, result.Data.Changed)
			var stored model.Model
			require.NoError(t, db.First(&stored, result.Data.ID).Error)
			assert.Equal(t, model.Model{Id: stored.Id, ModelName: name, Status: 1, SyncOfficial: 1, CreatedTime: stored.CreatedTime, UpdatedTime: stored.UpdatedTime}, stored)
			assert.Greater(t, stored.CreatedTime, int64(0))
			assert.Equal(t, stored.Metadata, result.Data.Metadata)
			assert.Equal(t, stored.Tags, result.Data.Tags)
			assert.Greater(t, model.PricingCacheRevision(), revision)
			for i, path := range paths {
				after := metadataCatalogRow(t, engine, path, name)
				delete(rows[i], "created_time")
				delete(after, "created_time")
				assert.Equal(t, rows[i], after, path)
			}
			afterPricing, ok := model.GetPricingByModelName(name)
			require.True(t, ok)
			afterPricing.CreatedTime = pricing.CreatedTime
			// The legacy version marker is assigned to an unordered first row.
			pricing.PricingVersion, afterPricing.PricingVersion = "", ""
			assert.Equal(t, pricing, afterPricing)
			assert.Equal(t, limits, model.GetModelLimits(name))
			assert.Equal(t, before, unrelated())
			response = metadataEnsureRequest(engine, metadataEnsureBody(t, name, []string{}, map[string]any{}), "")
			assert.Equal(t, 409, response.Code)
			assert.Contains(t, response.Body.String(), "MODEL_METADATA_CONFLICT")
			var task model.SystemTask
			require.NoError(t, db.First(&task).Error)
			assert.Equal(t, model.SyncTaskType(model.SyncTopicModels), task.Type)
			// A filled display patch changes no behavior fields or limits.
			const patched = "gpt-display-patched"
			addMetadataPublicChannel(t, db, patched, "default", common.ChannelStatusEnabled)
			metadataCatalogRow(t, engine, "/api/pricing/catalog/model?model="+patched, patched)
			response = metadataEnsureRequest(engine, metadataEnsureBody(t, patched, []string{"Text", "Cache", "Text", "128K"}, map[string]any{"releaseDate": "2025-01-02", "releaseTs": int64(1735776000000)}), "")
			require.Equal(t, 200, response.Code, response.Body.String())
			for _, path := range []string{"/api/pricing/catalog", "/api/pricing/catalog?full=1", "/api/pricing/catalog/model?model=" + patched} {
				row := metadataCatalogRow(t, engine, path, patched)
				assert.Equal(t, []any{"Text", "Cache", "128K"}, row["tags"])
				assert.Equal(t, float64(1735776000000), row["release_ts"])
			}
			assert.Equal(t, model.ModelLimits{}, model.GetModelLimits(patched))
			stored = model.Model{}
			require.NoError(t, db.Where("model_name = ?", patched).First(&stored).Error)
			assert.JSONEq(t, `{"releaseDate":"2025-01-02","releaseTs":1735776000000}`, stored.Metadata)
			t.Run("late sync failure rollback", func(t *testing.T) {
				const failed = "gpt-display-rollback"
				addMetadataPublicChannel(t, db, failed, "default", common.ChannelStatusEnabled)
				prior := unrelated()
				revision := model.PricingCacheRevision()
				var count int64
				require.NoError(t, db.Model(&model.SystemTask{}).Count(&count).Error)
				require.NoError(t, db.Callback().Create().Before("gorm:create").Register("ensure_fail_sync", func(tx *gorm.DB) {
					if tx.Statement.Table == "system_tasks" {
						tx.AddError(errors.New("synthetic late failure"))
					}
				}))
				response := metadataEnsureRequest(engine, metadataEnsureBody(t, failed, []string{"Text"}, map[string]any{}), "")
				require.NoError(t, db.Callback().Create().Remove("ensure_fail_sync"))
				assert.Equal(t, 500, response.Code)
				assert.NotContains(t, response.Body.String(), "synthetic late failure")
				var found int64
				require.NoError(t, db.Model(&model.Model{}).Where("model_name = ?", failed).Count(&found).Error)
				assert.Zero(t, found)
				var countAfter int64
				require.NoError(t, db.Model(&model.SystemTask{}).Count(&countAfter).Error)
				assert.Equal(t, count, countAfter)
				assert.Equal(t, revision, model.PricingCacheRevision())
				assert.Equal(t, prior, unrelated())
			})
			t.Run("generic create sequential and race", func(t *testing.T) {
				duplicate := model.Model{ModelName: name, Status: 1, SyncOfficial: 1}
				assert.ErrorIs(t, duplicate.Insert(), model.ErrModelMetadataConflict)
				for _, first := range []string{"generic", "ensure"} {
					candidate := "gpt-sequential-" + first
					addMetadataPublicChannel(t, db, candidate, "default", common.ChannelStatusEnabled)
					generic := model.Model{ModelName: candidate, Status: 1, SyncOfficial: 1}
					if first == "generic" {
						require.NoError(t, generic.Insert())
						assert.Equal(t, 409, metadataEnsureRequest(engine, metadataEnsureBody(t, candidate, []string{}, map[string]any{}), "").Code)
					} else {
						require.Equal(t, 200, metadataEnsureRequest(engine, metadataEnsureBody(t, candidate, []string{}, map[string]any{}), "").Code)
						assert.ErrorIs(t, generic.Insert(), model.ErrModelMetadataConflict)
					}
				}
				const candidate = "gpt-concurrent-create"
				addMetadataPublicChannel(t, db, candidate, "default", common.ChannelStatusEnabled)
				start := make(chan struct{})
				var wg sync.WaitGroup
				results := make(chan bool, 2)
				body := metadataEnsureBody(t, candidate, []string{}, map[string]any{})
				wg.Go(func() {
					<-start
					response := httptest.NewRecorder()
					engine.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/models/", strings.NewReader(`{"model_name":"gpt-concurrent-create","status":1,"sync_official":1}`)))
					var payload struct{ Success bool }
					if assert.NoError(t, common.Unmarshal(response.Body.Bytes(), &payload)) {
						assert.Equal(t, 200, response.Code, response.Body.String())
					}
					results <- payload.Success
				})
				wg.Go(func() {
					<-start
					code := metadataEnsureRequest(engine, body, "").Code
					assert.Contains(t, []int{200, 409}, code)
					results <- code == 200
				})
				close(start)
				wg.Wait()
				close(results)
				var wins int
				for success := range results {
					if success {
						wins++
					}
				}
				assert.Equal(t, 1, wins)
				var count int64
				require.NoError(t, db.Model(&model.Model{}).Where("model_name = ?", candidate).Count(&count).Error)
				assert.Equal(t, int64(1), count)
			})
			t.Run("collation and disabled policy", func(t *testing.T) {
				const candidate = "gpt-case-candidate"
				addMetadataPublicChannel(t, db, candidate, "default", common.ChannelStatusEnabled)
				row := model.Model{ModelName: strings.ToUpper(candidate), Status: 1, SyncOfficial: 1}
				require.NoError(t, db.Create(&row).Error)
				response := metadataEnsureRequest(engine, metadataEnsureBody(t, candidate, []string{}, map[string]any{}), "")
				assert.Equal(t, 409, response.Code)
				assert.Contains(t, response.Body.String(), "MODEL_METADATA_CONFLICT")
				duplicate := model.Model{ModelName: candidate, Status: 1, SyncOfficial: 1}
				assert.ErrorIs(t, duplicate.Insert(), model.ErrModelMetadataConflict)
				policy := model.Model{ModelName: "policy-", NameRule: model.NameRulePrefix, Status: 1, SyncOfficial: 1}
				require.NoError(t, db.Create(&policy).Error)
				require.NoError(t, db.Model(&policy).Updates(map[string]any{"status": 0, "sync_official": 0}).Error)
				addMetadataPublicChannel(t, db, "policy-public-model", "default", common.ChannelStatusEnabled)
				response = metadataEnsureRequest(engine, metadataEnsureBody(t, "policy-public-model", []string{}, map[string]any{}), "")
				assert.Equal(t, 409, response.Code)
				assert.Contains(t, response.Body.String(), "MODEL_METADATA_NOT_ELIGIBLE")
			})
			t.Run("independent process race", func(t *testing.T) {
				const candidate = "gpt-process-create"
				addMetadataPublicChannel(t, db, candidate, "default", common.ChannelStatusEnabled)
				binary, err := os.Executable()
				require.NoError(t, err)
				commands := make([]*exec.Cmd, 2)
				outputs := make([]bytes.Buffer, 2)
				for i, kind := range []string{"generic", "ensure"} {
					cmd := exec.Command(binary, "-test.run=^TestModelMetadataEnsureProcessWriter$", "-test.v")
					cmd.Env = append(os.Environ(), "MODEL_METADATA_CHILD="+kind, "MODEL_METADATA_DSN="+os.Getenv("SQL_DSN"), "MODEL_METADATA_SQLITE="+common.SQLitePath)
					cmd.Stdout, cmd.Stderr = &outputs[i], &outputs[i]
					commands[i] = cmd
					require.NoError(t, cmd.Start())
				}
				var wins int
				for i, cmd := range commands {
					require.NoError(t, cmd.Wait(), outputs[i].String())
					if strings.Contains(outputs[i].String(), "ENSURE_CREATED=true") {
						wins++
					}
				}
				assert.Equal(t, 1, wins)
				var count int64
				require.NoError(t, db.Model(&model.Model{}).Where("model_name = ?", candidate).Count(&count).Error)
				assert.Equal(t, int64(1), count)
			})
			t.Run("bounded ensure and pricing delete", func(t *testing.T) {
				addMetadataPublicChannel(t, db, "gpt-lock-order", "default", common.ChannelStatusEnabled)
				row := model.Model{ModelName: "synthetic-lock-delete", Status: 1, SyncOfficial: 1}
				require.NoError(t, db.Create(&row).Error)
				binary, err := os.Executable()
				require.NoError(t, err)
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, binary, "-test.run=^TestModelMetadataEnsureProcessWriter$", "-test.v")
				cmd.Env = append(os.Environ(), "MODEL_METADATA_CHILD=lock-order", "MODEL_METADATA_DSN="+os.Getenv("SQL_DSN"), "MODEL_METADATA_SQLITE="+common.SQLitePath, "MODEL_METADATA_DELETE_ID="+strconv.Itoa(row.Id))
				output, err := cmd.CombinedOutput()
				require.NoError(t, err, string(output))
			})
		})
	}
}

func TestModelMetadataEnsureProcessWriter(t *testing.T) {
	kind := os.Getenv("MODEL_METADATA_CHILD")
	if kind == "" {
		t.Skip("subprocess only")
	}
	common.IsMasterNode, common.RedisEnabled, common.MemoryCacheEnabled = false, false, false
	common.SQLitePath = os.Getenv("MODEL_METADATA_SQLITE")
	t.Setenv("SQL_DSN", os.Getenv("MODEL_METADATA_DSN"))
	t.Setenv("LOG_SQL_DSN", "")
	require.NoError(t, model.InitDB())
	if kind == "lock-order" {
		common.OptionMap = map[string]string{}
		id, err := strconv.Atoi(os.Getenv("MODEL_METADATA_DELETE_ID"))
		require.NoError(t, err)
		start := make(chan struct{})
		done := make(chan error, 2)
		go func() {
			<-start
			_, err := model.EnsureModelMetadata(model.ModelMetadataOnlyRequest{ModelName: "gpt-lock-order"})
			done <- err
		}()
		go func() { <-start; _, err := model.DeleteModelMetadata([]int{id}, false, true); done <- err }()
		close(start)
		for range 2 {
			require.NoError(t, <-done)
		}
		return
	}
	var err error
	if kind == "generic" {
		row := model.Model{ModelName: "gpt-process-create", Status: 1, SyncOfficial: 1}
		err = row.Insert()
	} else {
		request := model.ModelMetadataOnlyRequest{ModelName: "gpt-process-create", AppendTags: []string{}, MetadataPatch: map[string]common.RawMessage{}}
		_, err = model.EnsureModelMetadata(request)
	}
	if err != nil {
		require.ErrorIs(t, err, model.ErrModelMetadataConflict)
	}
	fmt.Printf("ENSURE_CREATED=%t\n", err == nil)
}

func TestModelMetadataEnsureEligibilityAndStrictContract(t *testing.T) {
	db, engine, _ := setupMetadataOnlyTest(t, "sqlite", "")
	saved := setting.UserUsableGroups2JSONString()
	t.Cleanup(func() { require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(saved)) })
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default"}`))
	const candidate = "gpt-eligible-synthetic"
	addMetadataPublicChannel(t, db, candidate, "default", common.ChannelStatusEnabled)
	valid := metadataEnsureBody(t, candidate, []string{}, map[string]any{})
	for _, body := range []string{
		`null`, `[]`, strings.TrimSuffix(valid, "}") + `,"status":1}`, strings.TrimSuffix(valid, "}") + `,"model_name":"x"}`,
		strings.TrimSuffix(valid, "}") + `,"expected_\u0061bsent":true}`, strings.Replace(valid, `"expected_absent":true`, `"expected_absent":false`, 1),
		strings.Replace(valid, `"expected_absent":true`, `"expected_absent":null`, 1), strings.Replace(valid, `"expected_absent":true`, `"expected_absent":"true"`, 1),
		strings.Replace(valid, `"expected_absent":true`, `"expected_absent":1`, 1), strings.Replace(valid, `"expected_absent":true,`, "", 1),
		strings.Replace(valid, `"append_tags":[]`, `"append_tags":null`, 1), strings.Replace(valid, `"append_tags":[]`, `"append_tags":[null]`, 1),
		strings.Replace(valid, `"metadata_patch":{}`, `"metadata_patch":null`, 1), strings.Replace(valid, `"metadata_patch":{}`, `"metadata_patch":{"mode":"chat"}`, 1),
		strings.Replace(valid, `"metadata_patch":{}`, `"metadata_patch":{"releaseDate":"2025-01-02","releaseTs":1735776000}`, 1),
		strings.Replace(valid, `"metadata_patch":{}`, `"metadata_patch":{"releaseDate":"2025-01-02","releaseTs":1735776000000,"releaseTs":1735776000000}`, 1),
		strings.Replace(valid, candidate, string([]byte{0xff}), 1), valid + `{}`,
	} {
		response := metadataEnsureRequest(engine, body, "")
		assert.Equal(t, 400, response.Code, response.Body.String())
		assert.Contains(t, response.Body.String(), "MODEL_METADATA_INVALID")
	}
	for _, tags := range [][]string{{"Unknown"}, {"0K"}, {"10.1M"}, {"1.25M"}, {"text"}, {strings.Repeat("T", 256)}} {
		response := metadataEnsureRequest(engine, metadataEnsureBody(t, candidate, tags, map[string]any{}), "")
		assert.Equal(t, 400, response.Code, response.Body.String())
	}
	// Every member is valid, but their combined persisted CSV must still fit.
	var overflow []string
	for i := 1000; i < 1050; i++ {
		overflow = append(overflow, strconv.Itoa(i)+"K")
	}
	assert.Equal(t, 400, metadataEnsureRequest(engine, metadataEnsureBody(t, candidate, overflow, map[string]any{}), "").Code)
	for _, tc := range []struct {
		name, group string
		status      int
		rule        *model.Model
		code        int
	}{
		{"missing", "default", 0, nil, 404},
		{"metadata-text", "default", 0, nil, 409},
		{"METADATA-TEXT", "default", 0, nil, 409},
		{"gpt-private-only", "private", common.ChannelStatusEnabled, nil, 404},
		{"gpt-disabled-only", "default", common.ChannelStatusManuallyDisabled, nil, 404},
		{"gpt-public-prefix", "default", common.ChannelStatusEnabled, &model.Model{ModelName: "gpt-public-", NameRule: model.NameRulePrefix, Status: 0, SyncOfficial: 0}, 409},
		{"gpt-public-suffix", "default", common.ChannelStatusEnabled, &model.Model{ModelName: "-suffix", NameRule: model.NameRuleSuffix, Status: 1, SyncOfficial: 0}, 409},
		{"gpt-public-contained", "default", common.ChannelStatusEnabled, &model.Model{ModelName: "public-contained", NameRule: model.NameRuleContains, Status: 0, SyncOfficial: 0}, 409},
		{"gpt-hidden-synthetic", "default", common.ChannelStatusEnabled, nil, 404},
		{"gpt-hidden[1m]", "default", common.ChannelStatusEnabled, nil, 404},
		{"gpt-modifier@thinking:on", "default", common.ChannelStatusEnabled, nil, 404},
		{"*", "default", common.ChannelStatusEnabled, nil, 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.status != 0 {
				addMetadataPublicChannel(t, db, tc.name, tc.group, tc.status)
			}
			if tc.rule != nil {
				status := tc.rule.Status
				require.NoError(t, db.Create(tc.rule).Error)
				require.NoError(t, db.Model(tc.rule).Updates(map[string]any{"status": status, "sync_official": 0}).Error)
			}
			require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{"global.catalog_hidden_models": `["gpt-hidden-synthetic"]`}))
			var before []model.Model
			require.NoError(t, db.Order("id").Find(&before).Error)
			revision := model.PricingCacheRevision()
			response := metadataEnsureRequest(engine, metadataEnsureBody(t, tc.name, []string{}, map[string]any{}), "")
			assert.Equal(t, tc.code, response.Code, response.Body.String())
			code := "MODEL_METADATA_NOT_FOUND"
			if tc.rule != nil {
				code = "MODEL_METADATA_NOT_ELIGIBLE"
			} else if tc.code == 409 {
				code = "MODEL_METADATA_CONFLICT"
			}
			assert.Contains(t, response.Body.String(), code)
			var after []model.Model
			require.NoError(t, db.Order("id").Find(&after).Error)
			assert.Equal(t, before, after)
			assert.Equal(t, revision, model.PricingCacheRevision())
			var count int64
			require.NoError(t, db.Model(&model.Option{}).Where(clause.Eq{Column: clause.Column{Name: "key"}, Value: "metadata_sync_lock"}).Count(&count).Error)
			assert.Zero(t, count)
			require.NoError(t, db.Model(&model.SystemTask{}).Count(&count).Error)
			assert.Zero(t, count)
			if tc.rule != nil {
				require.NoError(t, db.Unscoped().Delete(tc.rule).Error)
			}
		})
	}
	// A stale enabled ability alone cannot make a disabled channel eligible.
	channel := addMetadataPublicChannel(t, db, "gpt-stale-ability", "default", common.ChannelStatusEnabled)
	require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", channel.Id).Updates(map[string]any{"status": common.ChannelStatusManuallyDisabled, "status_version": 1}).Error)
	response := metadataEnsureRequest(engine, metadataEnsureBody(t, channel.Models, []string{}, map[string]any{}), "")
	assert.Equal(t, 404, response.Code)
	assert.Contains(t, response.Body.String(), "MODEL_METADATA_NOT_FOUND")
	for _, condition := range []string{"disabled ability", "no usable group"} {
		name := "gpt-ability-" + strings.ReplaceAll(condition, " ", "-")
		channel := addMetadataPublicChannel(t, db, name, "default", common.ChannelStatusEnabled)
		change := map[string]any{"enabled": false}
		if condition == "no usable group" {
			change = map[string]any{"group": ""}
		}
		require.NoError(t, db.Model(&model.Ability{}).Where("channel_id = ?", channel.Id).Updates(change).Error)
		response := metadataEnsureRequest(engine, metadataEnsureBody(t, name, []string{}, map[string]any{}), "")
		assert.Equal(t, 404, response.Code, response.Body.String())
		assert.Contains(t, response.Body.String(), "MODEL_METADATA_NOT_FOUND")
	}
	for _, public := range []string{`{}`, `{"default":"Default"}`} {
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(public))
		const all = "gpt-all-group"
		addMetadataPublicChannel(t, db, all, "all", common.ChannelStatusEnabled)
		response := metadataEnsureRequest(engine, metadataEnsureBody(t, all, []string{}, map[string]any{}), "")
		if public == `{}` {
			assert.Equal(t, 404, response.Code)
			assert.Contains(t, response.Body.String(), "MODEL_METADATA_NOT_FOUND")
		} else {
			assert.Equal(t, 200, response.Code, response.Body.String())
		}
	}
	// Old CRUD still uses its existing envelope, with its defensive duplicate check.
	old := gin.New()
	old.POST("/api/models/", CreateModelMeta)
	assert.Equal(t, 404, metadataEnsureRequest(old, valid, "").Code)
	for range 2 {
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/models/", strings.NewReader(`{"model_name":"legacy-created","status":1,"sync_official":1}`)))
		assert.Equal(t, 200, response.Code)
	}
	var count int64
	require.NoError(t, db.Model(&model.Model{}).Where("model_name = ?", "legacy-created").Count(&count).Error)
	assert.Equal(t, int64(1), count)
	var absent int64
	require.NoError(t, db.Model(&model.Model{}).Where("model_name = ?", candidate).Count(&absent).Error)
	assert.Zero(t, absent)
}

func TestModelMetadataEnsureAuthorization(t *testing.T) {
	db, _, _ := setupMetadataOnlyTest(t, "sqlite", "")
	require.NoError(t, db.AutoMigrate(&model.UserSession{}, &model.UserAccessToken{}))
	saved := setting.UserUsableGroups2JSONString()
	t.Cleanup(func() { require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(saved)) })
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default"}`))
	secret := common.SessionSecret
	common.SessionSecret = "synthetic-ensure-session-secret"
	t.Cleanup(func() { common.SessionSecret = secret })
	t.Setenv("SYNC_SERVICE_TOKEN", "synthetic-ensure-sync-token")
	engine := gin.New()
	group := engine.Group("/api/models", middleware.SyncAuth(common.RoleAdminUser), middleware.NoPAT())
	group.POST("/metadata/ensure", EnsureModelMetadata)
	for i, role := range []int{common.RoleAdminUser, common.RoleCommonUser} {
		name := "gpt-auth-" + strconv.Itoa(i)
		addMetadataPublicChannel(t, db, name, "default", common.ChannelStatusEnabled)
		user := model.User{Username: "ensure-user-" + strconv.Itoa(i), Role: role, Status: common.UserStatusEnabled, AuthVersion: 1, AffCode: "ensure-aff-" + strconv.Itoa(i)}
		require.NoError(t, db.Create(&user).Error)
		_, jwt := createAccessTokenTestSession(t, user.Id, "synthetic-ensure-session-"+strconv.Itoa(i))
		body := metadataEnsureBody(t, name, []string{}, map[string]any{})
		response := metadataEnsureRequest(engine, body, jwt)
		if role == common.RoleAdminUser {
			assert.Equal(t, 200, response.Code, response.Body.String())
		} else {
			assert.Equal(t, 403, response.Code, response.Body.String())
		}
		pat, _ := createScopedAccessToken(t, user.Id, 0, "model:write")
		response = metadataEnsureRequest(engine, body, pat)
		assert.Equal(t, 403, response.Code, response.Body.String())
	}
	const name = "gpt-auth-sync"
	addMetadataPublicChannel(t, db, name, "default", common.ChannelStatusEnabled)
	for _, token := range []string{"", "synthetic-invalid-token", "synthetic-ensure-sync-token"} {
		response := metadataEnsureRequest(engine, metadataEnsureBody(t, name, []string{}, map[string]any{}), token)
		if token == "synthetic-ensure-sync-token" {
			assert.Equal(t, 200, response.Code, response.Body.String())
		} else {
			assert.Contains(t, []int{401, 403}, response.Code)
		}
	}
	rule, found := middleware.AccessTokenRouteRule("POST /api/models/metadata/ensure")
	require.True(t, found)
	assert.Equal(t, "session", rule.Kind())
}

func TestModelMetadataEnsureVendorPresentation(t *testing.T) {
	db, engine, _ := setupMetadataOnlyTest(t, "sqlite", "")
	saved := setting.UserUsableGroups2JSONString()
	t.Cleanup(func() { require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(saved)) })
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default"}`))
	vendor := model.Vendor{Name: "Synthetic Vendor", Icon: "Synthetic.Icon", Status: 1}
	require.NoError(t, db.Create(&vendor).Error)
	for _, tc := range []struct {
		name, icon, wantVendor, wantIcon string
		vendor                           int
		offline, dark                    bool
	}{
		{"gpt-empty-display", "", "OpenAI", "OpenAI", 0, false, false},
		{"unidentified-display", "", "Unknown", "", 0, false, false},
		{"gpt-positive-display", "", "Synthetic Vendor", "Synthetic.Icon", vendor.Id, false, false},
		{"gpt-positive-custom", "Custom.Positive", "Synthetic Vendor", "Custom.Positive", vendor.Id, false, false},
		{"gpt-zero-custom", "Custom.Zero", "OpenAI", "Custom.Zero", 0, false, false},
		{"gpt-offline-display", "", "OpenAI", "OpenAI", 0, true, false},
		{"gpt-dark-display", "", "OpenAI", "OpenAI", 0, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := model.Model{ModelName: tc.name, Icon: tc.icon, VendorID: tc.vendor, Description: "Manual blurb", Tags: "Manual", Metadata: `{"contextWindow":8192,"maxOutputTokens":1024,"isReasoning":false}`, Status: 1, SyncOfficial: 1}
			require.NoError(t, db.Create(&row).Error)
			if !tc.dark {
				status := common.ChannelStatusEnabled
				if tc.offline {
					status = common.ChannelStatusManuallyDisabled
				}
				addMetadataPublicChannel(t, db, tc.name, "default", status)
			}
			model.InvalidatePricingCache()
			paths := []string{"/api/pricing/catalog/model?model=" + tc.name}
			if !tc.dark {
				paths = append(paths, "/api/pricing/catalog?full=1&include_offline=1")
				if !tc.offline {
					paths = append(paths, "/api/pricing/catalog")
				}
			}
			for _, path := range paths {
				data := metadataCatalogRow(t, engine, path, tc.name)
				assert.Equal(t, tc.wantVendor, data["vendor"])
				if tc.wantIcon == "" {
					assert.NotContains(t, data, "icon")
				} else {
					assert.Equal(t, tc.wantIcon, data["icon"])
				}
				if tc.vendor != 0 {
					assert.Equal(t, float64(tc.vendor), data["vendor_id"])
				} else if tc.wantVendor == "OpenAI" {
					assert.Equal(t, float64(-1012), data["vendor_id"])
				}
				if tc.wantVendor == "OpenAI" {
					found := false
					for _, v := range model.GetVendors() {
						if v.ID == -1012 {
							found = true
							assert.Equal(t, "OpenAI", v.Icon)
						}
					}
					assert.True(t, found)
				}
			}
			var after model.Model
			require.NoError(t, db.First(&after, row.Id).Error)
			assert.Equal(t, row, after)
		})
	}
	// One zero-vendor rule can resolve different vendors without changing its policy.
	rule := model.Model{ModelName: "shared-", NameRule: model.NameRulePrefix, Status: 1, SyncOfficial: 0, Tags: "ManualRule", Description: "Rule description", Metadata: `{"contextWindow":4096}`, Endpoints: `{"openai":"/v1/chat/completions"}`}
	require.NoError(t, db.Create(&rule).Error)
	for _, tc := range []struct {
		name, vendor, icon string
		id                 int
	}{{"shared-gpt-text", "OpenAI", "OpenAI", -1012}, {"shared-claude-text", "Anthropic", "Claude.Color", -1002}} {
		addMetadataPublicChannel(t, db, tc.name, "default", common.ChannelStatusEnabled)
	}
	for _, tc := range []struct {
		name, vendor, icon string
		id                 int
	}{{"shared-gpt-text", "OpenAI", "OpenAI", -1012}, {"shared-claude-text", "Anthropic", "Claude.Color", -1002}} {
		for _, path := range []string{"/api/pricing/catalog", "/api/pricing/catalog?full=1&include_offline=1", "/api/pricing/catalog/model?model=" + tc.name} {
			data := metadataCatalogRow(t, engine, path, tc.name)
			assert.Equal(t, tc.vendor, data["vendor"])
			assert.Equal(t, tc.icon, data["icon"])
			assert.Equal(t, float64(tc.id), data["vendor_id"])
			assert.Equal(t, []any{"ManualRule"}, data["tags"])
		}
		assert.Equal(t, 409, metadataEnsureRequest(engine, metadataEnsureBody(t, tc.name, []string{}, map[string]any{}), "").Code)
		assert.Equal(t, 4096, model.GetModelLimits(tc.name).ContextLength)
	}
	var after model.Model
	require.NoError(t, db.First(&after, rule.Id).Error)
	assert.Equal(t, rule, after)
	var vendors []model.Vendor
	require.NoError(t, db.Find(&vendors).Error)
	assert.Equal(t, []model.Vendor{vendor}, vendors)
}

func TestModelMetadataOnlyCAS(t *testing.T) {
	for _, dialect := range []struct{ name, env string }{{"sqlite", ""}, {"mysql", "TEST_MYSQL_DSN"}, {"postgres", "TEST_POSTGRES_DSN"}} {
		t.Run(dialect.name, func(t *testing.T) {
			if dialect.env != "" && os.Getenv(dialect.env) == "" {
				t.Skip("test database is not configured")
			}
			db, engine, row := setupMetadataOnlyTest(t, dialect.name, os.Getenv(dialect.env))
			id := strconv.Itoa(row.Id)
			unrelated := func() []byte {
				t.Helper()
				var options []model.Option
				var channels []model.Channel
				var abilities []model.Ability
				require.NoError(t, db.Order(clause.OrderByColumn{Column: clause.Column{Name: "key"}}).Find(&options).Error)
				require.NoError(t, db.Order("id").Find(&channels).Error)
				require.NoError(t, db.Order("channel_id").Find(&abilities).Error)
				raw, err := common.Marshal([]any{options, channels, abilities, model.OptionSnapshot()})
				require.NoError(t, err)
				return raw
			}
			before := unrelated()
			readRow := func() model.Model {
				t.Helper()
				var stored model.Model
				require.NoError(t, db.First(&stored, row.Id).Error)
				return stored
			}
			checkCatalog := func(name string, wantTags []any, wantTs float64) {
				t.Helper()
				for _, path := range []string{"/api/pricing/catalog", "/api/pricing/catalog?full=1&include_offline=1", "/api/pricing/catalog/model?model=" + name} {
					if name == "metadata-offline" && path == "/api/pricing/catalog" {
						continue
					}
					recorder := httptest.NewRecorder()
					engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
					require.Equal(t, 200, recorder.Code, recorder.Body.String())
					var data map[string]any
					require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &data))
					if models, ok := data["models"].([]any); ok {
						found := false
						for _, item := range models {
							if candidate := item.(map[string]any); candidate["model_name"] == name {
								data, found = candidate, true
								break
							}
						}
						require.True(t, found, recorder.Body.String())
					}
					assert.Equal(t, wantTags, data["tags"], path)
					assert.Equal(t, wantTs, data["release_ts"], path)
				}
			}
			checkCatalog(row.ModelName, []any{"Manual", "Unknown", "Text"}, 0)
			checkCatalog("metadata-offline", []any{"Manual"}, 0)
			limitsBefore := model.GetModelLimits(row.ModelName)
			revision := model.PricingCacheRevision()
			noop := metadataOnlyRequest(engine, id, metadataOnlyBody(t, row, []string{}, map[string]any{}), "")
			require.Equal(t, 200, noop.Code, noop.Body.String())
			assert.Contains(t, noop.Body.String(), `"changed":false`)
			assert.Equal(t, row, readRow())
			assert.Equal(t, revision, model.PricingCacheRevision())
			assert.Equal(t, before, unrelated())
			var taskCount int64
			require.NoError(t, db.Model(&model.SystemTask{}).Count(&taskCount).Error)
			assert.Zero(t, taskCount)
			patch := map[string]any{"releaseDate": "2025-01-02", "releaseTs": int64(1735776000000)}
			body := metadataOnlyBody(t, row, []string{"Tools", "128K", "Text", "Tools", "1.5M"}, patch)
			response := metadataOnlyRequest(engine, id, body, "")
			require.Equal(t, 200, response.Code, response.Body.String())
			var success struct {
				Success bool
				Message string
				Data    model.ModelMetadataOnlyResult
			}
			require.NoError(t, common.Unmarshal(response.Body.Bytes(), &success))
			assert.True(t, success.Success)
			assert.Empty(t, success.Message)
			assert.True(t, success.Data.Changed)
			stored := readRow()
			assert.Equal(t, "Manual,Unknown,Text,Tools,128K,1.5M", stored.Tags)
			assert.Equal(t, stored.Metadata, success.Data.Metadata)
			assert.Contains(t, stored.Metadata, "9007199254740993")
			var oldMetadata, newMetadata map[string]common.RawMessage
			require.NoError(t, common.UnmarshalJsonStr(row.Metadata, &oldMetadata))
			require.NoError(t, common.UnmarshalJsonStr(stored.Metadata, &newMetadata))
			delete(newMetadata, "releaseDate")
			delete(newMetadata, "releaseTs")
			assert.Equal(t, oldMetadata, newMetadata)
			unchangedColumns := stored
			unchangedColumns.Tags, unchangedColumns.Metadata, unchangedColumns.UpdatedTime = row.Tags, row.Metadata, row.UpdatedTime
			assert.Equal(t, row, unchangedColumns)
			assert.Equal(t, before, unrelated())
			assert.Equal(t, limitsBefore, model.GetModelLimits(row.ModelName))
			assert.Greater(t, model.PricingCacheRevision(), revision)
			checkCatalog(row.ModelName, []any{"Manual", "Unknown", "Text", "Tools", "128K", "1.5M"}, 1735776000000)
			var tasks []model.SystemTask
			require.NoError(t, db.Find(&tasks).Error)
			require.Len(t, tasks, 1)
			assert.Equal(t, model.SyncTaskType(model.SyncTopicModels), tasks[0].Type)
			response = metadataOnlyRequest(engine, id, body, "")
			assert.Equal(t, 409, response.Code)
			assert.NotContains(t, response.Body.String(), "9007199254740993")
			revision = model.PricingCacheRevision()
			response = metadataOnlyRequest(engine, id, metadataOnlyBody(t, stored, []string{"Tools", "Text"}, patch), "")
			assert.Equal(t, 200, response.Code, response.Body.String())
			assert.Contains(t, response.Body.String(), `"changed":false`)
			assert.Equal(t, stored, readRow())
			assert.Equal(t, revision, model.PricingCacheRevision())
			var offline model.Model
			require.NoError(t, db.Where("model_name = ?", "metadata-offline").First(&offline).Error)
			response = metadataOnlyRequest(engine, strconv.Itoa(offline.Id), metadataOnlyBody(t, offline, []string{"Cache"}, patch), "")
			require.Equal(t, 200, response.Code, response.Body.String())
			checkCatalog(offline.ModelName, []any{"Manual", "Cache"}, 1735776000000)

			t.Run("concurrent stale writers", func(t *testing.T) {
				start := make(chan struct{})
				results := make(chan int, 2)
				var writers sync.WaitGroup
				for _, tag := range []string{"Cache", "Vision"} {
					body := metadataOnlyBody(t, stored, []string{tag}, map[string]any{})
					writers.Go(func() { <-start; results <- metadataOnlyRequest(engine, id, body, "").Code })
				}
				close(start)
				writers.Wait()
				close(results)
				var codes []int
				for code := range results {
					codes = append(codes, code)
				}
				assert.ElementsMatch(t, []int{200, 409}, codes)
				assert.Equal(t, before, unrelated())
			})
			t.Run("late sync failure rolls back", func(t *testing.T) {
				prior := readRow()
				revision := model.PricingCacheRevision()
				require.NoError(t, db.Callback().Create().Before("gorm:create").Register("metadata_fail_sync", func(tx *gorm.DB) {
					if tx.Statement.Table == "system_tasks" {
						tx.AddError(errors.New("synthetic late failure"))
					}
				}))
				response := metadataOnlyRequest(engine, id, metadataOnlyBody(t, prior, []string{"Streaming"}, map[string]any{}), "")
				require.NoError(t, db.Callback().Create().Remove("metadata_fail_sync"))
				assert.Equal(t, 500, response.Code)
				assert.NotContains(t, response.Body.String(), "synthetic late failure")
				assert.Equal(t, prior, readRow())
				assert.Equal(t, revision, model.PricingCacheRevision())
				assert.Equal(t, before, unrelated())
			})
		})
	}
}

func TestModelMetadataOnlyRejectsUnsafeInput(t *testing.T) {
	db, engine, row := setupMetadataOnlyTest(t, "sqlite", "")
	valid := metadataOnlyBody(t, row, []string{"Cache"}, map[string]any{})
	for _, test := range []struct {
		name, body, id string
		code           int
	}{
		{"unknown key", strings.TrimSuffix(valid, "}") + `,"status":0}`, "", 400},
		{"duplicate root", strings.TrimSuffix(valid, "}") + `,"model_name":"metadata-text"}`, "", 400},
		{"escaped duplicate", strings.TrimSuffix(valid, "}") + `,"model_\u006eame":"metadata-text"}`, "", 400},
		{"duplicate expected", strings.Replace(valid, `"expected":{`, `"expected":{"tags":"",`, 1), "", 400},
		{"missing field", strings.Replace(valid, `"append_tags":["Cache"],`, "", 1), "", 400},
		{"null field", strings.Replace(valid, `["Cache"]`, `null`, 1), "", 400},
		{"null element", strings.Replace(valid, `["Cache"]`, `[null]`, 1), "", 400},
		{"extra value", valid + `{}`, "", 400},
		{"invalid UTF-8", strings.Replace(valid, "metadata-text", "metadata-\xfftext", 1), "", 400},
		{"array body", `[]`, "", 400},
		{"null body", `null`, "", 400},
		{"wrong expected type", strings.Replace(valid, `"tags":"Manual,Unknown,Text"`, `"tags":null`, 1), "", 400},
		{"name case", strings.Replace(valid, `"metadata-text"`, `"Metadata-text"`, 1), "", 409},
		{"CAS whitespace", strings.Replace(valid, `"Manual,Unknown,Text"`, `"Manual,Unknown,Text "`, 1), "", 409},
		{"zero id", valid, "0", 400}, {"negative id", valid, "-1", 400}, {"sign id", valid, "+1", 400},
		{"float id", valid, "1.0", 400}, {"large id", valid, "999999999999999999999999", 400}, {"missing row", valid, "9999", 404},
	} {
		t.Run(test.name, func(t *testing.T) {
			id := test.id
			if id == "" {
				id = strconv.Itoa(row.Id)
			}
			response := metadataOnlyRequest(engine, id, test.body, "")
			assert.Equal(t, test.code, response.Code, response.Body.String())
			assert.Contains(t, response.Body.String(), `"success":false`)
			var stored model.Model
			require.NoError(t, db.First(&stored, row.Id).Error)
			assert.Equal(t, row, stored)
		})
	}
	for _, patch := range []string{`{"releaseDate":"2025-01-02"}`, `{"releaseTs":1735776000000}`, `{"releaseDate":"2025-01-02","releaseTs":1735776000}`, `{"releaseDate":"2025-01-02","releaseTs":0}`, `{"releaseDate":"2025-02-30","releaseTs":1740873600000}`, `{"releaseDate":"2025-01-02T00:00:00+00:00","releaseTs":1735776000000}`, `{"releaseDate":"1900-01-01","releaseTs":-2208988800000}`, `{"releaseDate":"2200-01-01","releaseTs":7258118400000}`, `{"releaseDate":"2025-01-02","releaseTs":1735776000000.0}`, `{"releaseDate":"2025-01-02","releaseTs":1735776000001}`, `{"releaseDate":"2025-01-02","releaseTs":null}`, `{"releaseDate":null,"releaseTs":1735776000000}`, `{"releaseDate":"2025-01-02","releaseTs":1735776000000,"mode":"chat"}`, `{"releaseDate":"2025-01-02","releaseDate":"2025-01-02","releaseTs":1735776000000}`} {
		response := metadataOnlyRequest(engine, strconv.Itoa(row.Id), strings.Replace(valid, `"metadata_patch":{}`, `"metadata_patch":`+patch, 1), "")
		assert.Equal(t, 400, response.Code, patch+response.Body.String())
	}
	for _, tag := range []string{"text", "Manual", "0K", "10.1M", "10001K", "1.25M", "1e3K", "-1K", "1m", "", "1M,Tools"} {
		response := metadataOnlyRequest(engine, strconv.Itoa(row.Id), metadataOnlyBody(t, row, []string{tag}, map[string]any{}), "")
		assert.Equal(t, 400, response.Code, tag+response.Body.String())
	}
	for _, test := range []struct {
		name    string
		changes map[string]any
		code    int
	}{
		{"pattern", map[string]any{"name_rule": model.NameRulePrefix}, 409},
		{"manual ownership", map[string]any{"sync_official": 0}, 409},
		{"unexpected ownership", map[string]any{"sync_official": 2}, 409},
		{"malformed metadata", map[string]any{"metadata": `{"n":`}, 400},
		{"nonobject metadata", map[string]any{"metadata": `[]`}, 400},
		{"explicit false", map[string]any{"metadata": `{"supportsCache":false}`}, 409},
		{"overflow", map[string]any{"tags": strings.Repeat("x", 255)}, 400},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.NoError(t, db.Model(&model.Model{}).Where("id = ?", row.Id).Updates(test.changes).Error)
			var prior model.Model
			require.NoError(t, db.First(&prior, row.Id).Error)
			response := metadataOnlyRequest(engine, strconv.Itoa(row.Id), metadataOnlyBody(t, prior, []string{"Cache"}, map[string]any{}), "")
			assert.Equal(t, test.code, response.Code, response.Body.String())
			var stored model.Model
			require.NoError(t, db.First(&stored, row.Id).Error)
			assert.Equal(t, prior, stored)
			require.NoError(t, db.Model(&model.Model{}).Where("id = ?", row.Id).Select("tags", "metadata", "name_rule", "sync_official").Updates(&row).Error)
		})
	}
	// An old router has no matching PUT path, even though its full updater accepts arbitrary JSON keys.
	old := gin.New()
	old.PUT("/api/models/", UpdateModelMeta)
	old.GET("/api/models/:id", GetModelMeta)
	for _, methodNotAllowed := range []bool{false, true} {
		old.HandleMethodNotAllowed = methodNotAllowed
		response := metadataOnlyRequest(old, strconv.Itoa(row.Id), valid, "")
		assert.Contains(t, []int{404, 405}, response.Code)
	}
	var stored model.Model
	require.NoError(t, db.First(&stored, row.Id).Error)
	assert.Equal(t, row, stored)
}

func TestModelMetadataOnlyAuthorization(t *testing.T) {
	db, _, row := setupMetadataOnlyTest(t, "sqlite", "")
	require.NoError(t, db.AutoMigrate(&model.UserSession{}, &model.UserAccessToken{}))
	secret := common.SessionSecret
	common.SessionSecret = "synthetic-metadata-session-secret"
	t.Cleanup(func() { common.SessionSecret = secret })
	t.Setenv("SYNC_SERVICE_TOKEN", "synthetic-metadata-sync-token")
	engine := gin.New()
	group := engine.Group("/api/models", middleware.SyncAuth(common.RoleAdminUser), middleware.NoPAT())
	group.PUT("/:id/metadata", UpdateModelMetadataOnly)
	body := metadataOnlyBody(t, row, []string{}, map[string]any{})
	for i, role := range []int{common.RoleAdminUser, common.RoleCommonUser} {
		user := model.User{Username: "metadata-user-" + strconv.Itoa(i), Role: role, Status: common.UserStatusEnabled, AuthVersion: 1, AffCode: "metadata-aff-" + strconv.Itoa(i)}
		require.NoError(t, db.Create(&user).Error)
		_, jwt := createAccessTokenTestSession(t, user.Id, "synthetic-metadata-session-"+strconv.Itoa(i))
		response := metadataOnlyRequest(engine, strconv.Itoa(row.Id), body, jwt)
		if role == common.RoleAdminUser {
			assert.Equal(t, 200, response.Code, response.Body.String())
		} else {
			assert.Equal(t, 403, response.Code, response.Body.String())
		}
		pat, _ := createScopedAccessToken(t, user.Id, 0, "model:write")
		response = metadataOnlyRequest(engine, strconv.Itoa(row.Id), body, pat)
		assert.Equal(t, 403, response.Code, response.Body.String())
	}
	for _, token := range []string{"", "synthetic-invalid-token", "synthetic-metadata-sync-token"} {
		request := httptest.NewRequest(http.MethodPut, "/api/models/"+strconv.Itoa(row.Id)+"/metadata", strings.NewReader(body))
		request.RemoteAddr = net.JoinHostPort(net.IPv6loopback.String(), "12345")
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, request)
		if token == "synthetic-metadata-sync-token" {
			assert.Equal(t, 200, response.Code, response.Body.String())
		} else {
			assert.Contains(t, []int{401, 403}, response.Code, response.Body.String())
		}
	}
	rule, found := middleware.AccessTokenRouteRule("PUT /api/models/:id/metadata")
	require.True(t, found)
	assert.Equal(t, "session", rule.Kind())
	var stored model.Model
	require.NoError(t, db.First(&stored, row.Id).Error)
	assert.Equal(t, row, stored)
}

func TestModelMetadataOnlyDateTagsAndPreservation(t *testing.T) {
	db, engine, original := setupMetadataOnlyTest(t, "sqlite", "")
	for _, tc := range []struct {
		name, metadata, tags, date string
		append                     []string
		ts                         int64
		status                     int
	}{
		{name: "empty raw strings", metadata: "", append: []string{"Text"}, date: "2024-02-29", ts: 1709164800000, status: 200},
		{name: "canonical UTC instant", metadata: "{}", append: []string{"Streaming"}, date: "2025-01-02T03:04:05.123Z", ts: 1735787045123, status: 200},
		{name: "canonical UTC milliseconds", metadata: "{}", append: []string{}, date: "2025-01-02T00:00:00.000Z", ts: 1735776000000, status: 200},
		{name: "existing date retained", metadata: ` {"releaseDate":"2025-01-02"} `, append: []string{}, date: "2025-01-02T00:00:00Z", ts: 1735776000000, status: 200},
		{name: "manual date conflict", metadata: `{"releaseDate":"2025-01-01"}`, append: []string{"Text"}, date: "2025-01-02", ts: 1735776000000, status: 409},
		{name: "manual timestamp conflict", metadata: `{"releaseTs":1735689600000}`, append: []string{}, date: "2025-01-02", ts: 1735776000000, status: 409},
		{name: "malformed manual date", metadata: `{"releaseDate":"manual"}`, append: []string{}, date: "2025-01-02", ts: 1735776000000, status: 409},
		{name: "max context", metadata: "{}", append: []string{"10M", "10000K", "0.1K"}, status: 200},
		{name: "exact column limit", metadata: "{}", tags: strings.Repeat("x", 249), append: []string{"Cache"}, status: 200},
		{name: "column overflow", metadata: "{}", tags: strings.Repeat("x", 250), append: []string{"Cache"}, status: 400},
		{name: "all supported enums", metadata: "{}", append: []string{"Text", "Image", "Audio", "Video", "Reasoning", "Tools", "ParallelTools", "Files", "Vision", "Cache", "StructuredOutput", "WebSearch", "ComputerUse", "CodeExecution", "FileSearch", "Streaming", "AudioInput", "AudioOutput", "VideoInput", "VideoOutput"}, status: 200},
		{name: "opaque malformed no-op", metadata: "legacy manual text", append: []string{}, status: 400},
		{name: "manual whitespace and unknown tag", metadata: "{}", tags: " Manual ,Text,Unknown,", append: []string{"Text", "Tools", "Tools"}, status: 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, db.Model(&model.Model{}).Where("id = ?", original.Id).Updates(map[string]any{"tags": tc.tags, "metadata": tc.metadata, "updated_time": 123}).Error)
			var prior model.Model
			require.NoError(t, db.First(&prior, original.Id).Error)
			patch := map[string]any{}
			if tc.date != "" {
				patch = map[string]any{"releaseDate": tc.date, "releaseTs": tc.ts}
			}
			response := metadataOnlyRequest(engine, strconv.Itoa(prior.Id), metadataOnlyBody(t, prior, tc.append, patch), "")
			require.Equal(t, tc.status, response.Code, response.Body.String())
			var stored model.Model
			require.NoError(t, db.First(&stored, original.Id).Error)
			if tc.status != 200 {
				assert.Equal(t, prior, stored)
				return
			}
			assert.LessOrEqual(t, len([]rune(stored.Tags)), 255)
			if tc.name == "existing date retained" {
				assert.Contains(t, stored.Metadata, `"releaseDate":"2025-01-02"`)
			}
			if tc.name == "manual whitespace and unknown tag" {
				assert.Equal(t, " Manual ,Text,Unknown,Tools", stored.Tags)
			}
		})
	}
	for tag, field := range map[string]string{"Reasoning": "isReasoning", "Tools": "supportsTools", "ParallelTools": "supportsParallelTools", "Files": "supportsPdf", "Vision": "supportsVision", "Cache": "supportsCache", "StructuredOutput": "supportsResponseFormat", "WebSearch": "supportsWebSearch", "ComputerUse": "supportsComputerUse", "CodeExecution": "supportsCodeExecution", "FileSearch": "supportsFileSearch", "Streaming": "supportsNativeStreaming", "Audio": "supportsAudio", "AudioInput": "supportsAudio", "AudioOutput": "supportsAudioOutput", "Video": "supportsVideo", "VideoInput": "supportsVideo", "VideoOutput": "supportsVideoOutput"} {
		t.Run("explicit false "+tag, func(t *testing.T) {
			metadata := `{"` + field + `":false}`
			require.NoError(t, db.Model(&model.Model{}).Where("id = ?", original.Id).Updates(map[string]any{"tags": "", "metadata": metadata}).Error)
			var prior model.Model
			require.NoError(t, db.First(&prior, original.Id).Error)
			response := metadataOnlyRequest(engine, strconv.Itoa(prior.Id), metadataOnlyBody(t, prior, []string{tag}, map[string]any{}), "")
			assert.Equal(t, 409, response.Code, response.Body.String())
			var stored model.Model
			require.NoError(t, db.First(&stored, original.Id).Error)
			assert.Equal(t, prior, stored)
		})
	}
	require.NoError(t, db.Delete(&original).Error)
	response := metadataOnlyRequest(engine, strconv.Itoa(original.Id), metadataOnlyBody(t, original, []string{}, map[string]any{}), "")
	assert.Equal(t, 404, response.Code, response.Body.String())
}

// The IMS contract requires exact raw strings even before a model has any tags.
func TestModelMetadataOnlyReadbackEmptyTags(t *testing.T) {
	db, engine, row := setupMetadataOnlyTest(t, "sqlite", "")
	require.NoError(t, db.Model(&model.Model{}).Where("id = ?", row.Id).Updates(map[string]any{"tags": "", "metadata": ""}).Error)
	engine.GET("/api/models/list", GetAllModelsMeta)
	engine.GET("/api/models/:id", GetModelMeta)
	read := func(path string) map[string]any {
		t.Helper()
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, 200, response.Code, response.Body.String())
		var envelope struct {
			Success bool
			Data    map[string]any
		}
		require.NoError(t, common.Unmarshal(response.Body.Bytes(), &envelope))
		require.True(t, envelope.Success, response.Body.String())
		if strings.HasSuffix(path, "/list") {
			list, ok := envelope.Data["items"].([]any)
			require.True(t, ok)
			for _, item := range list {
				record, ok := item.(map[string]any)
				if ok && record["model_name"] == row.ModelName {
					return record
				}
			}
			t.Fatalf("missing model in admin list")
		}
		return envelope.Data
	}
	path := "/api/models/" + strconv.Itoa(row.Id)
	for _, readPath := range []string{"/api/models/list", path} {
		record := read(readPath)
		assert.Equal(t, "", record["tags"])
		assert.Equal(t, "", record["metadata"])
		assert.Equal(t, float64(0), record["name_rule"])
		assert.Equal(t, float64(1), record["sync_official"])
	}
	before := read(path)
	body, err := common.Marshal(map[string]any{
		"model_name":     before["model_name"],
		"expected":       map[string]any{"tags": before["tags"], "metadata": before["metadata"]},
		"append_tags":    []string{"Text", "Tools"},
		"metadata_patch": map[string]any{"releaseDate": "2025-01-15", "releaseTs": int64(1736899200000)},
	})
	require.NoError(t, err)
	response := metadataOnlyRequest(engine, strconv.Itoa(row.Id), string(body), "")
	require.Equal(t, 200, response.Code, response.Body.String())
	var result struct {
		Success bool
		Message string
		Data    model.ModelMetadataOnlyResult
	}
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
	require.True(t, result.Success)
	assert.Empty(t, result.Message)
	assert.True(t, result.Data.Changed)
	assert.Equal(t, "Text,Tools", result.Data.Tags)
	for _, readPath := range []string{"/api/models/list", path} {
		after := read(readPath)
		assert.Equal(t, result.Data.Tags, after["tags"])
		assert.Equal(t, result.Data.Metadata, after["metadata"])
		assert.Equal(t, float64(result.Data.UpdatedTime), after["updated_time"])
	}
}
