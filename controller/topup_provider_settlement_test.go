package controller

import (
	"crypto/hmac"
	"crypto/sha512"
	"encoding/hex"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stripe/stripe-go/v81"
	"github.com/stripe/stripe-go/v81/webhook"
	"github.com/waffo-com/waffo-go/core"
)

func TestStripeBoundPaymentAndCumulativeRefunds(t *testing.T) {
	testPaymentDatabaseMatrix(t, func(t *testing.T) {
		user := model.User{Username: "stripe-customer", Group: "default"}
		require.NoError(t, model.DB.Create(&user).Error)
		order := model.TopUp{
			UserId: user.Id, Amount: 2, Money: 2, ChargedMoney: 20,
			TradeNo: "stripe-order", PaymentMethod: model.PaymentMethodStripe,
			PaymentProvider: model.PaymentProviderStripe, Status: common.TopUpStatusPending,
			PaymentCheckout: model.PaymentCheckout{CheckoutID: "session", CheckoutCurrency: "usd", CheckoutMode: "payment"},
		}
		require.NoError(t, order.Insert())
		oldSecret := setting.StripeWebhookSecret
		t.Cleanup(func() { setting.StripeWebhookSecret = oldSecret })
		setting.StripeWebhookSecret = "test-stripe-signing-key"

		deliver := func(eventType stripe.EventType, payload map[string]any) {
			t.Helper()
			event, err := common.Marshal(map[string]any{
				"id": "event", "object": "event", "type": eventType, "data": map[string]any{"object": payload},
			})
			require.NoError(t, err)
			signed := webhook.GenerateTestSignedPayload(&webhook.UnsignedPayload{
				Payload: event, Secret: setting.StripeWebhookSecret,
			})
			req := httptest.NewRequest(http.MethodPost, "/stripe/webhook", strings.NewReader(string(event)))
			req.Header.Set("Stripe-Signature", signed.Header)
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = req
			StripeWebhook(c)
			require.Equal(t, http.StatusOK, recorder.Code)
		}
		session := map[string]any{
			"id": "session", "client_reference_id": order.TradeNo, "currency": "usd",
			"mode": "payment", "status": "complete", "payment_status": "paid",
			"amount_subtotal": 2000, "amount_total": 2000, "payment_intent": "intent",
		}
		for field, badValue := range map[string]any{
			"id": "other-session", "currency": "eur", "amount_subtotal": 100,
			"amount_total": 100, "mode": "subscription", "payment_status": "unpaid",
		} {
			invalid := maps.Clone(session)
			invalid[field] = badValue
			deliver(stripe.EventTypeCheckoutSessionAsyncPaymentSucceeded, invalid)
			got := model.GetTopUpByTradeNo(order.TradeNo)
			require.Equal(t, common.TopUpStatusPending, got.Status, field)
			require.Empty(t, got.ProviderPaymentId, field)
		}
		deliver(stripe.EventTypeCheckoutSessionCompleted, session)
		deliver(stripe.EventTypeCheckoutSessionAsyncPaymentSucceeded, session)
		paid := model.GetTopUpByTradeNo(order.TradeNo)
		require.Equal(t, common.TopUpStatusSuccess, paid.Status)
		require.Equal(t, "intent", paid.ProviderPaymentId)
		require.Equal(t, 20.0, paid.PaidAmount)
		require.NoError(t, model.DB.First(&user, user.Id).Error)
		require.Equal(t, int(2*common.QuotaPerUnit), user.Quota)

		for _, refund := range []struct{ cents, remaining int }{
			{500, int(1.5 * common.QuotaPerUnit)}, {500, int(1.5 * common.QuotaPerUnit)},
			{1000, int(common.QuotaPerUnit)}, {200, int(common.QuotaPerUnit)}, {2000, 0},
		} {
			deliver(stripe.EventTypeChargeRefunded, map[string]any{
				"id": "charge", "payment_intent": "intent", "amount": 2000, "amount_refunded": refund.cents,
			})
			require.NoError(t, model.DB.First(&user, user.Id).Error)
			assert.Equal(t, refund.remaining, user.Quota)
		}
	})
}

func TestCreemVerifiesSignedCheckoutFactsInTestMode(t *testing.T) {
	wasTest := setting.CreemTestMode
	t.Cleanup(func() { setting.CreemTestMode = wasTest })
	setting.CreemTestMode = true
	assert.False(t, verifyCreemSignature("{}", "", ""))
	facts := model.PaymentCheckout{
		CheckoutID: "checkout", CheckoutMode: "test", CheckoutCurrency: "USD", CheckoutProductID: "product",
	}
	var event dto.CreemWebhookEvent
	require.NoError(t, common.Unmarshal([]byte(`{"object":{
		"id":"checkout","status":"completed","mode":"test",
		"order":{"id":"order","product":"product","amount":1200,"currency":"USD","mode":"test"},
		"product":{"id":"product","currency":"USD","mode":"test"}
	}}`), &event))
	assert.True(t, creemCheckoutMatches(facts, 12, &event))
	assert.False(t, creemCheckoutMatches(facts, 12.01, &event))
	event.Object.Order.Product = "different-product"
	assert.False(t, creemCheckoutMatches(facts, 12, &event))
}

