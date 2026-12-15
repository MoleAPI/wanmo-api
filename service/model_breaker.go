package service

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/channelprobe"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/go-redis/redis/v8"
)

// The model breaker takes one model of a channel out of rotation instead of
// the whole channel (ported from moleapi origin/dev controller/
// channel_model_health.go and extended). A model-scope fault (ClassifyFault)
// is counted per (channel, model) over a 15 minute window; once a pause
// condition holds, one confirmation probe decides, so a fault on the user's
// side never pauses a model. Several models of one channel failing together
// is a channel fault: the channel is disabled and its model pauses cleared,
// leaving recovery to the channel probe.
//
// Counters live in Redis for the swarm, with an in-process fallback, like the
// channel windows. A model that met a pause condition and was not paused
// (observe mode, last upstream, waiting for confirmation) is SUSPECT: it lives
// only in these counters and counts toward escalation until it succeeds.
const (
	modelBreakerWindow = 15 * time.Minute
	// One confirmation probe per (channel, model) in this long, so a burst of
	// failures costs one upstream call.
	modelConfirmCooldown = 5 * time.Minute
	// A last upstream with this many failures and no success in the window is
	// dead in all but name and is paused anyway.
	modelDeadFloor = 30
	// ModelEscalationReason is the status reason of a channel disabled
	// because several of its models failed together.
	ModelEscalationReason = "channel:all_models_failing"
)

// ModelBreakerAction is what RecordModelFault did with one fault.
type ModelBreakerAction string

const (
	// ModelActionNone: no model, the channel is gone or not enabled, or the
	// model is already out of rotation.
	ModelActionNone ModelBreakerAction = "none"
	// ModelActionCounted: in the window, below every pause condition.
	ModelActionCounted ModelBreakerAction = "counted"
	// ModelActionObserved: a pause condition held while the breaker only
	// observes (model_breaker_enabled off).
	ModelActionObserved ModelBreakerAction = "observed"
	// ModelActionIgnored: a pause condition held on a channel with auto_ban off.
	ModelActionIgnored ModelBreakerAction = "ignored"
	// ModelActionCooled: the last upstream serving the model, not dead: it
	// stays in rotation and only the lane cooldown applies.
	ModelActionCooled ModelBreakerAction = "cooled"
	// ModelActionConfirming: another confirmation probe ran inside the cooldown.
	ModelActionConfirming ModelBreakerAction = "confirming"
	// ModelActionUnconfirmed: no cheap probe exists for the model (a paid
	// image or video model) and the fault is not deterministic.
	ModelActionUnconfirmed ModelBreakerAction = "unconfirmed"
	// ModelActionCandidatePass: the confirmation probe passed; not paused.
	ModelActionCandidatePass ModelBreakerAction = "candidate_pass"
	// ModelActionPaused: the model is out of rotation until its probes pass.
	ModelActionPaused ModelBreakerAction = "paused"
	// ModelActionEscalated: several models failed together and the channel
	// was disabled.
	ModelActionEscalated ModelBreakerAction = "escalated"
)

// Pause triggers, in the order RecordModelFault checks them.
const (
	ModelTriggerProbation = "probation"
	ModelTriggerImmediate = "immediate"
	ModelTriggerStreak    = "streak"
	ModelTriggerRate      = "rate"
)

// ModelFault is one model-scope relay failure.
type ModelFault struct {
	ChannelID int
	Model     string
	// RequestID tells retries of one request apart from different requests.
	RequestID string
	Decision  FaultDecision
	Failure   channelprobe.Failure
}

// ModelBreakerOutcome is the result of RecordModelFault.
type ModelBreakerOutcome struct {
	Action  ModelBreakerAction
	Trigger string
	State   channelprobe.ModelState
}

// ModelProbeResult is the answer of one model probe.
type ModelProbeResult struct {
	Passed bool
	// Passive: the model has no cheap probe (a paid image or video model);
	// the upstream was not called.
	Passive bool
	Failure channelprobe.Failure
}

