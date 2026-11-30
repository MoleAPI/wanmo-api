package service

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/channelprobe"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/alicebob/miniredis/v2"
	"github.com/glebarez/sqlite"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// breakerFixture is a database with channels and abilities, the breaker
// settings of the case, a fake clock and a scripted confirmation probe.
type breakerFixture struct {
	now    int64
	probes atomic.Int32
	// probePasses scripts the confirmation probe; it fails when false.
	probePasses atomic.Bool
}

// useModelBreaker opens a fresh database (SQLite unless TEST_TASK_DB_DIALECT
// names mysql or postgres), no memory cache, Redis on a miniredis server when
// withRedis is set and the in-process fallback otherwise, the breaker on or
// off, and a probe that counts its calls.
func useModelBreaker(t *testing.T, enabled bool, withRedis bool) *breakerFixture {
	t.Helper()
	var driver gorm.Dialector
	dialect := common.DatabaseType(os.Getenv("TEST_TASK_DB_DIALECT"))
	switch dialect {
	case "", common.DatabaseTypeSQLite:
		dialect = common.DatabaseTypeSQLite
		driver = sqlite.Open(filepath.Join(t.TempDir(), "breaker.db") + "?_pragma=busy_timeout(30000)&_txlock=immediate")
	case common.DatabaseTypeMySQL:
		require.NotEmpty(t, os.Getenv("TEST_MYSQL_DSN"))
		driver = mysql.Open(os.Getenv("TEST_MYSQL_DSN"))
	case common.DatabaseTypePostgreSQL:
		require.NotEmpty(t, os.Getenv("TEST_POSTGRES_DSN"))
		driver = postgres.New(postgres.Config{DSN: os.Getenv("TEST_POSTGRES_DSN"), PreferSimpleProtocol: true})
	default:
		t.Fatalf("unsupported test dialect %q", dialect)
	}
	db, err := gorm.Open(driver, &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	if dialect == common.DatabaseTypeSQLite {
		sqlDB.SetMaxOpenConns(1)
	}
	tables := []any{&model.Channel{}, &model.Ability{}, &model.ChannelDiagnostic{}, &model.AuditLog{}}
	require.NoError(t, db.AutoMigrate(tables...))
	for _, table := range []string{"channels", "abilities", "channel_diagnostics", "audit_logs"} {
		require.NoError(t, db.Exec("DELETE FROM "+table).Error)
	}

	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousMain, previousLog := common.MainDatabaseType(), common.LogDatabaseType()
	previousCache, previousRedis, previousRDB := common.MemoryCacheEnabled, common.RedisEnabled, common.RDB
	previousAutoDisable := common.AutomaticDisableChannelEnabled
	monitor := operation_setting.GetMonitorSetting()
	previousMonitor := *monitor
	model.DB, model.LOG_DB = db, db
	common.SetDatabaseTypes(dialect, dialect)
	common.MemoryCacheEnabled = false
	common.AutomaticDisableChannelEnabled = true
	monitor.ModelBreakerEnabled = enabled
	monitor.ChannelStatusNotifyEnabled = false
	monitor.ModelFailureMinRequests = 3
	monitor.ModelFailureMinSamples = 10
	monitor.ModelFailureRate = 0.8
	monitor.ModelReenableProbePasses = 2
	monitor.ModelProbationSeconds = 900
	monitor.ModelProbeBaseSeconds = 300
	monitor.ModelProbeMaxSeconds = 21600
	common.RedisEnabled = false
	if withRedis {
		server := miniredis.RunT(t)
		common.RDB = redis.NewClient(&redis.Options{Addr: server.Addr()})
		common.RedisEnabled = true
	}

	fixture := &breakerFixture{now: 1_800_000_000}
	restoreClock := SetModelBreakerClock(func() int64 { return fixture.now })
	previousProbe := SetModelProbe(func(context.Context, *model.Channel, string) ModelProbeResult {
		fixture.probes.Add(1)
		if fixture.probePasses.Load() {
			return ModelProbeResult{Passed: true}
		}
		return ModelProbeResult{Failure: channelprobe.Failure{StatusCode: http.StatusNotFound, ErrorCode: "model_not_found"}}
	})
	t.Cleanup(func() {
		SetModelProbe(previousProbe)
		restoreClock()
		*monitor = previousMonitor
		if withRedis {
			_ = common.RDB.Close()
		}
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.SetDatabaseTypes(previousMain, previousLog)
		common.MemoryCacheEnabled, common.RedisEnabled, common.RDB = previousCache, previousRedis, previousRDB
		common.AutomaticDisableChannelEnabled = previousAutoDisable
		if dialect != common.DatabaseTypeSQLite {
			assert.NoError(t, db.Migrator().DropTable(tables...))
		}
		assert.NoError(t, sqlDB.Close())
	})
	return fixture
}

// breakerChannel stores an enabled channel with its abilities. Channel ids
// differ per case, so the in-process windows never leak between cases.
var breakerChannelSeq atomic.Int32

func breakerChannel(t *testing.T, models string, baseURL string, autoBan bool) *model.Channel {
	t.Helper()
	ban := 0
	if autoBan {
		ban = 1
	}
	id := 70_000 + int(breakerChannelSeq.Add(1))
	channel := &model.Channel{Id: id, Name: fmt.Sprintf("breaker-%d", id), Type: 1, Key: "sk-breaker", Status: common.ChannelStatusEnabled,
		Models: models, Group: "default", BaseURL: &baseURL, AutoBan: &ban}
	require.NoError(t, model.DB.Create(channel).Error)
	require.NoError(t, channel.AddAbilities(nil))
	return channel
}

func breakerState(t *testing.T, channelID int) (channelprobe.State, int) {
	t.Helper()
	stored, err := model.GetChannelById(channelID, true)
	require.NoError(t, err)
	return channelprobe.StateFromOtherInfo(stored.OtherInfo), stored.Status
}

func breakerAbilities(t *testing.T, channelID int) map[string]bool {
	t.Helper()
	var abilities []model.Ability
	require.NoError(t, model.DB.Where("channel_id = ?", channelID).Find(&abilities).Error)
	enabled := make(map[string]bool)
	for _, ability := range abilities {
		enabled[ability.Model] = ability.Enabled
	}
	return enabled
}

func immediateModelFault(channelID int, modelName, requestID string) ModelFault {
	err := types.NewOpenAIError(fmt.Errorf("The model `%s` does not exist", modelName), types.ErrorCode("model_not_found"), http.StatusNotFound)
	return ModelFault{
		ChannelID: channelID, Model: modelName, RequestID: requestID,
		Decision: ClassifyFault(err, FaultContext{ChannelID: channelID, Model: modelName}),
		Failure:  channelprobe.Failure{StatusCode: http.StatusNotFound, ErrorCode: "model_not_found"},
	}
}

func countedModelFault(channelID int, modelName, requestID string) ModelFault {
	err := types.NewOpenAIError(fmt.Errorf("upstream exploded"), types.ErrorCodeBadResponseStatusCode, http.StatusInternalServerError)
	return ModelFault{
		ChannelID: channelID, Model: modelName, RequestID: requestID,
		Decision: ClassifyFault(err, FaultContext{ChannelID: channelID, Model: modelName}),
		Failure:  channelprobe.Failure{StatusCode: http.StatusInternalServerError},
	}
}

// T3-6 and T3-21: a model_not_found on model-a of a two-model channel pauses
// model-a once the confirmation probe fails too; model-b keeps its ability and
// the channel stays enabled. The Redis and the in-process counters agree.
func TestModelBreakerPausesOnlyTheFailingModel(t *testing.T) {
	for _, withRedis := range []bool{false, true} {
		t.Run(fmt.Sprintf("redis=%t", withRedis), func(t *testing.T) {
			fixture := useModelBreaker(t, true, withRedis)
			channel := breakerChannel(t, "model-a,model-b", "https://a.example", true)
			breakerChannel(t, "model-a", "https://b.example", true)

			fault := immediateModelFault(channel.Id, "model-a", "req-1")
			require.Equal(t, ScopeModel, fault.Decision.Scope)
			outcome := RecordModelFault(context.Background(), fault)

			assert.Equal(t, ModelActionPaused, outcome.Action)
			assert.Equal(t, ModelTriggerImmediate, outcome.Trigger)
			assert.Equal(t, int32(1), fixture.probes.Load(), "one confirmation probe")
			state, status := breakerState(t, channel.Id)
			assert.Equal(t, common.ChannelStatusEnabled, status)
			assert.True(t, state.IsAutoPaused("model-a"))
			assert.False(t, state.IsBlocked("model-b"))
			assert.Equal(t, 1, state.Models["model-a"].Strikes)
			assert.Equal(t, map[string]bool{"model-a": false, "model-b": true}, breakerAbilities(t, channel.Id))

			var audits int64
			require.NoError(t, model.DB.Model(&model.AuditLog{}).Where("action = ?", "channel.model_auto_pause").Count(&audits).Error)
			assert.Equal(t, int64(1), audits)
			var diagnostics []model.ChannelDiagnostic
			require.NoError(t, model.DB.Where("channel_id = ?", channel.Id).Find(&diagnostics).Error)
			require.Len(t, diagnostics, 1)
			assert.Equal(t, model.ChannelDiagnosticScopeModel, diagnostics[0].Scope)
			assert.Equal(t, model.ModelTriggerAutoPause, diagnostics[0].TriggerSource)

			// A paused model takes no further faults into account.
			again := RecordModelFault(context.Background(), immediateModelFault(channel.Id, "model-a", "req-2"))
			assert.Equal(t, ModelActionNone, again.Action)
			assert.Equal(t, int32(1), fixture.probes.Load())
		})
	}
}

// The pause conditions and what keeps a model in rotation: below the
// conditions, a retry of one request, a passing confirmation probe, auto_ban
// off, and observe mode, which probes nothing and only records the suspect.
func TestModelBreakerDecisions(t *testing.T) {
	for _, tc := range []struct {
		name        string
		enabled     bool
		autoBan     bool
		probePasses bool
		faults      func(channelID int) []ModelFault
		want        ModelBreakerAction
		wantProbes  int32
		wantRows    int
	}{
		{
			name: "two different requests stay counted", enabled: true, autoBan: true,
			faults: func(id int) []ModelFault {
				return []ModelFault{countedModelFault(id, "model-a", "r1"), countedModelFault(id, "model-a", "r2")}
			},
			want: ModelActionCounted,
		},
		{
			name: "retries of one request count once", enabled: true, autoBan: true,
			faults: func(id int) []ModelFault {
				return []ModelFault{countedModelFault(id, "model-a", "r1"), countedModelFault(id, "model-a", "r1"), countedModelFault(id, "model-a", "r1")}
			},
			want: ModelActionCounted,
		},
		{
			name: "three different requests in a row pause", enabled: true, autoBan: true,
			faults: func(id int) []ModelFault {
				return []ModelFault{countedModelFault(id, "model-a", "r1"), countedModelFault(id, "model-a", "r2"), countedModelFault(id, "model-a", "r3")}
			},
			want: ModelActionPaused, wantProbes: 1, wantRows: 1,
		},
		{
			name: "a passing confirmation probe keeps the model", enabled: true, autoBan: true, probePasses: true,
			faults: func(id int) []ModelFault { return []ModelFault{immediateModelFault(id, "model-a", "r1")} },
			want:   ModelActionCandidatePass, wantProbes: 1,
		},
		{
			name: "auto_ban off is honoured", enabled: true, autoBan: false,
			faults: func(id int) []ModelFault { return []ModelFault{immediateModelFault(id, "model-a", "r1")} },
			want:   ModelActionIgnored,
		},
		{
			name: "observe mode records the suspect only", enabled: false, autoBan: true,
			faults: func(id int) []ModelFault { return []ModelFault{immediateModelFault(id, "model-a", "r1")} },
			want:   ModelActionObserved, wantRows: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := useModelBreaker(t, tc.enabled, false)
			fixture.probePasses.Store(tc.probePasses)
			channel := breakerChannel(t, "model-a,model-b,model-c", "https://a.example", tc.autoBan)
			breakerChannel(t, "model-a", "https://b.example", true)

			var outcome ModelBreakerOutcome
			for _, fault := range tc.faults(channel.Id) {
				outcome = RecordModelFault(context.Background(), fault)
			}
			assert.Equal(t, tc.want, outcome.Action)
			assert.Equal(t, tc.wantProbes, fixture.probes.Load())
			state, status := breakerState(t, channel.Id)
			assert.Equal(t, common.ChannelStatusEnabled, status)
			assert.Equal(t, tc.want == ModelActionPaused, state.IsAutoPaused("model-a"))
			var rows int64
			require.NoError(t, model.DB.Model(&model.ChannelDiagnostic{}).Where("channel_id = ? AND scope = ?", channel.Id, model.ChannelDiagnosticScopeModel).Count(&rows).Error)
			assert.Equal(t, int64(tc.wantRows), rows)
		})
	}
}

