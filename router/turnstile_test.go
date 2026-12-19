package router

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type turnstileTransport func(*http.Request) (*http.Response, error)

func (f turnstileTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTurnstileAuthRoutes(t *testing.T) {
	oldTransport, oldWriter := http.DefaultTransport, gin.DefaultErrorWriter
	oldEnabled, oldSecret := common.TurnstileCheckEnabled, common.TurnstileSecretKey
	oldCritical, oldGlobal := common.CriticalRateLimitEnable, common.GlobalApiRateLimitEnable
	t.Cleanup(func() {
		http.DefaultTransport, gin.DefaultErrorWriter = oldTransport, oldWriter
		common.TurnstileCheckEnabled, common.TurnstileSecretKey = oldEnabled, oldSecret
		common.CriticalRateLimitEnable, common.GlobalApiRateLimitEnable = oldCritical, oldGlobal
	})
	common.TurnstileCheckEnabled, common.TurnstileSecretKey = true, "fixture"
	common.CriticalRateLimitEnable, common.GlobalApiRateLimitEnable = false, false
	engine := gin.New()
	require.NoError(t, engine.SetTrustedProxies(nil))
	setupRelayRouterTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.UserSession{}))
	user := model.User{Username: "turnstile-test", Status: common.UserStatusEnabled, Role: common.RoleCommonUser, Group: "default", AuthVersion: 1}
	require.NoError(t, model.DB.Create(&user).Error)
	session, err := service.CreateLoginSession(user.Id, "password", "127.0.0.1", "test")
	require.NoError(t, err)
	SetApiRouter(engine, newOpenAPIEngine())
	for _, route := range []struct{ method, path string }{
		{"POST", "/api/user/login"}, {"GET", "/api/oauth/state"}, {"POST", "/api/oauth/state"},
	} {
		for _, scenario := range []string{"accepted", "private proxy", "HTTP error", "malformed", "oversized reply", "redirect", "expired or reused", "timeout", "cancel", "session", "missing", "oversized token", "disabled"} {
			run := func(t *testing.T) {
				var logs bytes.Buffer
				gin.DefaultErrorWriter = &logs
				authenticated := scenario == "session"
				common.TurnstileCheckEnabled = scenario != "disabled"
				token := "sample"
				if scenario == "missing" || authenticated || scenario == "disabled" {
					token = ""
				}
				if scenario == "oversized token" {
					token = strings.Repeat("x", 2049)
				}
				req := httptest.NewRequest(route.method, route.path+"?turnstile="+token, strings.NewReader("{}"))
				if route.method == http.MethodGet {
					req.URL.RawQuery += "&redirect_uri=invalid"
				}
				if authenticated {
					req.Header.Set("Authorization", "Bearer "+session.AccessToken)
				}
				req.Header.Set("Content-Type", "application/json")
				req.RemoteAddr = "8.8.8.8:1234"
				if scenario == "private proxy" {
					req.RemoteAddr = "[::ffff:10.1.2.3]:1234"
				}
				ctx, cancel := context.WithCancel(req.Context())
				defer cancel()
				calls := 0
				http.DefaultTransport = turnstileTransport(func(r *http.Request) (*http.Response, error) {
					calls++
					require.Equal(t, "https://challenges.cloudflare.com/turnstile/v0/siteverify", r.URL.String())
					require.Equal(t, http.MethodPost, r.Method)
					require.NoError(t, r.ParseForm())
					assert.Equal(t, "sample", r.PostForm.Get("response"))
					assert.Equal(t, "fixture", r.PostForm.Get("secret"))
					if scenario == "private proxy" {
						assert.NotContains(t, r.PostForm, "remoteip")
					} else {
						assert.Equal(t, "8.8.8.8", r.PostForm.Get("remoteip"))
					}
					status, body := http.StatusOK, `{"success":true}`
					headers := http.Header{}
					switch scenario {
					case "timeout", "cancel":
						deadline, ok := r.Context().Deadline()
						require.True(t, ok)
						require.LessOrEqual(t, time.Until(deadline), 10*time.Second)
						if scenario == "cancel" {
							cancel()
						}
						select {
						case <-r.Context().Done():
						case <-time.After(11 * time.Second):
							t.Fatal("verification did not stop")
						}
						if scenario == "cancel" {
							require.ErrorIs(t, r.Context().Err(), context.Canceled)
						} else {
							require.ErrorIs(t, r.Context().Err(), context.DeadlineExceeded)
						}
						return nil, errors.New("private diagnostic")
					case "HTTP error":
						status, body = 400, `{"success":true,"error-codes":["invalid-input-secret","private diagnostic"]}`
					case "expired or reused":
						body = `{"success":false,"error-codes":["timeout-or-duplicate"]}`
					case "malformed":
						body = `{"success":true}junk`
					case "oversized reply":
						body += strings.Repeat(" ", 16<<10)
					case "redirect":
						status = 307
						headers.Set("Location", "https://example.invalid/")
					}
					return &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(body))}, nil
				})
				rec := httptest.NewRecorder()
				engine.ServeHTTP(rec, req.WithContext(ctx))
				require.Equal(t, http.StatusOK, rec.Code)
				var reply struct {
					Success bool
					Message string
				}
				require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &reply))
				if token == "" || scenario == "oversized token" {
					assert.Zero(t, calls)
				} else {
					assert.Equal(t, 1, calls)
				}
				if scenario == "accepted" || scenario == "private proxy" || scenario == "disabled" || (authenticated && route.path == "/api/oauth/state") {
					// Empty credentials/provider reach the entry point's own validation.
					if route.method == http.MethodGet {
						assert.Equal(t, "The redirect URI is not in the list of allowed origins", reply.Message)
					} else {
						assert.Equal(t, "Invalid parameters", reply.Message)
					}
				} else {
					assert.JSONEq(t, `{"success":false,"error":{"code":"turnstile_failed"},"message":"Turnstile verification failed, please refresh and try again!"}`, rec.Body.String())
				}
				assert.NotContains(t, logs.String(), "private diagnostic")
				if scenario == "HTTP error" {
					assert.Contains(t, logs.String(), "invalid-input-secret,unknown-error")
				}
				if scenario == "expired or reused" {
					assert.Contains(t, logs.String(), "timeout-or-duplicate")
				}
			}
			t.Run(route.method+route.path+"/"+scenario, func(t *testing.T) {
				if scenario == "timeout" {
					synctest.Test(t, run)
				} else {
					run(t)
				}
			})
		}
	}
}
