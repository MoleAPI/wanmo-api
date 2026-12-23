package controller

import (
	"bytes"
	"fmt"
	"github.com/stripe/stripe-go/v81"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service/authz"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
	"github.com/go-fuego/fuego"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func paymentPricingSettings(t *testing.T) *operation_setting.PaymentSetting {
	t.Helper()
	settings := operation_setting.GetPaymentSetting()
	saved := *settings
	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousRedis, previousMainType, previousLogType := common.RedisEnabled, common.MainDatabaseType(), common.LogDatabaseType()
	common.OptionMapRWMutex.RLock()
	options := make(map[string]string, len(common.OptionMap))
	for key, value := range common.OptionMap {
		options[key] = value
	}
	common.OptionMapRWMutex.RUnlock()
	t.Cleanup(func() {
		common.OptionMapRWMutex.Lock()
		*settings = saved
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.RedisEnabled = previousRedis
		common.SetDatabaseTypes(previousMainType, previousLogType)
		common.OptionMap = options
		common.OptionMapRWMutex.Unlock()
	})
	common.OptionMapRWMutex.Lock()
	common.OptionMap = make(map[string]string)
	settings.AmountBonus = map[int]float64{}
	settings.AmountDiscount = map[int]float64{}
	settings.EpaySignType = operation_setting.EpaySignTypeMD5
	settings.PartnerInvoiceFeePercent = 0.05
	settings.PartnerInvoiceWaiveMinUSD = 1000
	common.OptionMapRWMutex.Unlock()
	return settings
}

func TestPaymentPricingOptionsAndInfo(t *testing.T) {
	settings := paymentPricingSettings(t)
	openTokenControllerTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.Option{}, &model.SystemTask{}, &model.AuditLog{}, &model.User{}))
	for key, values := range map[string][]string{
		"payment_setting.amount_bonus":                  {`{}`, `{"0":0,"100":0.1,"1000":1}`, `{"-1":0.1}`, `{"10":-0.1}`, `{"10":1.1}`, `{"10":NaN}`, `{"10":Infinity}`, `{"10":1e999}`, `null`, `[]`},
		"payment_setting.partner_invoice_fee_percent":   {"0", "0.5", "-0.01", "0.51", "NaN", "+Inf", "-Inf", "bad"},
		"payment_setting.partner_invoice_waive_min_usd": {"0", "1000.5", "-1", "NaN", "+Inf", "-Inf", "bad"},
	} {
		for i, value := range values {
			t.Run(key+"/"+value, func(t *testing.T) {
				ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
				ginCtx.Request = httptest.NewRequest(http.MethodPut, "/api/option/", nil)
				ginCtx.Set("id", 1)
				ginCtx.Set("username", "operator")
				ginCtx.Set("role", common.RoleRootUser)
				ctx := fuego.NewMockContext[dto.OptionUpdateRequest, any](dto.OptionUpdateRequest{Key: key, Value: value}, nil)
				ctx.CommonCtx = ginCtx
				result, err := UpdateOption(ctx)
				require.NoError(t, err)
				require.Equal(t, i < 2, result.Success, result.Message)
				if i < 2 {
					var saved model.Option
					require.NoError(t, model.DB.First(&saved, "key = ?", key).Error)
					assert.Equal(t, value, saved.Value)
				}
			})
		}
	}
	for _, value := range []any{map[string]any{"100": 0.1}, map[string]any{"100": math.NaN()}} {
		ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ginCtx.Request = httptest.NewRequest(http.MethodPut, "/api/option/", nil)
		ginCtx.Set("id", 1)
		ginCtx.Set("username", "operator")
		ginCtx.Set("role", common.RoleRootUser)
		ctx := fuego.NewMockContext[dto.OptionUpdateRequest, any](dto.OptionUpdateRequest{Key: "payment_setting.amount_bonus", Value: value}, nil)
		ctx.CommonCtx = ginCtx
		response, err := UpdateOption(ctx)
		require.NoError(t, err)
		assert.Equal(t, !math.IsNaN(value.(map[string]any)["100"].(float64)), response.Success)
	}
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"payment_setting.amount_bonus": `{}`, "payment_setting.partner_invoice_fee_percent": "0.05", "payment_setting.partner_invoice_waive_min_usd": "1000",
	}))
	saved := map[string]string{}
	require.NoError(t, config.GlobalConfig.SaveToDB(func(key, value string) error { saved[key] = value; return nil }))
	assert.Equal(t, "{}", saved["payment_setting.amount_bonus"])
	assert.Equal(t, "0.05", saved["payment_setting.partner_invoice_fee_percent"])
	assert.Equal(t, "1000", saved["payment_setting.partner_invoice_waive_min_usd"])
	// The callback may write settings, and must not run under their read lock.
	require.NoError(t, config.GlobalConfig.SaveToDB(func(key, value string) error {
		if strings.HasPrefix(key, "payment_setting.") {
			return config.GlobalConfig.LoadFromDB(map[string]string{key: value})
		}
		return nil
	}))
	ctx := fuego.NewMockContext[any, any](nil, nil)
	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ginCtx.Request = httptest.NewRequest(http.MethodGet, "/api/user/topup/info", nil)
	ctx.CommonCtx = ginCtx
	result, err := GetTopUpInfo(ctx)
	require.NoError(t, err)
	require.True(t, result.Success)
	encoded, err := common.Marshal(result.Data)
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"amount_bonus":{}`)
	assert.Equal(t, 0.05, result.Data.PartnerInvoiceFeePercent)
	assert.Equal(t, 1000.0, result.Data.PartnerInvoiceWaiveMinUSD)
	for _, invalid := range []float64{-1, math.NaN(), math.Inf(1), math.Inf(-1)} {
		settings.PartnerInvoiceFeePercent = invalid
		settings.PartnerInvoiceWaiveMinUSD = invalid
		assert.Equal(t, 0.05, operation_setting.GetPartnerInvoiceFeePercent())
		assert.Equal(t, 1000.0, operation_setting.GetPartnerInvoiceWaiveMinUSD())
	}
	settings.PartnerInvoiceFeePercent = 0.51
	assert.Equal(t, 0.05, operation_setting.GetPartnerInvoiceFeePercent())
}

func TestPublicTopupTierSelection(t *testing.T) {
	settings := paymentPricingSettings(t)
	settings.AmountBonus = map[int]float64{-1: 0.9, 0: 0, 100: 0.1, 1000: 0.2, 2000: math.NaN()}
	for _, tc := range []struct {
		amount  int64
		rate    float64
		invalid bool
	}{
		{-1, 0, false}, {0, 0, false}, {99, 0, false}, {100, 0.1, false}, {999, 0.1, false}, {1000, 0.2, false}, {1999, 0.2, false}, {2000, 0, true},
	} {
		rate, err := operation_setting.GetTopupBonusRateChecked(tc.amount)
		if tc.invalid {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
			assert.Equal(t, tc.rate, rate)
		}
	}
	for _, invalid := range []float64{-0.01, 1.01, math.NaN(), math.Inf(1), math.Inf(-1)} {
		settings.AmountBonus = map[int]float64{100: invalid}
		_, err := operation_setting.GetTopupBonusRateChecked(100)
		require.Error(t, err)
		rate, err := operation_setting.GetTopupBonusRateChecked(99)
		require.NoError(t, err)
		assert.Zero(t, rate)
		assert.Empty(t, operation_setting.GetTopupBonusMapForAPI())
	}
	settings.AmountBonus = map[int]float64{-1: 0.2, 100: 0.1, 1000: 1}
	clean := operation_setting.GetTopupBonusMapForAPI()
	assert.Equal(t, map[int]float64{100: 0.1, 1000: 1}, clean)
	clean[100] = 0.8
	assert.Equal(t, 0.1, settings.AmountBonus[100])
	settings.AmountBonus = nil
	require.NotNil(t, operation_setting.GetTopupBonusMapForAPI())
}

func TestPartnerInvoiceDecimalFee(t *testing.T) {
	paymentPricingSettings(t)
	for _, tc := range []struct {
		base              float64
		amount            int64
		invoice, verified bool
		money, rate       float64
	}{
		{100, 100, true, false, 105, 0.05}, {10.01, 10, true, false, 10.52, 0.05},
		{100, 100, false, false, 100, 0}, {999, 999, true, true, 1048.95, 0.05},
		{1000, 1000, true, true, 1000, 0}, {1000, 1000, true, false, 1050, 0.05},
	} {
		money, rate := applyPartnerInvoiceFee(tc.base, tc.amount, tc.invoice, tc.verified)
		assert.Equal(t, tc.money, money)
		assert.Equal(t, tc.rate, rate)
	}
	operation_setting.GetPaymentSetting().PartnerInvoiceFeePercent = 0
	money, rate := applyPartnerInvoiceFee(10.01, 10, true, false)
	assert.Equal(t, 10.01, money)
	assert.Zero(t, rate)
}

func TestPartnerInvoiceQuoteCheckoutAndCredit(t *testing.T) {
	paymentPricingSettings(t)
	configureTopUpQuotaTest(t, operation_setting.QuotaDisplayTypeUSD)
	confirmPaymentComplianceForTest(t)
	oldMerchant, oldKey, oldEnabled := setting.LantuMchID, setting.LantuSecretKey, setting.LantuEnabled
	oldAddress, oldID, oldEpayKey, oldMethods := operation_setting.PayAddress, operation_setting.EpayId, operation_setting.EpayKey, operation_setting.PayMethods
	oldPrice, oldCallback, oldServer, oldHTTP := operation_setting.Price, operation_setting.CustomCallbackAddress, system_setting.ServerAddress, lanTuHTTPClient
	t.Cleanup(func() {
		setting.LantuMchID, setting.LantuSecretKey, setting.LantuEnabled = oldMerchant, oldKey, oldEnabled
		operation_setting.PayAddress, operation_setting.EpayId, operation_setting.EpayKey, operation_setting.PayMethods = oldAddress, oldID, oldEpayKey, oldMethods
		operation_setting.Price, operation_setting.CustomCallbackAddress, system_setting.ServerAddress, lanTuHTTPClient = oldPrice, oldCallback, oldServer, oldHTTP
	})
	setting.LantuMchID, setting.LantuSecretKey, setting.LantuEnabled = "merchant", "signing-key", true
	operation_setting.PayAddress, operation_setting.EpayId, operation_setting.EpayKey = "https://payment.example", "merchant", "signing-key"
	operation_setting.PayMethods = []map[string]string{{"type": "alipay"}}
	operation_setting.Price = 1.001
	operation_setting.CustomCallbackAddress, system_setting.ServerAddress = "https://gateway.example", "https://gateway.example"
	testPaymentDatabaseMatrix(t, func(t *testing.T) {
		for _, provider := range []string{model.PaymentProviderEpay, model.PaymentProviderLanTu} {
			for i, tc := range []struct {
				amount            int64
				invoice, verified bool
				money, rate       float64
			}{
				{10, false, false, 10.01, 0}, {10, true, false, 10.52, 0.05},
				{10, true, true, 10.52, 0.05}, {1000, true, true, 1001, 0}, {1000, true, false, 1051.05, 0.05}, {10000, true, true, 10010, 0},
			} {
				t.Run(fmt.Sprintf("%s/%d", provider, i), func(t *testing.T) {
					user := model.User{Username: fmt.Sprintf("%s-%d", provider, i), AffCode: fmt.Sprintf("%s-%d", provider, i), Group: "default", EnterpriseVerified: tc.verified}
					require.NoError(t, model.DB.Create(&user).Error)
					quoteCtx := newRequestAmountContext(user.Id, tc.amount)
					quoteCtx.RequestBody.NeedInvoice = tc.invoice
					dto.GinCtx(quoteCtx).Request = httptest.NewRequest(http.MethodPost, "/api/user/pay", nil)
					var quote *dto.Response[string]
					var err error
					if provider == model.PaymentProviderEpay {
						quote, err = RequestAmount(quoteCtx)
					} else {
						quote, err = RequestLanTuAmount(quoteCtx)
					}
					require.NoError(t, err)
					require.True(t, quote.Success, quote.Message)
					assert.Equal(t, fmt.Sprintf("%.2f", tc.money), quote.Data)
					var tradeNo, checkoutMoney string
					if provider == model.PaymentProviderEpay {
						ctx := fuego.NewMockContext[dto.EpayRequest, any](dto.EpayRequest{Amount: tc.amount, PaymentMethod: "alipay", NeedInvoice: tc.invoice}, nil)
						ctx.CommonCtx = quoteCtx.CommonCtx
						result, err := RequestEpay(ctx)
						require.NoError(t, err)
						require.True(t, result.Success, result.Message)
						params := result.Data.Params.(map[string]string)
						tradeNo, checkoutMoney = params["out_trade_no"], params["money"]
					} else {
						lanTuHTTPClient = &http.Client{Transport: lanTuTestTransport(func(req *http.Request) (*http.Response, error) {
							require.NoError(t, req.ParseForm())
							if req.URL.Path == lanTuQueryPath {
								response := fmt.Sprintf(`{"code":0,"data":{"mch_id":"merchant","out_trade_no":%q,"pay_no":"payment","total_fee":%q,"pay_status":1}}`, tradeNo, checkoutMoney)
								return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(response)), Header: make(http.Header)}, nil
							}
							tradeNo, checkoutMoney = req.PostForm.Get("out_trade_no"), req.PostForm.Get("total_fee")
							return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"code":0,"data":{"code_url":"weixin://wxpay/example"}}`)), Header: make(http.Header)}, nil
						})}
						response := httptest.NewRecorder()
						c, _ := gin.CreateTestContext(response)
						// An enterprise flag supplied by the client must never control the waiver.
						body := fmt.Sprintf(`{"amount":%d,"need_invoice":%t,"enterprise_verified":true}`, tc.amount, tc.invoice)
						c.Request = httptest.NewRequest(http.MethodPost, "/api/user/lantu/pay", strings.NewReader(body))
						c.Request.Header.Set("Content-Type", "application/json")
						c.Set("id", user.Id)
						RequestLanTuPay(c)
						require.Contains(t, response.Body.String(), `"message":"success"`)
					}
					require.NotEmpty(t, tradeNo)
					order := model.GetTopUpByTradeNo(tradeNo)
					require.NotNil(t, order)
					assert.Equal(t, tc.amount, order.Amount)
					assert.Equal(t, tc.money, order.Money)
					assert.Equal(t, tc.invoice, order.NeedInvoice)
					assert.Equal(t, tc.rate, order.InvoiceFeeRate)
					assert.Equal(t, quote.Data, checkoutMoney)
					assert.True(t, paymentMoneyMatches(order.Money, checkoutMoney))
					assert.False(t, paymentMoneyMatches(order.Money, "0.01"))
					notify := func(money string) string {
						form := url.Values{}
						if provider == model.PaymentProviderEpay {
							params, err := GetEpayClient().SignParams(map[string]string{"pid": "merchant", "type": "alipay", "money": money, "out_trade_no": tradeNo, "trade_status": "TRADE_SUCCESS"})
							require.NoError(t, err)
							for key, value := range params {
								form.Set(key, value)
							}
						} else {
							params := map[string]string{"code": "0", "timestamp": "123", "mch_id": "merchant", "order_no": "order", "out_trade_no": tradeNo, "pay_no": "payment", "total_fee": money}
							for key, value := range params {
								form.Set(key, value)
							}
							form.Set("sign", common.GenerateLanTuSignature(params, setting.LantuSecretKey))
						}
						response := httptest.NewRecorder()
						c, _ := gin.CreateTestContext(response)
						c.Request = httptest.NewRequest(http.MethodPost, "/notify", strings.NewReader(form.Encode()))
						c.Request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
						if provider == model.PaymentProviderEpay {
							EpayNotify(c)
						} else {
							LanTuPayNotify(c)
						}
						return response.Body.String()
					}
					if provider == model.PaymentProviderEpay {
						assert.Equal(t, "fail", notify("0.01"))
						assert.Equal(t, "success", notify(checkoutMoney))
						assert.Equal(t, "success", notify(checkoutMoney))
					} else {
						assert.Equal(t, "FAIL", notify("0.01"))
						assert.Equal(t, "SUCCESS", notify(checkoutMoney))
						assert.Equal(t, "SUCCESS", notify(checkoutMoney))
					}
					paid := model.GetTopUpByTradeNo(tradeNo)
					assert.EqualValues(t, tc.amount*500000, paid.CreditedQuota)
					require.NoError(t, model.DB.First(&user, user.Id).Error)
					assert.EqualValues(t, tc.amount*500000, user.Quota)
					view := newTopUpInvoiceView(paid)
					assert.Equal(t, tc.invoice, view.NeedInvoice)
					assert.Equal(t, tc.invoice, view.PartnerInvoiceEligible)
					if tc.invoice {
						assert.Equal(t, "requested", view.InvoiceStatus)
					} else {
						assert.Equal(t, "not_requested_non_retroactive", view.InvoiceStatus)
					}
					var html bytes.Buffer
					require.NoError(t, topUpReceiptHTML.Execute(&html, view))
					assert.Contains(t, html.String(), view.InvoiceStatus)
					if i == 0 {
						var pdf bytes.Buffer
						require.NoError(t, renderTopUpReceiptPDF(&pdf, view))
						assert.True(t, bytes.HasPrefix(pdf.Bytes(), []byte("%PDF-")))
					}
				})
			}
		}
	})
}

