package channelprobe

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// noJitter is the default policy with the jitter fixed, so waits are exact.
func noJitter() Policy {
	policy := DefaultPolicy()
	policy.Jitter = nil
	return policy
}

func TestProbeStateRoundTripPreservesOtherChannelMetadata(t *testing.T) {
	state := State{Models: map[string]ModelState{
		"model-a": {Status: StatusDegraded, AutoPaused: true, Strikes: 2, ManualDisabled: true, ManualReason: "vendor recall", Rev: 4},
	}}
	raw, err := StateIntoOtherInfo(`{"status_reason":"upstream timeout","status_time":1700000000}`, state)
	require.NoError(t, err)

	var other map[string]any
	require.NoError(t, common.UnmarshalJsonStr(raw, &other))
	assert.Equal(t, "upstream timeout", other["status_reason"])
	assert.EqualValues(t, 1700000000, other["status_time"])
	assert.Equal(t, state, StateFromOtherInfo(raw))
}

// T3-19: other_info written by moleapi, which knows none of the new fields,
// reads as the same state, and writing it back adds no empty new keys.
func TestProbeStateReadsMoleapiFormat(t *testing.T) {
	const moleapi = `{"status_reason":"manual","channel_probe":{"models":{"model-a":{"status":"degraded","auto_paused":true,"pause_reason":"confirmed model failure","paused_at":10,"next_probe_at":310,"last_failure":{"occurred_at":10,"status_code":404,"error_code":"model_not_found","requests":3}}}}}`

	state := StateFromOtherInfo(moleapi)
	model := state.Models["model-a"]
	assert.True(t, model.AutoPaused)
	assert.True(t, state.IsBlocked("model-a"))
	assert.Equal(t, int64(310), model.NextProbeAt)
	assert.Equal(t, Failure{OccurredAt: 10, StatusCode: 404, ErrorCode: "model_not_found", Requests: 3}, *model.LastFailure)
	assert.Zero(t, model.Strikes)
	assert.Zero(t, model.Rev)

	raw, err := StateIntoOtherInfo(moleapi, state)
	require.NoError(t, err)
	assert.JSONEq(t, moleapi, raw)
}

func TestStateFromOtherInfoWithoutProbeState(t *testing.T) {
	for _, raw := range []string{"", "   ", `{"status_reason":"x"}`, `not json channel_probe`} {
		state := StateFromOtherInfo(raw)
		assert.Empty(t, state.Models, raw)
		assert.False(t, state.IsBlocked("model-a"), raw)
	}
}

func TestBackoffSeconds(t *testing.T) {
	policy := Policy{ProbeBaseSeconds: 300, ProbeMaxSeconds: 21600}
	for _, tc := range []struct {
		strikes int
		want    int64
	}{
		{strikes: 0, want: 300},
		{strikes: 1, want: 300},
		{strikes: 2, want: 600},
		{strikes: 3, want: 1200},
		{strikes: 7, want: 19200},
		{strikes: 8, want: 21600},
		{strikes: 64, want: 21600},
	} {
		assert.Equal(t, tc.want, policy.BackoffSeconds(tc.strikes), "strikes=%d", tc.strikes)
	}

	for _, tc := range []struct {
		jitter float64
		want   int64
	}{
		{jitter: -1, want: 540},
		{jitter: 1, want: 660},
		{jitter: 0.5, want: 630},
		{jitter: 5, want: 660},
	} {
		policy.Jitter = func() float64 { return tc.jitter }
		assert.Equal(t, tc.want, policy.BackoffSeconds(2), "jitter=%v", tc.jitter)
	}

	defaults := noJitter()
	assert.Equal(t, int64(300), defaults.BackoffSeconds(1))
	assert.Equal(t, int64(21600), defaults.BackoffSeconds(10))
	assert.Equal(t, 2, defaults.ReenablePasses)
	assert.Equal(t, int64(900), defaults.ProbationSeconds)
}

