package middleware

import (
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/gin-gonic/gin"
)

var turnstileClient = &http.Client{
	Timeout: 10 * time.Second,
	CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

type turnstileCheckResponse struct {
	Success    bool     `json:"success"`
	ErrorCodes []string `json:"error-codes"`
}

func verifyTurnstile(c *gin.Context, secret, response string) bool {
	if response == "" || len(response) > 2048 || strings.TrimSpace(secret) == "" {
		return false
	}
	form := url.Values{"secret": {secret}, "response": {response}}
	if ip, err := netip.ParseAddr(c.ClientIP()); err == nil {
		ip = ip.Unmap()
		if ip.IsGlobalUnicast() && !ip.IsPrivate() {
			form.Set("remoteip", ip.String())
		}
	}
	req, err := http.NewRequestWithContext(c.Request.Context(), http.MethodPost,
		"https://challenges.cloudflare.com/turnstile/v0/siteverify", strings.NewReader(form.Encode()))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := turnstileClient.Do(req)
	if err != nil {
		logger.LogWarn(c, common.LogText("Turnstile verification unavailable"))
		return false
	}
	defer resp.Body.Close()
	const maxBody = 16 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	var result turnstileCheckResponse
	if err != nil || len(body) > maxBody || common.Unmarshal(body, &result) != nil {
		logger.LogWarn(c, common.LogText("Turnstile verification returned an invalid response"))
		return false
	}
	if resp.StatusCode == http.StatusOK && result.Success {
		return c.Request.Context().Err() == nil
	}
	for i, code := range result.ErrorCodes {
		switch code {
		case "missing-input-secret", "invalid-input-secret", "missing-input-response", "invalid-input-response",
			"bad-request", "timeout-or-duplicate", "internal-error":
		default:
			result.ErrorCodes[i] = "unknown-error"
		}
	}
	logger.LogWarn(c, common.LogText("Turnstile verification rejected (http_status=%d, error_codes=%s)", resp.StatusCode, strings.Join(result.ErrorCodes, ",")))
	return false
}

func TurnstileCheck() gin.HandlerFunc {
	return func(c *gin.Context) {
		common.OptionMapRWMutex.RLock()
		enabled, secret := common.TurnstileCheckEnabled, common.TurnstileSecretKey
		common.OptionMapRWMutex.RUnlock()
		if !enabled {
			c.Next()
			return
		}
		token := strings.TrimSpace(c.Query("turnstile"))
		if token == "" || !verifyTurnstile(c, secret, token) {
			c.AbortWithStatusJSON(http.StatusOK, gin.H{
				"success": false,
				"error":   gin.H{"code": "turnstile_failed"},
				"message": "Turnstile verification failed, please refresh and try again!",
			})
			return
		}
		c.Next()
	}
}

// TurnstileCheckAnonymous challenges only callers without a dashboard session.
// The OAuth start was the one way to create an account without a challenge (a
// Google Workspace farm, 2026-10-06), while linking a provider from a
// logged-in account has nothing to gain from one.
func TurnstileCheckAnonymous() gin.HandlerFunc {
	check := TurnstileCheck()
	return func(c *gin.Context) {
		if c.GetInt("id") > 0 {
			c.Next()
			return
		}
		check(c)
	}
}