// ModelProbe sends one low-cost request for modelName to the channel. The
// controller registers the real one (SetModelProbe); it must not change any
// state itself.
type ModelProbe func(ctx context.Context, channel *model.Channel, modelName string) ModelProbeResult

var (
	modelProbeMu sync.RWMutex
	modelProbe   ModelProbe

	modelClockMu sync.RWMutex
	modelClock   = func() int64 { return time.Now().Unix() }

	modelFailCounts   sync.Map // key -> emptyResponseWindow, fallback when Redis is unavailable
	modelOkCounts     sync.Map // key -> emptyResponseWindow, fallback when Redis is unavailable
	modelStreaks      sync.Map // key -> *modelStreakWindow, fallback when Redis is unavailable
	modelSuspects     sync.Map // channel id -> *modelSuspectSet, fallback when Redis is unavailable
	modelBreakerLocks sync.Map // key -> int64 expiry, fallback when Redis is unavailable
)

// SetModelProbe registers the probe the breaker confirms faults with and
// returns the one it replaces.
func SetModelProbe(probe ModelProbe) ModelProbe {
	modelProbeMu.Lock()
	defer modelProbeMu.Unlock()
	previous := modelProbe
	modelProbe = probe
	return previous
}

// RunModelProbe probes one model with the registered probe. Without one, no
// model can be confirmed and the result is passive.
func RunModelProbe(ctx context.Context, channel *model.Channel, modelName string) ModelProbeResult {
	modelProbeMu.RLock()
	probe := modelProbe
	modelProbeMu.RUnlock()
	if probe == nil || channel == nil {
		return ModelProbeResult{Passive: true}
	}
	return probe(ctx, channel, modelName)
}

// ModelBreakerNow is the clock of the model breaker and its probes, in unix
// seconds.
func ModelBreakerNow() int64 {
	modelClockMu.RLock()
	defer modelClockMu.RUnlock()
	return modelClock()
}

// SetModelBreakerClock replaces the clock, for tests, and returns a function
// that restores the previous one.
func SetModelBreakerClock(now func() int64) func() {
	modelClockMu.Lock()
	previous := modelClock
	modelClock = now
	modelClockMu.Unlock()
	return func() {
		modelClockMu.Lock()
		modelClock = previous
		modelClockMu.Unlock()
	}
}

// ModelProbePolicy is the backoff, recovery and probation policy of paused
// models, from the monitor settings.
func ModelProbePolicy() channelprobe.Policy {
	m := operation_setting.GetMonitorSetting()
	policy := channelprobe.DefaultPolicy()
	if m.ModelProbeBaseSeconds > 0 {
		policy.ProbeBaseSeconds = int64(m.ModelProbeBaseSeconds)
	}
	if m.ModelProbeMaxSeconds > 0 {
		policy.ProbeMaxSeconds = int64(max(m.ModelProbeMaxSeconds, m.ModelProbeBaseSeconds))
	}
	if m.ModelReenableProbePasses > 0 {
		policy.ReenablePasses = m.ModelReenableProbePasses
	}
	policy.ProbationSeconds = int64(max(m.ModelProbationSeconds, 0))
	return policy
}

func modelKeyHash(modelName string) string {
	sum := sha1.Sum([]byte(modelName))
	return hex.EncodeToString(sum[:])[:12]
}

func modelFailKey(channelID int, modelName string) string {
	return fmt.Sprintf("model_fail:%d:%s", channelID, modelKeyHash(modelName))
}

func modelOkKey(channelID int, modelName string) string {
	return fmt.Sprintf("model_ok:%d:%s", channelID, modelKeyHash(modelName))
}

func modelStreakKey(channelID int, modelName string) string {
	return fmt.Sprintf("model_streak:%d:%s", channelID, modelKeyHash(modelName))
}

func modelSuspectKey(channelID int) string {
	return fmt.Sprintf("model_suspect:%d", channelID)
}

func modelConfirmKey(channelID int, modelName string) string {
	return fmt.Sprintf("model_confirm:%d:%s", channelID, modelKeyHash(modelName))
}