func TestPublicBonusLockedAcrossSettlementProviders(t *testing.T) {
	settings := paymentPricingSettings(t)
	configureTopUpQuotaTest(t, operation_setting.QuotaDisplayTypeUSD)
	testPaymentDatabaseMatrix(t, func(t *testing.T) {
		for i, provider := range []string{model.PaymentProviderEpay, model.PaymentProviderLanTu, model.PaymentProviderStripe, model.PaymentProviderCreem, model.PaymentProviderNowPayments, model.PaymentProviderWaffo, model.PaymentProviderWaffoPancake, model.PaymentProviderDeloPay, model.PaymentProviderFreemius, model.PaymentProviderDigistore} {
			for _, manual := range []bool{false, true} {
				name := fmt.Sprintf("%s-%t", provider, manual)
				t.Run(name, func(t *testing.T) {
					settings.AmountBonus = map[int]float64{100: 0.1, 1000: 0.2}
					percent := 25.0
					user := model.User{Username: name, AffCode: name, TopUpBonusPercent: &percent}
					require.NoError(t, model.DB.Create(&user).Error)
					order := model.TopUp{UserId: user.Id, TradeNo: name, Amount: 1000, Money: 1000, PaymentProvider: provider, PaymentMethod: provider, Status: common.TopUpStatusPending}
					if provider == model.PaymentProviderCreem {
						order.Amount = 500000000
					}
					if provider == model.PaymentProviderEpay || provider == model.PaymentProviderLanTu {
						order.Money = 1050
						order.NeedInvoice = true
						order.InvoiceFeeRate = 0.05
					}
					require.NoError(t, order.Insert())
					assert.Equal(t, 0.2, order.PublicBonusRate)
					settings.AmountBonus = map[int]float64{1000: 1}
					var err error
					if manual {
						err = model.ManualCompleteTopUp(name, "")
					} else {
						switch provider {
						case model.PaymentProviderEpay:
							_, err = model.RechargeEpay(name, "alipay", "")
						case model.PaymentProviderLanTu:
							err = model.RechargeLanTu(name, "payment-"+name, "")
						case model.PaymentProviderStripe:
							err = model.Recharge(name, "customer", "", nil)
						case model.PaymentProviderCreem:
							err = model.RechargeCreem(name, "", "", "")
						case model.PaymentProviderNowPayments:
							err = model.RechargeNowPayments(name, "usd", 1000)
						case model.PaymentProviderWaffo:
							err = model.RechargeWaffo(name, "")
						case model.PaymentProviderWaffoPancake:
							err = model.RechargeWaffoPancake(name)
						case model.PaymentProviderDeloPay:
							err = model.RechargeDeloPay(name, "")
						default:
							err = model.RechargeHostedCheckout(provider, provider, name, "payment-"+name)
						}
					}
					require.NoError(t, err)
					require.NoError(t, model.DB.First(&user, user.Id).Error)
					assert.Equal(t, 750000000, user.Quota)
					paid := model.GetTopUpByTradeNo(name)
					assert.EqualValues(t, 750000000, paid.CreditedQuota)
					assert.Equal(t, 0.2, paid.PublicBonusRate)
					assert.Equal(t, common.TopUpStatusSuccess, paid.Status)
					if i == 0 {
						require.NoError(t, model.ManualCompleteTopUp(name, ""))
						require.NoError(t, model.DB.First(&user, user.Id).Error)
						assert.Equal(t, 750000000, user.Quota)
					}
				})
			}
		}
	})
}

