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

func takeEmailRequest(c *gin.Context, redisKey, memoryKey string, limit int, duration int64) (bool, int64) {
	if common.RedisEnabled {
		allowed, _, retry, err := redisFixedWindowTakeWithTTL(c.Request.Context(), redisKey, limit, duration, "PTTL")
		if err == nil {
			return allowed, retry
		}
	}
	return inMemoryRateLimiter.RequestWithRetryAfter(memoryKey, limit, duration)
}

func writeEmailRateLimited(c *gin.Context, retry int64, message *common.Message) {
	c.Header("Retry-After", strconv.FormatInt(retry, 10))
	common.ApiErrorStatus(c, http.StatusTooManyRequests, message, gin.H{
		"error": gin.H{"code": "rate_limit_exceeded"},
		"data":  gin.H{"retry_after_seconds": retry},
	})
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
	if allowed, retry := takeEmailRequest(c, key, key, emailRecipientMaxRequests, emailRecipientDuration); !allowed {
		writeEmailRateLimited(c, retry, common.NewMessage("Please try again later."))
	}
}

func writeAuthRateLimited(c *gin.Context, retryAfterSeconds int64) {
	c.Header("Retry-After", strconv.FormatInt(retryAfterSeconds, 10))
	common.ApiErrorStatus(c, http.StatusTooManyRequests, common.NewMessage("Please try again later."), gin.H{"error": gin.H{"code": "rate_limit_exceeded"}})
	c.Abort()
}

func EmailVerificationRateLimit() gin.HandlerFunc {
	// Keep the fallback ready before requests arrive so a concurrent Redis
	// outage cannot race the in-memory limiter's first initialization.
	inMemoryRateLimiter.Init(common.RateLimitKeyExpirationDuration)
	return func(c *gin.Context) {
		ip := c.ClientIP()
		allowed, retry := takeEmailRequest(c, redisIPRateLimitKey(EmailVerificationRateLimitMark, ip),
			EmailVerificationRateLimitMark+":"+ip, EmailVerificationMaxRequests, EmailVerificationDuration)
		if !allowed {
			writeEmailRateLimited(c, retry, common.NewMessage("Please wait {{seconds}} seconds before requesting another verification code.", map[string]any{"seconds": retry}))
			return
		}
		c.Next()
	}
}
