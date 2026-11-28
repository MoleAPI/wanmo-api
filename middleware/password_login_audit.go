package middleware

import (
	"context"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
)

const (
	passwordLoginAttemptKey    = "password_login_attempt"
	passwordLoginFailureWindow = 10 * time.Minute
	passwordLoginPairLimit     = 5
	passwordLoginPairCooldown  = 15 * time.Minute
	passwordLoginIPLimit       = 20
	passwordLoginIPCooldown    = 30 * time.Minute
)

// Reaching the threshold replaces the counting window with the cooldown.
// Both counters update atomically, and requests already in flight cannot extend a lock.
const passwordLoginRedisScript = `
local wait = 0
for i, key in ipairs(KEYS) do
  local limit = tonumber(ARGV[2 * i + 1])
  local count = tonumber(redis.call('GET', key) or '0')
  if count < limit and ARGV[1] == '1' then
    count = redis.call('INCR', key)
    if count == limit then
      redis.call('PEXPIRE', key, ARGV[2 * i + 2])
    elseif count == 1 then
      redis.call('PEXPIRE', key, ARGV[2])
    end
  end
  if count >= limit then
    wait = math.max(wait, redis.call('PTTL', key))
  end
end
return wait
`

type passwordLoginCounter struct {
	count int
	until time.Time
}

var passwordLoginMemory = struct {
	sync.Mutex
	counters map[string]passwordLoginCounter
	cleaned  time.Time
}{counters: make(map[string]passwordLoginCounter)}

type passwordLoginAttempt struct {
	accountRef string
	pairKey    string
	ipKey      string
	reason     string
	verified   bool
}

func (a *passwordLoginAttempt) cooldown(ctx context.Context, failed bool) time.Duration {
	if common.RedisEnabled && common.RDB != nil {
		record := 0
		if failed {
			record = 1
		}
		ms, err := common.RDB.Eval(ctx, passwordLoginRedisScript, []string{a.pairKey, a.ipKey},
			record, passwordLoginFailureWindow.Milliseconds(),
			passwordLoginPairLimit, passwordLoginPairCooldown.Milliseconds(),
			passwordLoginIPLimit, passwordLoginIPCooldown.Milliseconds()).Int64()
		if err == nil {
			return max(time.Duration(ms)*time.Millisecond, a.memoryCooldown(time.Now(), false))
		}
	}
	return a.memoryCooldown(time.Now(), failed)
}

func (a *passwordLoginAttempt) memoryCooldown(now time.Time, failed bool) time.Duration {
	passwordLoginMemory.Lock()
	defer passwordLoginMemory.Unlock()
	if failed && now.Sub(passwordLoginMemory.cleaned) >= time.Minute {
		for key, counter := range passwordLoginMemory.counters {
			if !counter.until.After(now) {
				delete(passwordLoginMemory.counters, key)
			}
		}
		passwordLoginMemory.cleaned = now
	}
	var remaining time.Duration
	for _, rule := range [...]struct {
		key      string
		limit    int
		cooldown time.Duration
	}{
		{a.pairKey, passwordLoginPairLimit, passwordLoginPairCooldown},
		{a.ipKey, passwordLoginIPLimit, passwordLoginIPCooldown},
	} {
		counter := passwordLoginMemory.counters[rule.key]
		if !counter.until.After(now) {
			counter = passwordLoginCounter{until: now.Add(passwordLoginFailureWindow)}
		}
		if failed && counter.count < rule.limit {
			counter.count++
			if counter.count == rule.limit {
				counter.until = now.Add(rule.cooldown)
			}
			passwordLoginMemory.counters[rule.key] = counter
		}
		if counter.count >= rule.limit {
			remaining = max(remaining, counter.until.Sub(now))
		}
	}
	return remaining
}

func PasswordLoginAudit() gin.HandlerFunc {
	return func(c *gin.Context) {
		attempt := &passwordLoginAttempt{}
		c.Set(passwordLoginAttemptKey, attempt)
		c.Next()

		if attempt.pairKey != "" && (attempt.verified || attempt.reason == "invalid_credentials") {
			// Count failed credentials even if the client disconnects before the response.
			ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), time.Second)
			defer cancel()
			if attempt.verified {
				if common.RedisEnabled && common.RDB != nil {
					_ = common.RDB.Del(ctx, attempt.pairKey).Err()
				}
				passwordLoginMemory.Lock()
				delete(passwordLoginMemory.counters, attempt.pairKey)
				passwordLoginMemory.Unlock()
			} else {
				attempt.cooldown(ctx, true)
			}
		}
		if attempt.reason == "" {
			if !c.IsAborted() {
				return
			}
			attempt.reason = "request_rejected"
		}
		params := model.AuditFields{"method": "password", "failure_reason": attempt.reason}
		if attempt.accountRef != "" {
			params["account_ref"] = attempt.accountRef
		}
		model.RecordAuditLog(c, model.AuditLog{
			Category: model.AuditCategoryLogin, Action: model.AuditActionPasswordLoginFailed,
			AuthMethod: "password", Content: "Password login failed",
			Other: model.AuditOther{LoginMethod: "password", Op: &model.AuditOperation{
				Action: model.AuditActionPasswordLoginFailed, Params: params,
			}},
		})
	}
}

func CheckPasswordLogin(c *gin.Context, username string) bool {
	attempt, _ := c.Value(passwordLoginAttemptKey).(*passwordLoginAttempt)
	if attempt == nil {
		return true
	}
	username = strings.ToLower(strings.TrimSpace(username))
	ip := c.ClientIP()
	if addr, err := netip.ParseAddr(ip); err == nil {
		ip = addr.Unmap().String()
	}
	attempt.accountRef = common.GenerateHMAC("password-login:account:" + username)
	attempt.pairKey = redisRateLimitNamespace + ":login:pair:" + common.GenerateHMAC("password-login:pair:"+ip+"\x00"+username)
	attempt.ipKey = redisRateLimitNamespace + ":login:ip:" + ip
	if remaining := attempt.cooldown(c.Request.Context(), false); remaining > 0 {
		attempt.reason = "login_cooldown"
		writeAuthRateLimited(c, int64((remaining+time.Second-1)/time.Second))
		return false
	}
	return true
}

func MarkPasswordLoginFailure(c *gin.Context, reason string) {
	if attempt, _ := c.Value(passwordLoginAttemptKey).(*passwordLoginAttempt); attempt != nil {
		attempt.reason = reason
	}
}

func MarkPasswordLoginVerified(c *gin.Context) {
	if attempt, _ := c.Value(passwordLoginAttemptKey).(*passwordLoginAttempt); attempt != nil {
		attempt.verified = true
	}
}
