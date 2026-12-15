package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/channelprobe"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/go-fuego/fuego"
)

// Model health of a channel: the probes that bring paused models back, and
// the admin routes that show and change model state. Ported from moleapi
// origin/dev (controller/channel_model_health.go) and extended with backoff,
// a pass streak, probation, manual disables and a passive mode for models no
// cheap probe can reach.

// Probe modes of a model.
const (
	// modelProbeModeAuto: the scheduled probe brings the model back.
	modelProbeModeAuto = "auto"
	// modelProbeModePassive: a paid image or video model. No automatic probe
	// calls the upstream; it stays paused until an operator retests or
	// enables it.
	modelProbeModePassive = "passive_recovery"
)

// modelProbeMode follows the cost rules of the scheduled channel test
// (pickAutoTestModel): text and embedding models are cheap to probe, and on
// a free channel any model is.
func modelProbeMode(channel *model.Channel, modelName string) string {
	if !isNonTextModel(modelName) || isEmbeddingModel(modelName) || isFreeChannel(channel) {
		return modelProbeModeAuto
	}
	return modelProbeModePassive
}

// testModelAvailability sends one low-cost request for the model, the same
// probe the scheduled channel test sends. A variable so that tests can put an
// upstream stub behind it.
var testModelAvailability = func(ctx context.Context, channel *model.Channel, testUserID int, modelName string) testResult {
	return testChannel(ctx, channel, testUserID, modelName, "", shouldUseStreamForAutomaticChannelTest(channel))
}

// modelProbeVerdict reads a probe result: passed, failed with the upstream's
// answer, or inconclusive because the probe never reached the upstream.
func modelProbeVerdict(result testResult, now int64) (passed bool, conclusive bool, failure channelprobe.Failure) {
	if result.localErr == nil && result.newAPIError == nil {
		return true, true, channelprobe.Failure{}
	}
	if result.newAPIError == nil || service.RelayErrorSource(result.newAPIError) == "local" {
		return false, false, channelprobe.Failure{}
	}
	return false, true, channelprobe.Failure{
		OccurredAt: now,
		StatusCode: result.newAPIError.StatusCode,
		ErrorCode:  string(result.newAPIError.GetErrorCode()),
		ErrorType:  string(result.newAPIError.GetErrorType()),
		Requests:   1,
	}
}

func init() {
	service.SetModelProbe(probeModelForBreaker)
}

// probeModelForBreaker is the confirmation probe of the model breaker.
func probeModelForBreaker(ctx context.Context, channel *model.Channel, modelName string) service.ModelProbeResult {
	if modelProbeMode(channel, modelName) == modelProbeModePassive {
		return service.ModelProbeResult{Passive: true}
	}
	testUserID, err := resolveChannelTestUserID(nil)
	if err != nil {
		common.SysError("model-breaker: no user to probe with: " + err.Error())
		return service.ModelProbeResult{Passive: true}
	}
	passed, conclusive, failure := modelProbeVerdict(testModelAvailability(ctx, channel, testUserID, modelName), service.ModelBreakerNow())
	if !conclusive {
		return service.ModelProbeResult{Passive: true}
	}
	return service.ModelProbeResult{Passed: passed, Failure: failure}
}

var lastModelHealthRun atomic.Int64

// modelHealthChecksDue reports whether ModelHealthCheckMinutes passed since
// the last run of the paused model probe, and claims the run when they did.
// Thirty seconds of slack keep a check interval equal to the test cycle from
// skipping every other cycle.
func modelHealthChecksDue(now int64) bool {
	minutes := max(operation_setting.GetMonitorSetting().ModelHealthCheckMinutes, 1)
	last := lastModelHealthRun.Load()
	if last > 0 && now-last < int64(minutes)*60-30 {
		return false
	}
	return lastModelHealthRun.CompareAndSwap(last, now)
}

// pausedModelProbe is one paused model due for its probe.
type pausedModelProbe struct {
	channel *model.Channel
	model   string
	rev     int64
	dueAt   int64
}

