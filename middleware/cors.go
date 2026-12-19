package middleware

import (
	"net/http"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/gin-gonic/gin"
)

// Dashboard requests may use credentials only from configured browser origins.
// API-key clients keep wildcard access without cookie credentials.
func CORS() gin.HandlerFunc {
	return func(c *gin.Context) {
		header := c.Writer.Header()
		path := c.Request.URL.Path
		dashboard := strings.HasPrefix(path, "/api/") || strings.HasPrefix(path, "/pg/") || strings.HasPrefix(path, "/oauth/v1/authorize/")
		if path == "/api/log/token" || path == "/api/usage/token/" {
			dashboard = false
		}
		if dashboard {
			header.Add("Vary", "Origin")
		}
		origin := c.GetHeader("Origin")
		if origin == "" {
			c.Next()
			return
		}
		if dashboard {
			normalized, err := common.NormalizeOrigin(origin)
			if err != nil || len(c.Request.Header.Values("Origin")) != 1 || !slices.Contains(common.SessionCookieTrustedURLs, normalized) {
				if c.Request.Method == http.MethodOptions && c.GetHeader("Access-Control-Request-Method") != "" {
					c.AbortWithStatus(http.StatusForbidden)
					return
				}
				// Some callbacks are cross-site form posts. CORS governs reads, not writes.
				c.Next()
				return
			}
			header.Set("Access-Control-Allow-Origin", origin)
			header.Set("Access-Control-Allow-Credentials", "true")
		} else {
			header.Set("Access-Control-Allow-Origin", "*")
			header.Del("Access-Control-Allow-Credentials")
		}
		if c.Request.Method != http.MethodOptions || c.GetHeader("Access-Control-Request-Method") == "" {
			c.Next()
			return
		}
		header.Add("Vary", "Access-Control-Request-Method")
		header.Add("Vary", "Access-Control-Request-Headers")
		header.Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		// Echoed rather than "*": the wildcard never covers Authorization.
		if requested := c.GetHeader("Access-Control-Request-Headers"); requested != "" {
			header.Set("Access-Control-Allow-Headers", requested)
		}
		header.Set("Access-Control-Max-Age", "43200")
		c.AbortWithStatus(http.StatusNoContent)
	}
}

func Version() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("X-New-Api-Version", common.Version)
		c.Next()
	}
}