// modelStreakWindow holds the different requests that failed in a row.
type modelStreakWindow struct {
	mu    sync.Mutex
	ids   map[string]struct{}
	start time.Time
}

// addModelStreak records a failed request of the model and returns how many
// different requests failed since its last success. A request with no id
// counts on its own.
func addModelStreak(channelID int, modelName, requestID string) int {
	if requestID == "" {
		requestID = common.NewRequestId()
	}
	key := modelStreakKey(channelID, modelName)
	if common.RedisEnabled {
		ctx := context.Background()
		var card *redis.IntCmd
		_, err := common.RDB.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
			pipe.SAdd(ctx, key, requestID)
			pipe.ExpireNX(ctx, key, modelBreakerWindow)
			card = pipe.SCard(ctx, key)
			return nil
		})
		if err == nil {
			return int(card.Val())
		}
		common.SysError("model streak Redis update failed: " + err.Error())
	}
	now := time.Now()
	value, _ := modelStreaks.LoadOrStore(key, &modelStreakWindow{ids: map[string]struct{}{}, start: now})
	window := value.(*modelStreakWindow)
	window.mu.Lock()
	defer window.mu.Unlock()
	if now.Sub(window.start) >= modelBreakerWindow {
		window.ids, window.start = map[string]struct{}{}, now
	}
	window.ids[requestID] = struct{}{}
	return len(window.ids)
}

// modelSuspectSet is the in-process set of suspect models of one channel,
// each with the time it was marked.
type modelSuspectSet struct {
	mu     sync.Mutex
	models map[string]int64
}

func markModelSuspect(channelID int, modelName string, now int64) {
	if common.RedisEnabled {
		ctx := context.Background()
		key := modelSuspectKey(channelID)
		_, err := common.RDB.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
			pipe.ZAdd(ctx, key, &redis.Z{Score: float64(now), Member: modelName})
			pipe.Expire(ctx, key, modelBreakerWindow)
			return nil
		})
		if err == nil {
			return
		}
		common.SysError("model suspect Redis update failed: " + err.Error())
	}
	value, _ := modelSuspects.LoadOrStore(channelID, &modelSuspectSet{models: map[string]int64{}})
	set := value.(*modelSuspectSet)
	set.mu.Lock()
	set.models[modelName] = now
	set.mu.Unlock()
}

// suspectModels lists the models of the channel marked suspect inside the
// window and not cleared by a success since.
func suspectModels(channelID int, now int64) []string {
	since := now - int64(modelBreakerWindow/time.Second)
	if common.RedisEnabled {
		models, err := common.RDB.ZRangeByScore(context.Background(), modelSuspectKey(channelID), &redis.ZRangeBy{
			Min: fmt.Sprintf("%d", since), Max: "+inf",
		}).Result()
		if err == nil {
			return models
		}
		common.SysError("model suspect Redis read failed: " + err.Error())
	}
	value, ok := modelSuspects.Load(channelID)
	if !ok {
		return nil
	}
	set := value.(*modelSuspectSet)
	set.mu.Lock()
	defer set.mu.Unlock()
	models := make([]string, 0, len(set.models))
	for modelName, at := range set.models {
		if at >= since {
			models = append(models, modelName)
		}
	}
	return models
}

// ResetModelFailures forgets the failure run of a model: its streak and its
// suspect mark. The window counts stay, they measure the rate.
func ResetModelFailures(channelID int, modelName string) {
	if common.RedisEnabled {
		ctx := context.Background()
		_, err := common.RDB.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
			pipe.Del(ctx, modelStreakKey(channelID, modelName))
			pipe.ZRem(ctx, modelSuspectKey(channelID), modelName)
			return nil
		})
		if err != nil {
			common.SysError("model failure reset Redis failed: " + err.Error())
		}
	}
	modelStreaks.Delete(modelStreakKey(channelID, modelName))
	if value, ok := modelSuspects.Load(channelID); ok {
		set := value.(*modelSuspectSet)
		set.mu.Lock()
		delete(set.models, modelName)
		set.mu.Unlock()
	}
}

