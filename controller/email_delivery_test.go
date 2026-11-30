package controller

import (
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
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
