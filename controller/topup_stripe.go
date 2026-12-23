package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/gin-gonic/gin"
	"github.com/go-fuego/fuego"
	"github.com/shopspring/decimal"
	"github.com/stripe/stripe-go/v81"
	"github.com/stripe/stripe-go/v81/charge"
	"github.com/stripe/stripe-go/v81/checkout/session"
	"github.com/stripe/stripe-go/v81/invoice"
	stripeprice "github.com/stripe/stripe-go/v81/price"
	"github.com/stripe/stripe-go/v81/webhook"
	"github.com/thanhpk/randstr"
	"gorm.io/gorm"
)

const (
	PaymentMethodStripe = "stripe"
)

func RequestStripeAmount(c fuego.ContextWithBody[dto.StripePayRequest]) (*dto.Response[string], error) {
	req, err := c.Body()
	if err != nil {
		return dto.Fail[string]("Invalid parameters")
	}
	credit, err := stripeTopUpCredit(req.Amount)
	if err != nil {
		return dto.Fail[string](err.Error())
	}
	id := dto.UserID(c)
	if err := checkTopUpQuota(id, req.Amount); err != nil {
		return dto.Fail[string](err.Error())
	}
	group, err := model.GetUserGroup(id, true)
	if err != nil {
		return dto.Fail[string]("Failed to get user group")
	}
	price, err := getStripeTopUpPrice(c.Request().Context())
	if err != nil {
		return dto.Fail[string]("Stripe checkout price is unavailable")
	}
	total, err := stripeTopUpSubtotal(req.Amount, credit, group, price.Currency)
	if err != nil {
		return dto.Fail[string](err.Error())
	}
	scale := stripeCurrencyScale(price.Currency)
	digits := int32(2)
	if scale == 1 {
		digits = 0
	}
	return dto.Ok(decimal.NewFromInt(total).Div(decimal.NewFromInt(scale)).StringFixed(digits))
}

func RequestStripePay(c fuego.ContextWithBody[dto.StripePayRequest]) (*dto.Response[dto.StripePayLinkData], error) {
	ginCtx := dto.GinCtx(c)
	if !isStripeTopUpEnabled() {
		return dto.Fail[dto.StripePayLinkData]("Stripe payment is disabled")
	}
	req, err := c.Body()
	if err != nil {
		return dto.Fail[dto.StripePayLinkData]("Invalid parameters")
	}
	if req.Embedded {
		setAuthNoStore(ginCtx)
		if !stripeEmbeddedEnabled() {
			return dto.Fail[dto.StripePayLinkData]("Stripe checkout is unavailable")
		}
	}
	if req.PaymentMethod != PaymentMethodStripe {
		return dto.Fail[dto.StripePayLinkData]("Payment channel is not supported")
	}
	credit, err := stripeTopUpCredit(req.Amount)
	if err != nil {
		return dto.Fail[dto.StripePayLinkData](err.Error())
	}

	if req.SuccessURL != "" && common.ValidateRedirectURL(req.SuccessURL) != nil {
		return dto.Fail[dto.StripePayLinkData]("Success redirect URL is not in the trusted domain list")
	}

	if req.CancelURL != "" && common.ValidateRedirectURL(req.CancelURL) != nil {
		return dto.Fail[dto.StripePayLinkData]("Cancel redirect URL is not in the trusted domain list")
	}

	id := dto.UserID(c)
	user, err := model.GetUserById(id, false)
	if err != nil || user == nil {
		return dto.Fail[dto.StripePayLinkData]("Failed to get user information")
	}
	if err := checkTopUpQuota(id, req.Amount); err != nil {
		return dto.Fail[dto.StripePayLinkData](err.Error())
	}

	if capUSD := setting.CardTopUpNewAccountCapUSD; capUSD > 0 && user.CreatedAt > 0 && time.Now().Unix()-user.CreatedAt < 86400 {
		committed, err := model.CardMoneyCommitted(id)
		if err != nil {
			return dto.Fail[dto.StripePayLinkData]("Failed to create order")
		}
		if committed+float64(credit) > capUSD {
			return dto.Fail[dto.StripePayLinkData](fmt.Sprintf("Card top-ups are limited to $%.0f in total during an account's first 24 hours. Please try again later or pay with crypto.", capUSD))
		}
	}

	reference := fmt.Sprintf("new-api-ref-%d-%d-%s", user.Id, time.Now().UnixMilli(), randstr.String(4))
	referenceId := "ref_" + common.Sha1([]byte(reference))

	price, err := getStripeTopUpPrice(c.Request().Context())
	if err != nil {
		return dto.Fail[dto.StripePayLinkData]("Stripe checkout price is unavailable")
	}
	subtotal, err := stripeTopUpSubtotal(req.Amount, credit, user.Group, price.Currency)
	if err != nil {
		return dto.Fail[dto.StripePayLinkData](err.Error())
	}
	topUp := stripeTopUpOrder(id, referenceId, credit, price.Currency, subtotal)
	checkout, err := startStripeCheckout(ginCtx, topUp, req, user.StripeCustomer, user.Email, price, subtotal)
	if err != nil {
		return dto.Fail[dto.StripePayLinkData]("Failed to start payment")
	}
	err = topUp.Insert()
	if err != nil {
		return dto.Fail[dto.StripePayLinkData]("Failed to create order")
	}
	if req.Embedded {
		return dto.Ok(dto.StripePayLinkData{ClientSecret: checkout.ClientSecret, TradeNo: referenceId})
	}
	return dto.Ok(dto.StripePayLinkData{PayLink: checkout.URL, TradeNo: referenceId})
}

