package controller

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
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
	engine.GET("/api/pricing/catalog", fuegoNoBody(GetPricingCatalog))
	engine.GET("/api/pricing/catalog/model", fuegoNoBody(GetPricingCatalogModel))
	return db, engine, row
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
