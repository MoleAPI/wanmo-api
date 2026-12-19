package common

import (
	"github.com/alicebob/miniredis/v2"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/require"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRedisVerificationSingleUse(t *testing.T) {
	server := miniredis.RunT(t)
	prev, enabled := RDB, RedisEnabled
	RDB, RedisEnabled = redis.NewClient(&redis.Options{Addr: server.Addr()}), true
	defer func() { RDB.Close(); RDB, RedisEnabled = prev, enabled }()
	key := "user@example.com"
	for _, purpose := range []string{EmailVerificationPurpose, PasswordResetPurpose} {
		code := GenerateVerificationCode(8)
		RedisEnabled = false
		RegisterVerificationCodeWithKey(key, "stale", purpose)
		RedisEnabled = true
		RegisterVerificationCodeWithKey(key, code, purpose)
		require.False(t, ConsumeCodeWithKey(key, "stale", purpose))
		require.False(t, ConsumeCodeWithKey(key, "wrong", purpose))
		require.True(t, VerifyCodeWithKey(key, code, purpose))
		var wins atomic.Int32
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				if ConsumeCodeWithKey(key, code, purpose) {
					wins.Add(1)
				}
			})
		}
		wg.Wait()
		require.Equal(t, int32(1), wins.Load())
		require.False(t, VerifyCodeWithKey(key, code, purpose))
		RegisterVerificationCodeWithKey(key, code, purpose)
		server.FastForward(time.Duration(VerificationValidMinutes) * time.Minute)
		require.False(t, ConsumeCodeWithKey(key, code, purpose))
	}
}