func TestPublicAndUserBonusCheckoutCeiling(t *testing.T) {
	settings := paymentPricingSettings(t)
	settings.AmountBonus = map[int]float64{0: 0.2}
	configureTopUpQuotaTest(t, operation_setting.QuotaDisplayTypeUSD)
	openTokenControllerTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.User{}, &model.TopUp{}))
	percent := 25.0
	user := model.User{Username: "ceiling", Quota: common.MaxWalletQuota - 750000000, TopUpBonusPercent: &percent}
	require.NoError(t, model.DB.Create(&user).Error)
	require.NoError(t, checkTopUpQuota(user.Id, 1000))
	require.NoError(t, model.DB.Model(&user).Update("quota", user.Quota+1).Error)
	require.ErrorIs(t, checkTopUpQuota(user.Id, 1000), model.ErrTopUpQuotaLimitExceeded)
	require.Error(t, model.ValidateTopUpQuotaCapacity(user.Id, common.MaxWalletQuota))
	require.Error(t, model.ValidateTopUpQuotaCapacity(user.Id, common.MaxWalletQuota/4*3, 0.2))
	// The shared insertion guard also covers providers without an earlier controller check.
	order := model.TopUp{UserId: user.Id, Amount: 1000, Money: 1000, TradeNo: "ceiling", PaymentProvider: model.PaymentProviderFreemius}
	require.ErrorIs(t, order.Insert(), model.ErrTopUpQuotaLimitExceeded)
}