func stripeTopUpOrder(id int, referenceId string, credit int64, currency stripe.Currency, subtotal int64) *model.TopUp {
	mode := string(stripe.CheckoutSessionModePayment)
	if setting.StripePromotionCodesEnabled {
		mode = "payment_promo"
	}
	return &model.TopUp{
		UserId:          id,
		Amount:          credit,
		Money:           float64(credit),
		ChargedMoney:    float64(subtotal) / float64(stripeCurrencyScale(currency)),
		TradeNo:         referenceId,
		PaymentMethod:   PaymentMethodStripe,
		PaymentProvider: model.PaymentProviderStripe,
		PaymentCheckout: model.PaymentCheckout{
			CheckoutCurrency: string(currency), CheckoutMode: mode,
		},
		CreateTime: time.Now().Unix(),
		Status:     common.TopUpStatusPending,
	}
}

func startStripeCheckout(c *gin.Context, order *model.TopUp, req dto.StripePayRequest, customer, email string, price *stripe.Price, subtotal int64) (*stripe.CheckoutSession, error) {
	embedded := req.Embedded
	checkout, err := genStripeLink(c, order.TradeNo, customer, email, price, subtotal, order.CheckoutMode == "payment_promo", req.SuccessURL, req.CancelURL, embedded)
	if err != nil || checkout == nil || checkout.ID == "" || (embedded && checkout.ClientSecret == "") || (!embedded && checkout.URL == "") || checkout.Currency != price.Currency || checkout.AmountSubtotal != subtotal {
		logger.LogWarn(c.Request.Context(), fmt.Sprintf("Stripe checkout creation failed trade_no=%s", order.TradeNo))
		return nil, errors.New("failed to start payment")
	}
	order.CheckoutID = checkout.ID
	return checkout, nil
}