// runModelAutoHealthChecks probes the paused models whose NextProbeAt has
// come, earliest first and at most ModelProbeBudgetPerCycle of them, and
// settles the recovered models whose probation passed. It runs on the master
// node only. A channel that is not enabled is skipped (a manual disable
// outranks everything, and an automatic one recovers as a channel), and so is
// a manually disabled model. Paid image and video models are never probed.
func runModelAutoHealthChecks(ctx context.Context, channels []*model.Channel, testUserID int) channelTestSummary {
	summary := channelTestSummary{}
	if !common.IsMasterNode {
		return summary
	}
	m := operation_setting.GetMonitorSetting()
	now := service.ModelBreakerNow()
	due := make([]pausedModelProbe, 0)
	settle := make(map[int][]string)
	for _, channel := range channels {
		if channel == nil || channel.Status != common.ChannelStatusEnabled {
			continue
		}
		state := channelprobe.StateFromOtherInfo(channel.OtherInfo)
		if len(state.Models) == 0 {
			continue
		}
		declared := channel.GetModels()
		for modelName, modelState := range state.Models {
			if modelState.ManualDisabled || !slices.Contains(declared, modelName) {
				continue
			}
			if !modelState.AutoPaused {
				if modelState.ProbationUntil > 0 && modelState.ProbationUntil <= now {
					settle[channel.Id] = append(settle[channel.Id], modelName)
				}
				continue
			}
			if modelState.NextProbeAt > now {
				continue
			}
			if modelProbeMode(channel, modelName) == modelProbeModePassive {
				summary.ModelPassive++
				continue
			}
			due = append(due, pausedModelProbe{channel: channel, model: modelName, rev: modelState.Rev, dueAt: modelState.NextProbeAt})
		}
	}
	for channelID, models := range settle {
		_, err := model.SaveProbeState(channelID, model.ProbeStateAutomatic, func(state *channelprobe.State) error {
			for _, modelName := range models {
				if state.SettleProbation(modelName, now) {
					summary.ModelSettled++
				}
			}
			return nil
		})
		if err != nil && !errors.Is(err, model.ErrProbeStateDiscarded) {
			common.SysError(fmt.Sprintf("model-health: failed to settle probation on channel #%d: %v", channelID, err))
		}
	}
	slices.SortFunc(due, func(a, b pausedModelProbe) int {
		if a.dueAt != b.dueAt {
			return int(a.dueAt - b.dueAt)
		}
		if a.channel.Id != b.channel.Id {
			return a.channel.Id - b.channel.Id
		}
		return strings.Compare(a.model, b.model)
	})
	due = due[:min(len(due), max(m.ModelProbeBudgetPerCycle, 0))]
	if len(due) == 0 {
		return summary
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, channelTestConcurrency(m.ChannelTestConcurrency))
	for _, item := range due {
		if ctx.Err() != nil {
			break
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			tested, recovered := probePausedModel(ctx, item, testUserID, now)
			mu.Lock()
			defer mu.Unlock()
			if tested {
				summary.ModelTested++
			}
			if recovered {
				summary.ModelRecovered++
			}
		})
	}
	wg.Wait()
	return summary
}

// probePausedModel probes one paused model and writes the result back only
// while the model is as it was when it was picked: still paused, on the same
// revision, not manually disabled, on a channel that is not manually
// disabled (SaveProbeState). Otherwise the result is dropped.
func probePausedModel(ctx context.Context, item pausedModelProbe, testUserID int, now int64) (tested bool, recovered bool) {
	result := testModelAvailability(ctx, item.channel, testUserID, item.model)
	if ctx.Err() != nil {
		return false, false
	}
	passed, conclusive, failure := modelProbeVerdict(result, now)
	if !conclusive {
		return false, false
	}
	label := "pass"
	var failurePtr *channelprobe.Failure
	if !passed {
		label = channelprobe.ProbeResultFailed
		failurePtr = &failure
	}
	_, err := model.SaveProbeState(item.channel.Id, model.ProbeStateAutomatic, func(state *channelprobe.State) error {
		recovered = false
		current := state.Models[item.model]
		if current.ManualDisabled || !current.AutoPaused || current.Rev != item.rev {
			return nil
		}
		recovered = state.RecordAutoProbe(item.model, passed, label, now, failurePtr, service.ModelProbePolicy()).Recovered
		return nil
	})
	if err != nil {
		if !errors.Is(err, model.ErrProbeStateDiscarded) {
			common.SysError(fmt.Sprintf("model-health: failed to save probe of channel #%d model %s: %v", item.channel.Id, item.model, err))
		}
		return true, false
	}
	if recovered {
		service.ResetModelFailures(item.channel.Id, item.model)
		common.SysLog(fmt.Sprintf("model-health: model %s on channel #%d (%s) recovered", item.model, item.channel.Id, item.channel.Name))
		service.RecordModelBreakerAudit("channel.model_auto_recover", item.channel, item.model, nil)
		model.RecordModelDiagnostic(item.channel, item.model, model.ModelTriggerAutoRecover, "", 0, "")
		service.NotifyModelState(item.channel, item.model, false, "")
	}
	return true, recovered
}