func TestSubscriptionSelfDistinguishesReadFailureFromNoPlans(t *testing.T) {
	db := setupManageUserTestDB(t)
	user := model.User{Username: "subscriber"}
	require.NoError(t, db.Create(&user).Error)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Set("id", user.Id)
	ctx := fuegoBind[any, any](c, nil, nil)

	// The fixture has user settings but no subscription table yet.
	failed, err := GetSubscriptionSelf(ctx)
	require.NoError(t, err)
	assert.False(t, failed.Success)
	assert.Equal(t, "Please try again later.", failed.Message)

	require.NoError(t, db.AutoMigrate(&model.UserSubscription{}))
	empty, err := GetSubscriptionSelf(ctx)
	require.NoError(t, err)
	require.True(t, empty.Success, empty.Message)
	assert.Equal(t, []model.SubscriptionSummary{}, empty.Data.Subscriptions)
	assert.Equal(t, []model.SubscriptionSummary{}, empty.Data.AllSubscriptions)
}

func TestEnterpriseVerificationAdminAndSelf(t *testing.T) {
	db := setupManageUserTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.SystemTask{}, &model.TopUp{}, &model.SubscriptionOrder{}))
	previousMaster := common.IsMasterNode
	common.IsMasterNode = false
	t.Cleanup(func() { common.IsMasterNode = previousMaster })
	require.NoError(t, authz.Init(db))
	user := model.User{Username: "enterprise-user", DisplayName: "Enterprise", Group: "default", Role: common.RoleCommonUser, Status: common.UserStatusEnabled, AuthVersion: 1}
	require.NoError(t, db.Create(&user).Error)
	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ginCtx.Set("id", 9999)
	ginCtx.Set("role", common.RoleRootUser)
	ginCtx.Request = httptest.NewRequest(http.MethodPut, "/api/user/", nil)
	for _, verified := range []bool{true, false, true} {
		update := user
		update.EnterpriseVerified = verified
		ctx := fuego.NewMockContext[model.User, any](update, nil)
		ctx.CommonCtx = ginCtx
		result, err := UpdateUser(ctx)
		require.NoError(t, err)
		require.True(t, result.Success, result.Message)
		require.NoError(t, db.First(&user, user.Id).Error)
		assert.Equal(t, verified, user.EnterpriseVerified)
	}
	ginCtx.Set("id", user.Id)
	ginCtx.Set("role", common.RoleCommonUser)
	selfCtx := fuego.NewMockContext[any, any](nil, nil)
	selfCtx.CommonCtx = ginCtx
	ginCtx.Request = httptest.NewRequest(http.MethodGet, "/api/user/self", nil)
	result, err := GetSelf(selfCtx)
	require.NoError(t, err)
	require.True(t, result.Success, result.Message)
	require.False(t, result.Data.HasPaid)
	assert.True(t, result.Data.EnterpriseVerified)
	for _, verified := range []bool{false, true} {
		require.NoError(t, db.Model(&user).Update("enterprise_verified", verified).Error)
		ginCtx.Request = httptest.NewRequest(http.MethodPut, "/api/user/self", strings.NewReader(fmt.Sprintf(`{"username":"enterprise-user","display_name":"Updated","enterprise_verified":%t}`, !verified)))
		ginCtx.Request.Header.Set("Content-Type", "application/json")
		selfCtx.SetRequest(ginCtx.Request)
		response, err := UpdateSelf(selfCtx)
		require.NoError(t, err)
		require.True(t, response.Success, response.Message)
		require.NoError(t, db.First(&user, user.Id).Error)
		assert.Equal(t, verified, user.EnterpriseVerified)
		stale := model.User{Id: user.Id, EnterpriseVerified: !verified}
		require.NoError(t, stale.Update(false))
		require.NoError(t, db.First(&user, user.Id).Error)
		assert.Equal(t, verified, user.EnterpriseVerified)
	}
	users, _, err := model.GetAllUsers(&common.PageInfo{Page: 1, PageSize: 10})
	require.NoError(t, err)
	require.Len(t, users, 1)
	assert.True(t, users[0].EnterpriseVerified)
	detail, err := model.GetSelfUserById(user.Id)
	require.NoError(t, err)
	assert.True(t, detail.EnterpriseVerified)
}

