package controller

import (
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

type emailHTTPTransport func(*http.Request) (*http.Response, error)

func (transport emailHTTPTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func configureEmailDelivery(t *testing.T, options map[string]string) {
	t.Helper()
	common.OptionMapRWMutex.Lock()
	original := common.OptionMap
	common.OptionMap = options
	common.OptionMapRWMutex.Unlock()
	originalTransport := http.DefaultTransport
	originalFrom, originalAccount, originalServer := common.SMTPFrom, common.SMTPAccount, common.SMTPServer
	common.SMTPFrom, common.SMTPAccount, common.SMTPServer = "", "", ""
	t.Cleanup(func() {
		common.OptionMapRWMutex.Lock()
		common.OptionMap = original
		common.OptionMapRWMutex.Unlock()
		http.DefaultTransport = originalTransport
		common.SMTPFrom, common.SMTPAccount, common.SMTPServer = originalFrom, originalAccount, originalServer
	})
}

func TestResendDeliversThroughSelectedProvider(t *testing.T) {
	configureEmailDelivery(t, map[string]string{"EmailProvider": "resend", "ResendApiKey": "test-key", "ResendFrom": "New API <sender@example.com>"})
	calls := 0
	http.DefaultTransport = emailHTTPTransport(func(request *http.Request) (*http.Response, error) {
		calls++
		assert.Equal(t, "https://api.resend.com/emails", request.URL.String())
		assert.Equal(t, http.MethodPost, request.Method)
		assert.Equal(t, "Bearer test-key", request.Header.Get("Authorization"))
		assert.Equal(t, "application/json", request.Header.Get("Content-Type"))
		_, hasDeadline := request.Context().Deadline()
		assert.True(t, hasDeadline, "email delivery must have a bounded wait")
		var body struct {
			From    string   `json:"from"`
			To      []string `json:"to"`
			Subject string   `json:"subject"`
			HTML    string   `json:"html"`
		}
		require.NoError(t, common.DecodeJson(request.Body, &body))
		assert.Equal(t, `"New API" <sender@example.com>`, body.From)
		assert.Equal(t, []string{"one@example.com", "two@example.com"}, body.To)
		assert.Equal(t, "验证码", body.Subject)
		assert.Equal(t, "<p>123456</p>", body.HTML)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"id":"email-test-id"}`)), Header: make(http.Header)}, nil
	})
	require.NoError(t, common.SendEmail("验证码", "one@example.com; two@example.com", "<p>123456</p>"))
	assert.Equal(t, 1, calls, "no SMTP configuration is needed and no duplicate request is made")
}

func TestResendFailuresDoNotRetryFallbackOrExposeSensitiveContent(t *testing.T) {
	for _, status := range []int{302, 400, 401, 403, 429, 500} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			configureEmailDelivery(t, map[string]string{"EmailProvider": "resend", "ResendApiKey": "test-key", "ResendFrom": "sender@example.com"})
			calls := 0
			http.DefaultTransport = emailHTTPTransport(func(request *http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: status, Header: http.Header{"Location": []string{"https://untrusted.example/emails"}}, Body: io.NopCloser(strings.NewReader(`{"message":"test-key 123456 reset-token"}`))}, nil
			})
			err := common.SendEmail("verification", "one@example.com", "123456 reset-token")
			require.EqualError(t, err, "Resend email delivery failed (HTTP "+strconv.Itoa(status)+")")
			assert.Equal(t, 1, calls, "do not retry or follow redirects")
		})
	}
}

func TestResendRejectsIncompleteOrInvalidConfigurationBeforeSending(t *testing.T) {
	tests := []struct{ name, key, from, receiver string }{
		{"missing key", "", "sender@example.com", "one@example.com"},
		{"header injection", "key\r\nInjected: value", "sender@example.com", "one@example.com"},
		{"missing sender", "test-key", "", "one@example.com"},
		{"invalid sender", "test-key", "bad-address", "one@example.com"},
		{"invalid recipient", "test-key", "sender@example.com", "bad-address"},
		{"empty recipient", "test-key", "sender@example.com", ""},
		{"too many recipients", "test-key", "sender@example.com", strings.Repeat("one@example.com;", 50) + "two@example.com"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			configureEmailDelivery(t, map[string]string{"EmailProvider": "resend", "ResendApiKey": test.key, "ResendFrom": test.from})
			http.DefaultTransport = emailHTTPTransport(func(*http.Request) (*http.Response, error) {
				t.Fatal("invalid settings must not make a request")
				return nil, errors.New("unexpected request")
			})
			err := common.SendEmail("verification", test.receiver, "123456")
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "123456")
			assert.NotContains(t, err.Error(), "test-key")
		})
	}
}

func TestResendRejectsMalformedSuccessAndSanitizesTransportErrors(t *testing.T) {
	for _, body := range []string{`{}`, `not json`, `{"id":false}`, `{"id":""}`} {
		t.Run(body, func(t *testing.T) {
			configureEmailDelivery(t, map[string]string{"EmailProvider": "resend", "ResendApiKey": "test-key", "ResendFrom": "sender@example.com"})
			http.DefaultTransport = emailHTTPTransport(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
			})
			require.EqualError(t, common.SendEmail("verification", "one@example.com", "123456"), "Invalid Resend delivery response")
		})
	}
	configureEmailDelivery(t, map[string]string{"EmailProvider": "resend", "ResendApiKey": "test-key", "ResendFrom": "sender@example.com"})
	http.DefaultTransport = emailHTTPTransport(func(*http.Request) (*http.Response, error) { return nil, errors.New("test-key 123456 reset-token") })
	require.EqualError(t, common.SendEmail("verification", "one@example.com", "123456"), "Resend request failed")
}

func TestSMTPAndLegacyConfigurationNeverUseResend(t *testing.T) {
	for _, provider := range []string{"", "smtp", "invalid"} {
		t.Run("provider="+provider, func(t *testing.T) {
			configureEmailDelivery(t, map[string]string{"EmailProvider": provider, "ResendApiKey": "test-key", "ResendFrom": "sender@example.com"})
			http.DefaultTransport = emailHTTPTransport(func(*http.Request) (*http.Response, error) {
				t.Fatal("SMTP and unknown providers must not invoke Resend")
				return nil, errors.New("unexpected request")
			})
			require.Error(t, common.SendEmail("verification", "one@example.com", "123456"))
		})
	}
}

func TestEmailOptionsNeverReturnResendCredentials(t *testing.T) {
	configureEmailDelivery(t, map[string]string{"EmailProvider": "resend", "ResendApiKey": "private-email-credential", "ResendFrom": "sender@example.com"})
	response := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(response)
	context.Request = httptest.NewRequest(http.MethodGet, "/api/option/", nil)
	fuegoNoBody(GetOptions)(context)
	require.Equal(t, http.StatusOK, response.Code)
	assert.NotContains(t, response.Body.String(), "private-email-credential")
	assert.NotContains(t, response.Body.String(), "ResendApiKey")
	assert.Contains(t, response.Body.String(), "ResendFrom")
	assert.Contains(t, response.Body.String(), `"key":"ResendKeyConfigured","value":"true"`)
}

func TestEmailProviderOptionRejectsInvalidValues(t *testing.T) {
	for _, provider := range []string{"", "both", "SMTP", "smtp,resend"} {
		t.Run(provider, func(t *testing.T) {
			configureEmailDelivery(t, map[string]string{"EmailProvider": "smtp"})
			body, err := common.Marshal(dto.OptionUpdateRequest{Key: "EmailProvider", Value: provider})
			require.NoError(t, err)
			response := httptest.NewRecorder()
			context, _ := gin.CreateTestContext(response)
			context.Request = httptest.NewRequest(http.MethodPut, "/api/option/", strings.NewReader(string(body)))
			fuegoWithBody(UpdateOption)(context)
			assert.Contains(t, response.Body.String(), `"success":false`)
			assert.Contains(t, response.Body.String(), `"message":"Email sending method must be SMTP, Resend, or GentleMail"`)
			assert.Equal(t, "smtp", common.OptionMap["EmailProvider"])
		})
	}
}

func TestEmailProviderCannotActivateIncompleteResend(t *testing.T) {
	for name, settings := range map[string]map[string]string{
		"missing key":    {"ResendFrom": "sender@example.com"},
		"missing sender": {"ResendApiKey": "test-key"},
		"invalid sender": {"ResendApiKey": "test-key", "ResendFrom": "invalid"},
		"invalid key":    {"ResendApiKey": "key\r\nInjected: value", "ResendFrom": "sender@example.com"},
	} {
		t.Run(name, func(t *testing.T) {
			settings["EmailProvider"] = "smtp"
			configureEmailDelivery(t, settings)
			response := httptest.NewRecorder()
			context, _ := gin.CreateTestContext(response)
			context.Request = httptest.NewRequest(http.MethodPut, "/api/option/", strings.NewReader(`{"key":"EmailProvider","value":"resend"}`))
			require.NotPanics(t, func() { fuegoWithBody(UpdateOption)(context) }, "invalid activation must fail before accessing storage")
			assert.Contains(t, response.Body.String(), `"success":false`)
			assert.Contains(t, response.Body.String(), `"message":"Resend `)
			assert.Equal(t, "smtp", common.OptionMap["EmailProvider"])
			assert.NotContains(t, response.Body.String(), "test-key")
		})
	}
}

