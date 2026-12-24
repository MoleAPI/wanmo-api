package controller

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

var optionGuardKeys = []string{
	"ModelRatio", "CompletionRatio", "CacheRatio", "CreateCacheRatio", "ModelPrice",
	"GroupGroupRatio", "billing_setting.billing_mode", "billing_setting.billing_expr",
}

// optionGuardDB starts from the state of a fresh gateway: default prices in
// memory and no option rows.
func optionGuardDB(t *testing.T, dialect string) *gorm.DB {
	t.Helper()
	dsn := map[string]string{"mysql": os.Getenv("TEST_MYSQL_DSN"), "postgres": os.Getenv("TEST_POSTGRES_DSN")}[dialect]
	if dialect != "sqlite" && dsn == "" {
		t.Skip("test database is not configured")
	}
	preserveLanePricingConfig(t)
	autoGroups := setting.AutoGroups2JsonString()
	t.Cleanup(func() { require.NoError(t, setting.UpdateAutoGroupsByJsonString(autoGroups)) })
	db := modelManagementDB(t, dialect, dsn)
	require.NoError(t, db.AutoMigrate(&model.SystemTask{}))
	ratio_setting.InitRatioSettings()
	model.InitOptionMap()
	return db
}

func visibleOptions(t *testing.T, engine http.Handler) map[string]string {
	t.Helper()
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/option/", nil))
	var snapshot dto.Response[[]model.Option]
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &snapshot))
	visible := make(map[string]string, len(snapshot.Data))
	for _, row := range snapshot.Data {
		visible[row.Key] = row.Value
	}
	return visible
}

// guardedBatch writes GroupRatio and checks every guard key against visible.
func guardedBatch(t *testing.T, groupRatio string, visible map[string]string, overrides map[string]any) string {
	t.Helper()
	expected := make([]map[string]any, 0, len(optionGuardKeys)+1)
	for _, key := range append([]string{"GroupRatio"}, optionGuardKeys...) {
		var value any
		if current, found := visible[key]; found {
			value = current
		}
		if override, found := overrides[key]; found {
			value = override
		}
		expected = append(expected, map[string]any{"key": key, "value": value})
	}
	body, err := common.Marshal(map[string]any{
		"atomic":   true,
		"options":  []map[string]any{{"key": "GroupRatio", "value": groupRatio}},
		"expected": expected,
	})
	require.NoError(t, err)
	return string(body)
}

func storedOptions(t *testing.T, db *gorm.DB) map[string]string {
	t.Helper()
	var rows []model.Option
	require.NoError(t, db.Find(&rows).Error)
	stored := make(map[string]string, len(rows))
	for _, row := range rows {
		stored[row.Key] = row.Value
	}
	return stored
}