// T3-14 / T3-15: two passing probes recover a paused model into probation;
// one failure in probation pauses it again with the strike kept, so the wait
// doubles; a clean probation clears the strikes.
func TestPauseRecoveryProbationFlow(t *testing.T) {
	policy := noJitter()
	state := State{}
	failure := Failure{OccurredAt: 1000, StatusCode: 404, ErrorCode: "model_not_found", Requests: 3}

	paused := state.Pause("model-a", "confirmed model failure", 1000, failure, policy)
	assert.Equal(t, StatusDegraded, paused.Status)
	assert.True(t, state.IsBlocked("model-a"))
	assert.Equal(t, 1, paused.Strikes)
	assert.Equal(t, int64(1300), paused.NextProbeAt)

	first := state.RecordAutoProbe("model-a", true, OutcomePass, 1300, nil, policy)
	assert.False(t, first.Recovered)
	assert.True(t, first.State.AutoPaused)
	assert.Equal(t, 1, first.State.PassStreak)
	assert.Equal(t, int64(1600), first.State.NextProbeAt)

	second := state.RecordAutoProbe("model-a", true, OutcomePass, 1600, nil, policy)
	assert.True(t, second.Recovered)
	assert.False(t, state.IsBlocked("model-a"))
	assert.Equal(t, StatusRecovering, second.State.Status)
	assert.Equal(t, int64(2500), second.State.ProbationUntil)
	assert.Equal(t, 1, second.State.Strikes)
	assert.Zero(t, second.State.PassStreak)
	assert.Equal(t, failure, *second.State.LastFailure)
	assert.True(t, state.InProbation("model-a", 2000))

	relapse := state.Pause("model-a", "failure in probation", 2000, Failure{OccurredAt: 2000, StatusCode: 500}, policy)
	assert.Equal(t, 2, relapse.Strikes)
	assert.Equal(t, int64(2600), relapse.NextProbeAt)
	assert.Zero(t, relapse.ProbationUntil)

	failed := state.RecordAutoProbe("model-a", false, ProbeResultFailed, 2600, &Failure{OccurredAt: 2600, StatusCode: 500}, policy)
	assert.False(t, failed.Recovered)
	assert.Equal(t, 3, failed.State.Strikes)
	assert.Equal(t, int64(2600+1200), failed.State.NextProbeAt)

	state.RecordAutoProbe("model-a", true, OutcomePass, 3800, nil, policy)
	recovered := state.RecordAutoProbe("model-a", true, OutcomePass, 4100, nil, policy)
	require.True(t, recovered.Recovered)
	assert.False(t, state.SettleProbation("model-a", 4999))
	assert.True(t, state.SettleProbation("model-a", 5000))
	settled := state.Models["model-a"]
	assert.Equal(t, StatusHealthy, settled.Status)
	assert.Zero(t, settled.Strikes)
	assert.Zero(t, settled.ProbationUntil)
}

// A passing probe with a zero probation recovers straight to healthy.
func TestRecoveryWithoutProbation(t *testing.T) {
	policy := Policy{ProbeBaseSeconds: 30, ReenablePasses: 1}
	state := State{}
	state.Pause("model-a", "confirmed model failure", 10, Failure{OccurredAt: 10}, policy)
	change := state.RecordAutoProbe("model-a", true, OutcomePass, 40, nil, policy)
	assert.True(t, change.Recovered)
	assert.Equal(t, StatusHealthy, change.State.Status)
	assert.Zero(t, change.State.Strikes)
	assert.Zero(t, change.State.ProbationUntil)
}

// T3-16 (R3): no automatic transition touches a manually disabled model, and
// ManualEnable is its only way out.
func TestManualDisableOutranksAutomaticTransitions(t *testing.T) {
	policy := noJitter()
	state := State{}
	state.Pause("model-a", "confirmed model failure", 10, Failure{OccurredAt: 10}, policy)
	disabled := state.ManualDisable("model-a", "vendor recall", 42, 20)
	assert.Equal(t, StatusManualDisabled, disabled.Status)
	assert.True(t, state.IsBlocked("model-a"))
	assert.False(t, state.InProbation("model-a", 20))

	before := state.Models["model-a"]
	assert.Equal(t, before, state.Pause("model-a", "again", 30, Failure{OccurredAt: 30}, policy))
	for range 3 {
		change := state.RecordAutoProbe("model-a", true, OutcomePass, 40, nil, policy)
		assert.False(t, change.Recovered)
		assert.Equal(t, before, change.State)
	}
	assert.Equal(t, before, state.RecoverNow("model-a", 50))
	assert.False(t, state.SettleProbation("model-a", 60))
	assert.Equal(t, before, state.Models["model-a"])
	assert.True(t, state.IsBlocked("model-a"))

	enabled := state.ManualEnable("model-a", 42, 70)
	assert.False(t, state.IsBlocked("model-a"))
	assert.Equal(t, StatusHealthy, enabled.Status)
	assert.False(t, enabled.AutoPaused)
	assert.Empty(t, enabled.ManualReason)
	assert.Zero(t, enabled.Strikes)
	assert.Zero(t, enabled.NextProbeAt)
	assert.Greater(t, enabled.Rev, before.Rev)
}

// Every change moves Rev forward, so a probe that read one revision can tell
// the state changed before it writes back.
func TestEveryTransitionAdvancesRev(t *testing.T) {
	policy := noJitter()
	state := State{}
	var revs []int64
	revs = append(revs, state.Pause("model-a", "r", 1, Failure{}, policy).Rev)
	revs = append(revs, state.RecordAutoProbe("model-a", false, ProbeResultFailed, 2, nil, policy).State.Rev)
	revs = append(revs, state.RecoverNow("model-a", 3).Rev)
	revs = append(revs, state.ManualDisable("model-a", "r", 1, 4).Rev)
	revs = append(revs, state.ManualEnable("model-a", 1, 5).Rev)
	assert.Equal(t, []int64{1, 2, 3, 4, 5}, revs)
	assert.Zero(t, state.Models["model-b"].Rev)
}
