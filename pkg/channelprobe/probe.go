// Package channelprobe holds the per-model health state of a channel, stored
// under other_info.channel_probe. Ported from moleapi origin/dev
// (pkg/channelprobe/probe.go) and extended with exponential probe backoff,
// a run of passing probes before recovery, a probation period, and a manual
// disable that no automatic transition may override. Every added field is
// omitempty, so JSON written by the moleapi version reads unchanged.
package channelprobe

import (
	"math"
	"math/rand/v2"
	"strings"

	"github.com/QuantumNous/new-api/common"
)

const (
	ModeHi = "hi"

	StatusPending        = "pending"
	StatusHealthy        = "healthy"
	StatusSuspect        = "suspect"
	StatusDegraded       = "degraded"
	StatusRecovering     = "recovering"
	StatusManualDisabled = "manual_disabled"

	OutcomePass = "pass"

	ProbeResultFailed     = "failed"
	ProbeResultManualPass = "manual_pass"
)

type Evaluation struct {
	Mode    string `json:"mode"`
	Outcome string `json:"outcome"`
}

func (e Evaluation) Passed() bool { return e.Outcome == OutcomePass }

type ModelState struct {
	Status          string   `json:"status"`
	AutoPaused      bool     `json:"auto_paused,omitempty"`
	PauseReason     string   `json:"pause_reason,omitempty"`
	PausedAt        int64    `json:"paused_at,omitempty"`
	NextProbeAt     int64    `json:"next_probe_at,omitempty"`
	LastAutoProbeAt int64    `json:"last_auto_probe_at,omitempty"`
	LastProbeResult string   `json:"last_probe_result,omitempty"`
	LastRecoveredAt int64    `json:"last_recovered_at,omitempty"`
	LastFailure     *Failure `json:"last_failure,omitempty"`
	// Strikes counts pauses in a row and sets the backoff exponent. It
	// survives recovery until the probation period passes without a failure.
	Strikes int `json:"strikes,omitempty"`
	// PassStreak counts passing probes in a row while paused.
	PassStreak int `json:"pass_streak,omitempty"`
	// ProbationUntil ends the period after a recovery in which one failure
	// pauses the model again.
	ProbationUntil int64 `json:"probation_until,omitempty"`
	// ManualDisabled is set by an operator and outranks every automatic
	// state: only ManualEnable clears it.
	ManualDisabled bool   `json:"manual_disabled,omitempty"`
	ManualReason   string `json:"manual_reason,omitempty"`
	ManualBy       int    `json:"manual_by,omitempty"`
	ManualAt       int64  `json:"manual_at,omitempty"`
	// Rev grows with every change, so a probe started on one revision can
	// tell that the state moved on before it writes its result back.
	Rev int64 `json:"rev,omitempty"`
}

type Failure struct {
	OccurredAt int64  `json:"occurred_at"`
	StatusCode int    `json:"status_code,omitempty"`
	ErrorType  string `json:"error_type,omitempty"`
	ErrorCode  string `json:"error_code,omitempty"`
	Requests   int    `json:"requests,omitempty"`
}

type State struct {
	Models map[string]ModelState `json:"models,omitempty"`
}

type StateChange struct {
	Recovered bool
	State     ModelState
}

// Policy is how a paused model is probed and brought back.
type Policy struct {
	// ProbeBaseSeconds is the wait before the probe after the first pause;
	// each further strike doubles it up to ProbeMaxSeconds.
	ProbeBaseSeconds int64
	ProbeMaxSeconds  int64
	// ReenablePasses is the run of passing probes that recovers a model.
	ReenablePasses int
	// ProbationSeconds follow a recovery; a failure in them pauses again
	// without resetting Strikes. Zero recovers straight to healthy.
	ProbationSeconds int64
	// Jitter returns a value in [-1, 1] that spreads each backoff by up to
	// ±10%. Nil applies none.
	Jitter func() float64
}

// DefaultPolicy is 5 minutes doubling to 6 hours, two passing probes, and 15
// minutes of probation, with random jitter.
func DefaultPolicy() Policy {
	return Policy{
		ProbeBaseSeconds: 300,
		ProbeMaxSeconds:  21600,
		ReenablePasses:   2,
		ProbationSeconds: 900,
		Jitter:           func() float64 { return rand.Float64()*2 - 1 },
	}
}