func TestOptionBatchGuards(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			t.Run("built-in defaults match GET and are not persisted", func(t *testing.T) {
				db := optionGuardDB(t, dialect)
				engine := atomicOptionRouter(true)
				visible := visibleOptions(t, engine)
				require.Contains(t, visible["billing_setting.billing_expr"], "gpt-image-2", "GET must overlay a built-in expression")

				response := atomicOptionRequest(engine, guardedBatch(t, `{"default":1,"synthetic":0.5}`, visible, nil))
				require.Equal(t, http.StatusOK, response.Code, response.Body.String())
				require.JSONEq(t, `{"success":true,"atomic":true,"applied":["GroupRatio"]}`, response.Body.String())
				stored := storedOptions(t, db)
				assert.JSONEq(t, `{"default":1,"synthetic":0.5}`, stored["GroupRatio"])
				for _, key := range optionGuardKeys {
					assert.NotContains(t, stored, key)
				}
			})
			t.Run("stored rows are neither rewritten, reloaded nor audited", func(t *testing.T) {
				db := optionGuardDB(t, dialect)
				engine := atomicOptionRouter(true)
				for key, value := range map[string]string{
					"ModelRatio":                   `{"gpt-image-2":1,"synthetic":2}`,
					"GroupGroupRatio":              `{"vip":{"default":0.9}}`,
					"ModelPrice":                   `{"gpt-image-2.5-sunburst":1}`,
					"billing_setting.billing_mode": `{"gpt-image-2.5-flare":"ratio"}`,
				} {
					require.NoError(t, model.UpdateOption(key, value))
				}
				visible := visibleOptions(t, engine)
				for _, name := range []string{"gpt-image-2", "gpt-image-2.5-sunburst", "gpt-image-2.5-flare"} {
					require.NotContains(t, visible["billing_setting.billing_expr"], `"`+name+`":`, "a configured ratio, price or mode disables the built-in")
				}
				require.Contains(t, visible["billing_setting.billing_expr"], `"gpt-6-astra":`)
				// Only a reload could replace these markers.
				for _, key := range []string{"ModelRatio", "GroupGroupRatio", "billing_setting.billing_mode"} {
					common.OptionMap[key] = "not reloaded"
				}
				before := storedOptions(t, db)

				response := atomicOptionRequest(engine, guardedBatch(t, `{"default":1,"synthetic":0.5}`, visible, nil))
				require.Contains(t, response.Body.String(), `"applied":["GroupRatio"]`)
				after := storedOptions(t, db)
				for _, key := range optionGuardKeys {
					assert.Equal(t, before[key], after[key], key)
				}
				for _, key := range []string{"ModelRatio", "GroupGroupRatio", "billing_setting.billing_mode"} {
					assert.Equal(t, "not reloaded", common.OptionMap[key], key)
				}
				var audit model.AuditLog
				require.NoError(t, db.Where("action = ?", "option.update").Last(&audit).Error)
				keys, err := common.Marshal(audit.Other.Op.Params["keys"])
				require.NoError(t, err)
				assert.JSONEq(t, `["GroupRatio"]`, string(keys))
			})
			t.Run("any mismatch rejects the whole batch", func(t *testing.T) {
				db := optionGuardDB(t, dialect)
				engine := atomicOptionRouter(true)
				visible := visibleOptions(t, engine)
				before := storedOptions(t, db)
				for _, key := range optionGuardKeys {
					for _, stale := range []any{`{"stale":1}`, nil} {
						response := atomicOptionRequest(engine, guardedBatch(t, `{"default":9}`, visible, map[string]any{key: stale}))
						require.Equal(t, http.StatusConflict, response.Code, response.Body.String())
						var conflict optionConflictResponse
						require.NoError(t, common.Unmarshal(response.Body.Bytes(), &conflict))
						assert.Equal(t, "OPTION_CONFLICT", conflict.Code)
						assert.Equal(t, key, conflict.Key)
						require.NotNil(t, conflict.Current)
						assert.JSONEq(t, visible[key], *conflict.Current)
						after := storedOptions(t, db)
						delete(after, "internal.option_write_lock")
						delete(before, "internal.option_write_lock")
						assert.Equal(t, before, after)
						assert.Equal(t, visible["GroupRatio"], common.OptionMap["GroupRatio"])
					}
				}
			})
			t.Run("null means absent", func(t *testing.T) {
				db := optionGuardDB(t, dialect)
				root := atomicOptionRouter(false)
				body := `{"atomic":true,"options":[{"key":"Notice","value":"synthetic"}],"expected":[{"key":"synthetic.absent","value":null}]}`
				require.Contains(t, atomicOptionRequest(root, body).Body.String(), `"success":true`)
				require.NoError(t, db.Create(&model.Option{Key: "synthetic.absent", Value: "present"}).Error)
				require.Equal(t, http.StatusConflict, atomicOptionRequest(root, body).Code)
			})
			t.Run("built-in overlay follows prices saved by another instance", func(t *testing.T) {
				db := optionGuardDB(t, dialect)
				engine := atomicOptionRouter(true)
				visible := visibleOptions(t, engine)
				// This process has not synchronized the new ratio yet.
				require.NoError(t, db.Create(&model.Option{Key: "ModelRatio", Value: `{"gpt-image-2":1}`}).Error)
				for _, key := range []string{"billing_setting.billing_mode", "billing_setting.billing_expr"} {
					body, err := common.Marshal(map[string]any{
						"atomic":   true,
						"options":  []map[string]any{{"key": "GroupRatio", "value": `{"default":9}`}},
						"expected": []map[string]any{{"key": key, "value": visible[key]}},
					})
					require.NoError(t, err)
					response := atomicOptionRequest(engine, string(body))
					assert.Equal(t, http.StatusConflict, response.Code, response.Body.String())
				}
				assert.NotContains(t, storedOptions(t, db), "GroupRatio")
			})
		})
	}
}