func TestStripeSubscriptionCheckoutReturns(t *testing.T) {
	db := setupManageUserTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.SubscriptionPlan{}, &model.UserSubscription{}, &model.SubscriptionOrder{}))
	user := model.User{Username: "subscriber", Group: "default"}
	plan := model.SubscriptionPlan{Enabled: true, PriceAmount: 12, Currency: "USD", StripePriceId: "price_plan"}
	require.NoError(t, db.Create(&user).Error)
	require.NoError(t, db.Create(&plan).Error)
	require.NoError(t, model.PurgeSubscriptionPlanCache())
	t.Cleanup(func() { assert.NoError(t, model.PurgeSubscriptionPlanCache()) })

	confirmPaymentComplianceForTest(t)
	enabled, key, webhook := setting.StripeEnabled, setting.StripeApiSecret, setting.StripeWebhookSecret
	domains, frontend := constant.TrustedRedirectDomains, system_setting.FrontendAddress
	backend := stripe.GetBackend(stripe.APIBackend)
	t.Cleanup(func() {
		setting.StripeEnabled, setting.StripeApiSecret, setting.StripeWebhookSecret = enabled, key, webhook
		constant.TrustedRedirectDomains, system_setting.FrontendAddress = domains, frontend
		stripe.SetBackend(stripe.APIBackend, backend)
	})
	setting.StripeEnabled, setting.StripeApiSecret, setting.StripeWebhookSecret = true, "sk_", "unused"
	constant.TrustedRedirectDomains = []string{"app.example.com"}
	system_setting.FrontendAddress = "https://app.example.com"
	var checkout url.Values
	stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
		HTTPClient: &http.Client{Transport: lanTuTestTransport(func(r *http.Request) (*http.Response, error) {
			require.Equal(t, "/v1/checkout/sessions", r.URL.Path)
			require.NoError(t, r.ParseForm())
			checkout = r.PostForm
			body := `{"id":"checkout","object":"checkout.session","url":"https://checkout.example.com/pay","currency":"usd","amount_subtotal":1200}`
			if checkout.Get("ui_mode") == "embedded" {
				body = `{"id":"inline","object":"checkout.session","client_secret":"fixture","currency":"usd","amount_subtotal":1200}`
			}
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
		})},
	}))

	const wallet = "https://app.example.com/billing"
	const success, cancel = wallet + "?subscription=success", wallet + "?subscription=cancel"
	for _, tc := range []struct {
		name, successURL, cancelURL, wantSuccess, wantCancel string
	}{
		{"trusted", success, cancel, success, cancel},
		{"legacy", "", "", wallet, wallet},
		{"success only", success, "", success, wallet},
		{"cancel only", "", cancel, wallet, cancel},
		{"external domain", "https://other.example.com/", cancel, "", ""},
		{"wrong scheme", success, "ftp://app.example.com/", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkout = nil
			c := ctxWithReturnBase("")
			c.Set("id", user.Id)
			req := dto.SubscriptionStripePayRequest{PlanId: plan.Id, SuccessURL: tc.successURL, CancelURL: tc.cancelURL}
			result, err := SubscriptionRequestStripePay(fuegoBind[dto.SubscriptionStripePayRequest, any](c, req, nil))
			require.NoError(t, err)
			if tc.wantSuccess == "" {
				assert.False(t, result.Success)
				assert.Nil(t, checkout)
				return
			}
			require.True(t, result.Success, result.Message)
			assert.Equal(t, tc.wantSuccess, checkout.Get("success_url"))
			assert.Equal(t, tc.wantCancel, checkout.Get("cancel_url"))
			assert.Equal(t, "https://checkout.example.com/pay", result.Data.PayLink)
			require.NotEmpty(t, result.Data.TradeNo)
			assert.Equal(t, checkout.Get("client_reference_id"), result.Data.TradeNo)

			orders, err := GetUserSubscriptionOrders(fuegoBind[any, any](c, nil, nil))
			require.NoError(t, err)
			require.True(t, orders.Success, orders.Message)
			require.NotEmpty(t, orders.Data.Items)
			assert.Equal(t, result.Data.TradeNo, orders.Data.Items[0].TradeNo)
			assert.Equal(t, common.TopUpStatusPending, orders.Data.Items[0].Status)
		})
	}
	c := ctxWithReturnBase("")
	c.Set("id", user.Id)
	req := dto.SubscriptionStripePayRequest{PlanId: plan.Id, Embedded: true, SuccessURL: success}
	run := func() *dto.Response[dto.StripePayLinkData] {
		result, err := SubscriptionRequestStripePay(fuegoBind[dto.SubscriptionStripePayRequest, any](c, req, nil))
		require.NoError(t, err)
		return result
	}
	require.False(t, run().Success)
	setting.StripeApiSecret = "rk_" + "live_" + "fixture"
	res := run()
	require.True(t, res.Success, res.Message)
	assert.Equal(t, "fixture", res.Data.ClientSecret)
	assert.Empty(t, res.Data.PayLink)
	assert.Equal(t, success, checkout.Get("return_url"))
	assert.False(t, checkout.Has("success_url") || checkout.Has("cancel_url"))
	assert.Equal(t, res.Data.TradeNo, checkout.Get("subscription_data[metadata][wanmo_order]"))
}