func TestResendSettingsChangesKeepActiveDeliveryWorking(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Option{}))
	previousDB, previousRedis := model.DB, common.RedisEnabled
	model.DB, common.RedisEnabled = db, false
	t.Cleanup(func() { model.DB, common.RedisEnabled = previousDB, previousRedis })

	tests := []struct {
		name, provider, key, value string
		saved                      bool
	}{
		{"active sender the parser rejects", "resend", "ResendFrom", "notify..team@example.com", false},
		{"active key cleared", "resend", "ResendApiKey", " ", false},
		{"active sender renamed", "resend", "ResendFrom", `"New API" <notify@example.com>`, true},
		{"inactive sender saved before its key", "smtp", "ResendFrom", "notify@example.com", true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			settings := map[string]string{"EmailProvider": test.provider, "ResendApiKey": "test-key", "ResendFrom": "sender@example.com"}
			if test.provider == "smtp" {
				settings["ResendApiKey"] = ""
			}
			configureEmailDelivery(t, settings)
			before := settings[test.key]
			body, err := common.Marshal(dto.OptionUpdateRequest{Key: test.key, Value: test.value})
			require.NoError(t, err)
			response := httptest.NewRecorder()
			context, _ := gin.CreateTestContext(response)
			context.Request = httptest.NewRequest(http.MethodPut, "/api/option/", strings.NewReader(string(body)))
			fuegoWithBody(UpdateOption)(context)
			if test.saved {
				assert.Contains(t, response.Body.String(), `"success":true`)
				assert.Equal(t, test.value, common.OptionMap[test.key])
				return
			}
			assert.Contains(t, response.Body.String(), `"message":"Resend `)
			assert.Equal(t, before, common.OptionMap[test.key])
		})
	}
}