// BackoffSeconds is min(base * 2^(strikes-1), max), spread by ±10% jitter.
func (p Policy) BackoffSeconds(strikes int) int64 {
	strikes = max(strikes, 1)
	delay := float64(p.ProbeBaseSeconds) * math.Pow(2, float64(strikes-1))
	if p.ProbeMaxSeconds > 0 {
		delay = min(delay, float64(p.ProbeMaxSeconds))
	}
	if p.Jitter != nil {
		delay *= 1 + 0.1*max(-1, min(1, p.Jitter()))
	}
	return max(int64(math.Round(delay)), 1)
}

func StateFromOtherInfo(raw string) State {
	state := State{}
	if !strings.Contains(raw, "channel_probe") {
		return state
	}
	other := make(map[string]any)
	if err := common.UnmarshalJsonStr(raw, &other); err != nil {
		return state
	}
	encoded, err := common.Marshal(other["channel_probe"])
	if err != nil {
		return state
	}
	_ = common.Unmarshal(encoded, &state)
	return state
}

func StateIntoOtherInfo(raw string, state State) (string, error) {
	other := make(map[string]any)
	if strings.TrimSpace(raw) != "" {
		if err := common.UnmarshalJsonStr(raw, &other); err != nil {
			return "", err
		}
	}
	other["channel_probe"] = state
	encoded, err := common.Marshal(other)
	return string(encoded), err
}

func (s *State) IsAutoPaused(model string) bool {
	return s.Models != nil && s.Models[model].AutoPaused
}

// IsBlocked reports a model that must not be routed: paused automatically or
// disabled by an operator.
func (s *State) IsBlocked(model string) bool {
	if s.Models == nil {
		return false
	}
	state := s.Models[model]
	return state.AutoPaused || state.ManualDisabled
}

// InProbation reports a recovered model still inside its probation period.
func (s *State) InProbation(model string, now int64) bool {
	if s.Models == nil {
		return false
	}
	state := s.Models[model]
	return !state.AutoPaused && !state.ManualDisabled && state.ProbationUntil > now
}

// Pause takes a model out of rotation after a confirmed failure, including a
// failure during probation. Each pause adds a strike and schedules the next
// probe after the backoff for it. A manually disabled model is left as is.
func (s *State) Pause(model string, reason string, now int64, failure Failure, policy Policy) ModelState {
	state := s.modelState(model)
	if state.ManualDisabled {
		return state
	}
	state.Status = StatusDegraded
	state.AutoPaused = true
	state.PauseReason = reason
	state.PausedAt = now
	state.Strikes++
	state.PassStreak = 0
	state.ProbationUntil = 0
	state.NextProbeAt = now + policy.BackoffSeconds(state.Strikes)
	state.LastAutoProbeAt = now
	state.LastProbeResult = ProbeResultFailed
	state.LastFailure = &failure
	return s.setModelState(model, state)
}

// RecordAutoProbe records a scheduled probe. While paused, a pass extends the
// pass streak and recovers the model once it reaches policy.ReenablePasses,
// entering probation; a failure resets the streak, adds a strike and doubles
// the wait. A manually disabled model is left as is.
func (s *State) RecordAutoProbe(model string, passed bool, result string, now int64, failure *Failure, policy Policy) StateChange {
	state := s.modelState(model)
	if state.ManualDisabled {
		return StateChange{State: state}
	}
	wasPaused := state.AutoPaused
	state.LastAutoProbeAt = now
	state.LastProbeResult = result
	if failure != nil {
		state.LastFailure = failure
	}
	switch {
	case !wasPaused:
		if passed && state.Status != StatusRecovering {
			state.Status = StatusHealthy
		}
	case passed:
		state.PassStreak++
		if state.PassStreak < max(policy.ReenablePasses, 1) {
			state.NextProbeAt = now + policy.BackoffSeconds(1)
			break
		}
		state.AutoPaused = false
		state.PauseReason = ""
		state.PausedAt = 0
		state.NextProbeAt = 0
		state.PassStreak = 0
		state.LastRecoveredAt = now
		if policy.ProbationSeconds > 0 {
			state.Status = StatusRecovering
			state.ProbationUntil = now + policy.ProbationSeconds
		} else {
			state.Status = StatusHealthy
			state.Strikes = 0
		}
	default:
		state.Status = StatusDegraded
		state.PassStreak = 0
		state.Strikes++
		state.NextProbeAt = now + policy.BackoffSeconds(state.Strikes)
	}
	state = s.setModelState(model, state)
	return StateChange{Recovered: wasPaused && !state.AutoPaused, State: state}
}