// ChannelModelDailyHealth is one day of traffic of a model on a channel.
type ChannelModelDailyHealth struct {
	Date          string  `json:"date"`
	Requests      int64   `json:"requests"`
	Failures      int64   `json:"failures"`
	FailureRate   float64 `json:"failure_rate"`
	LastFailureAt int64   `json:"last_failure_at,omitempty"`
}

// ChannelModelHealth is the health of one declared model of a channel.
type ChannelModelHealth struct {
	Model          string                    `json:"model"`
	Status         string                    `json:"status"`
	AutoPaused     bool                      `json:"auto_paused"`
	ManualDisabled bool                      `json:"manual_disabled"`
	ManualReason   string                    `json:"manual_reason,omitempty"`
	PauseReason    string                    `json:"pause_reason,omitempty"`
	PausedAt       int64                     `json:"paused_at,omitempty"`
	NextProbeAt    int64                     `json:"next_probe_at,omitempty"`
	Strikes        int                       `json:"strikes"`
	PassStreak     int                       `json:"pass_streak"`
	ProbationUntil int64                     `json:"probation_until"`
	ProbeMode      string                    `json:"probe_mode"`
	LastFailure    *channelprobe.Failure     `json:"last_failure,omitempty"`
	Today          ChannelModelDailyHealth   `json:"today"`
	Days           []ChannelModelDailyHealth `json:"days"`
}

// ChannelModelHealthData is the body of GET /api/channel/:id/model-health.
type ChannelModelHealthData struct {
	ChannelID        int                  `json:"channel_id"`
	ChannelStatus    int                  `json:"channel_status"`
	HistoryAvailable bool                 `json:"history_available"`
	Models           []ChannelModelHealth `json:"models"`
}