func TestEmailKeyStatusIsDerivedAndReadOnly(t *testing.T) {
	configureEmailDelivery(t, map[string]string{"EmailProvider": "smtp", "ResendKeyConfigured": "true"})
	response := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(response)
	context.Request = httptest.NewRequest(http.MethodGet, "/api/option/", nil)
	fuegoNoBody(GetOptions)(context)
	assert.Contains(t, response.Body.String(), `"key":"ResendKeyConfigured","value":"false"`)
	assert.NotContains(t, response.Body.String(), `"value":"true"`)

	response = httptest.NewRecorder()
	context, _ = gin.CreateTestContext(response)
	context.Request = httptest.NewRequest(http.MethodPut, "/api/option/", strings.NewReader(`{"key":"ResendKeyConfigured","value":true}`))
	fuegoWithBody(UpdateOption)(context)
	assert.Contains(t, response.Body.String(), `"success":false`)
	assert.Contains(t, response.Body.String(), "read-only")
}

func TestGentleMailSendsHTMLThroughSelectedProvider(t *testing.T) {
	for _, status := range []int{201, 200, 307, 401} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "/api/v1/send", r.URL.Path)
				assert.Equal(t, "Bearer gm_test-only", r.Header.Get("Authorization"))
				assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
				body, err := io.ReadAll(r.Body)
				if assert.NoError(t, err) {
					assert.JSONEq(t, `{"from":"notify@example.com","to":["one@example.com","two@example.com"],"subject":"验证码","html":"<p>test-code</p>"}`, string(body))
				}
				w.Header().Set("Location", "/must-not-follow")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"message":"gm_test-only test-code"}`)
			}))
			defer server.Close()
			configureEmailDelivery(t, map[string]string{
				"EmailProvider": "gentlemail", "GentleMailApiKey": "gm_test-only",
				"GentleMailFrom": "notify@example.com", "GentleMailBaseURL": server.URL + "///",
			})
			http.DefaultTransport = server.Client().Transport
			err := common.SendEmail("验证码", "one@example.com; two@example.com", "<p>test-code</p>")
			if status == http.StatusCreated {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, fmt.Sprintf("GentleMail email delivery failed (HTTP %d)", status))
			}
			assert.EqualValues(t, 1, requests.Load())
		})
	}
}

func TestPublicEmailResponsesDoNotWaitForDelivery(t *testing.T) {
	db := setupManageUserTestDB(t)
	const signup, reset = "new@example.org", "existing@example.org"
	require.NoError(t, db.Create(&model.User{Username: "existing", Email: reset, Status: common.UserStatusEnabled}).Error)
	register, password := common.RegisterEnabled, common.PasswordRegisterEnabled
	verification, login := common.EmailVerificationEnabled, common.PasswordLoginEnabled
	common.RegisterEnabled, common.PasswordRegisterEnabled = true, true
	common.EmailVerificationEnabled, common.PasswordLoginEnabled = true, true
	t.Cleanup(func() {
		common.RegisterEnabled, common.PasswordRegisterEnabled = register, password
		common.EmailVerificationEnabled, common.PasswordLoginEnabled = verification, login
		common.DeleteKey(signup, common.EmailVerificationPurpose)
		common.DeleteKey(reset, common.PasswordResetPurpose)
	})
	configureEmailDelivery(t, map[string]string{"EmailProvider": "resend", "ResendApiKey": "test-key", "ResendFrom": "sender@example.org"})
	engine := gin.New()
	engine.GET("/api/verification", fuegoWithParams(SendEmailVerification))
	engine.GET("/api/reset_password", fuegoWithParams(SendPasswordResetEmail))
	for _, path := range []string{"/api/verification?email=" + signup, "/api/reset_password?email=" + reset} {
		t.Run(path, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				defer close(release)
				var delivering bool
				http.DefaultTransport = emailHTTPTransport(func(req *http.Request) (*http.Response, error) {
					delivering = true
					<-release
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"id":"sent"}`))}, nil
				})
				var result *httptest.ResponseRecorder
				go func() {
					rec := httptest.NewRecorder()
					engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
					result = rec
				}()
				synctest.Wait()
				require.True(t, delivering)
				require.NotNil(t, result, "the handler must return while the provider is still blocked")
				assert.Equal(t, http.StatusOK, result.Code)
				assert.JSONEq(t, `{"success":true,"message":""}`, result.Body.String())
			})
		})
	}
}

