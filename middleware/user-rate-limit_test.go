package middleware

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestUserRateMemoryAdmissionAndCorrection(t *testing.T) {
	m := userRateMemory{users: map[int]*userRateWindow{}}
	tier := setting.UserRateLimitTier{RPM: 3, TPM: 100, Concurrency: 1}
	now := time.Unix(1000, 0)
	reason, rpm, tpm, _ := m.reserve(1, "first", 80, tier, now)
	assert.Zero(t, reason)
	assert.EqualValues(t, 2, rpm)
	assert.EqualValues(t, 20, tpm)
	reason, _, _, _ = m.reserve(1, "blocked", 10, tier, now)
	assert.EqualValues(t, 3, reason)
	m.complete(1, "first", 10)
	reason, _, tpm, _ = m.reserve(1, "second", 80, tier, now)
	assert.Zero(t, reason)
	assert.EqualValues(t, 10, tpm)
	m.complete(1, "second", 90)
	reason, _, _, _ = m.reserve(1, "tpm", 1, tier, now)
	assert.EqualValues(t, 2, reason)
	reason, _, _, _ = m.reserve(1, "new-window", 50, tier, now.Add(time.Minute))
	assert.Zero(t, reason)
	m.complete(1, "new-window", 0)
	for i := range 2 {
		reason, _, _, _ = m.reserve(1, string(rune('a'+i)), 1, tier, now.Add(time.Minute))
		require.Zero(t, reason)
		m.complete(1, string(rune('a'+i)), 0)
	}
	reason, _, _, _ = m.reserve(1, "rpm", 1, tier, now.Add(time.Minute))
	assert.EqualValues(t, 1, reason)
}

func TestUserRateMemoryConcurrentAdmission(t *testing.T) {
	m := userRateMemory{users: map[int]*userRateWindow{}}
	tier := setting.UserRateLimitTier{RPM: 100, TPM: 10000, Concurrency: 2}
	var wg sync.WaitGroup
	var admitted atomic.Int64
	for i := range 20 {
		wg.Go(func() {
			reason, _, _, _ := m.reserve(1, string(rune('a'+i)), 10, tier, time.Unix(1000, 0))
			if reason == 0 {
				admitted.Add(1)
			}
		})
	}
	wg.Wait()
	assert.EqualValues(t, 2, admitted.Load())
}

func TestUserRateRedisAtomicPath(t *testing.T) {
	for _, backend := range []string{"miniredis", "redis"} {
		t.Run(backend, func(t *testing.T) {
			address := os.Getenv("TEST_REDIS_ADDR")
			if backend == "redis" && address == "" {
				t.Skip("TEST_REDIS_ADDR not configured")
			}
			if backend == "miniredis" {
				address = miniredis.RunT(t).Addr()
			}
			rdb := redis.NewClient(&redis.Options{Addr: address})
			t.Cleanup(func() { _ = rdb.Close() })
			keys := userRateKeys(987654)
			ctx := context.Background()
			require.NoError(t, rdb.Del(ctx, keys...).Err())
			t.Cleanup(func() { _ = rdb.Del(ctx, keys...).Err() })
			now := time.Now().UnixMilli()
			reserve := func(member string, tokens int64) []int64 {
				result, err := userRateAdmission.Run(ctx, rdb, keys, now, member, tokens, 3, 100, 1).Int64Slice()
				require.NoError(t, err)
				return result
			}
			assert.Equal(t, []int64{0, 2, 20, 0}, reserve("first", 80))
			assert.EqualValues(t, 3, reserve("concurrent", 1)[0])
			require.NoError(t, userRateCompletion.Run(ctx, rdb, keys, "first", 10).Err())
			assert.Equal(t, []int64{0, 1, 10, 0}, reserve("second", 80))
			require.NoError(t, userRateCompletion.Run(ctx, rdb, keys, "second", 90).Err())
			assert.EqualValues(t, 2, reserve("tpm", 1)[0])
			now += 60000
			assert.Equal(t, []int64{0, 2, 50, 0}, reserve("new-window", 50))
			require.NoError(t, userRateCompletion.Run(ctx, rdb, keys, "first", 1000).Err())
			assert.Equal(t, "50", rdb.HGet(ctx, keys[1], "__total").Val())
			require.NoError(t, rdb.Del(ctx, keys...).Err())
			var wg sync.WaitGroup
			var admitted, failed atomic.Int64
			for i := range 20 {
				wg.Go(func() {
					result, err := userRateAdmission.Run(ctx, rdb, keys, now, string(rune('a'+i)), 10, 100, 10000, 2).Int64Slice()
					if err != nil {
						failed.Add(1)
					} else if result[0] == 0 {
						admitted.Add(1)
					}
				})
			}
			wg.Wait()
			assert.Zero(t, failed.Load())
			assert.EqualValues(t, 2, admitted.Load())
		})
	}
}