func StripeWebhook(c *gin.Context) {
	ctx := c.Request.Context()
	callerIp := c.ClientIP()

	if setting.StripeWebhookSecret == "" {
		logger.LogWarn(ctx, fmt.Sprintf("Stripe webhook secret not configured, refusing to process client_ip=%s", callerIp))
		c.AbortWithStatus(http.StatusForbidden)
		return
	}

	const bodyLimit = 256 << 10
	payload, err := io.ReadAll(io.LimitReader(c.Request.Body, bodyLimit+1))
	if err != nil {
		logger.LogError(ctx, fmt.Sprintf("Stripe webhook failed to parse payload client_ip=%s error=%q", callerIp, err.Error()))
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}

	if len(payload) > bodyLimit {
		c.AbortWithStatus(http.StatusRequestEntityTooLarge)
		return
	}
	signature := c.GetHeader("Stripe-Signature")
	event, err := webhook.ConstructEventWithOptions(payload, signature, setting.StripeWebhookSecret, webhook.ConstructEventOptions{
		IgnoreAPIVersionMismatch: true,
	})

	if err != nil {
		logger.LogWarn(ctx, fmt.Sprintf("Stripe webhook signature verification failed client_ip=%s error=%q", callerIp, err.Error()))
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}

	switch event.Type {
	case stripe.EventTypeCheckoutSessionCompleted:
		if event.GetObjectValue("payment_status") == "paid" {
			if err := fulfillStripeOrder(ctx, event, callerIp); err != nil {
				c.Status(http.StatusServiceUnavailable)
				return
			}
		}
	case stripe.EventTypeInvoicePaid, stripe.EventTypeCustomerSubscriptionDeleted:
		if err := stripeSubscriptionEvent(event); err != nil {
			logger.LogError(ctx, fmt.Sprintf("Stripe subscription event %s failed: %v", event.ID, err))
			c.Status(http.StatusServiceUnavailable)
			return
		}
	case stripe.EventTypeCheckoutSessionExpired:
		sessionExpired(ctx, event)
	case stripe.EventTypeCheckoutSessionAsyncPaymentSucceeded:
		if err := fulfillStripeOrder(ctx, event, callerIp); err != nil {
			c.Status(http.StatusServiceUnavailable)
			return
		}
	case stripe.EventTypeCheckoutSessionAsyncPaymentFailed:
		sessionAsyncPaymentFailed(ctx, event, callerIp)
	case stripe.EventTypeChargeDisputeCreated:
		if err := stripeReversal(ctx, event, callerIp, true); err != nil {
			c.Status(http.StatusServiceUnavailable)
			return
		}
	case stripe.EventTypeChargeRefunded:
		if err := stripeReversal(ctx, event, callerIp, false); err != nil {
			c.Status(http.StatusServiceUnavailable)
			return
		}
	default:
		logger.LogInfo(ctx, fmt.Sprintf("Stripe webhook ignoring event event_type=%s client_ip=%s", string(event.Type), callerIp))
	}

	c.Status(http.StatusOK)
}

// sessionAsyncPaymentFailed marks orders as failed when delayed payment methods
// ultimately fail (e.g. bank transfer not received, SEPA rejected).
func sessionAsyncPaymentFailed(ctx context.Context, event stripe.Event, callerIp string) {
	referenceId := event.GetObjectValue("client_reference_id")
	logger.LogWarn(ctx, fmt.Sprintf("Stripe async payment failed trade_no=%s client_ip=%s", referenceId, callerIp))

	if len(referenceId) == 0 {
		logger.LogWarn(ctx, fmt.Sprintf("Stripe async payment failed event missing order number client_ip=%s", callerIp))
		return
	}

	LockOrder(referenceId)
	defer UnlockOrder(referenceId)

	topUp := model.GetTopUpByTradeNo(referenceId)
	if topUp == nil {
		logger.LogWarn(ctx, fmt.Sprintf("Stripe async payment failed but local order does not exist trade_no=%s client_ip=%s", referenceId, callerIp))
		return
	}

	if topUp.PaymentProvider != model.PaymentProviderStripe {
		logger.LogWarn(ctx, fmt.Sprintf("Stripe async payment failed but order payment provider does not match trade_no=%s payment_provider=%s client_ip=%s", referenceId, topUp.PaymentProvider, callerIp))
		return
	}

	if topUp.Status != common.TopUpStatusPending {
		logger.LogInfo(ctx, fmt.Sprintf("Stripe async payment failed but order status is not pending, ignoring trade_no=%s status=%s client_ip=%s", referenceId, topUp.Status, callerIp))
		return
	}

	if topUp.CheckoutID != "" && topUp.CheckoutID != event.GetObjectValue("id") {
		return
	}
	if err := model.UpdatePendingTopUpStatus(referenceId, model.PaymentProviderStripe, common.TopUpStatusFailed); err != nil {
		logger.LogError(ctx, fmt.Sprintf("Stripe failed to mark topup order as failed trade_no=%s client_ip=%s error=%q", referenceId, callerIp, err.Error()))
		return
	}
	logger.LogInfo(ctx, fmt.Sprintf("Stripe topup order marked as failed trade_no=%s client_ip=%s", referenceId, callerIp))
}