func TestGentleMailOptionsGuardActivationAndRedactCredentials(t *testing.T) {
	settings := map[string]string{
		"EmailProvider": "smtp", "GentleMailBaseURL": common.DefaultGentleMailBaseURL,
		"GentleMailFrom": common.DefaultGentleMailFrom, "GentleMailWebhookSecret": "whsec_test-only",
		"GentleMailKeyConfigured": "true",
	}
	configureEmailDelivery(t, settings)
	update := func(key, value string) string {
		t.Helper()
		body, err := common.Marshal(dto.OptionUpdateRequest{Key: key, Value: value})
		require.NoError(t, err)
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodPut, "/api/option/", strings.NewReader(string(body)))
		fuegoWithBody(UpdateOption)(ctx)
		return recorder.Body.String()
	}
	read := func() string {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodGet, "/api/option/", nil)
		fuegoNoBody(GetOptions)(ctx)
		return recorder.Body.String()
	}
	assert.Contains(t, read(), `"key":"GentleMailKeyConfigured","value":"false"`)
	assert.Contains(t, update("EmailProvider", "gentlemail"), "GentleMail API key is not configured or invalid")
	assert.Contains(t, update("GentleMailKeyConfigured", "true"), "read-only")
	assert.Contains(t, update("GentleMailWebhookSecret", "invalid"), "Enter a valid GentleMail webhook signing secret")

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, sqlDB.Close()) })
	require.NoError(t, db.AutoMigrate(&model.Option{}))
	previousDB, previousRedis := model.DB, common.RedisEnabled
	model.DB, common.RedisEnabled = db, false
	t.Cleanup(func() { model.DB, common.RedisEnabled = previousDB, previousRedis })
	assert.Contains(t, update("GentleMailApiKey", "gm_test-only"), `"success":true`)
	assert.Contains(t, update("GentleMailFrom", ""), `"success":true`)
	assert.Contains(t, update("EmailProvider", "gentlemail"), "Enter a valid sender email address")
	assert.Contains(t, update("GentleMailFrom", "notify@example.com"), `"success":true`)
	assert.Contains(t, update("EmailProvider", "gentlemail"), "Enter a valid HTTPS base URL")
	assert.Contains(t, update("GentleMailBaseURL", "https://mail.example.com"), `"success":true`)
	assert.Contains(t, update("EmailProvider", "gentlemail"), `"success":true`)
	assert.Contains(t, update("GentleMailFrom", ""), "Enter a valid sender email address")
	assert.Contains(t, update("GentleMailApiKey", ""), "GentleMail API key is not configured or invalid")
	assert.Contains(t, update("GentleMailBaseURL", ""), "Enter a valid HTTPS base URL")
	assert.Contains(t, update("GentleMailBaseURL", "http://mail.example.com"), "Enter a valid HTTPS base URL")
	result := read()
	assert.Contains(t, result, `"key":"GentleMailKeyConfigured","value":"true"`)
	for _, secret := range []string{"GentleMailApiKey", "GentleMailWebhookSecret", "gm_test-only", "whsec_test-only"} {
		assert.NotContains(t, result, secret)
	}
}

func postGentleMailWebhook(body, secret, timestamp, event, id string) int {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = io.WriteString(mac, timestamp+"."+body)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/webhooks/gentlemail", strings.NewReader(body))
	ctx.Request.Header.Set("X-GentleMail-Timestamp", timestamp)
	ctx.Request.Header.Set("X-GentleMail-Signature", fmt.Sprintf("v1=%x", mac.Sum(nil)))
	ctx.Request.Header.Set("X-GentleMail-Event", event)
	ctx.Request.Header.Set("X-GentleMail-Delivery", id)
	GentleMailWebhook(ctx)
	ctx.Writer.WriteHeaderNow()
	return recorder.Code
}

func TestGentleMailWebhookChecksSignatureAndTimestampBeforeParsing(t *testing.T) {
	const secret = "whsec_test-only"
	configureEmailDelivery(t, map[string]string{"GentleMailWebhookSecret": secret})
	now := time.Now()
	timestamp := strconv.FormatInt(now.Unix(), 10)
	ping := "{\n  \"data\": { \"webhook\": \"Test\" }\n}"
	assert.Equal(t, http.StatusNoContent, postGentleMailWebhook(ping, secret, timestamp, "ping", "test-ping"))
	assert.Equal(t, http.StatusUnauthorized, postGentleMailWebhook("{bad JSON", strings.TrimPrefix(secret, "whsec_"), timestamp, "ping", "test-ping"))
	assert.Equal(t, http.StatusBadRequest, postGentleMailWebhook("{bad JSON", secret, timestamp, "ping", "test-ping"))
	for _, offset := range []time.Duration{-6 * time.Minute, 6 * time.Minute} {
		assert.Equal(t, http.StatusUnauthorized, postGentleMailWebhook(ping, secret, strconv.FormatInt(now.Add(offset).Unix(), 10), "ping", "test-ping"))
	}
	assert.Equal(t, http.StatusUnauthorized, postGentleMailWebhook(ping, secret, "", "ping", "test-ping"))
}