// SettleProbation makes a model that passed its probation without a failure
// healthy again and clears its strikes. It reports whether it did.
func (s *State) SettleProbation(model string, now int64) bool {
	state := s.modelState(model)
	if state.AutoPaused || state.ManualDisabled || state.ProbationUntil == 0 || state.ProbationUntil > now {
		return false
	}
	state.Status = StatusHealthy
	state.ProbationUntil = 0
	state.Strikes = 0
	s.setModelState(model, state)
	return true
}

// RecoverNow brings a paused model back after an operator's retest passed.
// The operator vouched for it, so no probation follows and strikes clear. A
// manually disabled model is left as is: ManualEnable is its only way out.
func (s *State) RecoverNow(model string, now int64) ModelState {
	state := s.modelState(model)
	if state.ManualDisabled {
		return state
	}
	state.Status = StatusHealthy
	state.AutoPaused = false
	state.PauseReason = ""
	state.PausedAt = 0
	state.NextProbeAt = 0
	state.Strikes = 0
	state.PassStreak = 0
	state.ProbationUntil = 0
	state.LastAutoProbeAt = now
	state.LastProbeResult = ProbeResultManualPass
	state.LastRecoveredAt = now
	return s.setModelState(model, state)
}

// ManualDisable takes a model out of rotation by an operator's decision. The
// automatic fields stay for the record; IsBlocked holds until ManualEnable.
func (s *State) ManualDisable(model string, reason string, by int, now int64) ModelState {
	state := s.modelState(model)
	state.Status = StatusManualDisabled
	state.ManualDisabled = true
	state.ManualReason = reason
	state.ManualBy = by
	state.ManualAt = now
	return s.setModelState(model, state)
}

// ManualEnable is the only way out of a manual disable. It clears the manual
// and the automatic state alike, so the model is healthy with no strikes.
func (s *State) ManualEnable(model string, by int, now int64) ModelState {
	state := s.modelState(model)
	state.Status = StatusHealthy
	state.ManualDisabled = false
	state.ManualReason = ""
	state.ManualBy = by
	state.ManualAt = now
	state.AutoPaused = false
	state.PauseReason = ""
	state.PausedAt = 0
	state.NextProbeAt = 0
	state.Strikes = 0
	state.PassStreak = 0
	state.ProbationUntil = 0
	return s.setModelState(model, state)
}

// ClearAuto drops the automatic state of a model: the pause, its strikes,
// the probe schedule and any probation. A manual disable stays as it is, so
// a manually disabled model stays blocked.
func (s *State) ClearAuto(model string) ModelState {
	state := s.modelState(model)
	if !state.ManualDisabled {
		state.Status = StatusHealthy
	}
	state.AutoPaused = false
	state.PauseReason = ""
	state.PausedAt = 0
	state.NextProbeAt = 0
	state.Strikes = 0
	state.PassStreak = 0
	state.ProbationUntil = 0
	return s.setModelState(model, state)
}

func (s *State) modelState(model string) ModelState {
	if s.Models == nil {
		s.Models = make(map[string]ModelState)
	}
	state := s.Models[model]
	if state.Status == "" {
		state.Status = StatusPending
	}
	return state
}

// setModelState stores a changed model state under the next revision and
// returns it as stored.
func (s *State) setModelState(model string, state ModelState) ModelState {
	if s.Models == nil {
		s.Models = make(map[string]ModelState)
	}
	state.Rev = s.Models[model].Rev + 1
	s.Models[model] = state
	return state
}