// stripeReversal answers charge.refunded and charge.dispute.created the way the
// Creem path does: the quota a one-time top-up granted is taken back, and a
// dispute also locks the account. Charges are matched through the payment
// intent recorded at checkout; a refund with no match is left alone, because
// subscription invoices refund through the same event and must not reverse an
// unrelated top-up. A dispute with no top-up match still locks the customer.
func stripeReversal(ctx context.Context, event stripe.Event, callerIp string, dispute bool) error {
	kind := "refund"
	in := model.TopUpReversalInput{Provider: model.PaymentProviderStripe, EventId: event.ID, Dispute: dispute, Cumulative: !dispute}
	if dispute {
		kind = "dispute"
		var d stripe.Dispute
		if err := common.Unmarshal(event.Data.Raw, &d); err != nil {
			logger.LogError(ctx, fmt.Sprintf("Stripe dispute parse failed event_id=%s error=%q", event.ID, err.Error()))
			return nil
		}
		if d.PaymentIntent != nil {
			in.OrderId = d.PaymentIntent.ID
		}
		if d.Charge != nil {
			in.TransactionId = d.Charge.ID
		}
		in.PaidCents = int(d.Amount)
		in.ReversedCents = int(d.Amount)
		// The dispute names only the charge; the customer behind it is one
		// fetch away and is what identifies the account when the top-up
		// predates payment intent recording.
		if in.TransactionId != "" && setting.StripeApiSecret != "" {
			client := charge.Client{B: stripe.GetBackend(stripe.APIBackend), Key: setting.StripeApiSecret}
			if ch, err := client.Get(in.TransactionId, nil); err == nil && ch != nil && ch.Customer != nil {
				in.CustomerId = ch.Customer.ID
			}
		}
	} else {
		var ch stripe.Charge
		if err := common.Unmarshal(event.Data.Raw, &ch); err != nil {
			logger.LogError(ctx, fmt.Sprintf("Stripe refund parse failed event_id=%s error=%q", event.ID, err.Error()))
			return nil
		}
		if ch.PaymentIntent != nil {
			in.OrderId = ch.PaymentIntent.ID
		}
		in.TransactionId = ch.ID
		if ch.Amount <= 0 || ch.AmountRefunded <= 0 || ch.AmountRefunded > ch.Amount {
			return nil
		}
		in.PaidCents = int(ch.Amount)
		in.ReversedCents = int(ch.AmountRefunded)
	}

	lockKey := in.OrderId
	if lockKey == "" {
		lockKey = in.TransactionId
	}
	if lockKey == "" {
		lockKey = event.ID
	}
	LockOrder(lockKey)
	defer UnlockOrder(lockKey)

	res, err := model.ReverseTopUp(in)
	matched := err == nil
	switch {
	case errors.Is(err, model.ErrReversalUnmatched):
		logger.LogWarn(ctx, fmt.Sprintf("Stripe %s could not match user event_id=%s payment_intent=%s charge=%s customer=%s client_ip=%s", kind, event.ID, in.OrderId, in.TransactionId, in.CustomerId, callerIp))
		return nil
	case errors.Is(err, model.ErrTopUpNotFound):
		logger.LogWarn(ctx, fmt.Sprintf("Stripe %s matched user but no top-up event_id=%s user_id=%d payment_intent=%s charge=%s amount=%d client_ip=%s", kind, event.ID, res.UserId, in.OrderId, in.TransactionId, in.PaidCents, callerIp))
	case err != nil:
		logger.LogError(ctx, fmt.Sprintf("Stripe %s processing failed event_id=%s payment_intent=%s error=%q", kind, event.ID, in.OrderId, err.Error()))
		return err
	}

	if dispute {
		if derr := model.DisableUserForFraud(res.UserId); derr != nil {
			logger.LogError(ctx, fmt.Sprintf("Stripe dispute failed to disable user event_id=%s user_id=%d error=%q", event.ID, res.UserId, derr.Error()))
			return derr
		}
	}

	if matched && res.AlreadyDone {
		logger.LogInfo(ctx, fmt.Sprintf("Stripe %s already applied event_id=%s user_id=%d top_up_id=%d", kind, event.ID, res.UserId, res.TopUpId))
		return nil
	}

	note := "Stripe {{kind}}: {{quota}} quota reversed, top-up {{top_up_id}}, payment_intent {{order_id}}, charge {{transaction_id}}, event {{event_id}}"
	if dispute {
		note += ", account disabled"
	}
	model.RecordLog(res.UserId, model.LogTypeRefund, common.NewMessage(note, map[string]any{"kind": kind, "quota": res.QuotaRemoved, "top_up_id": res.TopUpId, "order_id": in.OrderId, "transaction_id": in.TransactionId, "event_id": event.ID}))
	logger.LogInfo(ctx, fmt.Sprintf("Stripe %s applied event_id=%s user_id=%d top_up_id=%d quota_removed=%d disabled=%t", kind, event.ID, res.UserId, res.TopUpId, res.QuotaRemoved, dispute))
	return nil
}