func TestWaffoRequiresMatchingCallbackFacts(t *testing.T) {
	merchant, sandbox := setting.WaffoMerchantId, setting.WaffoSandbox
	t.Cleanup(func() { setting.WaffoMerchantId, setting.WaffoSandbox = merchant, sandbox })
	setting.WaffoMerchantId, setting.WaffoSandbox = "test-merchant", true
	order := &model.TopUp{
		TradeNo: "test-order", Money: 10, PaymentProvider: model.PaymentProviderWaffo, ProviderPaymentId: "acquirer",
		PaymentCheckout: model.PaymentCheckout{CheckoutMode: "test", CheckoutCurrency: "USD"},
	}
	result := &core.PaymentNotificationResult{
		MerchantOrderID: order.TradeNo, PaymentRequestID: order.TradeNo, AcquiringOrderID: "acquirer",
		MerchantInfo: map[string]any{"merchantId": "test-merchant"}, OrderCurrency: "USD",
		OrderAmount: "10.00", OrderStatus: core.OrderStatusPaySuccess,
	}
	assert.True(t, waffoPaymentMatches(order, result))
	result.OrderAmount = "0.01"
	assert.False(t, waffoPaymentMatches(order, result))
	result.OrderAmount, result.OrderCurrency = "10.00", "EUR"
	assert.False(t, waffoPaymentMatches(order, result))
	result.OrderCurrency, result.AcquiringOrderID = "USD", "different-order"
	assert.False(t, waffoPaymentMatches(order, result))
}

func TestNowPaymentsBoundPaymentAndRefund(t *testing.T) {
	testPaymentDatabaseMatrix(t, func(t *testing.T) {
		user := model.User{Username: "crypto-customer", Group: "default"}
		require.NoError(t, model.DB.Create(&user).Error)
		order := model.TopUp{
			UserId: user.Id, Amount: 2, Money: 2, ChargedMoney: 15.16,
			TradeNo: "crypto-order", PaymentMethod: model.PaymentMethodNowPayments,
			PaymentProvider: model.PaymentProviderNowPayments, Status: common.TopUpStatusPending,
			PaymentCheckout: model.PaymentCheckout{CheckoutID: "111", CheckoutCurrency: "EUR"},
		}
		require.NoError(t, order.Insert())
		oldSecret := setting.NowPaymentsIpnSecret
		t.Cleanup(func() { setting.NowPaymentsIpnSecret = oldSecret })
		setting.NowPaymentsIpnSecret = "test-crypto-signing-key"
		deliver := func(payload map[string]any, validSig bool) int {
			t.Helper()
			raw, err := common.Marshal(payload)
			require.NoError(t, err)
			canonical, err := common.CanonicalPaymentJSON(raw)
			require.NoError(t, err)
			mac := hmac.New(sha512.New, []byte(setting.NowPaymentsIpnSecret))
			_, err = mac.Write(canonical)
			require.NoError(t, err)

			req := httptest.NewRequest(http.MethodPost, "/nowpayments/webhook", strings.NewReader(string(raw)))
			if validSig {
				req.Header.Set(NowPaymentsSignatureHeader, hex.EncodeToString(mac.Sum(nil)))
			}
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = req
			NowPaymentsWebhook(c)
			return recorder.Code
		}
		payload := map[string]any{
			"order_id": order.TradeNo, "payment_id": "123", "invoice_id": "111", "payment_status": "finished",
			"price_amount": "15.16", "price_currency": "eur", "pay_currency": "ltc", "pay_amount": 0.1, "actually_paid": "0.1",
		}
		assert.Equal(t, http.StatusUnauthorized, deliver(payload, false))
		for field, badValue := range map[string]any{"invoice_id": 112, "price_currency": "usd", "price_amount": "15.160000000000000001"} {
			invalid := maps.Clone(payload)
			invalid[field] = badValue
			assert.Equal(t, http.StatusBadRequest, deliver(invalid, true), field)
		}
		got := model.GetTopUpByTradeNo(order.TradeNo)
		require.Equal(t, common.TopUpStatusPending, got.Status)
		require.Empty(t, got.ProviderPaymentId)
		unpaid := maps.Clone(payload)
		unpaid["payment_id"], unpaid["payment_status"], unpaid["actually_paid"] = 999, "waiting", 0
		require.Equal(t, http.StatusOK, deliver(unpaid, true))
		require.Empty(t, model.GetTopUpByTradeNo(order.TradeNo).ProviderPaymentId)
		underpaid := maps.Clone(payload)
		underpaid["actually_paid"] = 0.025
		require.Equal(t, http.StatusOK, deliver(underpaid, true))
		require.Equal(t, common.TopUpStatusPending, model.GetTopUpByTradeNo(order.TradeNo).Status)
		require.Equal(t, http.StatusOK, deliver(payload, true))
		require.Equal(t, http.StatusOK, deliver(payload, true))
		require.NoError(t, model.DB.First(&user, user.Id).Error)
		assert.Equal(t, int(2*common.QuotaPerUnit), user.Quota)
		payload["payment_status"] = "refunded"
		require.Equal(t, http.StatusOK, deliver(payload, true))
		require.Equal(t, http.StatusOK, deliver(payload, true))
		require.NoError(t, model.DB.First(&user, user.Id).Error)
		assert.Zero(t, user.Quota)
		assert.Equal(t, common.TopUpStatusRefunded, model.GetTopUpByTradeNo(order.TradeNo).Status)
	})
}