// acquireModelLock takes a lock that expires by itself after ttl and reports
// whether it was free.
func acquireModelLock(key string, ttl time.Duration) bool {
	if common.RedisEnabled {
		ok, err := common.RDB.SetNX(context.Background(), key, "1", ttl).Result()
		if err == nil {
			return ok
		}
		common.SysError("model breaker lock Redis failed: " + err.Error())
	}
	now := ModelBreakerNow()
	expiry := now + int64(ttl/time.Second)
	for {
		previous, loaded := modelBreakerLocks.LoadOrStore(key, expiry)
		if !loaded {
			return true
		}
		if previous.(int64) > now {
			return false
		}
		if modelBreakerLocks.CompareAndSwap(key, previous, expiry) {
			return true
		}
	}
}

// RecordModelSuccess counts a served request of the model and ends its
// failure run. Called on every relay success, so it is one Redis round trip.
func RecordModelSuccess(channelID int, modelName string) {
	modelName = strings.TrimSpace(modelName)
	if channelID <= 0 || modelName == "" {
		return
	}
	if common.RedisEnabled {
		ctx := context.Background()
		okKey := modelOkKey(channelID, modelName)
		_, err := common.RDB.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
			pipe.Incr(ctx, okKey)
			pipe.ExpireNX(ctx, okKey, modelBreakerWindow)
			pipe.Del(ctx, modelStreakKey(channelID, modelName))
			pipe.ZRem(ctx, modelSuspectKey(channelID), modelName)
			return nil
		})
		if err == nil {
			return
		}
		common.SysError("model success Redis update failed: " + err.Error())
	}
	key := modelOkKey(channelID, modelName)
	bumpWindowCounterFor(key, &modelOkCounts, key, modelBreakerWindow)
	ResetModelFailures(channelID, modelName)
}

// ModelFailureWindow returns the failures and successes of the model on the
// channel in the current window.
func ModelFailureWindow(channelID int, modelName string) (failures int, successes int) {
	failKey, okKey := modelFailKey(channelID, modelName), modelOkKey(channelID, modelName)
	return readWindowCounterFor(failKey, &modelFailCounts, failKey, modelBreakerWindow),
		readWindowCounterFor(okKey, &modelOkCounts, okKey, modelBreakerWindow)
}

// RecordModelFault counts one model-scope fault and, once a pause condition
// holds, confirms it with a probe and pauses the model, then escalates to the
// channel when enough of its models fail together. The conditions are, in
// order: any fault during the probation after a recovery (no probe); an
// immediate fault such as model_not_found; ModelFailureMinRequests different
// requests failing in a row; a failure rate of ModelFailureRate over at least
// ModelFailureMinSamples requests in the window.
//
// It may probe the upstream, so the relay calls it off the request path.
func RecordModelFault(ctx context.Context, fault ModelFault) ModelBreakerOutcome {
	modelName := strings.TrimSpace(fault.Model)
	if fault.ChannelID <= 0 || modelName == "" {
		return ModelBreakerOutcome{Action: ModelActionNone}
	}
	channel, err := model.CacheGetChannel(fault.ChannelID)
	if err != nil || channel == nil || channel.Status != common.ChannelStatusEnabled {
		return ModelBreakerOutcome{Action: ModelActionNone}
	}
	now := ModelBreakerNow()
	m := operation_setting.GetMonitorSetting()
	failKey := modelFailKey(channel.Id, modelName)
	failures := bumpWindowCounterFor(failKey, &modelFailCounts, failKey, modelBreakerWindow)
	okKey := modelOkKey(channel.Id, modelName)
	successes := readWindowCounterFor(okKey, &modelOkCounts, okKey, modelBreakerWindow)
	streak := addModelStreak(channel.Id, modelName, fault.RequestID)

	state := channelprobe.StateFromOtherInfo(channel.OtherInfo)
	if state.IsBlocked(modelName) {
		return ModelBreakerOutcome{Action: ModelActionNone, State: state.Models[modelName]}
	}
	trigger := ""
	minSamples := max(m.ModelFailureMinSamples, 1)
	switch {
	case state.InProbation(modelName, now):
		trigger = ModelTriggerProbation
	case fault.Decision.Immediate:
		trigger = ModelTriggerImmediate
	case streak >= max(m.ModelFailureMinRequests, 1):
		trigger = ModelTriggerStreak
	case failures >= minSamples && m.ModelFailureRate > 0 && float64(failures)/float64(failures+successes) >= m.ModelFailureRate:
		trigger = ModelTriggerRate
	}
	if trigger == "" {
		return ModelBreakerOutcome{Action: ModelActionCounted}
	}
	markModelSuspect(channel.Id, modelName, now)

	failure := fault.Failure
	if failure.OccurredAt == 0 {
		failure.OccurredAt = now
	}
	failure.Requests = streak
	outcome := breakModel(ctx, channel, modelName, trigger, fault.Decision, failure, failures, successes, now)
	outcome.Trigger = trigger
	if escalateModelFailures(channel.Id, modelName, now) {
		outcome.Action = ModelActionEscalated
	}
	return outcome
}

