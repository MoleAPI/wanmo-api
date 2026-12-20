package middleware

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/tokenkit"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
)

const UserRateLimitActualTokens = "user_rate_limit_actual_tokens"

type userRateEntry struct {
	at     time.Time
	tokens int64
}
type userRateWindow struct {
	entries map[string]userRateEntry
	active  int64
}
type userRateMemory struct {
	sync.Mutex
	users       map[int]*userRateWindow
	lastCleanup time.Time
}

// shortcut: fallback limits are per process, require Redis for cluster-wide limits.
var userRateFallback = userRateMemory{users: map[int]*userRateWindow{}}

// One lock reserves all three resources. Expired token entries do not release active requests.
func (m *userRateMemory) reserve(user int, member string, tokens int64, tier setting.UserRateLimitTier, now time.Time) (int64, int64, int64, int64) {
	m.Lock()
	defer m.Unlock()
	if now.Sub(m.lastCleanup) >= time.Minute {
		m.lastCleanup = now
		for id, w := range m.users {
			for key, e := range w.entries {
				if !e.at.After(now.Add(-time.Minute)) {
					delete(w.entries, key)
				}
			}
			if len(w.entries) == 0 && w.active == 0 {
				delete(m.users, id)
			}
		}
	}
	w := m.users[user]
	if w == nil {
		w = &userRateWindow{entries: map[string]userRateEntry{}}
		m.users[user] = w
	}
	for key, e := range w.entries {
		if !e.at.After(now.Add(-time.Minute)) {
			delete(w.entries, key)
		}
	}
	var used int64
	for _, e := range w.entries {
		used += e.tokens
	}
	reason := int64(0)
	var retry int64
	switch {
	case int64(len(w.entries)) >= tier.RPM:
		reason = 1
	case tokens > tier.TPM-used:
		reason = 2
		if tokens > tier.TPM {
			break
		}
		entries := make([]userRateEntry, 0, len(w.entries))
		for _, e := range w.entries {
			entries = append(entries, e)
		}
		slices.SortFunc(entries, func(a, b userRateEntry) int { return a.at.Compare(b.at) })
		needed := used - (tier.TPM - tokens)
		for _, e := range entries {
			needed -= e.tokens
			if needed <= 0 {
				retry = max(1, int64(math.Ceil(e.at.Add(time.Minute).Sub(now).Seconds())))
				break
			}
		}
	case w.active >= tier.Concurrency:
		reason = 3
	}
	if reason == 0 {
		w.entries[member] = userRateEntry{now, tokens}
		w.active++
		used += tokens
	}
	return reason, max(0, tier.RPM-int64(len(w.entries))), max(0, tier.TPM-used), retry
}

func (m *userRateMemory) complete(user int, member string, actual int64) {
	m.Lock()
	defer m.Unlock()
	if w := m.users[user]; w != nil {
		w.active = max(0, w.active-1)
		if e, ok := w.entries[member]; ok {
			e.tokens = actual
			w.entries[member] = e
		}
	}
}

// Each member owns its token reservation; correction cannot refund a newer window.
var userRateAdmission = redis.NewScript(`
local now,amount,rpm,tpm,concurrent=tonumber(ARGV[1]),tonumber(ARGV[3]),tonumber(ARGV[4]),tonumber(ARGV[5]),tonumber(ARGV[6])
local expired=redis.call('ZRANGEBYSCORE',KEYS[1],'-inf',now-60000)
for _,id in ipairs(expired) do
 local old=tonumber(redis.call('HGET',KEYS[2],id) or '0'); redis.call('HINCRBY',KEYS[2],'__total',-old); redis.call('HDEL',KEYS[2],id)
end
redis.call('ZREMRANGEBYSCORE',KEYS[1],'-inf',now-60000)
redis.call('ZREMRANGEBYSCORE',KEYS[3],'-inf',now-120000)
local count=redis.call('ZCARD',KEYS[1])
local used=tonumber(redis.call('HGET',KEYS[2],'__total') or '0')
local reason=0
if count>=rpm then reason=1 elseif used+amount>tpm then reason=2 elseif redis.call('ZCARD',KEYS[3])>=concurrent then reason=3 end
local retry=0
if reason==2 and amount<=tpm then
 local needed=used+amount-tpm
 local entries=redis.call('ZRANGE',KEYS[1],0,-1,'WITHSCORES')
 for i=1,#entries,2 do
  needed=needed-tonumber(redis.call('HGET',KEYS[2],entries[i]) or '0')
  if needed<=0 then
   retry=math.max(1,math.ceil((tonumber(entries[i+1])+60000-now)/1000))
   break
  end
 end
end
if reason==0 then
 redis.call('ZADD',KEYS[1],now,ARGV[2]); redis.call('HSET',KEYS[2],ARGV[2],amount); redis.call('HINCRBY',KEYS[2],'__total',amount); redis.call('ZADD',KEYS[3],now,ARGV[2]); count=count+1; used=used+amount
end
redis.call('PEXPIRE',KEYS[1],120000); redis.call('PEXPIRE',KEYS[2],120000); redis.call('PEXPIRE',KEYS[3],180000)
return {reason,math.max(0,rpm-count),math.max(0,tpm-used),retry}
`)