func TestUserTPMRetryAfter(t *testing.T) {
	const user = 45678
	previous := common.RedisEnabled
	t.Cleanup(func() { common.RedisEnabled = previous })
	saved := setting.UserRateLimitTiersJSON()
	t.Cleanup(func() { require.NoError(t, setting.UpdateUserRateLimitTiers(saved)) })
	require.NoError(t, setting.UpdateUserRateLimitTiers(`{"free":{"rpm":5,"tpm":2500,"concurrency":1},"payg":{"rpm":5,"tpm":500,"concurrency":2},"subscription":{"rpm":8,"tpm":10000,"concurrency":3}}`))
	tier := setting.GetUserRateLimitTier("free")
	override := "free"
	engine := gin.New()
	engine.GET("/v1/realtime", func(c *gin.Context) {
		c.Set("id", user)
		common.SetContextKey(c, constant.ContextKeyUserSetting, types.UserSetting{RateLimitTierOverride: override})
	}, UserRequestRateLimit(), func(c *gin.Context) { c.Status(http.StatusNoContent) })
	for _, backend := range []string{"memory", "redis"} {
		t.Run(backend, func(t *testing.T) {
			common.RedisEnabled = false
			if backend == "redis" {
				useRateLimitMiniRedis(t)
			} else {
				t.Cleanup(func() { delete(userRateFallback.users, user) })
			}
			override = "payg"
			oversized := httptest.NewRecorder()
			engine.ServeHTTP(oversized, httptest.NewRequest(http.MethodGet, "/v1/realtime", nil))
			require.Equal(t, http.StatusTooManyRequests, oversized.Code)
			assert.Equal(t, "60", oversized.Header().Get("Retry-After"))
			assert.Contains(t, oversized.Body.String(), "500 tokens per minute")
			assert.Contains(t, oversized.Body.String(), "Reduce the requested tokens")
			override = "free"
			now := time.Now()
			// The first expiry frees only 100 of the 1024 tokens needed.
			for _, e := range []struct {
				id     string
				age    time.Duration
				tokens int64
			}{
				{"first", 55 * time.Second, 100},
				{"second", 42100 * time.Millisecond, tier.TPM - 600},
				{"third", time.Second, 500},
			} {
				at := now.Add(-e.age)
				if common.RedisEnabled {
					result, err := userRateAdmission.Run(t.Context(), common.RDB, userRateKeys(user), at.UnixMilli(), e.id, e.tokens, tier.RPM, tier.TPM, tier.Concurrency).Int64Slice()
					require.NoError(t, err)
					require.Zero(t, result[0])
					require.NoError(t, userRateCompletion.Run(t.Context(), common.RDB, userRateKeys(user), e.id, e.tokens).Err())
				} else {
					reason, _, _, _ := userRateFallback.reserve(user, e.id, e.tokens, tier, at)
					require.Zero(t, reason)
					userRateFallback.complete(user, e.id, e.tokens)
				}
			}
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/realtime", nil))
			require.Equal(t, http.StatusTooManyRequests, w.Code)
			assert.Equal(t, "18", w.Header().Get("Retry-After"))
			assert.Equal(t, strconv.FormatInt(tier.TPM, 10), w.Header().Get("X-RateLimit-Limit-Tokens"))
			assert.JSONEq(t, fmt.Sprintf(`{"error":{"type":"rate_limit_error","code":"user_tpm_exceeded","message":"Token rate limit exceeded (%d tokens per minute). Retry after 18 seconds. / 每分钟令牌数上限为 %[1]d，请在 18 秒后重试。"}}`, tier.TPM), w.Body.String())
		})
	}
}

