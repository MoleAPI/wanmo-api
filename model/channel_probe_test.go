package model

import (
	"context"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/channelprobe"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newProbeChannel stores an enabled channel serving model-a and model-b in
// two groups, with its abilities, and loads the routing cache.
func newProbeChannel(t *testing.T, otherInfo string) *Channel {
	t.Helper()
	tag := "probe-tag"
	channel := &Channel{Name: "probe", Key: "k", Status: common.ChannelStatusEnabled, Models: "model-a,model-b", Group: "default,vip", Tag: &tag, OtherInfo: otherInfo}
	require.NoError(t, DB.Create(channel).Error)
	require.NoError(t, channel.AddAbilities(nil))
	InitChannelCache()
	return channel
}

func abilityEnabled(t *testing.T, channelID int) map[string]bool {
	t.Helper()
	var abilities []Ability
	require.NoError(t, DB.Where("channel_id = ?", channelID).Find(&abilities).Error)
	enabled := make(map[string]bool)
	for _, ability := range abilities {
		key := ability.Group + "/" + ability.Model
		enabled[key] = ability.Enabled
	}
	return enabled
}

func routedModels(channelID int) map[string]bool {
	channelSyncLock.RLock()
	defer channelSyncLock.RUnlock()
	routed := make(map[string]bool)
	for _, group := range []string{"default", "vip"} {
		for _, modelName := range []string{"model-a", "model-b"} {
			for _, id := range group2model2channels[group][modelName] {
				if id == channelID {
					routed[group+"/"+modelName] = true
				}
			}
		}
	}
	return routed
}

func storedProbeState(t *testing.T, channelID int) (channelprobe.State, map[string]any) {
	t.Helper()
	var stored Channel
	require.NoError(t, DB.First(&stored, channelID).Error)
	return channelprobe.StateFromOtherInfo(stored.OtherInfo), stored.GetOtherInfo()
}

var onlyModelBRouted = map[string]bool{"default/model-b": true, "vip/model-b": true}
var bothModelsRouted = map[string]bool{"default/model-a": true, "vip/model-a": true, "default/model-b": true, "vip/model-b": true}

// T3-6 routing (F5): pausing model-a takes only model-a out of the abilities
// and of the routing cache, both the incremental update and a full reload,
// keeps the rest of other_info, and an operator brings it back.
func TestSaveProbeStatePausesOneModelInRouting(t *testing.T) {
	useScheduledChannelDatabase(t)
	channel := newProbeChannel(t, `{"status_reason":"kept"}`)
	require.Equal(t, bothModelsRouted, routedModels(channel.Id))

	policy := channelprobe.DefaultPolicy()
	saved, err := SaveProbeState(channel.Id, ProbeStateAutomatic, func(state *channelprobe.State) error {
		state.Pause("model-a", "confirmed model failure", 100, channelprobe.Failure{OccurredAt: 100, StatusCode: 404, ErrorCode: "model_not_found"}, policy)
		return nil
	})
	require.NoError(t, err)
	assert.True(t, saved.IsBlocked("model-a"))

	assert.Equal(t, map[string]bool{"default/model-a": false, "vip/model-a": false, "default/model-b": true, "vip/model-b": true}, abilityEnabled(t, channel.Id))
	assert.Equal(t, onlyModelBRouted, routedModels(channel.Id))
	InitChannelCache()
	assert.Equal(t, onlyModelBRouted, routedModels(channel.Id))
	cached, err := CacheGetChannel(channel.Id)
	require.NoError(t, err)
	cachedState := channelprobe.StateFromOtherInfo(cached.OtherInfo)
	assert.True(t, cachedState.IsBlocked("model-a"))

	state, other := storedProbeState(t, channel.Id)
	assert.True(t, state.IsBlocked("model-a"))
	assert.Equal(t, "kept", other["status_reason"])
	assert.Equal(t, common.ChannelStatusEnabled, mustChannel(t, channel.Id).Status)

	_, err = SaveProbeState(channel.Id, ProbeStateManual, func(state *channelprobe.State) error {
		state.ManualEnable("model-a", 1, 200)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"default/model-a": true, "vip/model-a": true, "default/model-b": true, "vip/model-b": true}, abilityEnabled(t, channel.Id))
	assert.Equal(t, bothModelsRouted, routedModels(channel.Id))
}

// T3-16 / R3 / R4: an automatic writer cannot undo or set a manual disable,
// and writes nothing on a manually disabled channel.
func TestSaveProbeStateHoldsManualDisables(t *testing.T) {
	useScheduledChannelDatabase(t)
	channel := newProbeChannel(t, "")
	policy := channelprobe.DefaultPolicy()

	_, err := SaveProbeState(channel.Id, ProbeStateManual, func(state *channelprobe.State) error {
		state.ManualDisable("model-a", "vendor recall", 1, 100)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, onlyModelBRouted, routedModels(channel.Id))

	// A raw write that clears the manual disable, as a buggy writer might.
	_, err = SaveProbeState(channel.Id, ProbeStateAutomatic, func(state *channelprobe.State) error {
		model := state.Models["model-a"]
		model.ManualDisabled = false
		state.Models["model-a"] = model
		return nil
	})
	assert.ErrorIs(t, err, ErrProbeStateDiscarded)

	// Changes to other models are still saved; setting a manual disable is not.
	_, err = SaveProbeState(channel.Id, ProbeStateAutomatic, func(state *channelprobe.State) error {
		state.RecordAutoProbe("model-a", true, channelprobe.OutcomePass, 150, nil, policy)
		state.ManualDisable("model-b", "not allowed", 0, 150)
		state.Pause("model-b", "confirmed model failure", 150, channelprobe.Failure{OccurredAt: 150}, policy)
		return nil
	})
	assert.ErrorIs(t, err, ErrProbeStateDiscarded)
	_, err = SaveProbeState(channel.Id, ProbeStateAutomatic, func(state *channelprobe.State) error {
		state.RecordAutoProbe("model-a", true, channelprobe.OutcomePass, 160, nil, policy)
		state.Pause("model-b", "confirmed model failure", 160, channelprobe.Failure{OccurredAt: 160}, policy)
		return nil
	})
	require.NoError(t, err)
	state, _ := storedProbeState(t, channel.Id)
	assert.Equal(t, channelprobe.StatusManualDisabled, state.Models["model-a"].Status)
	assert.True(t, state.Models["model-a"].ManualDisabled)
	assert.True(t, state.Models["model-b"].AutoPaused)
	assert.False(t, state.Models["model-b"].ManualDisabled)
	assert.Equal(t, map[string]bool{"default/model-a": false, "vip/model-a": false, "default/model-b": false, "vip/model-b": false}, abilityEnabled(t, channel.Id))
	assert.Empty(t, routedModels(channel.Id))

	require.NoError(t, DB.Model(&Channel{}).Where("id = ?", channel.Id).Updates(map[string]any{"status": common.ChannelStatusManuallyDisabled, "status_version": 1}).Error)
	before, _ := storedProbeState(t, channel.Id)
	_, err = SaveProbeState(channel.Id, ProbeStateAutomatic, func(state *channelprobe.State) error {
		state.RecordAutoProbe("model-b", true, channelprobe.OutcomePass, 170, nil, policy)
		return nil
	})
	assert.ErrorIs(t, err, ErrProbeStateDiscarded)
	after, _ := storedProbeState(t, channel.Id)
	assert.Equal(t, before, after)
}

// Every path that recomputes abilities keeps a blocked model disabled: a
// re-enabled channel, an edited channel, a rebuilt ability table, and a tag.
func TestAbilityRecomputationKeepsBlockedModels(t *testing.T) {
	useScheduledChannelDatabase(t)
	state := channelprobe.State{}
	state.Pause("model-a", "confirmed model failure", 100, channelprobe.Failure{OccurredAt: 100}, channelprobe.DefaultPolicy())
	otherInfo, err := channelprobe.StateIntoOtherInfo("", state)
	require.NoError(t, err)
	channel := newProbeChannel(t, otherInfo)
	blocked := map[string]bool{"default/model-a": false, "vip/model-a": false, "default/model-b": true, "vip/model-b": true}
	disabled := map[string]bool{"default/model-a": false, "vip/model-a": false, "default/model-b": false, "vip/model-b": false}
	assert.Equal(t, blocked, abilityEnabled(t, channel.Id), "AddAbilities")
	assert.Equal(t, onlyModelBRouted, routedModels(channel.Id), "InitChannelCache")

	for _, tc := range []struct {
		name    string
		disable func() error
		enable  func() error
	}{
		{
			name:    "UpdateAbilityStatus",
			disable: func() error { return UpdateAbilityStatus(channel.Id, false) },
			enable:  func() error { return UpdateAbilityStatus(channel.Id, true) },
		},
		{
			name:    "UpdateAbilityStatusByTag",
			disable: func() error { return UpdateAbilityStatusByTag(channel.GetTag(), false) },
			enable:  func() error { return UpdateAbilityStatusByTag(channel.GetTag(), true) },
		},
		{
			name:    "UpdateAbilities from a form without other_info",
			disable: func() error { return UpdateAbilityStatus(channel.Id, false) },
			enable: func() error {
				edited := *mustChannel(t, channel.Id)
				edited.OtherInfo = ""
				return edited.UpdateAbilities(nil)
			},
		},
		{
			name:    "FixAbility",
			disable: func() error { return UpdateAbilityStatus(channel.Id, false) },
			enable: func() error {
				_, _, err := FixAbility()
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, tc.disable())
			assert.Equal(t, disabled, abilityEnabled(t, channel.Id))
			require.NoError(t, tc.enable())
			assert.Equal(t, blocked, abilityEnabled(t, channel.Id))
		})
	}

	// A disabled channel keeps every ability off whatever its probe state.
	require.NoError(t, DB.Model(&Channel{}).Where("id = ?", channel.Id).Updates(map[string]any{"status": common.ChannelStatusAutoDisabled, "status_version": 2}).Error)
	require.NoError(t, UpdateAbilityStatus(channel.Id, true))
	assert.Equal(t, disabled, abilityEnabled(t, channel.Id))

	// A scheduled re-enable puts the channel back into the routing cache,
	// still without its paused model.
	InitChannelCache()
	require.Empty(t, routedModels(channel.Id))
	_, err = UpdateScheduledChannelLocked(context.Background(), channel.Id, func(stored *Channel) error {
		stored.Status = common.ChannelStatusEnabled
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, onlyModelBRouted, routedModels(channel.Id))
	assert.Equal(t, blocked, abilityEnabled(t, channel.Id))
}

func TestCacheSetChannelModelBlocked(t *testing.T) {
	useScheduledChannelDatabase(t)
	channel := newProbeChannel(t, "")

	CacheSetChannelModelBlocked(channel.Id, "model-a", true)
	assert.Equal(t, onlyModelBRouted, routedModels(channel.Id))
	CacheSetChannelModelBlocked(channel.Id, "model-a", true)
	assert.Equal(t, onlyModelBRouted, routedModels(channel.Id))
	CacheSetChannelModelBlocked(channel.Id, "model-a", false)
	assert.Equal(t, bothModelsRouted, routedModels(channel.Id))
	CacheSetChannelModelBlocked(channel.Id, "model-a", false)
	assert.Equal(t, bothModelsRouted, routedModels(channel.Id))

	// A model the channel does not serve, or a disabled channel, is never added.
	CacheSetChannelModelBlocked(channel.Id, "model-z", false)
	CacheUpdateChannelStatus(channel.Id, common.ChannelStatusAutoDisabled)
	CacheSetChannelModelBlocked(channel.Id, "model-a", false)
	channelSyncLock.RLock()
	assert.Empty(t, group2model2channels["default"]["model-z"])
	channelSyncLock.RUnlock()
	assert.Empty(t, routedModels(channel.Id))
}

func mustChannel(t *testing.T, id int) *Channel {
	t.Helper()
	var channel Channel
	require.NoError(t, DB.First(&channel, id).Error)
	return &channel
}