// breakModel decides what a model that met a pause condition gets: an
// observation, nothing on an auto_ban 0 channel, only the cooldown as the
// last upstream, a confirmation probe, or the pause.
func breakModel(ctx context.Context, channel *model.Channel, modelName, trigger string, decision FaultDecision, failure channelprobe.Failure, failures, successes int, now int64) ModelBreakerOutcome {
	m := operation_setting.GetMonitorSetting()
	reason := fmt.Sprintf("%s (trigger: %s)", decision.Reason, trigger)
	if !m.ModelBreakerEnabled {
		// One row per (channel, model) per cooldown, not one per failure.
		if acquireModelLock(modelConfirmKey(channel.Id, modelName)+":observe", modelConfirmCooldown) {
			common.SysLog(fmt.Sprintf("model-breaker(observe): channel #%d (%s) model %s would pause: %s fail=%d ok=%d",
				channel.Id, channel.Name, modelName, reason, failures, successes))
			model.RecordModelDiagnostic(channel, modelName, model.ModelTriggerSuspect, reason, failure.StatusCode, failure.ErrorCode)
		}
		return ModelBreakerOutcome{Action: ModelActionObserved}
	}
	// A model pause honours auto_ban 0 (moleapi filters on GetAutoBan too).
	if !channel.GetAutoBan() {
		return ModelBreakerOutcome{Action: ModelActionIgnored}
	}
	// Never pause the last upstream serving the model on a counted verdict:
	// the model errors either way, and in rotation it serves again the moment
	// the upstream recovers. Unless nothing at all got through.
	if trigger != ModelTriggerProbation && trigger != ModelTriggerImmediate &&
		!HasEnabledSiblingUpstream(modelName, channel.Id, channel.GetBaseURL()) &&
		(failures < modelDeadFloor || successes > 0) {
		return ModelBreakerOutcome{Action: ModelActionCooled}
	}
	if trigger != ModelTriggerProbation {
		if !acquireModelLock(modelConfirmKey(channel.Id, modelName), modelConfirmCooldown) {
			return ModelBreakerOutcome{Action: ModelActionConfirming}
		}
		result := RunModelProbe(ctx, channel, modelName)
		switch {
		case result.Passive && trigger != ModelTriggerImmediate:
			return ModelBreakerOutcome{Action: ModelActionUnconfirmed}
		case result.Passive:
			// A deterministic fault on a model no probe may call: paused on
			// the upstream's own word, as the scheduled test cannot do better.
		case result.Passed:
			saved, err := model.SaveProbeState(channel.Id, model.ProbeStateAutomatic, func(state *channelprobe.State) error {
				state.RecordAutoProbe(modelName, true, "candidate_pass", now, nil, ModelProbePolicy())
				return nil
			})
			if err != nil && !errors.Is(err, model.ErrProbeStateDiscarded) {
				common.SysError(fmt.Sprintf("model-breaker: failed to save candidate pass: channel #%d model %s: %v", channel.Id, modelName, err))
			}
			ResetModelFailures(channel.Id, modelName)
			return ModelBreakerOutcome{Action: ModelActionCandidatePass, State: saved.Models[modelName]}
		default:
			if result.Failure.StatusCode != 0 || result.Failure.ErrorCode != "" {
				requests := failure.Requests
				failure = result.Failure
				failure.Requests = requests
				if failure.OccurredAt == 0 {
					failure.OccurredAt = now
				}
			}
		}
	}
	state, paused, err := pauseModel(channel.Id, modelName, reason, failure, now)
	if err != nil || !paused {
		return ModelBreakerOutcome{Action: ModelActionNone, State: state}
	}
	ResetModelFailures(channel.Id, modelName)
	// Still counts toward escalation as a paused model.
	markModelSuspect(channel.Id, modelName, now)
	common.SysLog(fmt.Sprintf("model-breaker: paused model %s on channel #%d (%s): %s strikes=%d next_probe_at=%d",
		modelName, channel.Id, channel.Name, reason, state.Strikes, state.NextProbeAt))
	RecordModelBreakerAudit("channel.model_auto_pause", channel, modelName, map[string]any{"reason": reason, "strikes": state.Strikes})
	model.RecordModelDiagnostic(channel, modelName, model.ModelTriggerAutoPause, reason, failure.StatusCode, failure.ErrorCode)
	NotifyModelState(channel, modelName, true, reason)
	return ModelBreakerOutcome{Action: ModelActionPaused, State: state}
}