func TestOptionBatchGuardPermissions(t *testing.T) {
	db := optionGuardDB(t, "sqlite")
	sync, root := atomicOptionRouter(true), atomicOptionRouter(false)
	require.NoError(t, model.UpdateOption("SMTPToken", "synthetic-secret"))
	token := common.SMTPToken
	t.Cleanup(func() { common.SMTPToken = token })
	before := storedOptions(t, db)
	for name, tc := range map[string]struct {
		engine http.Handler
		body   string
	}{
		"sync cannot batch write GroupGroupRatio":           {sync, `{"atomic":true,"options":[{"key":"GroupGroupRatio","value":{}}]}`},
		"sync cannot write GroupGroupRatio it also expects": {sync, `{"atomic":true,"options":[{"key":"GroupGroupRatio","value":{}}],"expected":[{"key":"GroupGroupRatio","value":{}}]}`},
		"sync cannot save GroupGroupRatio alone":            {sync, `{"key":"GroupGroupRatio","value":"{}"}`},
		"sync cannot check the storage alias":               {sync, `{"atomic":true,"options":[{"key":"GroupRatio","value":{}}],"expected":[{"key":"group_ratio_setting.group_group_ratio","value":null}]}`},
		"sync cannot check another key":                     {sync, `{"atomic":true,"options":[{"key":"GroupRatio","value":{}}],"expected":[{"key":"TurnstileCheckEnabled","value":null}]}`},
		"sync cannot check a secret":                        {sync, `{"atomic":true,"options":[{"key":"GroupRatio","value":{}}],"expected":[{"key":"SMTPToken","value":null}]}`},
		"root cannot check a secret":                        {root, `{"atomic":true,"options":[{"key":"GroupRatio","value":{}}],"expected":[{"key":"SMTPToken","value":"guess"}]}`},
		"root cannot confirm a secret":                      {root, `{"atomic":true,"options":[{"key":"GroupRatio","value":{}}],"expected":[{"key":"SMTPToken","value":"synthetic-secret"}]}`},
		"guards alone are not a batch":                      {root, `{"atomic":true,"options":[],"expected":[{"key":"ModelRatio","value":null}]}`},
		"duplicate guards":                                  {root, `{"atomic":true,"options":[{"key":"GroupRatio","value":{}}],"expected":[{"key":"ModelRatio","value":{}},{"key":"ModelRatio","value":{}}]}`},
		"empty guard key":                                   {root, `{"atomic":true,"options":[{"key":"GroupRatio","value":{}}],"expected":[{"key":"","value":null}]}`},
	} {
		t.Run(name, func(t *testing.T) {
			response := atomicOptionRequest(tc.engine, tc.body)
			assert.Equal(t, http.StatusOK, response.Code)
			assert.Contains(t, response.Body.String(), `"success":false`)
			assert.NotContains(t, response.Body.String(), "synthetic-secret")
			assert.Equal(t, before, storedOptions(t, db))
		})
	}
}