func TestStripeTenThousandDollarCheckout(t *testing.T) {
	settings := paymentPricingSettings(t)
	settings.AmountBonus = map[int]float64{10000: 0.1}
	configureTopUpQuotaTest(t, operation_setting.QuotaDisplayTypeUSD)
	confirmPaymentComplianceForTest(t)
	oldEnabled, oldSecret, oldWebhook, oldPriceID, oldUnitPrice := setting.StripeEnabled, setting.StripeApiSecret, setting.StripeWebhookSecret, setting.StripePriceId, setting.StripeUnitPrice
	oldBackend := stripe.GetBackend(stripe.APIBackend)
	oldServer := system_setting.ServerAddress
	t.Cleanup(func() {
		setting.StripeEnabled, setting.StripeApiSecret, setting.StripeWebhookSecret, setting.StripePriceId, setting.StripeUnitPrice = oldEnabled, oldSecret, oldWebhook, oldPriceID, oldUnitPrice
		stripe.SetBackend(stripe.APIBackend, oldBackend)
		system_setting.ServerAddress = oldServer
		stripePriceCache.Lock()
		stripePriceCache.price = nil
		stripePriceCache.Unlock()
	})
	setting.StripeEnabled, setting.StripeApiSecret, setting.StripeWebhookSecret, setting.StripePriceId, setting.StripeUnitPrice = true, "sk_test_checkout_fixture", "test-webhook-key", "test-price", 1
	system_setting.ServerAddress = "https://gateway.example"
	stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
		HTTPClient: &http.Client{Transport: lanTuTestTransport(func(req *http.Request) (*http.Response, error) {
			body := `{"id":"test-price","object":"price","type":"one_time","currency":"usd","product":"product"}`
			if req.URL.Path == "/v1/checkout/sessions" {
				require.NoError(t, req.ParseForm())
				assert.Equal(t, "1000000", req.PostForm.Get("line_items[0][price_data][unit_amount]"))
				assert.Equal(t, "embedded", req.PostForm.Get("ui_mode"))
				assert.NotEmpty(t, req.PostForm.Get("return_url"))
				assert.False(t, req.PostForm.Has("success_url") || req.PostForm.Has("cancel_url"))
				body = `{"id":"checkout","object":"checkout.session","client_secret":"fixture","currency":"usd","amount_subtotal":1000000}`
			}
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
		})},
	}))
	testPaymentDatabaseMatrix(t, func(t *testing.T) {
		user := model.User{Username: "large-stripe", Group: "default", CreatedAt: common.GetTimestamp() - 172800}
		require.NoError(t, model.DB.Create(&user).Error)
		ctx := fuego.NewMockContext[dto.StripePayRequest, any](dto.StripePayRequest{Embedded: true, Amount: 10000, PaymentMethod: model.PaymentMethodStripe}, nil)
		ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ginCtx.Set("id", user.Id)
		ginCtx.Request = httptest.NewRequest(http.MethodPost, "/api/user/stripe/pay", nil)
		ctx.CommonCtx = ginCtx
		ctx.SetRequest(ginCtx.Request)
		result, err := RequestStripePay(ctx)
		require.NoError(t, err)
		require.True(t, result.Success, result.Message)
		var order model.TopUp
		require.NoError(t, model.DB.First(&order, "user_id = ?", user.Id).Error)
		require.NotEmpty(t, result.Data.TradeNo)
		assert.Equal(t, order.TradeNo, result.Data.TradeNo)
		assert.Equal(t, "fixture", result.Data.ClientSecret)
		assert.Empty(t, result.Data.PayLink)
		assert.EqualValues(t, 10000, order.Amount)
		assert.Equal(t, 0.1, order.PublicBonusRate)
		require.NoError(t, model.Recharge(order.TradeNo, "customer", "", nil))
		require.NoError(t, model.DB.First(&user, user.Id).Error)
		assert.Equal(t, 5500000000, user.Quota)
	})
}

