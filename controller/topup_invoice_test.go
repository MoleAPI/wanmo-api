package controller_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/router"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestTopUpInvoiceRoutes(t *testing.T) {
	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousType, previousLogType := common.MainDatabaseType(), common.LogDatabaseType()
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.SetMainDatabaseType(previousType)
		common.SetLogDatabaseType(previousLogType)
	})
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.UserSession{}, &model.UserAccessToken{},
		&model.TopUp{}, &model.TopUpInvoice{}, &model.SubscriptionOrder{}))
	logDB, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	logSQL, err := logDB.DB()
	require.NoError(t, err)
	logSQL.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, logSQL.Close()) })
	require.NoError(t, logDB.AutoMigrate(&model.AuditLog{}))
	model.DB, model.LOG_DB = db, logDB
	common.SetMainDatabaseType(common.DatabaseTypeSQLite)
	common.SetLogDatabaseType(common.DatabaseTypeSQLite)
	previousMode := gin.Mode()
	t.Cleanup(func() { gin.SetMode(previousMode) })
	gin.SetMode(gin.TestMode)
	prevRedis, prevSecret, prevSecure := common.RedisEnabled, common.SessionSecret, common.SessionCookieSecure
	common.RedisEnabled, common.SessionSecret, common.SessionCookieSecure = false, "invoice-test-session-key", true
	t.Cleanup(func() {
		common.RedisEnabled, common.SessionSecret, common.SessionCookieSecure = prevRedis, prevSecret, prevSecure
	})

	addUser := func(name string, role int) (int, string) {
		user := model.User{Username: name, DisplayName: "Receipt Buyer", Email: name + "@example.com",
			Role: role, Status: common.UserStatusEnabled, AuthVersion: 1, AffCode: "invoice-" + name}
		require.NoError(t, db.Create(&user).Error)
		bundle, err := service.CreateLoginSession(user.Id, "password", "127.0.0.1", "invoice test")
		require.NoError(t, err)
		return user.Id, bundle.AccessToken
	}
	ownerID, owner := addUser("owner", common.RoleCommonUser)
	_, stranger := addUser("stranger", common.RoleCommonUser)
	_, admin := addUser("admin", common.RoleAdminUser)
	addOrder := func(trade, provider, status string) model.TopUp {
		order := model.TopUp{UserId: ownerID, TradeNo: trade, PaymentProvider: provider,
			Status: status, Money: 12.25, PaidAmount: 13.25, CompleteTime: 1790000000,
			PaymentCheckout: model.PaymentCheckout{CheckoutCurrency: "USD"}}
		require.NoError(t, db.Create(&order).Error)
		return order
	}
	paid := addOrder("paid-receipt", model.PaymentProviderStripe, common.TopUpStatusSuccess)
	pending := addOrder("pending-receipt", model.PaymentProviderStripe, common.TopUpStatusPending)
	waffo := addOrder("waffo-receipt", model.PaymentProviderWaffoPancake, common.TopUpStatusSuccess)
	subscription := model.SubscriptionOrder{TradeNo: waffo.TradeNo, UserId: ownerID,
		PaymentProvider: model.PaymentProviderWaffoPancake, Status: common.TopUpStatusSuccess}
	require.NoError(t, db.Create(&subscription).Error)

	api := gin.New()
	router.SetApiRouter(api, nil)
	request := func(method, token, origin string, id int, query, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, fmt.Sprintf("https://receipts.test/api/user/topup/%d/invoice%s", id, query), strings.NewReader(body))
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp := httptest.NewRecorder()
		api.ServeHTTP(resp, req)
		return resp
	}
	const origin = "https://receipts.test"
	longAddress := strings.Repeat("研究路一段", 18)
	fields := `{"name":"买家😀", "company":"星河 <script>alert(1)</script>", "tax_id":"TW-123", "address":"台北市 & <南港區> ` + longAddress + `"}`
	for _, tc := range []struct {
		name, method, token, origin, body string
		orderID, status                   int
	}{
		{"anonymous", http.MethodGet, "", origin, "", paid.Id, http.StatusUnauthorized},
		{"stranger read", http.MethodGet, stranger, origin, "", paid.Id, http.StatusForbidden},
		{"stranger edit", http.MethodPut, stranger, origin, fields, paid.Id, http.StatusForbidden},
		{"unpaid read", http.MethodGet, owner, origin, "", pending.Id, http.StatusConflict},
		{"unpaid admin edit", http.MethodPut, admin, origin, fields, pending.Id, http.StatusConflict},
		{"cross-origin edit", http.MethodPut, owner, "https://untrusted.test", fields, paid.Id, http.StatusForbidden},
		{"invalid fields", http.MethodPut, owner, origin, `{"email":"bad email"}`, paid.Id, http.StatusBadRequest},
		{"malformed JSON", http.MethodPut, owner, origin, "{}{}", paid.Id, http.StatusBadRequest},
		{"oversized body", http.MethodPut, owner, origin, "{}" + strings.Repeat(" ", 17<<10), paid.Id, http.StatusBadRequest},
		{"owner edit", http.MethodPut, owner, origin, `{"company":"First company"}`, paid.Id, http.StatusOK},
		{"admin edit", http.MethodPut, admin, origin, fields, paid.Id, http.StatusOK},
		{"provider invoice edit", http.MethodPut, admin, origin, fields, waffo.Id, http.StatusConflict},
		{"provider link missing", http.MethodGet, owner, origin, "", waffo.Id, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := request(tc.method, tc.token, tc.origin, tc.orderID, "?format=json", tc.body)
			assert.Equal(t, tc.status, resp.Code, resp.Body.String())
		})
	}

	id := fmt.Sprintf("REC-%d", paid.Id)
	data := request(http.MethodGet, owner, origin, paid.Id, "?format=json", "")
	require.Equal(t, http.StatusOK, data.Code, data.Body.String())
	var payload struct {
		Success bool
		Data    struct {
			InvoiceNo  string                    `json:"invoice_no"`
			PaidAmount string                    `json:"paid_amount"`
			CanEdit    bool                      `json:"can_edit"`
			Details    model.TopUpInvoiceDetails `json:"invoice_details"`
		}
	}
	require.NoError(t, common.Unmarshal(data.Body.Bytes(), &payload))
	assert.True(t, payload.Success)
	assert.True(t, payload.Data.CanEdit)
	assert.Equal(t, id, payload.Data.InvoiceNo)
	assert.Equal(t, "USD 13.25", payload.Data.PaidAmount)
	assert.Equal(t, "星河 <script>alert(1)</script>", payload.Data.Details.Company)
	assert.Equal(t, "TW-123", payload.Data.Details.TaxID)
	var audit model.AuditLog
	require.NoError(t, logDB.Where("action = ?", "topup.invoice_update").First(&audit).Error)
	assert.Equal(t, common.RoleAdminUser, audit.ActorRole)
	assert.NotContains(t, audit.Content, "TW-123")

	html := request(http.MethodGet, admin, origin, paid.Id, "", "")
	require.Equal(t, http.StatusOK, html.Code, html.Body.String())
	assert.Equal(t, "text/html; charset=utf-8", html.Header().Get("Content-Type"))
	assert.Contains(t, html.Header().Get("Content-Security-Policy"), "sandbox")
	assert.Contains(t, html.Header().Get("Cache-Control"), "no-store")
	assert.Contains(t, html.Body.String(), id)
	assert.Contains(t, html.Body.String(), "买家😀")
	assert.Contains(t, html.Body.String(), "星河 &lt;script&gt;alert(1)&lt;/script&gt;")
	assert.Contains(t, html.Body.String(), "台北市 &amp; &lt;南港區&gt;")
	assert.Contains(t, html.Body.String(), longAddress)
	assert.NotContains(t, html.Body.String(), "<script>")
	pdf := request(http.MethodGet, owner, origin, paid.Id, "?download=1", "")
	require.Equal(t, http.StatusOK, pdf.Code)
	assert.Equal(t, "application/pdf", pdf.Header().Get("Content-Type"))
	assert.Equal(t, `attachment; filename="receipt-`+id+`.pdf"`, pdf.Header().Get("Content-Disposition"))
	assert.True(t, strings.HasPrefix(pdf.Body.String(), "%PDF-"))
	assert.Contains(t, pdf.Body.String(), "%%EOF")

	for _, scope := range []string{"wallet:read", "profile:read"} {
		suffix, err := common.GenerateRandomCharsKey(43)
		require.NoError(t, err)
		raw := model.AccessTokenPrefix + suffix
		pat := &model.UserAccessToken{Name: "receipt test " + scope, TokenHash: model.AccessTokenFingerprint(raw)}
		require.NoError(t, pat.SetScopes([]string{scope}))
		require.NoError(t, model.CreateUserAccessToken(ownerID, pat, service.AccessTokenMaxPerUser))
		status := http.StatusOK
		if scope != "wallet:read" {
			status = http.StatusForbidden
		}
		resp := request(http.MethodGet, raw, origin, paid.Id, "?format=json", "")
		assert.Equal(t, status, resp.Code, resp.Body.String())
		if status == http.StatusOK {
			assert.Contains(t, resp.Body.String(), `"can_edit":false`)
		}
		assert.Equal(t, http.StatusForbidden, request(http.MethodPut, raw, origin, paid.Id, "", fields).Code)
	}

	assert.Empty(t, service.WaffoPancakeInvoiceURL("javascript:alert(1)"))
	assert.Empty(t, service.WaffoPancakeInvoiceURL("https://pancake.waffo.ai@external.test/invoice"))
	assert.Empty(t, service.WaffoPancakeInvoiceURL("http://pancake.waffo.ai/invoice"))
	const officialURL = "https://pancake.waffo.ai/invoice/abc"
	require.Equal(t, officialURL, service.WaffoPancakeInvoiceURL(officialURL))
	require.NoError(t, model.RecordWaffoPancakeInvoiceURL(waffo.TradeNo, officialURL, true))
	require.NoError(t, model.RecordWaffoPancakeInvoiceURL(waffo.TradeNo, officialURL+"-duplicate", true))
	require.NoError(t, db.First(&subscription, subscription.Id).Error)
	assert.Equal(t, officialURL, subscription.InvoiceUrl)
	resp := request(http.MethodGet, owner, origin, waffo.Id, "", "")
	assert.Equal(t, http.StatusFound, resp.Code)
	assert.Equal(t, officialURL, resp.Header().Get("Location"))
	resp = request(http.MethodGet, owner, origin, waffo.Id, "?format=json", "")
	assert.Equal(t, http.StatusOK, resp.Code)
	assert.Contains(t, resp.Body.String(), `"invoice_url":"`+officialURL+`"`)
	assert.Contains(t, resp.Body.String(), `"can_edit":false`)
	assert.Equal(t, http.StatusForbidden, request(http.MethodGet, stranger, origin, waffo.Id, "", "").Code)
}
