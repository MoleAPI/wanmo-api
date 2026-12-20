package router

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/authz"
	"github.com/QuantumNous/new-api/setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGatewayPolicy(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, i18n.Init())
	require.NoError(t, model.DB.AutoMigrate(&model.UserSession{}, &model.AuditLog{}, &model.Channel{}, &model.CasbinRule{}, &model.AuthzRole{}, &model.TopUp{}, &model.SubscriptionOrder{}))
	master, secure, origins, issuer := common.IsMasterNode, common.SessionCookieSecure, common.SessionCookieTrustedURLs, setting.OAuthIssuerUrl
	t.Cleanup(func() {
		common.IsMasterNode, common.SessionCookieSecure, common.SessionCookieTrustedURLs, setting.OAuthIssuerUrl = master, secure, origins, issuer
	})
	const trusted = "https://console.example.org"
	const other = "https://other.example.org"
	common.IsMasterNode, common.SessionCookieSecure, common.SessionCookieTrustedURLs = true, true, []string{trusted}
	setting.OAuthIssuerUrl = "https://api.example.org"
	require.NoError(t, authz.Init(model.DB))
	engine := gin.New()
	SetRouter(engine, WebAssets{IndexPage: []byte("dashboard")})
	handler := middleware.GatewayHeaders(engine)
	call := func(method, path, origin, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
			if path == "/api/user/logout" {
				id, err := service.ParseAccessToken(token)
				require.NoError(t, err)
				req.Header.Set("New-Api-User", strconv.Itoa(id.UserID))
			}
		}
		if method == http.MethodOptions {
			req.Header.Set("Access-Control-Request-Method", "GET")
			req.Header.Set("Access-Control-Request-Headers", "Authorization")
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		h := w.Result().Header
		assert.Equal(t, []string{"noindex, nofollow, noarchive"}, h.Values("X-Robots-Tag"), path)
		if path != "/api/status" && path != "/security" && path != "/robots.txt" {
			assert.Contains(t, h.Get("Cache-Control"), "no-store", path)
			assert.Empty(t, h.Get("CDN-Cache-Control"), path)
		}
		return w
	}
	for _, path := range []string{"/sitemap.xml", "/sitemap-index.xml", "/nested/map.xml.gz", "/llms.txt", "/llms-full.txt", "/.well-known/mcp.json", "/.well-known/other", "/missing.JSON?q=test", "/other.txt"} {
		w := call("GET", path, "", "")
		assert.Equal(t, http.StatusNotFound, w.Code, path)
		assert.NotContains(t, w.Body.String(), "dashboard")
	}
	assert.Equal(t, "no-cache", call("GET", "/robots.txt", "", "").Result().Header.Get("Cache-Control"))
	assert.Equal(t, "dashboard", call("GET", "/security", "", "").Body.String())
	metadata := call("GET", "/.well-known/oauth-protected-resource", "", "")
	assert.Contains(t, metadata.Body.String(), setting.OAuthIssuerUrl)
	setting.OAuthIssuerUrl = ""
	assert.Equal(t, 404, call("GET", "/.well-known/oauth-protected-resource", "", "").Code)
	status := call("GET", "/api/status", "", "")
	assert.NotContains(t, status.Body.String(), "localhost")
	assert.Contains(t, status.Result().Header.Get("Cache-Control"), "s-maxage=60")
	assert.Contains(t, status.Body.String(), `"passkey_display_name":"Wanmo"`)
	assert.Contains(t, status.Body.String(), `"docs_link":"https://wanmo.ai/en/docs"`)
	assert.Equal(t, 301, call("GET", "/api/channel", "", "").Code)
	for _, path := range []string{"/api/user/self", "/api/channel/", "/api/user/auth/refresh", "/pg/chat/completions"} {
		denied := call("OPTIONS", path, other, "")
		assert.Equal(t, 403, denied.Code)
		assert.Empty(t, denied.Header().Get("Access-Control-Allow-Origin"))
		allowed := call("OPTIONS", path, trusted, "")
		assert.Equal(t, 204, allowed.Code)
		assert.Equal(t, trusted, allowed.Header().Get("Access-Control-Allow-Origin"))
		assert.Equal(t, "true", allowed.Header().Get("Access-Control-Allow-Credentials"))
	}
	for _, origin := range []string{other, trusted} {
		w := call("OPTIONS", "/v1/chat/completions", origin, "")
		assert.Equal(t, 204, w.Code)
		assert.Equal(t, "*", w.Header().Get("Access-Control-Allow-Origin"))
		assert.Empty(t, w.Header().Get("Access-Control-Allow-Credentials"))
	}
	assert.Equal(t, 403, call("POST", "/api/user/auth/refresh", other, "").Code)
	assert.Equal(t, 403, call("POST", "/api/user/auth/logout", other, "").Code)
	assert.Equal(t, 403, call("GET", "/api/user/logout", other, "").Code)
	for _, path := range []string{"/api/user/topup/self", "/api/token/", "/api/user/topup/info"} {
		call("GET", path, "", "")
	}
	for _, path := range []string{"/api/stripe/webhook", "/api/webhooks/gentlemail", "/v1/messages", "/v1beta/models/sample:generateContent"} {
		call("POST", path, "", "")
	}
	for _, tc := range []struct {
		name              string
		role, self, admin int
	}{
		{"anonymous", 0, 401, 401}, {"member", common.RoleCommonUser, 200, 403}, {"operator", common.RoleAdminUser, 200, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := ""
			if tc.role != 0 {
				user := model.User{Username: tc.name, AffCode: tc.name, Role: tc.role, Status: common.UserStatusEnabled, Group: "default", AuthVersion: 1}
				require.NoError(t, model.DB.Create(&user).Error)
				session, err := service.CreateLoginSession(user.Id, "password", "", "test")
				require.NoError(t, err)
				token = session.AccessToken
			}
			for _, host := range []string{"https://api.example.org", trusted} {
				self := call("GET", host+"/api/user/self", trusted, token)
				assert.Equal(t, tc.self, self.Code)
				assert.Equal(t, trusted, self.Header().Get("Access-Control-Allow-Origin"))
				if token != "" {
					assert.Contains(t, self.Body.String(), `"username":"`+tc.name+`"`)
				}
				admin := call("GET", host+"/api/ims/v1/capabilities", other, token)
				assert.Equal(t, tc.admin, admin.Code)
				assert.Empty(t, admin.Header().Get("Access-Control-Allow-Origin"))
			}
			if tc.role == common.RoleCommonUser {
				missing := call("GET", "/api/user/logout", "", token)
				require.Equal(t, http.StatusForbidden, missing.Code)
				assert.Contains(t, missing.Body.String(), "AUTH_ORIGIN_FORBIDDEN")
				assert.Equal(t, http.StatusForbidden, call("POST", "/api/user/auth/logout", other, token).Code)
				assert.Equal(t, http.StatusOK, call("GET", "/api/user/self", trusted, token).Code)
				require.Equal(t, http.StatusOK, call("POST", "/api/user/auth/logout", trusted, token).Code)
				assert.Equal(t, http.StatusUnauthorized, call("GET", "/api/user/self", trusted, token).Code)
			}
		})
	}
}