func TestGentleMailWebhookStoresInboundOnce(t *testing.T) {
	const secret = "whsec_test-only"
	configureEmailDelivery(t, map[string]string{"GentleMailWebhookSecret": secret})
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			var driver gorm.Dialector
			switch dialect {
			case "sqlite":
				driver = sqlite.Open(":memory:")
			case "mysql":
				dsn := os.Getenv("TEST_MYSQL_DSN")
				if dsn == "" {
					t.Skip("TEST_MYSQL_DSN is not configured")
				}
				driver = mysql.Open(dsn)
			case "postgres":
				dsn := os.Getenv("TEST_POSTGRES_DSN")
				if dsn == "" {
					t.Skip("TEST_POSTGRES_DSN is not configured")
				}
				driver = postgres.Open(dsn)
			}
			db, err := gorm.Open(driver, &gorm.Config{})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, sqlDB.Close()) })
			previousDB := model.DB
			model.DB = db
			t.Cleanup(func() { model.DB = previousDB })
			require.NoError(t, db.AutoMigrate(&model.GentleMailDelivery{}))
			var version string
			if dialect == "sqlite" {
				require.NoError(t, db.Raw("SELECT sqlite_version()").Scan(&version).Error)
			} else {
				require.NoError(t, db.Raw("SELECT version()").Scan(&version).Error)
			}
			t.Log(version)
			deliveryID := fmt.Sprintf("gentlemail-test-%d", time.Now().UnixNano())
			t.Cleanup(func() {
				assert.NoError(t, db.Delete(&model.GentleMailDelivery{DeliveryID: deliveryID}).Error)
			})
			body := fmt.Sprintf(`{"id":%q,"event":"message.received","created_at":"2026-11-13T09:46:02Z","data":{"id":"message-test","thread_id":"thread-test","mailbox":{"id":"mailbox-test","address":"inbox@example.com"},"folder":"inbox","from":{"address":"sender@example.com"},"to":[{"address":"inbox@example.com"}],"subject":"Test","snippet":"A sample message","text":"%s","has_html":true,"attachments":[{"filename":"test.pdf","size":321,"content_type":"application/pdf"}]}}`, deliveryID, strings.Repeat("sample text ", 6000))
			timestamp := strconv.FormatInt(time.Now().Unix(), 10)
			assert.Equal(t, http.StatusBadRequest, postGentleMailWebhook(body, secret, timestamp, "message.sent", deliveryID))
			assert.Equal(t, http.StatusBadRequest, postGentleMailWebhook(body, secret, timestamp, "message.received", "wrong-id"))
			var deliveries []model.GentleMailDelivery
			require.NoError(t, db.Where("delivery_id = ?", deliveryID).Find(&deliveries).Error)
			require.Empty(t, deliveries)
			require.Equal(t, http.StatusNoContent, postGentleMailWebhook(body, secret, timestamp, "message.received", deliveryID))
			require.NoError(t, db.AutoMigrate(&model.GentleMailDelivery{}))
			require.Equal(t, http.StatusNoContent, postGentleMailWebhook(strings.Replace(body, "A sample message", "Duplicate", 1), secret, timestamp, "message.received", deliveryID))
			require.NoError(t, db.Where("delivery_id = ?", deliveryID).Find(&deliveries).Error)
			require.Len(t, deliveries, 1)
			assert.Equal(t, "message-test", deliveries[0].MessageID)
			assert.Equal(t, "thread-test", deliveries[0].ThreadID)
			assert.Equal(t, "inbox@example.com", deliveries[0].Mailbox)
			assert.False(t, deliveries[0].ReceivedAt.IsZero())
			assert.True(t, string(deliveries[0].Payload) == body, "stored payload preserves the original message and attachment metadata")
		})
	}
}