// T3-12: two models of a two-model channel failing three requests each with
// no success pause one after the other, then the channel is disabled with
// channel:all_models_failing and the model pauses are handed to the channel
// recovery.
func TestModelBreakerEscalatesToTheChannel(t *testing.T) {
	useModelBreaker(t, true, false)
	channel := breakerChannel(t, "model-a,model-b", "https://a.example", true)
	breakerChannel(t, "model-a,model-b", "https://b.example", true)

	var outcome ModelBreakerOutcome
	for i := range 3 {
		outcome = RecordModelFault(context.Background(), countedModelFault(channel.Id, "model-a", fmt.Sprintf("a-%d", i)))
	}
	require.Equal(t, ModelActionPaused, outcome.Action)
	_, status := breakerState(t, channel.Id)
	require.Equal(t, common.ChannelStatusEnabled, status, "one failing model is not the channel")

	for i := range 3 {
		outcome = RecordModelFault(context.Background(), countedModelFault(channel.Id, "model-b", fmt.Sprintf("b-%d", i)))
	}
	assert.Equal(t, ModelActionEscalated, outcome.Action)
	state, status := breakerState(t, channel.Id)
	assert.Equal(t, common.ChannelStatusAutoDisabled, status)
	stored, err := model.GetChannelById(channel.Id, true)
	require.NoError(t, err)
	assert.Equal(t, ModelEscalationReason, stored.GetOtherInfo()["status_reason"])
	assert.False(t, state.IsBlocked("model-a"), "the channel recovery owns it now")
	assert.False(t, state.IsBlocked("model-b"))
	assert.Equal(t, map[string]bool{"model-a": false, "model-b": false}, breakerAbilities(t, channel.Id))
}