func TestGatewayUpstreamHeaders(t *testing.T) {
	for _, name := range []string{"Access-Control-Allow-Origin", "access-control-allow-credentials", "Cache-Control", "CDN-Cache-Control", "Cloudflare-CDN-Cache-Control", "X-Robots-Tag", "Set-Cookie"} {
		assert.False(t, service.ShouldCopyUpstreamHeader(nil, name, nil), name)
	}
	assert.True(t, service.ShouldCopyUpstreamHeader(nil, "Content-Type", nil))
}

func TestGatewayRefreshCookie(t *testing.T) {
	secure := common.SessionCookieSecure
	t.Cleanup(func() { common.SessionCookieSecure = secure })
	common.SessionCookieSecure = true
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	service.WriteRefreshCookie(c, "sample")
	cookies := w.Result().Cookies()
	require.Len(t, cookies, 2)
	for _, cookie := range cookies {
		assert.Empty(t, cookie.Domain)
		assert.True(t, cookie.Secure)
		assert.Equal(t, http.SameSiteStrictMode, cookie.SameSite)
		if cookie.Name == service.RefreshCookieName {
			assert.True(t, cookie.HttpOnly)
			assert.Equal(t, "/api/user/auth", cookie.Path)
		} else {
			assert.Equal(t, service.SessionHintCookieName, cookie.Name)
			assert.Equal(t, service.SessionHintCookieValue, cookie.Value)
			assert.False(t, cookie.HttpOnly)
		}
	}
}