func TestRegistrationLogin(t *testing.T) {
	db := setupManageUserTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.UserAttribution{}))
	register, password, login, verification := common.RegisterEnabled, common.PasswordRegisterEnabled, common.PasswordLoginEnabled, common.EmailVerificationEnabled
	t.Cleanup(func() {
		common.RegisterEnabled, common.PasswordRegisterEnabled, common.PasswordLoginEnabled, common.EmailVerificationEnabled = register, password, login, verification
	})
	engine := gin.New()
	dto.PostB(dto.NewRouter(nil, engine, "User"), "/api/user/register", Register)
	post := func(name string) *httptest.ResponseRecorder {
		body, err := common.Marshal(dto.RegisterRequest{Username: name, Password: common.GetRandomString(24)})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/user/register", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		return rec
	}
	common.PasswordLoginEnabled = true
	for _, tc := range []struct {
		name                      string
		register, password, email bool
	}{
		{"disabled", false, true, false},
		{"password-disabled", true, false, false},
		{"missing-code", true, true, true},
	} {
		common.RegisterEnabled, common.PasswordRegisterEnabled, common.EmailVerificationEnabled = tc.register, tc.password, tc.email
		rec := post(tc.name)
		assert.Empty(t, rec.Result().Cookies())
		var result dto.MessageResponse
		require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &result))
		assert.False(t, result.Success)
		assert.NotEmpty(t, result.Message)
	}
	var count int64
	require.NoError(t, db.Model(&model.User{}).Count(&count).Error)
	require.Zero(t, count)
	common.RegisterEnabled, common.PasswordRegisterEnabled = true, true
	common.EmailVerificationEnabled, common.PasswordLoginEnabled = false, false
	rec := post("no-login")
	assert.JSONEq(t, `{"success":true,"message":""}`, rec.Body.String())
	assert.Empty(t, rec.Result().Cookies())
	common.PasswordLoginEnabled = true
	rec = post("new-user")
	var result dto.Response[dto.RegisterData]
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &result))
	require.True(t, result.Success)
	assert.Empty(t, result.Message)
	require.NotNil(t, result.Data.User)
	assert.Equal(t, "new-user", result.Data.User.Username)
	identity, err := service.ParseAccessToken(result.Data.AccessToken)
	require.NoError(t, err)
	_, _, err = service.ValidateLoginSession(identity)
	require.NoError(t, err)
	assert.Equal(t, result.Data.User.Id, identity.UserID)
	assert.Equal(t, result.Data.Session.SID, identity.SessionID)
	assert.Equal(t, "password", result.Data.Session.LoginMethod)
	assert.Contains(t, rec.Header().Get("Cache-Control"), "no-store")
	var refresh string
	for _, cookie := range rec.Result().Cookies() {
		if cookie.Name == service.RefreshCookieName {
			assert.True(t, cookie.HttpOnly)
			refresh = cookie.Value
		}
	}
	sid, ok := service.RefreshTokenSID(refresh)
	require.True(t, ok)
	assert.Equal(t, identity.SessionID, sid)
	rec = post("new-user")
	assert.JSONEq(t, `{"success":false,"message":"Username already exists or has been deleted"}`, rec.Body.String())
	assert.Empty(t, rec.Result().Cookies())

	// Simulate a factor being enrolled between account creation and login.
	require.NoError(t, db.Callback().Create().After("gorm:create").Register("registration_factor", func(tx *gorm.DB) {
		if user, ok := tx.Statement.Dest.(*model.User); ok && user.Username == "factor" {
			tx.AddError(tx.Session(&gorm.Session{NewDB: true}).Create(&model.TwoFA{
				UserId: user.Id, IsEnabled: true, Secret: common.GetRandomString(32),
			}).Error)
		}
	}))
	rec = post("factor")
	var challenge dto.Response[service.LoginChallenge]
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &challenge))
	require.True(t, challenge.Success)
	assert.True(t, challenge.Data.RequireVerification)
	assert.NotEmpty(t, challenge.Data.FlowToken)
	assert.Empty(t, rec.Result().Cookies())
	require.NoError(t, db.Model(&model.UserSession{}).Count(&count).Error)
	assert.EqualValues(t, 1, count)
}