func TestUserRateTiersHeadersFailureAndFallback(t *testing.T) {
	savedDB, savedRedis, savedRDB := model.DB, common.RedisEnabled, common.RDB
	common.RedisEnabled = false
	saved := setting.UserRateLimitTiersJSON()
	t.Cleanup(func() {
		model.DB = savedDB
		common.RedisEnabled = savedRedis
		common.RDB = savedRDB
		require.NoError(t, setting.UpdateUserRateLimitTiers(saved))
	})
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	model.DB = db
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.SubscriptionPlan{}, &model.UserSubscription{}, &model.TopUp{}))
	require.NoError(t, setting.UpdateUserRateLimitTiers(`{"free":{"rpm":3,"tpm":10000,"concurrency":1},"payg":{"rpm":5,"tpm":20000,"concurrency":2},"subscription":{"rpm":8,"tpm":30000,"concurrency":3},"pro":{"rpm":9,"tpm":40000,"concurrency":4}}`))
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Set("id", 12345)
	tier, err := resolveUserRateTier(c)
	require.NoError(t, err)
	assert.EqualValues(t, 3, tier.RPM)
	common.SetContextKey(c, constant.ContextKeyUserQuota, 1)
	tier, err = resolveUserRateTier(c)
	require.NoError(t, err)
	assert.EqualValues(t, 5, tier.RPM)
	common.SetContextKey(c, constant.ContextKeyUserQuota, 0)
	require.NoError(t, db.Create(&model.TopUp{UserId: 12345, Status: common.TopUpStatusSuccess, TradeNo: "tier-topup"}).Error)
	tier, err = resolveUserRateTier(c)
	require.NoError(t, err)
	assert.EqualValues(t, 5, tier.RPM)
	require.NoError(t, db.Create(&model.SubscriptionPlan{Id: 1, Title: "Pro", TierKey: "pro"}).Error)
	require.NoError(t, db.Create(&model.UserSubscription{UserId: 12345, PlanId: 1, Status: "active", EndTime: time.Now().Unix() + 60}).Error)
	tier, err = resolveUserRateTier(c)
	require.NoError(t, err)
	assert.EqualValues(t, 9, tier.RPM)
	// A stored admin override beats an active subscription and wallet balance.
	user := model.User{Id: 12345, Username: "tier-user", Setting: `{"language":"ja","rate_limit_tier_override":"free"}`}
	require.NoError(t, db.Create(&user).Error)
	common.SetContextKey(c, constant.ContextKeyUserQuota, 1)
	tier, err = resolveUserRateTier(c)
	require.NoError(t, err)
	assert.EqualValues(t, 3, tier.RPM)
	for _, raw := range []string{`{"rate_limit_tier_override":"missing"}`, `{"rate_limit_tier_override":""}`, `{"language":"ja"}`, ""} {
		require.NoError(t, db.Model(&user).Update("setting", raw).Error)
		tier, err = resolveUserRateTier(c)
		require.NoError(t, err)
		assert.EqualValues(t, 9, tier.RPM, raw)
	}
	// Request settings use the current tier map, including hot reloads and removals.
	for _, tc := range []struct {
		key string
		rpm int64
	}{{"free", 3}, {"missing", 9}, {"", 9}} {
		common.SetContextKey(c, constant.ContextKeyUserSetting, types.UserSetting{RateLimitTierOverride: tc.key})
		tier, err = resolveUserRateTier(c)
		require.NoError(t, err)
		assert.Equal(t, tc.rpm, tier.RPM)
	}
	common.SetContextKey(c, constant.ContextKeyUserSetting, types.UserSetting{RateLimitTierOverride: "pro"})
	require.NoError(t, setting.UpdateUserRateLimitTiers(`{"free":{"rpm":3,"tpm":10000,"concurrency":1},"payg":{"rpm":5,"tpm":20000,"concurrency":2},"subscription":{"rpm":8,"tpm":30000,"concurrency":3},"pro":{"rpm":12,"tpm":40000,"concurrency":4}}`))
	tier, err = resolveUserRateTier(c)
	require.NoError(t, err)
	assert.EqualValues(t, 12, tier.RPM)
	require.NoError(t, setting.UpdateUserRateLimitTiers(`{"free":{"rpm":3,"tpm":10000,"concurrency":1},"payg":{"rpm":5,"tpm":20000,"concurrency":2},"subscription":{"rpm":8,"tpm":30000,"concurrency":3}}`))
	tier, err = resolveUserRateTier(c)
	require.NoError(t, err)
	assert.EqualValues(t, 8, tier.RPM)
	// An unavailable Redis uses the same local admission and deferred completion.
	common.RedisEnabled = true
	common.RDB = redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1, DialTimeout: time.Millisecond})
	t.Cleanup(func() { _ = common.RDB.Close() })
	engine := gin.New()
	engine.Use(func(c *gin.Context) { c.Set("id", 876543) })
	engine.Use(UserRequestRateLimit())
	engine.POST("/v1/responses", func(c *gin.Context) { c.Set(UserRateLimitActualTokens, int64(0)); c.Status(502) })
	for i := range 4 {
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"test","input":"hello","max_output_tokens":1}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		if i < 3 {
			assert.Equal(t, 502, w.Code)
		} else {
			assert.Equal(t, 429, w.Code)
			assert.Contains(t, w.Body.String(), "user_rpm_exceeded")
			assert.Equal(t, "60", w.Header().Get("Retry-After"))
		}
		assert.Equal(t, "3", w.Header().Get("X-RateLimit-Limit-Requests"))
		assert.Equal(t, "10000", w.Header().Get("X-RateLimit-Limit-Tokens"))
		assert.NotEmpty(t, w.Header().Get("X-RateLimit-Remaining-Tokens"))
	}
	_, err = setting.ParseUserRateLimitTiers(`{"free":{"rpm":-1}}`)
	require.Error(t, err)
}

