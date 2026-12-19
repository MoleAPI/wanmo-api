package service

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/model"
)

// Per-channel in-flight cap, per-user in-flight cap, and token bucket from the
// channel's own settings. Per process, like the cooldowns: a replica only knows
// what it sent, so the configured limits are per replica.
var (
	laneInFlight sync.Map // channel id -> *atomic.Int64
	laneBuckets  sync.Map // channel id -> *laneBucket

	userLaneMu       sync.Mutex
	userLaneInFlight = make(map[userLaneKey]int)
)

type userLaneKey struct {
	channelID int
	userID    int
}

type laneBucket struct {
	mu     sync.Mutex
	tokens float64
	last   time.Time
}

func (b *laneBucket) take(rate float64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	if b.last.IsZero() {
		b.tokens = rate
	} else {
		b.tokens += now.Sub(b.last).Seconds() * rate
		if b.tokens > rate {
			b.tokens = rate
		}
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// TryAcquireLane reserves one in-flight slot and one rate token on the channel
// without per-user concurrency accounting.
func TryAcquireLane(channel *model.Channel) bool {
	return TryAcquireLaneForUser(channel, 0)
}

// TryAcquireLaneForUser reserves one rate token, one channel in-flight slot,
// and one per-user in-flight slot on channel in order:
// MaxRPS -> MaxConcurrency -> MaxUserConcurrency.
// If any concurrency check fails, previously acquired concurrency slots are
// rolled back (rate tokens are not returned) and false is returned.
func TryAcquireLaneForUser(channel *model.Channel, userID int) bool {
	if channel == nil {
		return false
	}
	setting := channel.GetSetting()
	checkUser := setting.MaxUserConcurrency > 0 && userID > 0
	if setting.MaxConcurrency <= 0 && setting.MaxRPS <= 0 && !checkUser {
		return true
	}
	if setting.MaxRPS > 0 {
		v, _ := laneBuckets.LoadOrStore(channel.Id, &laneBucket{})
		if !v.(*laneBucket).take(setting.MaxRPS) {
			return false
		}
	}
	var channelCounter *atomic.Int64
	if setting.MaxConcurrency > 0 {
		v, _ := laneInFlight.LoadOrStore(channel.Id, new(atomic.Int64))
		counter := v.(*atomic.Int64)
		if counter.Add(1) > int64(setting.MaxConcurrency) {
			counter.Add(-1)
			return false
		}
		channelCounter = counter
	}
	if checkUser {
		key := userLaneKey{channelID: channel.Id, userID: userID}
		userLaneMu.Lock()
		cur := userLaneInFlight[key]
		if cur >= setting.MaxUserConcurrency {
			userLaneMu.Unlock()
			if channelCounter != nil {
				channelCounter.Add(-1)
			}
			return false
		}
		userLaneInFlight[key] = cur + 1
		userLaneMu.Unlock()
	}
	return true
}

// ReleaseLane returns the channel in-flight slot taken by TryAcquireLane.
func ReleaseLane(channel *model.Channel) {
	ReleaseLaneForUser(channel, 0)
}

// ReleaseLaneForUser returns both the channel and per-user in-flight slots
// taken by TryAcquireLaneForUser. Per-user entries are deleted when reaching 0.
// Rate tokens are not returned: the request happened.
func ReleaseLaneForUser(channel *model.Channel, userID int) {
	if channel == nil {
		return
	}
	if channel.GetSetting().MaxConcurrency > 0 {
		if v, ok := laneInFlight.Load(channel.Id); ok {
			v.(*atomic.Int64).Add(-1)
		}
	}
	if userID > 0 {
		key := userLaneKey{channelID: channel.Id, userID: userID}
		userLaneMu.Lock()
		if cur, ok := userLaneInFlight[key]; ok {
			if cur <= 1 {
				delete(userLaneInFlight, key)
			} else {
				userLaneInFlight[key] = cur - 1
			}
		}
		userLaneMu.Unlock()
	}
}