// optionGuardWriters are the other ways to change a guarded key. Each runs in
// its own process, so only the database can keep it out.
var optionGuardWriters = map[string]struct {
	key  string
	save func(*testing.T) *httptest.ResponseRecorder
}{
	"single model option": {"ModelRatio", func(*testing.T) *httptest.ResponseRecorder {
		return atomicOptionRequest(atomicOptionRouter(true), `{"key":"ModelRatio","value":"{\"synthetic\":7}"}`)
	}},
	"single group option": {"GroupGroupRatio", func(*testing.T) *httptest.ResponseRecorder {
		return atomicOptionRequest(atomicOptionRouter(false), `{"key":"GroupGroupRatio","value":"{\"vip\":{\"default\":0.7}}"}`)
	}},
	"single plain option": {"AutoGroups", func(*testing.T) *httptest.ResponseRecorder {
		return atomicOptionRequest(atomicOptionRouter(true), `{"key":"AutoGroups","value":"[\"synthetic\"]"}`)
	}},
	"model pricing": {"ModelRatio", func(t *testing.T) *httptest.ResponseRecorder {
		return modelManagementRequest(t, UpdateModelPricingConfig, http.MethodPut, "/", map[string]any{"changes": []model.ModelPricingChange{{
			ModelName: "synthetic", ExpectedVersion: model.ModelPricingVersion(model.PricingValues{}), Pricing: model.PricingValues{"ModelRatio": float64(7)},
		}}}, nil)
	}},
}

const optionGuardHold = 300 * time.Millisecond

func TestOptionBatchGuardsExcludeOtherWriters(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		for writer, spec := range optionGuardWriters {
			t.Run(dialect+"/"+writer, func(t *testing.T) {
				db := optionGuardDB(t, dialect)
				path := common.SQLitePath
				if dialect == "sqlite" {
					// Like production, wait for the database lock instead of failing.
					waiting, err := gorm.Open(sqlite.Open(path+"?_pragma=busy_timeout(30000)"), &gorm.Config{})
					require.NoError(t, err)
					model.DB, model.LOG_DB, db = waiting, waiting, waiting
					t.Cleanup(func() {
						connection, err := waiting.DB()
						require.NoError(t, err)
						require.NoError(t, connection.Close())
					})
				}
				engine := atomicOptionRouter(true)
				batch := func(groupRatio string) string {
					visible := visibleOptions(t, engine)
					body, err := common.Marshal(map[string]any{
						"atomic":  true,
						"options": []map[string]any{{"key": "GroupRatio", "value": groupRatio}},
						"expected": []map[string]any{
							{"key": "GroupRatio", "value": visible["GroupRatio"]}, {"key": spec.key, "value": visible[spec.key]},
						},
					})
					require.NoError(t, err)
					return string(body)
				}
				start := func(hold string) (lines <-chan string, release func(), wait func()) {
					binary, err := os.Executable()
					require.NoError(t, err)
					cmd := exec.Command(binary, "-test.run=^TestOptionGuardProcessWriter$", "-test.v")
					cmd.Env = append(os.Environ(), "OPTION_GUARD_CHILD="+dialect, "OPTION_GUARD_WRITER="+writer, "OPTION_GUARD_HOLD="+hold, "OPTION_GUARD_SQLITE="+path)
					stdin, err := cmd.StdinPipe()
					require.NoError(t, err)
					stdout, err := cmd.StdoutPipe()
					require.NoError(t, err)
					var output strings.Builder
					cmd.Stderr = cmd.Stdout
					require.NoError(t, cmd.Start())
					t.Cleanup(func() { _ = cmd.Process.Kill() })
					marks, done := make(chan string, 8), make(chan struct{})
					go func() {
						defer close(done)
						defer close(marks)
						for scanner := bufio.NewScanner(stdout); scanner.Scan(); {
							output.WriteString(scanner.Text() + "\n")
							if mark, found := strings.CutPrefix(scanner.Text(), "GUARD="); found {
								marks <- mark
							}
						}
					}()
					return marks, func() { _, _ = io.WriteString(stdin, "go\n") }, func() {
						<-done
						require.NoError(t, cmd.Wait(), output.String())
					}
				}

				t.Run("writer waits until a checked batch commits", func(t *testing.T) {
					checked, release := make(chan struct{}), make(chan struct{})
					require.NoError(t, db.Callback().Update().Before("gorm:update").Register("guard_barrier", func(tx *gorm.DB) {
						if row, ok := tx.Statement.Dest.(*model.Option); ok && row.Key == "GroupRatio" {
							close(checked)
							<-release
						}
					}))
					body := batch(`{"default":1,"synthetic":0.5}`)
					result := make(chan *httptest.ResponseRecorder, 1)
					go func() { result <- atomicOptionRequest(engine, body) }()
					select {
					case <-checked:
					case early := <-result:
						t.Fatalf("batch ended before its write: %s", early.Body.String())
					}
					marks, _, wait := start("")
					require.Equal(t, "started", <-marks)
					select {
					case mark := <-marks:
						t.Errorf("writer reached %q between the check and the commit", mark)
					case <-time.After(optionGuardHold):
					}
					close(release)
					response := <-result
					require.NoError(t, db.Callback().Update().Remove("guard_barrier"))
					require.Contains(t, response.Body.String(), `"success":true`)
					wait()
					stored := storedOptions(t, db)
					assert.JSONEq(t, `{"default":1,"synthetic":0.5}`, stored["GroupRatio"])
					assert.Contains(t, stored[spec.key], map[string]string{"ModelRatio": "7", "GroupGroupRatio": "0.7", "AutoGroups": "synthetic"}[spec.key])
				})
				t.Run("batch waits for a started writer and then conflicts", func(t *testing.T) {
					require.NoError(t, db.Where("1 = 1").Delete(&model.Option{}).Error)
					ratio_setting.InitRatioSettings()
					model.InitOptionMap()
					body := batch(`{"default":9}`)
					marks, release, wait := start("1")
					require.Equal(t, "started", <-marks)
					require.Equal(t, "written", <-marks)
					result := make(chan *httptest.ResponseRecorder, 1)
					go func() { result <- atomicOptionRequest(engine, body) }()
					select {
					case early := <-result:
						t.Errorf("batch ended while another writer was uncommitted: %s", early.Body.String())
						result <- early
					case <-time.After(optionGuardHold):
					}
					release()
					response := <-result
					wait()
					assert.Equal(t, http.StatusConflict, response.Code, response.Body.String())
					assert.Contains(t, response.Body.String(), `"key":"`+spec.key+`"`)
					assert.NotContains(t, storedOptions(t, db), "GroupRatio")
				})
			})
		}
	}
}