func TestRegistrationEmailRequiresSuccessfulLookupAndSingleUseCode(t *testing.T) {
	db := setupManageUserTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.UserAttribution{}))
	const email = "signup@example.org"
	oldQuota := common.QuotaForNewUser
	common.QuotaForNewUser = 250000
	t.Cleanup(func() { common.QuotaForNewUser = oldQuota })
	register, password, verification := common.RegisterEnabled, common.PasswordRegisterEnabled, common.EmailVerificationEnabled
	common.RegisterEnabled, common.PasswordRegisterEnabled, common.EmailVerificationEnabled = true, true, true
	t.Cleanup(func() {
		common.RegisterEnabled, common.PasswordRegisterEnabled, common.EmailVerificationEnabled = register, password, verification
		common.DeleteKey(email, common.EmailVerificationPurpose)
	})
	configureEmailDelivery(t, map[string]string{"EmailProvider": "resend", "ResendApiKey": "test-key", "ResendFrom": "sender@example.org"})
	var code string
	codePattern := regexp.MustCompile(`<strong>([0-9a-f]{6})</strong>`)
	failDelivery := true
	http.DefaultTransport = emailHTTPTransport(func(req *http.Request) (*http.Response, error) {
		var mail struct{ HTML string }
		if err := common.DecodeJson(req.Body, &mail); err != nil {
			return nil, err
		}
		match := codePattern.FindStringSubmatch(mail.HTML)
		if len(match) != 2 {
			return nil, errors.New("missing verification code")
		}
		code = match[1]
		if failDelivery {
			return nil, errors.New("delivery unavailable")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"id":"test-email"}`))}, nil
	})
	engine := gin.New()
	engine.GET("/api/verification", fuegoWithParams(SendEmailVerification))
	engine.POST("/api/user/register", fuegoWithBody(Register))
	const path = "/api/verification?email=" + email
	const accepted = `{"success":true,"message":""}`

	model.DB = db.Session(&gorm.Session{})
	model.DB.AddError(errors.New("lookup unavailable"))
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	require.NoError(t, WaitForAccountEmails(t.Context()))
	model.DB = db
	assert.JSONEq(t, accepted, rec.Body.String())
	assert.Empty(t, code, "lookup failures must not trigger delivery")

	rec = httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	require.NoError(t, WaitForAccountEmails(t.Context()))
	require.NotEmpty(t, code)
	assert.JSONEq(t, accepted, rec.Body.String())
	assert.False(t, common.VerifyCodeWithKey(email, code, common.EmailVerificationPurpose))

	failDelivery = false
	rec = httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	require.NoError(t, WaitForAccountEmails(t.Context()))
	require.JSONEq(t, accepted, rec.Body.String())
	available := rec
	body, err := common.Marshal(model.User{Username: "signup", Password: "Test-password-123", Email: email, VerificationCode: code})
	require.NoError(t, err)
	rec = httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/user/register", strings.NewReader(string(body))))
	require.Contains(t, rec.Body.String(), `"success":true`)
	var registered dto.Response[dto.RegisterData]
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &registered))
	require.NotNil(t, registered.Data.User)
	assert.Equal(t, email, registered.Data.User.Email)
	assert.Equal(t, common.QuotaForNewUser, registered.Data.User.Quota)
	assert.NotEmpty(t, registered.Data.AccessToken)
	rec = httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/user/register", strings.NewReader(string(body))))
	assert.Contains(t, rec.Body.String(), `"message":"Verification code is incorrect or has expired"`)

	assert.Empty(t, rec.Result().Cookies())
	count, err := model.CountActiveUserSessions(registered.Data.User.Id, time.Now().Unix())
	require.NoError(t, err)
	assert.EqualValues(t, 1, count)

	// The same request after registration must look identical, without issuing a new code.
	code = ""
	common.RegisterVerificationCodeWithKey(email, "previous", common.EmailVerificationPurpose)
	rec = httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/verification?email=Signup@Example.ORG", nil))
	require.NoError(t, WaitForAccountEmails(t.Context()))
	assert.Equal(t, available.Code, rec.Code)
	assert.Equal(t, available.Header(), rec.Header())
	assert.Equal(t, available.Body.String(), rec.Body.String())
	assert.Empty(t, code)
	assert.True(t, common.VerifyCodeWithKey(email, "previous", common.EmailVerificationPurpose))
}

func TestPasswordResetUsesStoredEmailAndSingleUseToken(t *testing.T) {
	require.NoError(t, i18n.Init())
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.UserSession{}))
	previousDB, previousRedis, previousServerAddress, previousValidMinutes := model.DB, common.RedisEnabled, system_setting.ServerAddress, common.VerificationValidMinutes
	previousLogin := common.PasswordLoginEnabled
	common.PasswordLoginEnabled = true
	model.DB, common.RedisEnabled, system_setting.ServerAddress = db, false, "https://gateway.example"
	t.Cleanup(func() {
		common.DeleteKey("victim+tag@example.com", common.PasswordResetPurpose)
		common.DeleteKey("victim+tag@exámple.com", common.PasswordResetPurpose)
		model.DB = previousDB
		common.RedisEnabled = previousRedis
		system_setting.ServerAddress = previousServerAddress
		common.VerificationValidMinutes = previousValidMinutes
		common.PasswordLoginEnabled = previousLogin
	})

	originalHash, err := common.HashAccountPassword("OriginalPass123!")
	require.NoError(t, err)
	victim := model.User{
		Username:    "victim",
		Password:    originalHash,
		Email:       "Victim+Tag@Example.com",
		AffCode:     "vic1",
		Status:      common.UserStatusEnabled,
		AuthVersion: 1,
	}
	require.NoError(t, db.Create(&victim).Error)
	// Also ensure a look-alike email stored alongside does not confuse lookup.
	require.NoError(t, db.Create(&model.User{
		Username: "other",
		Password: originalHash,
		Email:    "victim+tag@exàmple.com",
		AffCode:  "oth1",
		Status:   common.UserStatusEnabled,
	}).Error)

	type deliveredEmail struct {
		To   []string
		HTML string
	}
	var delivered []deliveredEmail
	failDelivery := false
	var replacementCode string
	configureEmailDelivery(t, map[string]string{
		"EmailProvider": "resend",
		"ResendApiKey":  "test-key",
		"ResendFrom":    "sender@example.com",
	})
	http.DefaultTransport = emailHTTPTransport(func(request *http.Request) (*http.Response, error) {
		var body struct {
			To   []string `json:"to"`
			HTML string   `json:"html"`
		}
		if err := common.DecodeJson(request.Body, &body); err != nil {
			return nil, err
		}
		delivered = append(delivered, deliveredEmail{To: body.To, HTML: body.HTML})
		if failDelivery {
			if replacementCode != "" {
				common.RegisterVerificationCodeWithKey(model.NormalizeEmail(victim.Email), replacementCode, common.PasswordResetPurpose)
			}
			return &http.Response{StatusCode: http.StatusInternalServerError, Body: io.NopCloser(strings.NewReader(`{"message":"smtp down"}`)), Header: make(http.Header)}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"id":"email-1"}`)), Header: make(http.Header)}, nil
	})

	tokenRe := regexp.MustCompile(`https://gateway\.example/user/reset\?email=([^&'"<\s]+)&token=([0-9a-f]+)`)

	// 1. Accent look-alike address does not match victim and sends no mail.
	resp := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(resp)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/api/reset_password?email="+url.QueryEscape("victim+tag@exámple.com"), nil)
	fuegoWithParams(SendPasswordResetEmail)(ctx)
	require.NoError(t, WaitForAccountEmails(t.Context()))
	require.Equal(t, http.StatusOK, resp.Code)
	assert.Contains(t, resp.Body.String(), `"success":true`)
	assert.Empty(t, delivered)

	// 2. Preserve the mailbox on file for delivery, but use the normalized key in the URL.
	resp = httptest.NewRecorder()
	ctx, _ = gin.CreateTestContext(resp)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/api/reset_password?email="+url.QueryEscape("VICTIM+TAG@EXAMPLE.COM"), nil)
	fuegoWithParams(SendPasswordResetEmail)(ctx)
	require.NoError(t, WaitForAccountEmails(t.Context()))
	require.Equal(t, http.StatusOK, resp.Code)
	require.Len(t, delivered, 1)
	assert.Equal(t, []string{victim.Email}, delivered[0].To)
	matches := tokenRe.FindStringSubmatch(delivered[0].HTML)
	require.Len(t, matches, 3)
	assert.Equal(t, url.QueryEscape("victim+tag@example.com"), matches[1])
	token := matches[2]

	// Closing password login must also block redemption of a previously issued link.
	common.PasswordLoginEnabled = false
	resp = httptest.NewRecorder()
	ctx, _ = gin.CreateTestContext(resp)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/user/reset", strings.NewReader(`{"email":"victim+tag@example.com","token":"`+token+`"}`))
	fuegoWithBody(ResetPassword)(ctx)
	require.Contains(t, resp.Body.String(), `"message":"Password login has been disabled by administrator"`)
	common.PasswordLoginEnabled = true

	// 3. Redeeming with look-alike email fails even with the real token.
	resp = httptest.NewRecorder()
	ctx, _ = gin.CreateTestContext(resp)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/user/reset", strings.NewReader(`{"email":"victim+tag@exámple.com","token":"`+token+`"}`))
	fuegoWithBody(ResetPassword)(ctx)
	assert.Contains(t, resp.Body.String(), `"success":false`)

	// 4. Redeeming once with the real email resets the password and rotates auth version.
	resp = httptest.NewRecorder()
	ctx, _ = gin.CreateTestContext(resp)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/user/reset", strings.NewReader(`{"email":"Victim+Tag@Example.com","token":"`+token+`"}`))
	fuegoWithBody(ResetPassword)(ctx)
	require.Equal(t, http.StatusOK, resp.Code)
	var resetResp struct {
		Success bool   `json:"success"`
		Data    string `json:"data"`
	}
	require.NoError(t, common.Unmarshal(resp.Body.Bytes(), &resetResp))
	require.True(t, resetResp.Success)
	require.NotEmpty(t, resetResp.Data)

	var updated model.User
	require.NoError(t, db.First(&updated, victim.Id).Error)
	assert.True(t, common.ValidatePasswordAndHash(resetResp.Data, updated.Password))
	assert.False(t, common.ValidatePasswordAndHash("OriginalPass123!", updated.Password))
	assert.Equal(t, int64(2), updated.AuthVersion)

	// 5. Replaying the same token is rejected.
	resp = httptest.NewRecorder()
	ctx, _ = gin.CreateTestContext(resp)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/user/reset", strings.NewReader(`{"email":"victim+tag@example.com","token":"`+token+`"}`))
	fuegoWithBody(ResetPassword)(ctx)
	assert.Contains(t, resp.Body.String(), `"success":false`)

	// 6. Failed delivery revokes the generated token so no undelivered code remains active.
	failDelivery = true
	resp = httptest.NewRecorder()
	ctx, _ = gin.CreateTestContext(resp)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/api/reset_password?email="+url.QueryEscape("victim+tag@example.com"), nil)
	fuegoWithParams(SendPasswordResetEmail)(ctx)
	require.NoError(t, WaitForAccountEmails(t.Context()))
	require.Len(t, delivered, 2)
	failedMatches := tokenRe.FindStringSubmatch(delivered[1].HTML)
	require.Len(t, failedMatches, 3)
	assert.False(t, common.VerifyCodeWithKey("victim+tag@example.com", failedMatches[2], common.PasswordResetPurpose))

	// A late delivery failure must not revoke the code issued by a newer request.
	replacementCode = common.GenerateVerificationCode(0)
	ctx, _ = gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodGet, "/api/reset_password?email="+url.QueryEscape(victim.Email), nil)
	fuegoWithParams(SendPasswordResetEmail)(ctx)
	require.NoError(t, WaitForAccountEmails(t.Context()))
	require.Len(t, delivered, 3)
	assert.True(t, common.ConsumeCodeWithKey(model.NormalizeEmail(victim.Email), replacementCode, common.PasswordResetPurpose))

	// 7. Expired token is rejected and cleared.
	failDelivery = false
	common.VerificationValidMinutes = 0
	common.RegisterVerificationCodeWithKey("victim+tag@example.com", "expired-token-value", common.PasswordResetPurpose)
	resp = httptest.NewRecorder()
	ctx, _ = gin.CreateTestContext(resp)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/user/reset", strings.NewReader(`{"email":"victim+tag@example.com","token":"expired-token-value"}`))
	fuegoWithBody(ResetPassword)(ctx)
	assert.Contains(t, resp.Body.String(), `"success":false`)
}