var userRateCompletion = redis.NewScript(`
redis.call('ZREM',KEYS[3],ARGV[1])
if redis.call('ZSCORE',KEYS[1],ARGV[1]) then
 local old=tonumber(redis.call('HGET',KEYS[2],ARGV[1]) or '0'); redis.call('HINCRBY',KEYS[2],'__total',tonumber(ARGV[2])-old); redis.call('HSET',KEYS[2],ARGV[1],ARGV[2])
end
return 1
`)

func userRateKeys(user int) []string {
	key := fmt.Sprintf("rateLimit:USER:{%d}", user)
	return []string{key + ":requests", key + ":tokens", key + ":active"}
}

func resolveUserRateTier(c *gin.Context) (setting.UserRateLimitTier, error) {
	userSetting, ok := common.GetContextKeyType[types.UserSetting](c, constant.ContextKeyUserSetting)
	if !ok {
		var err error
		userSetting, err = model.GetUserSetting(c.GetInt("id"), false)
		if err != nil {
			return setting.UserRateLimitTier{}, err
		}
	}
	if userSetting.RateLimitTierOverride != "" {
		if tier, exists := setting.FindUserRateLimitTier(userSetting.RateLimitTierOverride); exists {
			return tier, nil
		}
	}
	var plan model.SubscriptionPlan
	now := time.Now().Unix()
	result := model.DB.Model(&model.SubscriptionPlan{}).Select("subscription_plans.*").
		Joins("JOIN user_subscriptions ON user_subscriptions.plan_id = subscription_plans.id").
		Where("user_subscriptions.user_id = ? AND user_subscriptions.status = ? AND user_subscriptions.end_time > ?", c.GetInt("id"), "active", now).
		Order("subscription_plans.sort_order desc, subscription_plans.id desc").Limit(1).Find(&plan)
	if result.Error != nil {
		return setting.UserRateLimitTier{}, result.Error
	}
	if result.RowsAffected > 0 {
		return setting.GetUserRateLimitTier(plan.TierKey), nil
	}
	if common.GetContextKeyInt(c, constant.ContextKeyUserQuota) > 0 {
		return setting.GetUserRateLimitTier("payg"), nil
	}
	var count int64
	if err := model.DB.Model(&model.TopUp{}).Where("user_id = ? AND status = ?", c.GetInt("id"), common.TopUpStatusSuccess).Limit(1).Count(&count).Error; err != nil {
		return setting.UserRateLimitTier{}, err
	}
	if count > 0 {
		return setting.GetUserRateLimitTier("payg"), nil
	}
	return setting.GetUserRateLimitTier("free"), nil
}

func estimateUserRateTokens(c *gin.Context) (int64, error) {
	if c.Request.Method == http.MethodGet {
		return 1024, nil
	}
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return 0, err
	}
	// Non-JSON media are reconciled from usage rather than counting upload bytes.
	prompt := int64(0)
	output := int64(0)
	foundOutput := false
	if strings.Contains(c.GetHeader("Content-Type"), "json") {
		fields, err := common.ReadBodyJSONFields(storage, "max_tokens", "max_completion_tokens", "max_output_tokens", "generationConfig.maxOutputTokens", "model", "messages", "input", "prompt", "contents", "system", "tools", "instructions")
		if err != nil {
			return 0, err
		}
		for _, field := range fields[5:] {
			if field.Exists() {
				prompt += int64(tokenkit.Estimate(fields[4].String(), field.String()))
			}
		}
		for _, field := range fields[:4] {
			if !field.Exists() {
				continue
			}
			n := field.Float()
			if n < 0 || n > math.MaxInt32 || math.Trunc(n) != n || field.Type.String() != "Number" {
				return 0, fmt.Errorf("invalid max tokens")
			}
			if helper.ExceedsMaxTokensLimit(common.GetPointer(uint(n))) {
				return 0, fmt.Errorf("invalid max tokens")
			}
			output = max(output, int64(n))
			foundOutput = true
		}
	}
	if !foundOutput {
		output = 1024
	}
	return min(prompt+output, int64(math.MaxInt32)), nil
}