// persistStripeInvoiceUrl resolves the checkout session's invoice into a stable
// hosted URL and stores it on the paid record. The session event carries only an
// invoice id, so the document URL needs a follow-up fetch. Best-effort: any
// failure is logged and never interrupts fulfilment.
func persistStripeInvoiceUrl(ctx context.Context, event stripe.Event, referenceId string) {
	invoiceId := event.GetObjectValue("invoice")
	if invoiceId == "" || setting.StripeApiSecret == "" {
		return
	}

	client := invoice.Client{B: stripe.GetBackend(stripe.APIBackend), Key: setting.StripeApiSecret}
	inv, err := client.Get(invoiceId, &stripe.InvoiceParams{Params: stripe.Params{Context: ctx}})
	if err != nil || inv == nil || inv.HostedInvoiceURL == "" {
		if err != nil {
			logger.LogWarn(ctx, fmt.Sprintf("Stripe fetch invoice url failed trade_no=%s invoice_id=%s error=%q", referenceId, invoiceId, err.Error()))
		}
		return
	}

	if err := model.SetPaymentInvoiceUrl(referenceId, inv.HostedInvoiceURL); err != nil {
		logger.LogWarn(ctx, fmt.Sprintf("Stripe persist invoice url failed trade_no=%s error=%q", referenceId, err.Error()))
	}
}

func stripeAmountMatches(expected float64, actual, scale int64) bool {
	return expected > 0 && !math.IsInf(expected, 0) &&
		decimal.NewFromFloat(expected).Mul(decimal.NewFromInt(scale)).Round(0).Equal(decimal.NewFromInt(actual))
}

func stripePaidAmount(checkout *stripe.CheckoutSession, facts model.PaymentCheckout, expected float64, mode stripe.CheckoutSessionMode) (float64, bool) {
	if checkout.Status != stripe.CheckoutSessionStatusComplete || checkout.PaymentStatus != stripe.CheckoutSessionPaymentStatusPaid ||
		checkout.Mode != mode || checkout.AmountSubtotal <= 0 || checkout.AmountTotal <= 0 {
		return 0, false
	}
	scale := stripeCurrencyScale(checkout.Currency)
	if scale == 0 || expected < 0.01 || math.IsNaN(expected) || math.IsInf(expected, 0) {
		return 0, false
	}
	expectedMinor := decimal.NewFromFloat(expected).Mul(decimal.NewFromInt(scale)).Round(0)
	subtotal := decimal.NewFromInt(checkout.AmountSubtotal)
	if facts.CheckoutID == "" {
		// Existing orders did not record Stripe's checkout facts. Their historical
		// Money is a credit or plan value, so it provides only a lower bound.
		if subtotal.LessThan(expectedMinor) {
			return 0, false
		}
	} else {
		if checkout.ID != facts.CheckoutID || !strings.EqualFold(string(checkout.Currency), facts.CheckoutCurrency) ||
			!subtotal.Equal(expectedMinor) {
			return 0, false
		}
		discount, tax := int64(0), int64(0)
		if details := checkout.TotalDetails; details != nil {
			discount, tax = details.AmountDiscount, details.AmountTax
		}
		if discount < 0 || discount >= checkout.AmountSubtotal || tax < 0 || tax > math.MaxInt64-checkout.AmountSubtotal ||
			(discount > 0 && facts.CheckoutMode != "payment_promo") ||
			checkout.AmountTotal != checkout.AmountSubtotal-discount+tax {
			return 0, false
		}
	}
	return float64(checkout.AmountTotal) / float64(scale), true
}

