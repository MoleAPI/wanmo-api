package controller

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/go-fuego/fuego"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stripe/stripe-go/v81"
	"github.com/stripe/stripe-go/v81/webhook"
)

func postGuestTopUp(t *testing.T, handler gin.HandlerFunc, body gin.H, success bool) gin.H {
	t.Helper()
	raw, err := common.Marshal(body)
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	c, engine := gin.CreateTestContext(rec)
	engine.RemoteIPHeaders = middleware.ClientIPHeaders()
	c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(raw))
	c.Request.Header.Set("Content-Type", "application/json")
	ip, _, err := net.SplitHostPort(c.Request.RemoteAddr)
	require.NoError(t, err)
	c.Request.RemoteAddr = net.JoinHostPort(net.IPv6loopback.String(), "1")
	c.Request.Header.Set(engine.RemoteIPHeaders[0], ip)
	handler(c)
	require.Equal(t, http.StatusOK, rec.Code)
	var out struct {
		Success *bool
		Data    gin.H
	}
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &out))
	require.NotNil(t, out.Success)
	require.Equal(t, success, *out.Success)
	login := out.Data["status"] == "ok"
	token, _ := out.Data["access_token"].(string)
	assert.Equal(t, login, token != "")
	assert.Equal(t, login, len(rec.Result().Cookies()) > 0)
	return out.Data
}

