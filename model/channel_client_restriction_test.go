package model

import (
	"slices"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	relaydto "github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChannelValidateSettingsClientRestriction(t *testing.T) {
	t.Run("normalizes case and deduplicates allowed_clients", func(t *testing.T) {
		ch := &Channel{}
		ch.SetSetting(relaydto.ChannelSettings{
			AllowedClients:     []string{"Claude_Code", " claude_code ", "CODEX", "Gemini_CLI"},
			RequireStream:      true,
			MaxUserConcurrency: 3,
		})
		require.NoError(t, ch.ValidateSettings())
		got := ch.GetSetting()
		assert.Equal(t, []string{"claude_code", "codex", "gemini_cli"}, got.AllowedClients)
		assert.True(t, got.RequireStream)
		assert.Equal(t, 3, got.MaxUserConcurrency)
	})

	t.Run("accepts empty allowed_clients and zero max_user_concurrency", func(t *testing.T) {
		ch := &Channel{}
		ch.SetSetting(relaydto.ChannelSettings{
			AllowedClients:     nil,
			RequireStream:      false,
			MaxUserConcurrency: 0,
		})
		require.NoError(t, ch.ValidateSettings())
	})

	t.Run("rejects unknown allowed_clients preset", func(t *testing.T) {
		ch := &Channel{}
		ch.SetSetting(relaydto.ChannelSettings{
			AllowedClients: []string{"claude_code", "custom_sdk"},
		})
		err := ch.ValidateSettings()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid allowed_clients")
	})

	t.Run("rejects empty entry in allowed_clients", func(t *testing.T) {
		ch := &Channel{}
		ch.SetSetting(relaydto.ChannelSettings{
			AllowedClients: []string{"   "},
		})
		require.Error(t, ch.ValidateSettings())
	})

	t.Run("rejects negative max_user_concurrency", func(t *testing.T) {
		ch := &Channel{}
		ch.SetSetting(relaydto.ChannelSettings{
			MaxUserConcurrency: -1,
		})
		err := ch.ValidateSettings()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "max_user_concurrency")
	})
}

func TestFilterClientProfileEvaluationAndOrder(t *testing.T) {
	ownIdx := slices.Index(filterEvalOrder, dto.FilterOwnPurposeObjection)
	clientIdx := slices.Index(filterEvalOrder, dto.FilterClientProfile)
	require.Greater(t, ownIdx, -1)
	require.Greater(t, clientIdx, ownIdx, "FilterClientProfile must evaluate after FilterOwnPurposeObjection")

	unrestricted := &Channel{Id: 101}
	restricted := &Channel{Id: 102}
	restricted.SetSetting(relaydto.ChannelSettings{
		AllowedClients: []string{"claude_code"},
		RequireStream:  true,
	})
	unknownPreset := &Channel{Id: 103}
	unknownPreset.SetSetting(relaydto.ChannelSettings{
		AllowedClients: []string{"not_a_known_preset"},
	})
	streamOnly := &Channel{Id: 104}
	streamOnly.SetSetting(relaydto.ChannelSettings{
		RequireStream: true,
	})

	// Unrestricted channel accepts nil or empty profile.
	ok, _ := ChannelSatisfiesFilters(unrestricted, "claude-sonnet-4-6", []dto.ChannelFilter{{Kind: dto.FilterClientProfile}})
	assert.True(t, ok)

	// Restricted channel fails closed on nil profile.
	ok, kind := ChannelSatisfiesFilters(restricted, "claude-sonnet-4-6", []dto.ChannelFilter{{Kind: dto.FilterClientProfile}})
	assert.False(t, ok)
	assert.Equal(t, dto.FilterClientProfile, kind)

	// Matching client + stream passes.
	ok, _ = ChannelSatisfiesFilters(restricted, "claude-sonnet-4-6", []dto.ChannelFilter{{
		Kind:          dto.FilterClientProfile,
		ClientProfile: &dto.ClientProfile{MatchedClients: []string{"claude_code"}, IsStream: true},
	}})
	assert.True(t, ok)

	// Matching client without stream fails unless StreamExempt.
	ok, kind = ChannelSatisfiesFilters(restricted, "claude-sonnet-4-6", []dto.ChannelFilter{{
		Kind:          dto.FilterClientProfile,
		ClientProfile: &dto.ClientProfile{MatchedClients: []string{"claude_code"}, IsStream: false},
	}})
	assert.False(t, ok)
	assert.Equal(t, dto.FilterClientProfile, kind)

	ok, _ = ChannelSatisfiesFilters(restricted, "claude-sonnet-4-6", []dto.ChannelFilter{{
		Kind:          dto.FilterClientProfile,
		ClientProfile: &dto.ClientProfile{MatchedClients: []string{"claude_code"}, IsStream: false, StreamExempt: true},
	}})
	assert.True(t, ok)

	// Unknown runtime preset fails closed even if MatchedClients somehow contained it.
	ok, kind = ChannelSatisfiesFilters(unknownPreset, "claude-sonnet-4-6", []dto.ChannelFilter{{
		Kind:          dto.FilterClientProfile,
		ClientProfile: &dto.ClientProfile{MatchedClients: []string{"not_a_known_preset"}, IsStream: true},
	}})
	assert.False(t, ok)
	assert.Equal(t, dto.FilterClientProfile, kind)

	// RequireStream alone blocks non-streaming and allows streaming / exempt.
	ok, kind = ChannelSatisfiesFilters(streamOnly, "claude-sonnet-4-6", []dto.ChannelFilter{{
		Kind:          dto.FilterClientProfile,
		ClientProfile: &dto.ClientProfile{IsStream: false},
	}})
	assert.False(t, ok)
	assert.Equal(t, dto.FilterClientProfile, kind)

	ok, _ = ChannelSatisfiesFilters(streamOnly, "claude-sonnet-4-6", []dto.ChannelFilter{{
		Kind:          dto.FilterClientProfile,
		ClientProfile: &dto.ClientProfile{IsStream: true},
	}})
	assert.True(t, ok)
}