func TestUserRateTokenReservationBounds(t *testing.T) {
	for _, tc := range []struct {
		body    string
		invalid bool
	}{
		{`{"model":"test","input":"hello","max_output_tokens":0}`, false},
		{`{"model":"test","messages":[{"role":"user","content":"hello"}],"max_completion_tokens":12}`, false},
		{`{"contents":[{"parts":[{"text":"hello"}]}],"generationConfig":{"maxOutputTokens":12}}`, false},
		{`{"max_tokens":-1}`, true}, {`{"max_output_tokens":1073741824}`, true}, {`{"max_tokens":"10"}`, true}, {`{"max_tokens":1.5}`, true},
	} {
		t.Run(tc.body, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(tc.body))
			c.Request.Header.Set("Content-Type", "application/json")
			t.Cleanup(func() { common.CleanupBodyStorage(c) })
			estimate, err := estimateUserRateTokens(c)
			if tc.invalid {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Positive(t, estimate)
				assert.Less(t, estimate, int64(len(tc.body)))
			}
		})
	}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", strings.NewReader(strings.Repeat("x", 100000)))
	c.Request.Header.Set("Content-Type", "application/octet-stream")
	t.Cleanup(func() { common.CleanupBodyStorage(c) })
	estimate, err := estimateUserRateTokens(c)
	require.NoError(t, err)
	assert.EqualValues(t, 1024, estimate)
}