func UserRequestRateLimit() gin.HandlerFunc {
	return func(c *gin.Context) {
		if value, ok := c.Get(jsplugin.ContextKeyPinnedRoute); ok {
			if pinned, ok := value.(jsplugin.PinnedRoute); ok && pinned.Route.Type == "query" {
				c.Next()
				return
			}
		}
		if c.GetBool("user_rate_limit_admitted") {
			c.Next()
			return
		}
		tier, err := resolveUserRateTier(c)
		if err != nil {
			abortWithOpenAiMessage(c, http.StatusServiceUnavailable, "User rate limit unavailable / 用户限流暂不可用")
			return
		}
		estimate, err := estimateUserRateTokens(c)
		if err != nil {
			abortWithOpenAiMessage(c, http.StatusBadRequest, "Invalid request for token reservation / 无法预留请求令牌")
			return
		}
		user := c.GetInt("id")
		member := common.GetRandomString(32)
		var reason, requests, tokens, retry int64
		redisReserved := false
		rdb := common.RDB
		if common.RedisEnabled && rdb != nil {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			result, e := userRateAdmission.Run(ctx, rdb, userRateKeys(user), time.Now().UnixMilli(), member, estimate, tier.RPM, tier.TPM, tier.Concurrency).Int64Slice()
			cancel()
			if e == nil {
				reason, requests, tokens, retry = result[0], result[1], result[2], result[3]
				redisReserved = true
			}
		}
		if !redisReserved {
			reason, requests, tokens, retry = userRateFallback.reserve(user, member, estimate, tier, time.Now())
		}
		c.Header("X-RateLimit-Limit-Requests", strconv.FormatInt(tier.RPM, 10))
		c.Header("X-RateLimit-Remaining-Requests", strconv.FormatInt(requests, 10))
		c.Header("X-RateLimit-Limit-Tokens", strconv.FormatInt(tier.TPM, 10))
		c.Header("X-RateLimit-Remaining-Tokens", strconv.FormatInt(tokens, 10))
		if reason != 0 {
			if retry == 0 {
				retry = 60
			}
			code, message := "user_rpm_exceeded", "Request rate limit exceeded / 每分钟请求数超限"
			if reason == 2 {
				code = "user_tpm_exceeded"
				message = fmt.Sprintf("Token rate limit exceeded (%d tokens per minute). Retry after %d seconds. / 每分钟令牌数上限为 %[1]d，请在 %[2]d 秒后重试。", tier.TPM, retry)
				if estimate > tier.TPM {
					message += " Reduce the requested tokens before retrying. / 请先减少请求令牌数。"
				}
			}
			if reason == 3 {
				code, message = "user_concurrency_exceeded", "Concurrent request limit exceeded / 并发请求数超限"
			}
			c.Header("Retry-After", strconv.FormatInt(retry, 10))
			c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": gin.H{"code": code, "type": "rate_limit_error", "message": message}})
			return
		}
		// A renewable lease releases slots after a crashed process or a Redis outage.
		var stop, stopped chan struct{}
		if redisReserved {
			stop, stopped = make(chan struct{}), make(chan struct{})
			go func() {
				defer close(stopped)
				ticker := time.NewTicker(30 * time.Second)
				defer ticker.Stop()
				for {
					select {
					case <-stop:
						return
					case <-ticker.C:
						ctx, cancel := context.WithTimeout(context.Background(), time.Second)
						_ = rdb.ZAddXX(ctx, userRateKeys(user)[2], &redis.Z{Score: float64(time.Now().UnixMilli()), Member: member}).Err()
						_ = rdb.Expire(ctx, userRateKeys(user)[2], 180*time.Second).Err()
						cancel()
					}
				}
			}()
		}
		c.Set("user_rate_limit_admitted", true)
		defer func() {
			if stop != nil {
				close(stop)
				<-stopped
			}
			actual := estimate
			if n, ok := c.Get(UserRateLimitActualTokens); ok {
				actual = min(int64(common.MaxQuota), max(0, n.(int64)))
			} else if !modelRequestSucceeded(c) && !responseDelivered(c) {
				actual = 0
			}
			if redisReserved {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				if err := userRateCompletion.Run(ctx, rdb, userRateKeys(user), member, actual).Err(); err != nil {
					common.SysError("failed to release user rate limit reservation")
				}
			} else {
				userRateFallback.complete(user, member, actual)
			}
		}()
		c.Next()
	}
}