func TestGetRandomSatisfiedChannelWithReasonEmptiedByClientProfile(t *testing.T) {
	savedMem := common.MemoryCacheEnabled
	common.MemoryCacheEnabled = true
	channelSyncLock.Lock()
	savedChannels := channelsIDM
	savedMap := group2model2channels
	restricted := &Channel{Id: 9901, Status: common.ChannelStatusEnabled}
	restricted.SetSetting(relaydto.ChannelSettings{
		AllowedClients: []string{"claude_code"},
		RequireStream:  true,
	})
	channelsIDM = map[int]*Channel{9901: restricted}
	group2model2channels = map[string]map[string][]int{
		"s01-claude": {"claude-sonnet-4-6": {9901}},
	}
	channelSyncLock.Unlock()
	t.Cleanup(func() {
		channelSyncLock.Lock()
		channelsIDM = savedChannels
		group2model2channels = savedMap
		channelSyncLock.Unlock()
		common.MemoryCacheEnabled = savedMem
	})

	ch, emptiedBy, hadEligible, err := GetRandomSatisfiedChannelWithReason("s01-claude", "claude-sonnet-4-6", 0, []dto.ChannelFilter{{
		Kind:          dto.FilterClientProfile,
		ClientProfile: &dto.ClientProfile{IsStream: false},
	}})
	require.NoError(t, err)
	assert.Nil(t, ch)
	assert.Equal(t, dto.FilterClientProfile, emptiedBy)
	assert.False(t, hadEligible)

	// When passing candidate is skipped via skipIDs, emptiedBy is empty and hadEligible is true.
	ch, emptiedBy, hadEligible, err = GetRandomSatisfiedChannelWithReason("s01-claude", "claude-sonnet-4-6", 0, []dto.ChannelFilter{{
		Kind:          dto.FilterClientProfile,
		ClientProfile: &dto.ClientProfile{MatchedClients: []string{"claude_code"}, IsStream: true},
	}}, map[int]bool{9901: true})
	require.NoError(t, err)
	assert.Nil(t, ch)
	assert.Equal(t, dto.ChannelFilterKind(""), emptiedBy)
	assert.True(t, hadEligible)
}
