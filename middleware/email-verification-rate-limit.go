package middleware

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"

	"github.com/gin-gonic/gin"
)

const (
	EmailVerificationRateLimitMark = "EV"
	EmailVerificationMaxRequests   = 2  // 30秒内最多2次
	EmailVerificationDuration      = 30 // 30秒时间窗口
	emailRecipientMaxRequests      = 3
	emailRecipientDuration         = 10 * 60
)

func redisEmailVerificationRateLimiter(c *gin.Context) {
	allowed, _, ttlSeconds, err := redisFixedWindowTake(
		c.Request.Context(),
		redisIPRateLimitKey(EmailVerificationRateLimitMark, c.ClientIP()),
		EmailVerificationMaxRequests,
		EmailVerificationDuration,
	)
	if err != nil {
		memoryEmailVerificationRateLimiter(c)
		return
	}
	if allowed {
		c.Next()
		return
	}

	waitSeconds := int64(EmailVerificationDuration)
	if ttlSeconds > 0 {
		waitSeconds = ttlSeconds
	}

	common.ApiErrorStatus(c, http.StatusTooManyRequests, common.NewMessage("Please wait {{seconds}} seconds before requesting another verification code.", map[string]any{"seconds": waitSeconds}), gin.H{"error": gin.H{"code": "rate_limit_exceeded"}})
	c.Abort()
}

// EmailRecipientRateLimit shares a recipient's budget across public mail endpoints.
func EmailRecipientRateLimit() gin.HandlerFunc {
	inMemoryRateLimiter.Init(common.RateLimitKeyExpirationDuration)
	return func(c *gin.Context) {
		CheckEmailRecipientRateLimit(c, model.NormalizeEmail(c.Query("email")))
	}
}

// CheckEmailRecipientRateLimit also accepts the validated recipient from a JSON body.
func CheckEmailRecipientRateLimit(c *gin.Context, email string) {
	if common.Validate.Var(email, "required,email") != nil {
		return
	}
	local, domain, _ := strings.Cut(email, "@")
	if domain == "gmail.com" || domain == "googlemail.com" {
		local, _, _ = strings.Cut(local, "+")
		email = strings.ReplaceAll(local, ".", "") + "@gmail.com"
	}
	key := redisRateLimitNamespace + ":email:recipient:" + common.GenerateHMAC("email-recipient:"+email)
	if common.RedisEnabled {
		allowed, _, ttl, err := redisFixedWindowTake(c.Request.Context(), key, emailRecipientMaxRequests, emailRecipientDuration)
		if err == nil {
			if !allowed {
				writeAuthRateLimited(c, max(ttl, 1))
			}
			return
		}
	}
	if !inMemoryRateLimiter.Request(key, emailRecipientMaxRequests, emailRecipientDuration) {
		writeAuthRateLimited(c, emailRecipientDuration)
	}
}

func writeAuthRateLimited(c *gin.Context, retryAfterSeconds int64) {
	c.Header("Retry-After", strconv.FormatInt(retryAfterSeconds, 10))
	common.ApiErrorStatus(c, http.StatusTooManyRequests, common.NewMessage("Please try again later."), gin.H{"error": gin.H{"code": "rate_limit_exceeded"}})
	c.Abort()
}

func memoryEmailVerificationRateLimiter(c *gin.Context) {
	key := EmailVerificationRateLimitMark + ":" + c.ClientIP()

	if !inMemoryRateLimiter.Request(key, EmailVerificationMaxRequests, EmailVerificationDuration) {
		common.ApiErrorStatus(c, http.StatusTooManyRequests, common.NewMessage("Please wait before requesting another verification code."), gin.H{"error": gin.H{"code": "rate_limit_exceeded"}})
		c.Abort()
		return
	}

	c.Next()
}

func EmailVerificationRateLimit() gin.HandlerFunc {
	// Keep the fallback ready before requests arrive so a concurrent Redis
	// outage cannot race the in-memory limiter's first initialization.
	inMemoryRateLimiter.Init(common.RateLimitKeyExpirationDuration)
	return func(c *gin.Context) {
		if common.RedisEnabled {
			redisEmailVerificationRateLimiter(c)
		} else {
			memoryEmailVerificationRateLimiter(c)
		}
	}
}