func TestReferralCommissionVisibility(t *testing.T) {
	db := setupManageUserTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.TopUp{}, &model.SubscriptionOrder{}))
	enabled, rate := common.ReferralCommissionEnabled, common.ReferralCommissionPercent
	t.Cleanup(func() { common.ReferralCommissionEnabled, common.ReferralCommissionPercent = enabled, rate })
	common.ReferralCommissionPercent = 12.5
	personal := 7.5
	user := model.User{Username: "member", Role: common.RoleCommonUser, ReferralCommissionPercent: &personal}
	require.NoError(t, db.Create(&user).Error)
	g, _ := gin.CreateTestContext(httptest.NewRecorder())
	g.Set("id", user.Id)
	g.Set("role", user.Role)
	g.Request = httptest.NewRequest(http.MethodGet, "/api/user/self", nil)
	ctx := fuego.NewMockContext[any, any](nil, nil)
	ctx.CommonCtx = g
	check := func(on bool, global, override float64) {
		t.Helper()
		common.ReferralCommissionEnabled = on
		status, err := GetStatus(ctx)
		require.NoError(t, err)
		require.True(t, status.Success, status.Message)
		assert.Equal(t, global, status.Data.ReferralCommissionPercent)
		self, err := GetSelf(ctx)
		require.NoError(t, err)
		require.True(t, self.Success, self.Message)
		assert.Equal(t, override, self.Data.AffCommissionRate)
	}
	check(true, 12.5, personal)
	assert.Zero(t, effectiveCommissionRate(new(float64)))
	check(false, 0, 0)

	// Admin edits must still load the saved override when payouts are off.
	g.Set("role", common.RoleAdminUser)
	ctx.PathParams = map[string]string{"id": fmt.Sprint(user.Id)}
	admin, err := GetUser(ctx)
	require.NoError(t, err)
	require.True(t, admin.Success, admin.Message)
	assert.Equal(t, &personal, admin.Data.ReferralCommissionPercent)
}

