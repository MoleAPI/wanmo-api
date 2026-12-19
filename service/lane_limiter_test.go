package service

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/model"
	relaydto "github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTryAcquireLaneForUserRollbackAndZeroCleanup(t *testing.T) {
	const chID = 880101
	ch := &model.Channel{Id: chID}
	ch.SetSetting(relaydto.ChannelSettings{
		MaxConcurrency:     2,
		MaxUserConcurrency: 1,
	})
	t.Cleanup(func() {
		laneInFlight.Delete(chID)
		laneBuckets.Delete(chID)
		userLaneMu.Lock()
		delete(userLaneInFlight, userLaneKey{channelID: chID, userID: 11})
		delete(userLaneInFlight, userLaneKey{channelID: chID, userID: 22})
		userLaneMu.Unlock()
	})

	// User 11 acquires slot 1 (channel=1, user11=1).
	require.True(t, TryAcquireLaneForUser(ch, 11))

	// User 11's 2nd acquire hits MaxUserConcurrency=1 and MUST roll back channel slot back to 1.
	assert.False(t, TryAcquireLaneForUser(ch, 11))
	v, ok := laneInFlight.Load(chID)
	require.True(t, ok)
	assert.Equal(t, int64(1), v.(*atomic.Int64).Load(), "channel concurrency slot must roll back when user cap fails")

	// User 22 can still acquire the 2nd channel slot (channel=2, user22=1).
	require.True(t, TryAcquireLaneForUser(ch, 22))
	assert.Equal(t, int64(2), v.(*atomic.Int64).Load())

	// Channel is now full: user 33 cannot acquire and does not pollute userLaneInFlight.
	assert.False(t, TryAcquireLaneForUser(ch, 33))
	userLaneMu.Lock()
	_, exists33 := userLaneInFlight[userLaneKey{channelID: chID, userID: 33}]
	userLaneMu.Unlock()
	assert.False(t, exists33)

	// Releasing both users deletes their map entries immediately at zero.
	ReleaseLaneForUser(ch, 11)
	ReleaseLaneForUser(ch, 22)
	assert.Equal(t, int64(0), v.(*atomic.Int64).Load())

	userLaneMu.Lock()
	_, exists11 := userLaneInFlight[userLaneKey{channelID: chID, userID: 11}]
	_, exists22 := userLaneInFlight[userLaneKey{channelID: chID, userID: 22}]
	userLaneMu.Unlock()
	assert.False(t, exists11, "user 11 entry must be deleted at zero")
	assert.False(t, exists22, "user 22 entry must be deleted at zero")
}

func TestTryAcquireLaneForUserOrderRPSBeforeConcurrency(t *testing.T) {
	const chID = 880102
	ch := &model.Channel{Id: chID}
	ch.SetSetting(relaydto.ChannelSettings{
		MaxRPS:             1,
		MaxConcurrency:     2,
		MaxUserConcurrency: 2,
	})
	t.Cleanup(func() {
		laneInFlight.Delete(chID)
		laneBuckets.Delete(chID)
		userLaneMu.Lock()
		delete(userLaneInFlight, userLaneKey{channelID: chID, userID: 15})
		userLaneMu.Unlock()
	})

	require.True(t, TryAcquireLaneForUser(ch, 15))
	// Second immediate call fails MaxRPS=1 and must not touch channel or user counters.
	assert.False(t, TryAcquireLaneForUser(ch, 15))
	v, ok := laneInFlight.Load(chID)
	require.True(t, ok)
	assert.Equal(t, int64(1), v.(*atomic.Int64).Load())
	userLaneMu.Lock()
	assert.Equal(t, 1, userLaneInFlight[userLaneKey{channelID: chID, userID: 15}])
	userLaneMu.Unlock()

	ReleaseLaneForUser(ch, 15)
	userLaneMu.Lock()
	_, exists := userLaneInFlight[userLaneKey{channelID: chID, userID: 15}]
	userLaneMu.Unlock()
	assert.False(t, exists)
}

func TestTryAcquireLaneForUserConcurrentSafety(t *testing.T) {
	const chID = 880103
	ch := &model.Channel{Id: chID}
	ch.SetSetting(relaydto.ChannelSettings{
		MaxConcurrency:     10,
		MaxUserConcurrency: 3,
	})
	t.Cleanup(func() {
		laneInFlight.Delete(chID)
		userLaneMu.Lock()
		delete(userLaneInFlight, userLaneKey{channelID: chID, userID: 77})
		userLaneMu.Unlock()
	})

	var succeeded atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if TryAcquireLaneForUser(ch, 77) {
				succeeded.Add(1)
			}
		}()
	}
	wg.Wait()
	assert.Equal(t, int32(3), succeeded.Load())

	for i := 0; i < 3; i++ {
		ReleaseLaneForUser(ch, 77)
	}
	userLaneMu.Lock()
	_, exists := userLaneInFlight[userLaneKey{channelID: chID, userID: 77}]
	userLaneMu.Unlock()
	assert.False(t, exists)
}