// pauseModel pauses a model that is not blocked already.
func pauseModel(channelID int, modelName, reason string, failure channelprobe.Failure, now int64) (channelprobe.ModelState, bool, error) {
	paused := false
	var pausedState channelprobe.ModelState
	saved, err := model.SaveProbeState(channelID, model.ProbeStateAutomatic, func(state *channelprobe.State) error {
		paused = false
		if state.IsBlocked(modelName) {
			return nil
		}
		pausedState = state.Pause(modelName, reason, now, failure, ModelProbePolicy())
		paused = true
		return nil
	})
	if err != nil {
		if !errors.Is(err, model.ErrProbeStateDiscarded) {
			common.SysError(fmt.Sprintf("model-breaker: failed to pause channel #%d model %s: %v", channelID, modelName, err))
		}
		return channelprobe.ModelState{}, false, err
	}
	if !paused {
		return saved.Models[modelName], false, nil
	}
	return pausedState, true, nil
}

// escalateModelFailures disables the channel when at least
// max(2, ceil(declared/2)) of its declared models are paused or suspect inside
// the window with no success among them, and clears the model pauses so the
// channel recovery alone brings it back. It reports whether it did.
func escalateModelFailures(channelID int, modelName string, now int64) bool {
	channel, err := model.CacheGetChannel(channelID)
	if err != nil || channel == nil || channel.Status != common.ChannelStatusEnabled {
		return false
	}
	declared := make(map[string]bool)
	for _, name := range channel.GetModels() {
		if name = strings.TrimSpace(name); name != "" {
			declared[name] = true
		}
	}
	need := max(2, int(math.Ceil(0.5*float64(len(declared)))))
	failing := make(map[string]bool)
	for _, name := range suspectModels(channelID, now) {
		if declared[name] {
			failing[name] = true
		}
	}
	since := now - int64(modelBreakerWindow/time.Second)
	state := channelprobe.StateFromOtherInfo(channel.OtherInfo)
	for name, modelState := range state.Models {
		if declared[name] && modelState.AutoPaused && modelState.PausedAt >= since {
			failing[name] = true
		}
	}
	if len(failing) < need {
		return false
	}
	m := operation_setting.GetMonitorSetting()
	if !m.ModelBreakerEnabled {
		if acquireModelLock(fmt.Sprintf("model_escalate:%d:observe", channelID), modelConfirmCooldown) {
			common.SysLog(fmt.Sprintf("model-breaker(observe): channel #%d (%s) would be disabled, %d of %d models failing", channelID, channel.Name, len(failing), len(declared)))
			model.RecordModelDiagnostic(channel, modelName, model.ModelTriggerEscalated, ModelEscalationReason, 0, "")
		}
		return false
	}
	if !channel.GetAutoBan() {
		return false
	}
	DisableChannel(*types.NewChannelError(channel.Id, channel.Type, channel.Name, channel.ChannelInfo.IsMultiKey, "", true), ModelEscalationReason,
		model.WithChannelStatusTrigger(model.ChannelStatusTriggerLiveRequest),
		model.WithChannelStatusModel(modelName))
	stored, err := model.GetChannelById(channelID, true)
	if err != nil || stored.Status != common.ChannelStatusAutoDisabled {
		// A manual disable won the race, or the write failed: nothing of
		// ours to hand over to the channel recovery.
		return false
	}
	if _, err := model.SaveProbeState(channelID, model.ProbeStateAutomatic, func(state *channelprobe.State) error {
		for name, modelState := range state.Models {
			if modelState.AutoPaused {
				state.ClearAuto(name)
			}
		}
		return nil
	}); err != nil && !errors.Is(err, model.ErrProbeStateDiscarded) {
		common.SysError(fmt.Sprintf("model-breaker: failed to clear model pauses of escalated channel #%d: %v", channelID, err))
	}
	for name := range failing {
		ResetModelFailures(channelID, name)
	}
	common.SysLog(fmt.Sprintf("model-breaker: disabled channel #%d (%s), %d of %d models failing together", channelID, channel.Name, len(failing), len(declared)))
	RecordModelBreakerAudit("channel.model_escalated_channel_disable", stored, modelName, map[string]any{"failing_models": len(failing), "declared_models": len(declared)})
	model.RecordModelDiagnostic(stored, modelName, model.ModelTriggerEscalated, ModelEscalationReason, 0, "")
	return true
}

