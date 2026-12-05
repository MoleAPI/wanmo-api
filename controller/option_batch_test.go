package controller

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func atomicOptionRouter(syncToken bool) *gin.Engine {
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set("role", common.RoleRootUser)
		c.Set("authenticated_via_sync_token", syncToken)
	})
	router := dto.NewRouter(nil, engine.Group("/api/option"), "Options")
	dto.PutB(router, "/", UpdateOptions)
	dto.Get(router, "/", GetOptions)
	dto.Get(dto.NewRouter(nil, engine.Group("/api/ims/v1"), "IMS"), "/capabilities", GetIMSCapabilities)
	return engine
}

func atomicOptionRequest(engine http.Handler, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPut, "/api/option/", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, req)
	return response
}

func TestIMSAtomicOptionBatch(t *testing.T) {
	for _, dialect := range []struct{ name, env string }{{"sqlite", ""}, {"mysql", "TEST_MYSQL_DSN"}, {"postgres", "TEST_POSTGRES_DSN"}} {
		t.Run(dialect.name, func(t *testing.T) {
			if dialect.env != "" && os.Getenv(dialect.env) == "" {
				t.Skip("test database is not configured")
			}
			db := modelManagementDB(t, dialect.name, os.Getenv(dialect.env))
			require.NoError(t, db.AutoMigrate(&model.SystemTask{}))
			saved := ratio_setting.OfficialModelPricingJSON()
			savedSMTPToken := common.SMTPToken
			savedFooter := common.Footer
			t.Cleanup(func() {
				require.NoError(t, ratio_setting.UpdateOfficialModelPricing(saved))
				common.SMTPToken = savedSMTPToken
				common.Footer = savedFooter
			})
			engine := atomicOptionRouter(true)
			keys := []string{"ModelRatio", "CompletionRatio", "CacheRatio", "CreateCacheRatio", "ModelPrice", "ModelQuotaType", "OfficialModelPricing"}
			// A GET-visible default can be absent from the options table.
			for _, key := range keys {
				common.OptionMap[key] = "{}"
			}
			get := httptest.NewRecorder()
			engine.ServeHTTP(get, httptest.NewRequest(http.MethodGet, "/api/option/", nil))
			var snapshot dto.Response[[]model.Option]
			require.NoError(t, common.Unmarshal(get.Body.Bytes(), &snapshot))
			visible := make(map[string]string)
			for _, row := range snapshot.Data {
				visible[row.Key] = row.Value
			}
			options, expected := make([]map[string]any, 0, 7), make([]map[string]any, 0, 7)
			for _, key := range keys {
				value := `{"synthetic-model":1}`
				if key == "OfficialModelPricing" {
					value = `{"synthetic-model":{"input":1,"output":2,"cache_read":0,"cache_write":3,"fixed":0,"source_url":"https://provider.example/prices","source_checked_at":"2026-01-01"}}`
				}
				options = append(options, map[string]any{"key": key, "value": value})
				expected = append(expected, map[string]any{"key": key, "value": visible[key]})
			}
			body, err := common.Marshal(map[string]any{"atomic": true, "options": options, "expected": expected})
			require.NoError(t, err)
			response := atomicOptionRequest(engine, string(body))
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			want, err := common.Marshal(map[string]any{"success": true, "atomic": true, "applied": keys})
			require.NoError(t, err)
			require.JSONEq(t, string(want), response.Body.String())
			for _, option := range options {
				var row model.Option
				require.NoError(t, db.Where(&model.Option{Key: option["key"].(string)}).Take(&row).Error)
				assert.Equal(t, option["value"], row.Value)
				assert.Equal(t, row.Value, common.OptionMap[row.Key])
			}
			entry, found := ratio_setting.GetOfficialModelPrice("synthetic-model")
			require.True(t, found)
			assert.Equal(t, 1.0, *entry.Input)
			assert.Equal(t, 2.0, *entry.Output)
			assert.Zero(t, *entry.CacheRead)
			assert.Equal(t, 3.0, *entry.CacheWrite)
			assert.Zero(t, *entry.Fixed)
			assert.Equal(t, "https://provider.example/prices", entry.SourceURL)
			assert.Equal(t, "2026-01-01", entry.SourceCheckedAt)

			t.Run("inline structured expected and value", func(t *testing.T) {
				response := atomicOptionRequest(engine, `{"atomic":true,"options":[{"key":"ModelRatio","value":{"synthetic-model":2},"expected":{"synthetic-model":1}},{"key":"CacheRatio","value":{"synthetic-model":0},"expected":"{\"synthetic-model\":1}"}]}`)
				require.Equal(t, http.StatusOK, response.Code)
				require.JSONEq(t, `{"success":true,"atomic":true,"applied":["ModelRatio","CacheRatio"]}`, response.Body.String())
			})
			t.Run("conflict leaves every value and cache unchanged", func(t *testing.T) {
				before := maps.Clone(common.OptionMap)
				revision := model.PricingCacheRevision()
				pricing := ratio_setting.ModelRatio2JSONString()
				cache := ratio_setting.CacheRatio2JSONString()
				response := atomicOptionRequest(engine, `{"atomic":true,"options":[{"key":"CacheRatio","value":{"synthetic-model":9}},{"key":"ModelRatio","value":{"synthetic-model":9}}],"expected":[{"key":"ModelRatio","value":"stale"}]}`)
				require.Equal(t, http.StatusConflict, response.Code, response.Body.String())
				assert.JSONEq(t, `{"code":"OPTION_CONFLICT","key":"ModelRatio","current":"{\"synthetic-model\":2}"}`, response.Body.String())
				assert.Equal(t, before, common.OptionMap)
				assert.Equal(t, revision, model.PricingCacheRevision())
				assert.Equal(t, pricing, ratio_setting.ModelRatio2JSONString())
				assert.Equal(t, cache, ratio_setting.CacheRatio2JSONString())
				var row model.Option
				require.NoError(t, db.Where(&model.Option{Key: "CacheRatio"}).Take(&row).Error)
				assert.Equal(t, before[row.Key], row.Value)
			})
			t.Run("late database failure rolls back", func(t *testing.T) {
				before := maps.Clone(common.OptionMap)
				revision := model.PricingCacheRevision()
				pricing := ratio_setting.ModelRatio2JSONString()
				cache := ratio_setting.CacheRatio2JSONString()
				require.NoError(t, db.Callback().Update().Before("gorm:update").Register("atomic_test_failure", func(tx *gorm.DB) {
					if row, ok := tx.Statement.Dest.(*model.Option); ok && row.Key == "ModelRatio" {
						tx.AddError(errors.New("synthetic late write failure"))
					}
				}))
				response := atomicOptionRequest(engine, `{"atomic":true,"options":[{"key":"CacheRatio","value":{"synthetic-model":8}},{"key":"ModelRatio","value":{"synthetic-model":8}}]}`)
				require.NoError(t, db.Callback().Update().Remove("atomic_test_failure"))
				assert.Contains(t, response.Body.String(), `"success":false`)
				assert.Equal(t, before, common.OptionMap)
				assert.Equal(t, revision, model.PricingCacheRevision())
				assert.Equal(t, pricing, ratio_setting.ModelRatio2JSONString())
				assert.Equal(t, cache, ratio_setting.CacheRatio2JSONString())
				var row model.Option
				require.NoError(t, db.Where(&model.Option{Key: "CacheRatio"}).Take(&row).Error)
				assert.Equal(t, before[row.Key], row.Value)
			})
			t.Run("authorize all keys before querying", func(t *testing.T) {
				for _, body := range []string{
					`{"atomic":true,"options":[{"key":"TurnstileCheckEnabled","value":false}]}`,
					`{"atomic":true,"options":[{"key":"ModelRatio","value":{}},{"key":"SMTPToken","value":"synthetic"}],"expected":[{"key":"ModelRatio","value":"stale"}]}`,
					`{"atomic":true,"options":[{"key":"ModelRatio","value":{}}],"expected":[{"key":"SMTPToken","value":null}]}`,
				} {
					queries := 0
					require.NoError(t, db.Callback().Query().Before("gorm:query").Register("atomic_no_read", func(tx *gorm.DB) { queries++ }))
					response := atomicOptionRequest(engine, body)
					require.NoError(t, db.Callback().Query().Remove("atomic_no_read"))
					assert.Contains(t, response.Body.String(), "insufficient privileges")
					assert.Zero(t, queries)
				}
			})
			t.Run("malformed batches never fall back", func(t *testing.T) {
				before := maps.Clone(common.OptionMap)
				for _, body := range []string{
					`{"options":[{"key":"ModelRatio","value":{}}]}`,
					`{"atomic":false,"options":[{"key":"ModelRatio","value":{}}]}`,
					`{"atomic":true,"key":"ModelRatio","value":{},"options":[{"key":"ModelRatio","value":{}}]}`,
					`{"atomic":true,"key":"","value":null,"options":[{"key":"ModelRatio","value":{}}]}`,
					`{"atomic":true,"options":[{"key":"ModelRatio","value":{}},{"key":"ModelRatio","value":{}}]}`,
					`{"atomic":true,"options":[{"key":"ModelRatio","value":{},"expected":{}}],"expected":[]}`,
					`{"atomic":true,"options":[{"key":"ModelRatio","value":{}}],"expected":[{"key":"ModelRatio","value":{}},{"key":"ModelRatio","value":{}}]}`,
					`{"atomic":true,"options":[{"key":"ModelRatio","value":{}}],"expected":[{"key":"ModelPrice","value":{}}]}`,
					`{"atomic":true,"options":[]}`,
				} {
					response := atomicOptionRequest(engine, body)
					assert.Contains(t, response.Body.String(), `"success":false`, body)
					assert.Equal(t, before, common.OptionMap)
				}
			})
			t.Run("original single option", func(t *testing.T) {
				response := atomicOptionRequest(engine, `{"key":"ModelRatio","value":"{\"synthetic-model\":3}"}`)
				assert.Equal(t, http.StatusOK, response.Code)
				assert.JSONEq(t, `{"success":true,"message":""}`, response.Body.String())
			})
			t.Run("runtime defaults and dry validation", func(t *testing.T) {
				get := httptest.NewRecorder()
				engine.ServeHTTP(get, httptest.NewRequest(http.MethodGet, "/api/option/", nil))
				var result dto.Response[[]model.Option]
				require.NoError(t, common.Unmarshal(get.Body.Bytes(), &result))
				for _, row := range result.Data {
					if row.Key != "billing_setting.billing_mode" {
						continue
					}
					body, err := common.Marshal(map[string]any{"atomic": true, "options": []map[string]any{{"key": row.Key, "value": "{}", "expected": row.Value}}})
					require.NoError(t, err)
					require.Contains(t, atomicOptionRequest(engine, string(body)).Body.String(), `"success":true`)
					// Repeat with a persisted row whose GET value contains built-ins.
					require.Contains(t, atomicOptionRequest(engine, string(body)).Body.String(), `"success":true`)
				}
				before := maps.Clone(common.OptionMap)
				cache := ratio_setting.CacheRatio2JSONString()
				for _, body := range []string{
					`{"atomic":true,"options":[{"key":"CacheRatio","value":{"synthetic-model":7}},{"key":"ImageRatio","value":"invalid"}]}`,
					`{"atomic":true,"options":[{"key":"CacheRatio","value":{},"expected":null}]}`,
				} {
					response := atomicOptionRequest(engine, body)
					assert.NotContains(t, response.Body.String(), `"success":true`)
					assert.Equal(t, before, common.OptionMap)
					assert.Equal(t, cache, ratio_setting.CacheRatio2JSONString())
				}
			})
			t.Run("root options and redacted conflicts", func(t *testing.T) {
				root := atomicOptionRouter(false)
				var sqlLog bytes.Buffer
				previousLogger := db.Logger
				db.Logger = logger.New(log.New(&sqlLog, "", 0), logger.Config{LogLevel: logger.Info})
				response := atomicOptionRequest(root, `{"atomic":true,"options":[{"key":"SMTPToken","value":"synthetic-secret","expected":null},{"key":"Notice","value":"synthetic notice","expected":null}]}`)
				db.Logger = previousLogger
				assert.NotContains(t, sqlLog.String(), "synthetic-secret")
				require.Contains(t, response.Body.String(), `"success":true`)
				response = atomicOptionRequest(root, `{"atomic":true,"options":[{"key":"SMTPToken","value":"replacement","expected":"stale"}]}`)
				assert.Equal(t, http.StatusConflict, response.Code)
				assert.JSONEq(t, `{"code":"OPTION_CONFLICT","key":"SMTPToken","current":null}`, response.Body.String())
				response = atomicOptionRequest(root, `{"atomic":true,"options":[{"key":"internal.option_write_lock","value":"invalid"}]}`)
				assert.Contains(t, response.Body.String(), `"success":false`)
				before := maps.Clone(common.OptionMap)
				for _, body := range []string{
					`{"atomic":true,"options":[{"key":"theme.frontend","value":"unsupported"},{"key":"Notice","value":"must not apply"}]}`,
					`{"atomic":true,"options":[{"key":"TaskPublicAddress","value":"javascript:invalid"},{"key":"Notice","value":"must not apply"}]}`,
					`{"atomic":true,"options":[{"key":"payment_setting.compliance_confirmed","value":true},{"key":"Notice","value":"must not apply"}]}`,
					`{"atomic":true,"options":[{"key":"request_plugin_setting.instances","value":[],"expected":"stale"},{"key":"Notice","value":"must not apply"}]}`,
				} {
					response := atomicOptionRequest(root, body)
					assert.Contains(t, response.Body.String(), `"success":false`)
					assert.Equal(t, before, common.OptionMap)
				}
			})
			t.Run("independent processes serialize absent keys", func(t *testing.T) {
				binary, err := os.Executable()
				require.NoError(t, err)
				commands := make([]*exec.Cmd, 2)
				outputs := make([]bytes.Buffer, 2)
				for i := range 2 {
					cmd := exec.Command(binary, "-test.run=^TestAtomicOptionProcessWriter$", "-test.v")
					cmd.Env = append(os.Environ(), "IMS_ATOMIC_CHILD="+dialect.name, "IMS_ATOMIC_DSN="+os.Getenv("SQL_DSN"), "IMS_ATOMIC_SQLITE="+common.SQLitePath)
					cmd.Stdout, cmd.Stderr = &outputs[i], &outputs[i]
					commands[i] = cmd
					require.NoError(t, cmd.Start())
				}
				statuses := make([]string, 0, 2)
				for i, cmd := range commands {
					require.NoError(t, cmd.Wait(), outputs[i].String())
					for _, line := range strings.Split(outputs[i].String(), "\n") {
						if strings.HasPrefix(line, "ATOMIC_STATUS=") {
							statuses = append(statuses, strings.TrimSpace(line))
						}
					}
				}
				assert.ElementsMatch(t, []string{"ATOMIC_STATUS=200", "ATOMIC_STATUS=409"}, statuses)
			})
			t.Run("concurrent first insert and single writer", func(t *testing.T) {
				root := atomicOptionRouter(false)
				var responses [2]*httptest.ResponseRecorder
				var wg sync.WaitGroup
				for i := range 2 {
					wg.Go(func() {
						responses[i] = atomicOptionRequest(root, `{"atomic":true,"options":[{"key":"Header","value":"synthetic header","expected":null}]}`)
					})
				}
				wg.Wait()
				statuses := []int{responses[0].Code, responses[1].Code}
				assert.ElementsMatch(t, []int{http.StatusOK, http.StatusConflict}, statuses)
				wg.Go(func() { responses[0] = atomicOptionRequest(root, `{"key":"Notice","value":"single writer"}`) })
				wg.Go(func() {
					responses[1] = atomicOptionRequest(root, `{"atomic":true,"options":[{"key":"Notice","value":"batch writer"}]}`)
				})
				wg.Wait()
				for _, response := range responses {
					assert.Contains(t, response.Body.String(), `"success":true`)
				}
				var row model.Option
				require.NoError(t, db.Where(&model.Option{Key: "Notice"}).Take(&row).Error)
				assert.Equal(t, row.Value, common.OptionMap["Notice"])
			})
			t.Run("reload hides lock and capability is advertised", func(t *testing.T) {
				require.NoError(t, model.LoadOptionsFromDatabase())
				assert.NotContains(t, common.OptionMap, "internal.option_write_lock")
				get := httptest.NewRecorder()
				engine.ServeHTTP(get, httptest.NewRequest(http.MethodGet, "/api/option/", nil))
				assert.NotContains(t, get.Body.String(), "internal.option_write_lock")
				capabilities := httptest.NewRecorder()
				engine.ServeHTTP(capabilities, httptest.NewRequest(http.MethodGet, "/api/ims/v1/capabilities", nil))
				assert.Contains(t, capabilities.Body.String(), `"atomic_option_batch"`)
			})
		})
	}
}