// GetChannelModelHealth shows the state of every declared model of the
// channel with seven days of request and failure counts.
func GetChannelModelHealth(c fuego.ContextNoBody) (*dto.Response[ChannelModelHealthData], error) {
	channelID, err := c.PathParamIntErr("id")
	if err != nil || channelID <= 0 {
		return dto.Fail[ChannelModelHealthData]("Invalid parameters")
	}
	channel, err := model.GetChannelById(channelID, true)
	if err != nil {
		return dto.Fail[ChannelModelHealthData]("Channel not found")
	}
	state := channelprobe.StateFromOtherInfo(channel.OtherInfo)
	data := ChannelModelHealthData{ChannelID: channel.Id, ChannelStatus: channel.Status, Models: make([]ChannelModelHealth, 0)}
	for _, modelName := range channel.GetModels() {
		if modelName == "" || slices.ContainsFunc(data.Models, func(item ChannelModelHealth) bool { return item.Model == modelName }) {
			continue
		}
		modelState := state.Models[modelName]
		status := modelState.Status
		if status == "" || status == channelprobe.StatusPending {
			status = channelprobe.StatusHealthy
		}
		data.Models = append(data.Models, ChannelModelHealth{
			Model:          modelName,
			Status:         status,
			AutoPaused:     modelState.AutoPaused,
			ManualDisabled: modelState.ManualDisabled,
			ManualReason:   modelState.ManualReason,
			PauseReason:    modelState.PauseReason,
			PausedAt:       modelState.PausedAt,
			NextProbeAt:    modelState.NextProbeAt,
			Strikes:        modelState.Strikes,
			PassStreak:     modelState.PassStreak,
			ProbationUntil: modelState.ProbationUntil,
			ProbeMode:      modelProbeMode(channel, modelName),
			LastFailure:    modelState.LastFailure,
			Days:           make([]ChannelModelDailyHealth, 0, 7),
		})
	}
	data.HistoryAvailable = model.LOG_DB != nil
	if !data.HistoryAvailable || len(data.Models) == 0 {
		return dto.Ok(data)
	}
	now := time.Unix(service.ModelBreakerNow(), 0)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	for dayOffset := range 7 {
		start := today.AddDate(0, 0, -dayOffset)
		counts, err := model.GetChannelModelLogCounts(c.Context(), channel.Id, start.Unix(), start.AddDate(0, 0, 1).Unix())
		if err != nil {
			return dto.Fail[ChannelModelHealthData](err.Error())
		}
		for index := range data.Models {
			day := ChannelModelDailyHealth{Date: start.Format("2006-01-02")}
			for _, count := range counts {
				if count.ModelName != data.Models[index].Model {
					continue
				}
				day.Requests += count.Count
				if count.Type == model.LogTypeError {
					day.Failures += count.Count
					day.LastFailureAt = max(day.LastFailureAt, count.LastAt)
				}
			}
			if day.Requests > 0 {
				day.FailureRate = float64(day.Failures) / float64(day.Requests)
			}
			data.Models[index].Days = append(data.Models[index].Days, day)
			if dayOffset == 0 {
				data.Models[index].Today = day
			}
		}
	}
	return dto.Ok(data)
}

// ChannelModelRequest names one declared model of a channel.
type ChannelModelRequest struct {
	Model string `json:"model"`
}

// declaredChannelModel loads the channel of the request path and checks that
// it declares modelName.
func declaredChannelModel(c fuego.ContextWithBody[ChannelModelRequest]) (*model.Channel, string, string) {
	channelID, err := c.PathParamIntErr("id")
	if err != nil || channelID <= 0 {
		return nil, "", "Invalid parameters"
	}
	request, err := c.Body()
	if err != nil {
		return nil, "", "Invalid parameters"
	}
	modelName := strings.TrimSpace(request.Model)
	channel, err := model.GetChannelById(channelID, true)
	if err != nil {
		return nil, "", "Channel not found"
	}
	if modelName == "" || !slices.Contains(channel.GetModels(), modelName) {
		return nil, "", "Model is not configured on this channel"
	}
	return channel, modelName, ""
}

// errModelStateMoved reports a retest whose model changed while it ran.
var errModelStateMoved = errors.New("model state changed during the retest")

// RetestChannelModel probes one model now and writes the result back: a pass
// recovers a paused model at once (the operator vouched for it), a failure
// pauses the model or adds a strike. It never touches a manual disable, and
// a result whose model changed while the probe ran is dropped (CAS on Rev).
func RetestChannelModel(c fuego.ContextWithBody[ChannelModelRequest]) (*dto.Response[channelprobe.ModelState], error) {
	channel, modelName, problem := declaredChannelModel(c)
	if problem != "" {
		return dto.Fail[channelprobe.ModelState](problem)
	}
	ginCtx := dto.GinCtx(c)
	testUserID, err := resolveChannelTestUserID(ginCtx)
	if err != nil {
		return dto.Fail[channelprobe.ModelState](err.Error())
	}
	before := channelprobe.StateFromOtherInfo(channel.OtherInfo).Models[modelName]
	result := testModelAvailability(c.Context(), channel, testUserID, modelName)
	now := service.ModelBreakerNow()
	passed, conclusive, failure := modelProbeVerdict(result, now)
	if !conclusive {
		message := "Model test could not reach the upstream"
		if result.localErr != nil {
			message = result.localErr.Error()
		}
		return dto.Fail[channelprobe.ModelState](message)
	}
	var after channelprobe.ModelState
	recovered := false
	saved, err := model.SaveProbeState(channel.Id, model.ProbeStateManual, func(state *channelprobe.State) error {
		current := state.Models[modelName]
		if current.Rev != before.Rev {
			return errModelStateMoved
		}
		switch {
		case current.ManualDisabled:
			// Recorded nowhere: only manual_enable leaves a manual disable.
		case passed:
			recovered = current.AutoPaused
			after = state.RecoverNow(modelName, now)
		case current.AutoPaused:
			after = state.RecordAutoProbe(modelName, false, "manual_failed", now, &failure, service.ModelProbePolicy()).State
		default:
			after = state.Pause(modelName, "Manual retest failed", now, failure, service.ModelProbePolicy())
		}
		return nil
	})
	if errors.Is(err, errModelStateMoved) {
		return dto.Fail[channelprobe.ModelState]("Model state changed during the retest; reload and try again")
	}
	if err != nil {
		return dto.Fail[channelprobe.ModelState](err.Error())
	}
	if after.Status == "" {
		after = saved.Models[modelName]
	}
	if recovered {
		service.ResetModelFailures(channel.Id, modelName)
		service.NotifyModelState(channel, modelName, false, "")
	}
	recordManageAudit(ginCtx, "channel.model_manual_retest", map[string]any{
		"id": channel.Id, "name": channel.Name, "model": modelName, "success": passed, "status": after.Status,
	})
	model.RecordModelDiagnostic(channel, modelName, model.ModelTriggerManualRetest, fmt.Sprintf("manual retest passed=%t", passed), failure.StatusCode, failure.ErrorCode)
	return dto.Ok(after)
}