// T3-13: the last upstream serving a model is only cooled on counted
// failures, unless nothing at all got through.
func TestModelBreakerKeepsTheLastUpstream(t *testing.T) {
	fixture := useModelBreaker(t, true, false)
	channel := breakerChannel(t, "model-a,model-b", "https://a.example", true)
	// The same host is the same upstream: no sibling.
	breakerChannel(t, "model-a", "https://a.example/v2", true)

	var outcome ModelBreakerOutcome
	for i := range 3 {
		outcome = RecordModelFault(context.Background(), countedModelFault(channel.Id, "model-a", fmt.Sprintf("r-%d", i)))
	}
	assert.Equal(t, ModelActionCooled, outcome.Action)
	assert.Equal(t, int32(0), fixture.probes.Load())
	state, _ := breakerState(t, channel.Id)
	assert.False(t, state.IsBlocked("model-a"))

	for i := 3; i < modelDeadFloor; i++ {
		outcome = RecordModelFault(context.Background(), countedModelFault(channel.Id, "model-a", fmt.Sprintf("r-%d", i)))
	}
	assert.Equal(t, ModelActionPaused, outcome.Action, "dead in all but name")
}

// T3-15: one fault during the probation after a recovery pauses the model
// again without a probe, keeps its strikes, and doubles the wait.
func TestModelBreakerProbationRelapse(t *testing.T) {
	fixture := useModelBreaker(t, true, false)
	channel := breakerChannel(t, "model-a,model-b", "https://a.example", true)
	policy := ModelProbePolicy()
	_, err := model.SaveProbeState(channel.Id, model.ProbeStateAutomatic, func(state *channelprobe.State) error {
		state.Pause("model-a", "confirmed", fixture.now-1000, channelprobe.Failure{StatusCode: 500}, policy)
		state.RecordAutoProbe("model-a", true, "pass", fixture.now-600, nil, policy)
		state.RecordAutoProbe("model-a", true, "pass", fixture.now-300, nil, policy)
		return nil
	})
	require.NoError(t, err)
	state, _ := breakerState(t, channel.Id)
	require.True(t, state.InProbation("model-a", fixture.now))
	require.Equal(t, 1, state.Models["model-a"].Strikes)

	outcome := RecordModelFault(context.Background(), countedModelFault(channel.Id, "model-a", "relapse"))
	assert.Equal(t, ModelActionPaused, outcome.Action)
	assert.Equal(t, ModelTriggerProbation, outcome.Trigger)
	assert.Equal(t, int32(0), fixture.probes.Load())
	state, _ = breakerState(t, channel.Id)
	paused := state.Models["model-a"]
	assert.True(t, paused.AutoPaused)
	assert.Equal(t, 2, paused.Strikes)
	assert.InDelta(t, 600, paused.NextProbeAt-fixture.now, 60, "600s ±10%")
}