func fulfillStripeOrder(ctx context.Context, event stripe.Event, callerIP string) error {
	var checkout stripe.CheckoutSession
	if err := common.Unmarshal(event.Data.Raw, &checkout); err != nil || checkout.ClientReferenceID == "" {
		return nil
	}
	ref := checkout.ClientReferenceID
	LockOrder(ref)
	defer UnlockOrder(ref)
	customerID := ""
	if checkout.Customer != nil {
		customerID = checkout.Customer.ID
	}
	subscription, err := model.FindSubscriptionOrderByTradeNo(ref)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	if order := subscription; order != nil {
		expected := order.ChargedMoney
		if expected == 0 {
			expected = order.Money
		}
		_, valid := stripePaidAmount(&checkout, order.PaymentCheckout, expected, stripe.CheckoutSessionModeSubscription)
		if order.PaymentProvider != model.PaymentProviderStripe || !valid {
			logger.LogWarn(ctx, fmt.Sprintf("Stripe subscription checkout did not match order trade_no=%s", ref))
			return nil
		}
		payload := map[string]any{"checkout_session": checkout.ID, "amount_total": checkout.AmountTotal, "currency": checkout.Currency}
		if checkout.Subscription == nil {
			return errors.New("missing Stripe subscription")
		}
		if err := model.CompleteStripeSubscription(ref, common.GetJsonString(payload), checkout.Subscription.ID, customerID); err != nil {
			return err
		}
		persistStripeInvoiceUrl(ctx, event, ref)
		return nil
	}

	order, err := model.FindTopUpByTradeNo(ref)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	if order == nil || order.PaymentProvider != model.PaymentProviderStripe || order.Status != common.TopUpStatusPending {
		return nil
	}
	if order.UserId == 0 && order.CheckoutID == "" {
		return model.ErrTopUpStatusInvalid
	}
	expected := order.ChargedMoney
	if expected == 0 {
		expected = order.Money
	}
	paid, valid := stripePaidAmount(&checkout, order.PaymentCheckout, expected, stripe.CheckoutSessionModePayment)
	if !valid || checkout.PaymentIntent == nil || checkout.PaymentIntent.ID == "" {
		logger.LogWarn(ctx, fmt.Sprintf("Stripe checkout did not match order trade_no=%s", ref))
		return nil
	}
	if order.ProviderPaymentId != "" && order.ProviderPaymentId != checkout.PaymentIntent.ID {
		return nil
	}
	if err := model.SetTopUpProviderPaymentId(ref, checkout.PaymentIntent.ID); err != nil {
		return err
	}
	if err := model.SetTopUpPaidAmount(ref, paid); err != nil {
		return err
	}
	if err := model.Recharge(ref, customerID, callerIP, sendGuestTopUpEmail); err != nil {
		return err
	}
	// A guest's billing details must not be exposed to the recipient.
	if order.UserId != 0 {
		persistStripeInvoiceUrl(ctx, event, ref)
	}
	return nil
}

func expireGuestStripeSession(ctx context.Context, id string) bool {
	if setting.StripeApiSecret == "" {
		return false
	}
	client := session.Client{B: stripe.GetBackend(stripe.APIBackend), Key: setting.StripeApiSecret}
	params := &stripe.CheckoutSessionExpireParams{}
	params.Context = ctx
	checkout, err := client.Expire(id, params)
	return err == nil && checkout != nil && checkout.ID == id &&
		checkout.Status == stripe.CheckoutSessionStatusExpired && checkout.PaymentStatus == stripe.CheckoutSessionPaymentStatusUnpaid
}