// ChannelModelStatusRequest is the body of POST /api/channel/:id/model/status.
type ChannelModelStatusRequest struct {
	Model  string `json:"model"`
	Action string `json:"action"`
	Reason string `json:"reason,omitempty"`
}

// Actions of POST /api/channel/:id/model/status and their audit actions.
var channelModelStatusActions = map[string]string{
	"manual_disable": "channel.model_manual_disable",
	"manual_enable":  "channel.model_manual_enable",
	"clear_auto":     "channel.model_clear_auto",
}

// SetChannelModelStatus applies an operator's decision to one model:
// manual_disable takes it out of rotation until manual_enable, the only way
// back, which also clears the automatic state; clear_auto drops a pause and
// its strikes and leaves a manual disable in place.
func SetChannelModelStatus(c fuego.ContextWithBody[ChannelModelStatusRequest]) (*dto.Response[channelprobe.ModelState], error) {
	channelID, err := c.PathParamIntErr("id")
	if err != nil || channelID <= 0 {
		return dto.Fail[channelprobe.ModelState]("Invalid parameters")
	}
	request, err := c.Body()
	if err != nil {
		return dto.Fail[channelprobe.ModelState]("Invalid parameters")
	}
	auditAction, ok := channelModelStatusActions[request.Action]
	if !ok {
		return dto.Fail[channelprobe.ModelState]("Invalid parameters")
	}
	reason := strings.TrimSpace(request.Reason)
	if len([]rune(reason)) > 200 {
		return dto.Fail[channelprobe.ModelState]("Reason must be at most 200 characters")
	}
	modelName := strings.TrimSpace(request.Model)
	channel, err := model.GetChannelById(channelID, true)
	if err != nil {
		return dto.Fail[channelprobe.ModelState]("Channel not found")
	}
	if modelName == "" || !slices.Contains(channel.GetModels(), modelName) {
		return dto.Fail[channelprobe.ModelState]("Model is not configured on this channel")
	}
	ginCtx := dto.GinCtx(c)
	operator := ginCtx.GetInt("id")
	now := service.ModelBreakerNow()
	var after channelprobe.ModelState
	_, err = model.SaveProbeState(channel.Id, model.ProbeStateManual, func(state *channelprobe.State) error {
		switch request.Action {
		case "manual_disable":
			after = state.ManualDisable(modelName, reason, operator, now)
		case "manual_enable":
			after = state.ManualEnable(modelName, operator, now)
		default:
			after = state.ClearAuto(modelName)
		}
		return nil
	})
	if err != nil {
		return dto.Fail[channelprobe.ModelState](err.Error())
	}
	if request.Action != "manual_disable" {
		service.ResetModelFailures(channel.Id, modelName)
	}
	recordManageAudit(ginCtx, auditAction, map[string]any{
		"id": channel.Id, "name": channel.Name, "model": modelName, "reason": reason, "status": after.Status,
	})
	trigger := map[string]string{
		"manual_disable": model.ModelTriggerManualDisable,
		"manual_enable":  model.ModelTriggerManualEnable,
		"clear_auto":     model.ModelTriggerClearAuto,
	}[request.Action]
	model.RecordModelDiagnostic(channel, modelName, trigger, reason, 0, "")
	return dto.Ok(after)
}

