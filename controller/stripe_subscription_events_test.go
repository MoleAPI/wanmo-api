package controller

import (
	"fmt"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/require"
	"github.com/stripe/stripe-go/v81"
)

func TestStripeSubscriptionLifecycle(t *testing.T) {
	db := setupManageUserTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.SubscriptionPlan{}, &model.UserSubscription{}, &model.SubscriptionOrder{}, &model.TopUp{}))
	require.NoError(t, model.PurgeSubscriptionPlanCache())
	t.Cleanup(func() { require.NoError(t, model.PurgeSubscriptionPlanCache()) })
	user := model.User{Username: "weekly", Quota: 123, Group: "default"}
	require.NoError(t, db.Create(&user).Error)
	plan := model.SubscriptionPlan{Title: "Pro", TotalAmount: 3750000, QuotaResetPeriod: "weekly", DurationUnit: "month", DurationValue: 1, StripePriceId: "price_month", PriceAmount: 29, Currency: "USD", AllowWalletOverflow: common.GetPointer(false)}
	require.NoError(t, db.Create(&plan).Error)
	order := model.SubscriptionOrder{TradeNo: "sub_ref_test", UserId: user.Id, PlanId: plan.Id, Money: 29, ChargedMoney: 29, PaymentMethod: "stripe", PaymentProvider: "stripe", Status: common.TopUpStatusPending, PaymentCheckout: model.PaymentCheckout{CheckoutID: "cs_example", CheckoutMode: "subscription", CheckoutCurrency: "usd"}}
	require.NoError(t, db.Create(&order).Error)
	initial := stripe.Event{Data: &stripe.EventData{Raw: []byte(`{"id":"cs_example","client_reference_id":"sub_ref_test","currency":"usd","payment_status":"paid","status":"complete","mode":"subscription","amount_total":2900,"amount_subtotal":2900,"subscription":"sub_example","customer":"cus_example"}`)}}
	require.NoError(t, fulfillStripeOrder(t.Context(), initial, ""))
	require.NoError(t, fulfillStripeOrder(t.Context(), initial, ""))
	var sub model.UserSubscription
	require.NoError(t, db.Where("provider_subscription_id = ?", "sub_example").First(&sub).Error)
	require.False(t, sub.AllowWalletOverflow)
	now := time.Now().Unix() - 60
	end := now + 30*86400
	require.NoError(t, db.Model(&sub).Updates(map[string]any{"amount_used": 1234, "end_time": now, "status": "expired"}).Error)
	invoice := func(amt int, price string) error {
		raw := fmt.Sprintf(`{"id":"in_example","billing_reason":"subscription_cycle","amount_paid":%d,"status":"paid","currency":"usd","parent":{"subscription_details":{"subscription":"sub_example","metadata":{"wanmo_order":"sub_ref_test"}}},"lines":{"data":[{"pricing":{"price_details":{"price":"%s"}},"period":{"start":%d,"end":%d}}]}}`, amt, price, now, end)
		return stripeSubscriptionEvent(stripe.Event{Type: stripe.EventTypeInvoicePaid, Data: &stripe.EventData{Raw: []byte(raw)}})
	}
	require.Error(t, invoice(1, "price_month"))
	require.Error(t, invoice(2900, "price_other"))
	require.NoError(t, invoice(2900, "price_month"))
	require.NoError(t, db.First(&sub, sub.Id).Error)
	require.Equal(t, "active", sub.Status)
	require.Equal(t, end, sub.EndTime)
	require.Zero(t, sub.AmountUsed)
	require.Equal(t, now+7*86400, sub.NextResetTime)
	require.NoError(t, db.Model(&sub).Update("amount_used", 321).Error)
	require.NoError(t, invoice(2900, "price_month"))
	require.NoError(t, db.First(&sub, sub.Id).Error)
	require.EqualValues(t, 321, sub.AmountUsed)
	cancel := stripe.Event{Type: stripe.EventTypeCustomerSubscriptionDeleted, Data: &stripe.EventData{Raw: []byte(`{"id":"sub_example","metadata":{"wanmo_order":"sub_ref_test"}}`)}}
	require.NoError(t, stripeSubscriptionEvent(cancel))
	require.NoError(t, stripeSubscriptionEvent(cancel))
	require.NoError(t, invoice(2900, "price_month"))
	require.NoError(t, db.First(&sub, sub.Id).Error)
	require.Equal(t, "cancelled", sub.Status)
	require.NoError(t, db.First(&user, user.Id).Error)
	require.Equal(t, "cus_example", user.StripeCustomer)
	require.EqualValues(t, 123, user.Quota)
	var count int64
	require.NoError(t, db.Model(&model.SubscriptionOrder{}).Count(&count).Error)
	require.EqualValues(t, 2, count)
}