func sessionExpired(ctx context.Context, event stripe.Event) {
	referenceId := event.GetObjectValue("client_reference_id")
	status := event.GetObjectValue("status")
	if "expired" != status {
		logger.LogWarn(ctx, fmt.Sprintf("Stripe checkout.expired abnormal status, ignoring trade_no=%s status=%s", referenceId, status))
		return
	}

	if len(referenceId) == 0 {
		logger.LogWarn(ctx, "Stripe checkout.expired missing order number")
		return
	}

	// Subscription order expiration
	LockOrder(referenceId)
	defer UnlockOrder(referenceId)
	if order := model.GetSubscriptionOrderByTradeNo(referenceId); order != nil &&
		order.CheckoutID != "" && order.CheckoutID != event.GetObjectValue("id") {
		return
	}
	if err := model.ExpireSubscriptionOrder(referenceId, model.PaymentProviderStripe); err == nil {
		logger.LogInfo(ctx, fmt.Sprintf("Stripe subscription order expired trade_no=%s", referenceId))
		return
	} else if err != nil && !errors.Is(err, model.ErrSubscriptionOrderNotFound) {
		logger.LogError(ctx, fmt.Sprintf("Stripe subscription order expiration processing failed trade_no=%s error=%q", referenceId, err.Error()))
		return
	}

	if order := model.GetTopUpByTradeNo(referenceId); order != nil &&
		order.CheckoutID != "" && order.CheckoutID != event.GetObjectValue("id") {
		return
	}
	err := model.UpdatePendingTopUpStatus(referenceId, model.PaymentProviderStripe, common.TopUpStatusExpired)
	if errors.Is(err, model.ErrTopUpNotFound) {
		logger.LogWarn(ctx, fmt.Sprintf("Stripe topup order does not exist, cannot mark as expired trade_no=%s", referenceId))
		return
	}
	if err != nil {
		logger.LogError(ctx, fmt.Sprintf("Stripe topup order expiration processing failed trade_no=%s error=%q", referenceId, err.Error()))
		return
	}

	logger.LogInfo(ctx, fmt.Sprintf("Stripe topup order expired trade_no=%s", referenceId))
}

// genStripeLink generates a Stripe Checkout session URL for payment.
func genStripeLink(c *gin.Context, referenceId string, customerId string, email string, price *stripe.Price, subtotal int64, promotions bool, successURL, cancelURL string, embedded bool) (*stripe.CheckoutSession, error) {
	if !strings.HasPrefix(setting.StripeApiSecret, "sk_") && !strings.HasPrefix(setting.StripeApiSecret, "rk_") {
		return nil, fmt.Errorf("invalid Stripe API key")
	}

	// Use custom URLs if provided, otherwise use defaults
	if successURL == "" {
		successURL = paymentReturnPath(c, "/usage-logs")
	}
	if cancelURL == "" {
		cancelURL = paymentReturnPath(c, "/wallet")
	}

	params := &stripe.CheckoutSessionParams{
		ClientReferenceID: stripe.String(referenceId),
		SuccessURL:        stripe.String(successURL),
		CancelURL:         stripe.String(cancelURL),
		LineItems: []*stripe.CheckoutSessionLineItemParams{
			{
				PriceData: &stripe.CheckoutSessionLineItemPriceDataParams{
					Currency:   stripe.String(string(price.Currency)),
					Product:    stripe.String(price.Product.ID),
					UnitAmount: stripe.Int64(subtotal),
				},
				Quantity: stripe.Int64(1),
			},
		},
		Mode:                stripe.String(string(stripe.CheckoutSessionModePayment)),
		AllowPromotionCodes: stripe.Bool(promotions),
		AdaptivePricing:     &stripe.CheckoutSessionAdaptivePricingParams{Enabled: stripe.Bool(false)},
		// Payment mode issues only a receipt by default; opt in so one-off top-ups
		// produce a real invoice with a stable hosted URL the user can reopen.
		InvoiceCreation: &stripe.CheckoutSessionInvoiceCreationParams{
			Enabled: stripe.Bool(true),
		},
	}

	if embedded {
		params.UIMode = stripe.String(string(stripe.CheckoutSessionUIModeEmbedded))
		params.ReturnURL, params.SuccessURL, params.CancelURL = params.SuccessURL, nil, nil
	}

	if setting.StripeRequest3DS && !setting.StripeManagedPayments {
		params.PaymentMethodOptions = &stripe.CheckoutSessionPaymentMethodOptionsParams{
			Card: &stripe.CheckoutSessionPaymentMethodOptionsCardParams{
				RequestThreeDSecure: stripe.String(string(stripe.CheckoutSessionPaymentMethodOptionsCardRequestThreeDSecureAny)),
			},
		}
	}

	if "" == customerId {
		if "" != email {
			params.CustomerEmail = stripe.String(email)
		}

		params.CustomerCreation = stripe.String(string(stripe.CheckoutSessionCustomerCreationAlways))
	} else {
		params.Customer = stripe.String(customerId)
	}

	applyStripeManagedPayments(params)

	params.Context = c.Request.Context()
	return (session.Client{B: stripe.GetBackend(stripe.APIBackend), Key: setting.StripeApiSecret}).New(params)
}