// ChannelHealthSummaryParams are the query parameters of
// GET /api/channel/health/summary.
type ChannelHealthSummaryParams struct {
	TagPrefix string `query:"tag_prefix" description:"Only channels whose tag starts with this prefix"`
	Page      int    `query:"page"       description:"Page number (1-based)"`
	PageSize  int    `query:"page_size"  description:"Items per page, at most 100"`
}

// ChannelModelCounts counts the declared models of a channel by state.
type ChannelModelCounts struct {
	Total          int `json:"total"`
	AutoPaused     int `json:"auto_paused"`
	ManualDisabled int `json:"manual_disabled"`
}

// ChannelHealthSummaryItem is one channel of the health summary.
type ChannelHealthSummaryItem struct {
	ChannelID     int                `json:"channel_id"`
	Name          string             `json:"name"`
	Tag           string             `json:"tag"`
	Status        int                `json:"status"`
	StatusReason  string             `json:"status_reason"`
	StatusTrigger string             `json:"status_trigger"`
	Models        ChannelModelCounts `json:"models"`
}

// ChannelHealthSummaryData is the body of GET /api/channel/health/summary.
type ChannelHealthSummaryData struct {
	Items    []ChannelHealthSummaryItem `json:"items"`
	Total    int64                      `json:"total"`
	Page     int                        `json:"page"`
	PageSize int                        `json:"page_size"`
}

const channelHealthSummaryMaxPageSize = 100

// GetChannelHealthSummary lists channels with their status and model state
// counts, for IMS to collect.
func GetChannelHealthSummary(c fuego.ContextWithParams[ChannelHealthSummaryParams]) (*dto.Response[ChannelHealthSummaryData], error) {
	params, _ := dto.ParseParams[ChannelHealthSummaryParams](c)
	page := max(params.Page, 1)
	pageSize := params.PageSize
	if pageSize <= 0 {
		pageSize = 20
	}
	if pageSize > channelHealthSummaryMaxPageSize {
		return dto.Fail[ChannelHealthSummaryData](fmt.Sprintf("page_size must be at most %d", channelHealthSummaryMaxPageSize))
	}
	channels, total, err := model.ListChannelsByTagPrefix(strings.TrimSpace(params.TagPrefix), (page-1)*pageSize, pageSize)
	if err != nil {
		return dto.Fail[ChannelHealthSummaryData](err.Error())
	}
	ids := make([]int, 0, len(channels))
	for _, channel := range channels {
		ids = append(ids, channel.Id)
	}
	triggers, err := model.LatestTransitionTriggers(ids)
	if err != nil {
		return dto.Fail[ChannelHealthSummaryData](err.Error())
	}
	data := ChannelHealthSummaryData{Items: make([]ChannelHealthSummaryItem, 0, len(channels)), Total: total, Page: page, PageSize: pageSize}
	for _, channel := range channels {
		state := channelprobe.StateFromOtherInfo(channel.OtherInfo)
		reason, _ := channel.GetOtherInfo()["status_reason"].(string)
		item := ChannelHealthSummaryItem{
			ChannelID:     channel.Id,
			Name:          channel.Name,
			Tag:           channel.GetTag(),
			Status:        channel.Status,
			StatusReason:  reason,
			StatusTrigger: triggers[channel.Id],
		}
		for _, modelName := range channel.GetModels() {
			item.Models.Total++
			modelState := state.Models[modelName]
			if modelState.AutoPaused {
				item.Models.AutoPaused++
			}
			if modelState.ManualDisabled {
				item.Models.ManualDisabled++
			}
		}
		data.Items = append(data.Items, item)
	}
	return dto.Ok(data)
}