func TestSelfPaymentHistory(t *testing.T) {
	testPaymentDatabaseMatrix(t, func(t *testing.T) {
		db := model.DB
		for _, order := range []any{&model.TopUp{}, &model.SubscriptionOrder{}} {
			require.True(t, db.Migrator().HasIndex(order, "UserId"))
		}
		u := model.User{Username: "payment-flags", Password: "set"}
		require.NoError(t, db.Create(&u).Error)
		check := func(want bool) {
			t.Helper()
			password, paid, err := model.SelfAccountFlags(u.Id)
			require.NoError(t, err)
			require.True(t, password)
			require.Equal(t, want, paid)
		}
		require.NoError(t, db.Create(&model.TopUp{UserId: u.Id + 1, Money: 1, TradeNo: "other", Status: common.TopUpStatusSuccess}).Error)
		order := model.TopUp{UserId: u.Id, Money: 1, TradeNo: "mine", Status: common.TopUpStatusPending}
		require.NoError(t, db.Create(&order).Error)
		require.NoError(t, db.Create(&model.SubscriptionOrder{UserId: u.Id, TradeNo: "free", Status: common.TopUpStatusSuccess}).Error)
		check(false)
		require.NoError(t, db.Model(&order).Update("status", common.TopUpStatusSuccess).Error)
		check(true)
		require.NoError(t, db.Model(&order).Update("status", common.TopUpStatusRefunded).Error)
		check(false)
		require.NoError(t, db.Create(&model.SubscriptionOrder{UserId: u.Id, Money: 1, TradeNo: "plan", Status: common.TopUpStatusSuccess}).Error)
		check(true)
	})
}