// RecordModelBreakerAudit writes the audit row of an automatic model state
// change. It carries the channel and model only, never request content.
func RecordModelBreakerAudit(action string, channel *model.Channel, modelName string, extra map[string]any) {
	if channel == nil {
		return
	}
	params := model.AuditFields{"channel_id": channel.Id, "channel_name": channel.Name, "model": modelName}
	for key, value := range extra {
		params[key] = value
	}
	model.RecordAuditLog(nil, model.AuditLog{
		ActorRole:  common.RoleRootUser,
		AuthMethod: "system",
		Category:   model.AuditCategoryOperation,
		Action:     action,
		Content:    fmt.Sprintf("%s: model %s of channel %s (ID: %d)", action, modelName, channel.Name, channel.Id),
		Success:    true,
		Other:      model.AuditOther{Op: &model.AuditOperation{Action: action, Params: params}},
	})
}

// NotifyModelState tells the channel watchers that a model paused or
// recovered, once per state per (channel, model) notify window.
func NotifyModelState(channel *model.Channel, modelName string, paused bool, reason string) {
	if channel == nil || !operation_setting.GetMonitorSetting().ChannelStatusNotifyEnabled {
		return
	}
	state := "recovered"
	subjectKey, contentKey := i18n.MsgChannelModelRecoveredSubject, i18n.MsgChannelModelRecoveredContent
	if paused {
		state = "paused"
		subjectKey, contentKey = i18n.MsgChannelModelPausedSubject, i18n.MsgChannelModelPausedContent
	}
	params := map[string]any{"Name": channel.Name, "Id": channel.Id, "Model": modelName, "Reason": reason}
	notifyType := fmt.Sprintf("%s_model_%d_%s_%s", dto.NotifyTypeChannelUpdate, channel.Id, modelKeyHash(modelName), state)
	NotifyChannelWatchers(notifyType, func(lang string) (string, string) {
		return i18n.Translate(lang, subjectKey, params), i18n.Translate(lang, contentKey, params)
	})
}