func TestGuestStripeTopUp(t *testing.T) {
	t.Setenv("TEST_MANAGE_USER_DIALECT", "sqlite")
	paymentPricingSettings(t)
	configureTopUpQuotaTest(t, operation_setting.QuotaDisplayTypeUSD)
	confirmPaymentComplianceForTest(t)
	common.OptionMap["RegisterIPMaxAccounts"] = "1"
	oldAlias, oldInvitee, oldInviter := common.EmailAliasRestrictionEnabled, common.QuotaForInvitee, common.QuotaForInviter
	common.EmailAliasRestrictionEnabled, common.QuotaForInvitee, common.QuotaForInviter = true, 12, 23
	t.Cleanup(func() {
		common.EmailAliasRestrictionEnabled, common.QuotaForInvitee, common.QuotaForInviter = oldAlias, oldInvitee, oldInviter
	})
	register, link, domain, quota := common.RegisterEnabled, common.EmailLinkLoginEnabled, common.EmailDomainRestrictionEnabled, common.QuotaForNewUser
	enabled, api, signing, price := setting.StripeEnabled, setting.StripeApiSecret, setting.StripeWebhookSecret, setting.StripePriceId
	unit, minimum, capUSD := setting.StripeUnitPrice, setting.StripeMinTopUp, setting.CardTopUpNewAccountCapUSD
	backend, send := stripe.GetBackend(stripe.APIBackend), sendGuestTopUpEmail
	t.Cleanup(func() {
		common.RegisterEnabled, common.EmailLinkLoginEnabled, common.EmailDomainRestrictionEnabled, common.QuotaForNewUser = register, link, domain, quota
		setting.StripeEnabled, setting.StripeApiSecret, setting.StripeWebhookSecret, setting.StripePriceId = enabled, api, signing, price
		setting.StripeUnitPrice, setting.StripeMinTopUp, setting.CardTopUpNewAccountCapUSD = unit, minimum, capUSD
		sendGuestTopUpEmail = send
		stripe.SetBackend(stripe.APIBackend, backend)
		stripePriceCache.Lock()
		stripePriceCache.price = nil
		stripePriceCache.Unlock()
	})
	common.EmailDomainRestrictionEnabled, common.QuotaForNewUser = false, 41
	setting.StripeApiSecret, setting.StripeWebhookSecret, setting.StripePriceId = "sk_", "unused", "fixture"
	setting.StripeUnitPrice, setting.StripeMinTopUp, setting.CardTopUpNewAccountCapUSD = 1, 1, 10

	for _, scenario := range []string{
		"registration disabled", "email link disabled", "Stripe disabled", "over cap",
		"new", "expired", "existing", "registered before payment", "alias", "disabled", "ip limit", "canceled", "cancel then switch email", "cancel failed", "cancel paid", "cancel webhook", "invitation", "changed credentials", "old account",
	} {
		t.Run(scenario, func(t *testing.T) {
			db := setupManageUserTestDB(t)
			require.NoError(t, db.AutoMigrate(&model.GuestTopUp{}, &model.TopUp{}, &model.SubscriptionOrder{},
				&model.UserAttribution{}, &model.TermsAcceptance{}, &registrationIPLock{}))
			common.RegisterEnabled = scenario != "registration disabled"
			common.EmailLinkLoginEnabled = scenario != "email link disabled"
			setting.StripeEnabled = scenario != "Stripe disabled"
			ctx := fuego.NewMockContext[any, any](nil, nil)
			gc, _ := gin.CreateTestContext(httptest.NewRecorder())
			gc.Request = httptest.NewRequest(http.MethodGet, "/api/user/topup/info", nil)
			ctx.CommonCtx = gc
			info, err := GetTopUpInfo(ctx)
			require.NoError(t, err)
			require.Equal(t, common.RegisterEnabled && common.EmailLinkLoginEnabled && setting.StripeEnabled, info.Data.GuestTopUp)
			require.Equal(t, 10.0, info.Data.GuestTopUpMaxUSD)
			if scenario == "new" {
				setting.CardTopUpNewAccountCapUSD = 0
				unlimited, err := GetTopUpInfo(ctx)
				setting.CardTopUpNewAccountCapUSD = 10
				require.NoError(t, err)
				assert.Zero(t, unlimited.Data.GuestTopUpMaxUSD)
			}
			email := strings.ToLower(common.GetRandomString(12)) + "@example.com"
			count := func(table any, want int64) {
				t.Helper()
				var n int64
				require.NoError(t, db.Model(table).Count(&n).Error)
				assert.Equal(t, want, n)
			}
			var seeded int64
			mails := 0
			sendGuestTopUpEmail = func(address, locale string) {
				mails++
				assert.Equal(t, email, address)
				assert.Equal(t, "en", locale)
				count(&model.User{}, 1+seeded)
			}
			var reference string
			expires := 0
			stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
				HTTPClient: &http.Client{Transport: lanTuTestTransport(func(req *http.Request) (*http.Response, error) {
					body := `{"id":"fixture","object":"price","type":"one_time","currency":"usd","product":"product"}`
					if req.URL.Path == "/v1/checkout/sessions/checkout/expire" {
						expires++
						require.Equal(t, http.MethodPost, req.Method)
						before, err := model.FindTopUpByTradeNo(reference)
						require.NoError(t, err)
						require.Equal(t, common.TopUpStatusPending, before.Status)
						count(&model.GuestTopUp{}, 1)
						body = `{"id":"checkout","status":"expired","payment_status":"unpaid"}`
						switch scenario {
						case "cancel failed":
							return &http.Response{StatusCode: http.StatusBadRequest, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"message":"session unavailable"}}`))}, nil
						case "cancel paid":
							body = `{"id":"checkout","status":"complete","payment_status":"paid"}`
						case "cancel webhook":
							require.NoError(t, model.UpdatePendingTopUpStatus(reference, model.PaymentProviderStripe, common.TopUpStatusExpired))
						}
					} else if req.Method == http.MethodPost {
						require.NoError(t, req.ParseForm())
						reference = req.PostForm.Get("client_reference_id")
						assert.Equal(t, "1000", req.PostForm.Get("line_items[0][price_data][unit_amount]"))
						assert.Empty(t, req.PostForm.Get("customer"))
						assert.Equal(t, email, req.PostForm.Get("customer_email"))
						if scenario == "new" {
							assert.Equal(t, "embedded", req.PostForm.Get("ui_mode"))
							assert.NotEmpty(t, req.PostForm.Get("return_url"))
							assert.False(t, req.PostForm.Has("success_url") || req.PostForm.Has("cancel_url"))
							body = `{"id":"checkout","client_secret":"fixture","currency":"usd","amount_subtotal":1000}`
						} else {
							body = `{"id":"checkout","object":"checkout.session","url":"pay","currency":"usd","amount_subtotal":1000}`
						}
					}
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
				})},
			}))
			existing := model.User{
				Email: email, Username: "buyer", AffCode: "buyer", Group: "default",
				Role: common.RoleCommonUser, Status: common.UserStatusEnabled, StripeCustomer: "original", Quota: 17,
			}
			if scenario == "disabled" {
				existing.Status = common.UserStatusDisabled
			}
			if scenario == "old account" {
				existing.CreatedAt = time.Now().Add(-48 * time.Hour).Unix()
				setting.CardTopUpNewAccountCapUSD = 1
				t.Cleanup(func() { setting.CardTopUpNewAccountCapUSD = 10 })
			}
			if scenario == "ip limit" || scenario == "invitation" {
				seeded = 1
				other := model.User{Username: "referrer", AffCode: "invite", Email: "other@example.com", CreatedAt: time.Now().Unix()}
				if scenario == "ip limit" {
					ip, _, _ := net.SplitHostPort(httptest.NewRequest(http.MethodPost, "/", nil).RemoteAddr)
					other.RegisterIpHash = common.RegisterIpHash(ip)
				}
				require.NoError(t, db.Create(&other).Error)
			}
			if scenario == "existing" || scenario == "disabled" || scenario == "old account" {
				require.NoError(t, db.Create(&existing).Error)
			}
			request := gin.H{"email": email, "locale": "en", "payment_method": model.PaymentMethodStripe, "amount": 10}
			if scenario == "new" {
				common.EmailDomainRestrictionEnabled = true
				allow := common.EmailDomainWhitelist
				common.EmailDomainWhitelist = []string{"example.org"}
				t.Cleanup(func() { common.EmailDomainWhitelist = allow })
				postGuestTopUp(t, RequestGuestStripePay, request, false)
				common.EmailDomainRestrictionEnabled = false
				for _, amount := range []int{0, 10001} {
					request["amount"] = amount
					postGuestTopUp(t, RequestGuestStripePay, request, false)
				}
				request["amount"] = 10
				assert.Empty(t, reference)
				count(&model.TopUp{}, 0)
			}
			if scenario == "alias" {
				request["email"] = "alias+one@example.com"
			}
			if scenario == "invitation" {
				request["aff_code"] = "invite"
				request["attribution"] = gin.H{"first": gin.H{"utm_source": "newsletter"}}
				request["terms_version"] = "2026-01-01"
				request["terms_locale"] = "en"
				request["terms_text"] = "Terms"
			}
			if scenario == "over cap" {
				request["amount"] = 11
			}
			if !common.RegisterEnabled || !common.EmailLinkLoginEnabled || !setting.StripeEnabled || scenario == "over cap" || scenario == "alias" || scenario == "disabled" || scenario == "ip limit" {
				postGuestTopUp(t, RequestGuestStripePay, request, false)
				assert.True(t, reference == "")
				count(&model.TopUp{}, 0)
				count(&model.GuestTopUp{}, 0)
				count(&model.User{}, seeded+int64(existing.Id))
				assert.Zero(t, mails)
				return
			}
			if scenario == "new" {
				request["embedded"] = true
				postGuestTopUp(t, RequestGuestStripePay, request, false)
				setting.StripeApiSecret = "sk_test_" + "fixture"
				t.Cleanup(func() { setting.StripeApiSecret = "sk_" })
			}
			data := postGuestTopUp(t, RequestGuestStripePay, request, true)
			require.Equal(t, 3, len(data))
			require.True(t, reference != "" && data["trade_no"] == reference)
			if scenario == "new" {
				require.Equal(t, "fixture", data["client_secret"])
			} else {
				require.Equal(t, "pay", data["pay_link"])
			}
			token, _ := data["claim_token"].(string)
			require.True(t, token != "")
			claim := func(proof, want string) gin.H {
				t.Helper()
				out := postGuestTopUp(t, ClaimGuestTopUp, gin.H{"trade_no": reference, "claim_token": proof}, true)
				require.Equal(t, want, out["status"])
				return out
			}
			assert.Equal(t, false, claim(token, "pending")["paid"])
			assert.Equal(t, false, claim(strings.Repeat("x", len(token)), "login_required")["paid"])
			order, err := model.FindTopUpByTradeNo(reference)
			require.NoError(t, err)
			assert.Equal(t, common.TopUpStatusPending, order.Status)
			assert.Zero(t, order.CreditedQuota)
			assert.Zero(t, mails)
			count(&model.UserSession{}, 0)
			if existing.Id == 0 {
				count(&model.User{}, seeded)
			}
			var grant model.GuestTopUp
			require.NoError(t, db.First(&grant).Error)
			require.True(t, grant.ClaimHash != token && grant.ClaimHash == model.GuestClaimHash(token))
			cancel := func(proof, want string, paid bool) {
				t.Helper()
				out := postGuestTopUp(t, ClaimGuestTopUp, gin.H{"trade_no": reference, "claim_token": proof, "cancel": true}, true)
				require.Equal(t, gin.H{"status": want, "paid": paid}, out)
			}
			if strings.HasPrefix(scenario, "cancel") {
				cancel(strings.Repeat("x", len(token)), "login_required", false)
				require.Zero(t, expires)
				if scenario == "cancel failed" || scenario == "cancel paid" {
					cancel(token, "pending", false)
					require.Equal(t, 1, expires)
					assert.Equal(t, false, claim(token, "pending")["paid"])
					count(&model.GuestTopUp{}, 1)
					count(&model.User{}, 0)
					// A later payment notification must still be able to settle.
				} else {
					if scenario == "cancel then switch email" {
						email = "another@example.com"
						request["email"] = email
					}
					postGuestTopUp(t, RequestGuestStripePay, request, false)
					cancel(token, "cancelled", false)
					require.Equal(t, 1, expires)
					after, err := model.FindTopUpByTradeNo(reference)
					require.NoError(t, err)
					assert.Equal(t, common.TopUpStatusExpired, after.Status)
					assert.Equal(t, false, claim(token, "login_required")["paid"])
					count(&model.GuestTopUp{}, 0)
					count(&model.User{}, 0)
					assert.Zero(t, mails)
					retry := postGuestTopUp(t, RequestGuestStripePay, request, true)
					require.NotEqual(t, order.TradeNo, retry["trade_no"])
					count(&model.GuestTopUp{}, 1)
					return
				}
			}
			if scenario == "new" {
				postGuestTopUp(t, RequestGuestStripePay, request, false)
				count(&model.TopUp{}, 1)
			}
			if scenario == "registered before payment" {
				require.NoError(t, db.Create(&existing).Error)
			}
			pay := func(total int, signed bool) {
				t.Helper()
				checkout := gin.H{
					"id": "checkout", "client_reference_id": reference, "customer": "payer", "payment_intent": "intent",
					"mode": "payment", "status": "complete", "payment_status": "paid", "currency": "usd", "amount_subtotal": 1000, "amount_total": total,
				}
				raw, err := common.Marshal(gin.H{"type": stripe.EventTypeCheckoutSessionCompleted, "data": gin.H{"object": checkout}})
				require.NoError(t, err)
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/stripe/webhook", bytes.NewReader(raw))
				want := http.StatusBadRequest
				if signed {
					proof := webhook.GenerateTestSignedPayload(&webhook.UnsignedPayload{Payload: raw, Secret: setting.StripeWebhookSecret})
					c.Request.Header.Set("Stripe-Signature", proof.Header)
					want = http.StatusOK
				}
				StripeWebhook(c)
				require.Equal(t, want, rec.Code)
			}
			if scenario == "new" {
				pay(1000, false)
				pay(999, true)
				missing := postGuestTopUp(t, ClaimGuestTopUp, gin.H{"trade_no": reference + "x", "claim_token": token}, true)
				assert.Equal(t, "login_required", missing["status"])
				assert.Equal(t, false, missing["paid"])
				count(&model.User{}, 0)
				assert.Zero(t, mails)
				assert.Equal(t, false, claim(token, "pending")["paid"])
			}
			pay(1000, true)
			order, err = model.FindTopUpByTradeNo(reference)
			require.NoError(t, err)
			require.Equal(t, common.TopUpStatusSuccess, order.Status)
			require.Positive(t, order.CompleteTime)
			if scenario == "new" {
				cancel(token, "pending", true)
				assert.Zero(t, expires)
			}
			assert.EqualValues(t, 5_000_000, order.CreditedQuota)
			pay(1000, true)
			count(&model.User{}, 1+seeded)
			count(&model.UserSession{}, 0)
			var user model.User
			require.NoError(t, db.First(&user, "email = ?", email).Error)
			assert.Equal(t, user.Id, order.UserId)
			if existing.Id != 0 {
				assert.Equal(t, existing.Id, user.Id)
				assert.Equal(t, existing.StripeCustomer, user.StripeCustomer)
				assert.Equal(t, 5_000_017, user.Quota)
				assert.Equal(t, true, claim(token, "login_required")["paid"])
				count(&model.UserSession{}, 0)
				assert.Zero(t, mails)
				return
			}
			assert.NotEmpty(t, user.RegisterIpHash)
			assert.True(t, user.GetSetting().QuotaWarningEnabled)
			if scenario == "invitation" {
				assert.Equal(t, 5_000_053, user.Quota)
				var inviter model.User
				require.NoError(t, db.First(&inviter, user.InviterId).Error)
				assert.Equal(t, 23, inviter.AffQuota)
				assert.Equal(t, 1, inviter.AffCount)
				var attribution model.UserAttribution
				require.NoError(t, db.First(&attribution, "user_id = ?", user.Id).Error)
				assert.Equal(t, "newsletter", attribution.FirstUTMSource)
				count(&model.TermsAcceptance{}, 1)
			} else {
				assert.Equal(t, 5_000_041, user.Quota)
			}
			if scenario == "changed credentials" {
				require.NoError(t, db.Model(&user).Update("auth_version", user.AuthVersion+1).Error)
				assert.Equal(t, true, claim(token, "login_required")["paid"])
				count(&model.UserSession{}, 0)
				return
			}
			assert.Equal(t, 1, mails)
			if scenario == "expired" {
				require.NoError(t, db.Model(order).Update("complete_time", time.Now().Add(-30*time.Minute-time.Second).Unix()).Error)
				assert.Equal(t, true, claim(token, "login_required")["paid"])
				count(&model.UserSession{}, 0)
				return
			}
			require.NoError(t, db.Model(order).Update("complete_time", time.Now().Add(-29*time.Minute).Unix()).Error)
			wrong := "a" + token[1:]
			if wrong == token {
				wrong = "b" + token[1:]
			}
			assert.Equal(t, false, claim(wrong, "login_required")["paid"])
			count(&model.UserSession{}, 0)
			claimed := claim(token, "ok")
			assert.Equal(t, true, claimed["paid"])
			access, _ := claimed["access_token"].(string)
			id, err := service.ParseAccessToken(access)
			require.NoError(t, err)
			assert.Equal(t, user.Id, id.UserID)
			_, _, err = service.ValidateLoginSession(id)
			require.NoError(t, err)
			assert.Equal(t, true, claim(token, "login_required")["paid"])
			count(&model.UserSession{}, 1)
			assert.Equal(t, 1, mails)
			if scenario == "new" {
				reversed, err := model.ReverseTopUp(model.TopUpReversalInput{Provider: model.PaymentProviderStripe, TransactionId: "intent", PaidCents: 1000, ReversedCents: 1000, Cumulative: true})
				require.NoError(t, err)
				assert.Equal(t, user.Id, reversed.UserId)
				assert.Equal(t, 5_000_000, reversed.QuotaRemoved)
				assert.Equal(t, false, claim(token, "login_required")["paid"])
			}
		})
	}
}

func TestGuestTopUpMail(t *testing.T) {
	for locale, text := range emailLinkTexts {
		subject, body := guestTopUpMail(locale, "https://example.com")
		assert.NotEmpty(t, subject)
		assert.Contains(t, body, subject)
		assert.Contains(t, body, "/"+locale+"/login")
		assert.Contains(t, body, text.Button)
		assert.NotContains(t, body, "#l=")
	}
}