func TestOptionGuardProcessWriter(t *testing.T) {
	dialect := os.Getenv("OPTION_GUARD_CHILD")
	if dialect == "" {
		t.Skip("child process fixture")
	}
	driver := map[string]gorm.Dialector{
		"sqlite":   sqlite.Open(os.Getenv("OPTION_GUARD_SQLITE") + "?_pragma=busy_timeout(30000)"),
		"mysql":    mysql.Open(os.Getenv("SQL_DSN") + "?parseTime=true"),
		"postgres": postgres.Open(os.Getenv("SQL_DSN")),
	}[dialect]
	db, err := gorm.Open(driver, &gorm.Config{})
	require.NoError(t, err)
	model.DB, model.LOG_DB = db, db
	common.RedisEnabled, common.MemoryCacheEnabled = false, false
	common.SetDatabaseTypes(common.DatabaseType(dialect), common.DatabaseType(dialect))
	ratio_setting.InitRatioSettings()
	common.OptionMap = map[string]string{}
	writer := optionGuardWriters[os.Getenv("OPTION_GUARD_WRITER")]
	if os.Getenv("OPTION_GUARD_HOLD") != "" {
		held := false
		require.NoError(t, db.Callback().Update().After("gorm:update").Register("guard_hold", func(tx *gorm.DB) {
			if !held && slices.Contains(tx.Statement.Vars, any(writer.key)) {
				held = true
				fmt.Println("GUARD=written")
				_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
			}
		}))
	}
	fmt.Println("GUARD=started")
	response := writer.save(t)
	require.Contains(t, response.Body.String(), `"success":true`)
	fmt.Println("GUARD=committed")
}