func GetChargedAmount(count float64, user model.User) float64 {
	topUpGroupRatio := common.GetTopupGroupRatio(user.Group)
	if topUpGroupRatio == 0 {
		topUpGroupRatio = 1
	}

	return count * topUpGroupRatio
}

var stripePriceCache struct {
	sync.RWMutex
	apiKey  string
	priceID string
	price   *stripe.Price
}

func getStripeTopUpPrice(ctx context.Context) (*stripe.Price, error) {
	if !isStripeTopUpEnabled() {
		return nil, errors.New("Stripe payment is disabled")
	}
	key, priceID := strings.TrimSpace(setting.StripeApiSecret), strings.TrimSpace(setting.StripePriceId)
	stripePriceCache.RLock()
	cached := stripePriceCache.price
	if stripePriceCache.apiKey != key || stripePriceCache.priceID != priceID {
		cached = nil
	}
	stripePriceCache.RUnlock()
	if cached != nil {
		return cached, nil
	}
	client := stripeprice.Client{B: stripe.GetBackend(stripe.APIBackend), Key: key}
	price, err := client.Get(priceID, &stripe.PriceParams{Params: stripe.Params{Context: ctx}})
	if err != nil || price == nil || price.Deleted || price.Type != stripe.PriceTypeOneTime ||
		price.Product == nil || price.Product.ID == "" || stripeCurrencyScale(price.Currency) == 0 {
		return nil, errors.New("Stripe checkout price is unavailable")
	}
	stripePriceCache.Lock()
	stripePriceCache.apiKey, stripePriceCache.priceID, stripePriceCache.price = key, priceID, price
	stripePriceCache.Unlock()
	return price, nil
}

func stripeTopUpCredit(requested int64) (int64, error) {
	if requested < getStripeMinTopup() || requested > getConfiguredMinTopUp(10000) {
		return 0, errors.New("Invalid top-up amount")
	}
	return normalizeCurrencyTopUpAmount(requested)
}

func stripeTopUpSubtotal(requested, credit int64, group string, currency stripe.Currency) (int64, error) {
	ratio := common.GetTopupGroupRatio(group)
	if ratio == 0 {
		ratio = 1
	}
	unitPrice := setting.StripeUnitPrice
	if ratio <= 0 || unitPrice <= 0 || math.IsNaN(ratio) || math.IsNaN(unitPrice) ||
		math.IsInf(ratio, 0) || math.IsInf(unitPrice, 0) {
		return 0, errors.New("Invalid top-up amount")
	}
	discount := operation_setting.GetPaymentSetting().AmountDiscount[int(requested)]
	if discount <= 0 || math.IsNaN(discount) || math.IsInf(discount, 0) {
		discount = 1
	}
	scale := stripeCurrencyScale(currency)
	if scale == 0 {
		return 0, errors.New("Stripe checkout price is unavailable")
	}
	amount := decimal.NewFromInt(credit).Mul(decimal.NewFromFloat(unitPrice)).
		Mul(decimal.NewFromFloat(ratio)).Mul(decimal.NewFromFloat(discount))
	if currency == "isk" || currency == "ugx" {
		amount = amount.Round(0)
	}
	minor := amount.Mul(decimal.NewFromInt(scale)).Round(0)
	if minor.LessThan(decimal.NewFromInt(1)) || minor.GreaterThan(decimal.NewFromInt(99_999_999)) {
		return 0, errors.New("Invalid top-up amount")
	}
	return minor.IntPart(), nil
}

func stripeCurrencyScale(currency stripe.Currency) int64 {
	if len(currency) != 3 {
		return 0
	}
	for _, digit := range currency {
		if digit < 'a' || digit > 'z' {
			return 0
		}
	}
	switch currency {
	case "bif", "clp", "djf", "gnf", "jpy", "kmf", "krw", "mga", "pyg", "rwf", "vnd", "vuv", "xaf", "xof", "xpf":
		return 1
	default:
		return 100
	}
}

func getStripeMinTopup() int64 {
	return getConfiguredMinTopUp(setting.StripeMinTopUp)
}