func TestAtomicOptionProcessWriter(t *testing.T) {
	dialect := os.Getenv("IMS_ATOMIC_CHILD")
	if dialect == "" {
		t.Skip("child process fixture")
	}
	var driver gorm.Dialector
	switch dialect {
	case "sqlite":
		driver = sqlite.Open(os.Getenv("IMS_ATOMIC_SQLITE"))
	case "mysql":
		driver = mysql.Open(os.Getenv("IMS_ATOMIC_DSN"))
	case "postgres":
		driver = postgres.Open(os.Getenv("IMS_ATOMIC_DSN"))
	default:
		t.Fatal("unknown test database")
	}
	db, err := gorm.Open(driver, &gorm.Config{})
	require.NoError(t, err)
	model.DB, model.LOG_DB = db, db
	common.RedisEnabled, common.MemoryCacheEnabled = false, false
	common.SetDatabaseTypes(common.DatabaseType(dialect), common.DatabaseType(dialect))
	common.OptionMap = map[string]string{}
	response := atomicOptionRequest(atomicOptionRouter(false), `{"atomic":true,"options":[{"key":"Footer","value":"synthetic footer","expected":null}]}`)
	require.Contains(t, []int{http.StatusOK, http.StatusConflict}, response.Code, response.Body.String())
	if response.Code == http.StatusOK {
		require.Contains(t, response.Body.String(), `"success":true`)
	}
	fmt.Printf("ATOMIC_STATUS=%d\n", response.Code)
}

func TestAtomicOptionStructuredNumbersKeepPrecision(t *testing.T) {
	db := modelManagementDB(t, "sqlite", "")
	require.NoError(t, db.AutoMigrate(&model.SystemTask{}))
	root := atomicOptionRouter(false)
	response := atomicOptionRequest(root, `{"atomic":true,"options":[{"key":"Notice","value":{"n":9007199254740993,"nested":[true,"text"]}}]}`)
	require.Contains(t, response.Body.String(), `"success":true`)
	var row model.Option
	require.NoError(t, db.Where(&model.Option{Key: "Notice"}).Take(&row).Error)
	assert.Contains(t, row.Value, "9007199254740993")
	response = atomicOptionRequest(root, `{"atomic":true,"options":[{"key":"Notice","value":"wrong","expected":{"n":9007199254740992,"nested":[true,"text"]}}]}`)
	assert.Equal(t, http.StatusConflict, response.Code)
	response = atomicOptionRequest(root, `{"atomic":true,"options":[{"key":"Notice","value":"right","expected":{"nested":[true,"text"],"n":9007199254740993}}]}`)
	assert.Contains(t, response.Body.String(), `"success":true`)
}
