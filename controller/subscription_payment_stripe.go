package controller

import (
	"cmp"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/go-fuego/fuego"
	"github.com/stripe/stripe-go/v81"
	"github.com/stripe/stripe-go/v81/checkout/session"
	"github.com/thanhpk/randstr"
)

// Managed Payments requires API version 2025-03-31.basil or later; the v81 SDK
// pins 2025-02-24.acacia, so the version is overridden per-request via the header.
const stripeManagedPaymentsAPIVersion = "2025-03-31.basil"

// applyStripeManagedPayments conditionally turns a Checkout Session into a
// Managed-Payments (merchant-of-record) session when the toggle is on. No-op
// otherwise, so normal Stripe sessions are unaffected.
func applyStripeManagedPayments(params *stripe.CheckoutSessionParams) {
	if !setting.StripeManagedPayments {
		return
	}
	params.AddExtra("managed_payments[enabled]", "true")
	if params.Headers == nil {
		params.Headers = http.Header{}
	}
	params.Headers.Set("Stripe-Version", stripeManagedPaymentsAPIVersion)
}

func stripeEmbeddedEnabled() bool {
	for _, prefix := range []string{"rk_test_", "sk_test_", "rk_live_", "sk_live_"} {
		if strings.HasPrefix(setting.StripeApiSecret, prefix) && len(setting.StripeApiSecret) > len(prefix) {
			return true
		}
	}
	return false
}

func SubscriptionRequestStripePay(c fuego.ContextWithBody[dto.SubscriptionStripePayRequest]) (*dto.Response[dto.StripePayLinkData], error) {
	ginCtx := dto.GinCtx(c)
	if !operation_setting.IsPaymentComplianceConfirmed() || !setting.StripeEnabled {
		return dto.Fail[dto.StripePayLinkData]("Payment, redemption, subscription, and invitation reward features are disabled. The administrator must confirm compliance terms before enabling them.")
	}
	req, err := c.Body()
	if err != nil || req.PlanId <= 0 {
		return dto.Fail[dto.StripePayLinkData]("Invalid parameters")
	}

	if req.Embedded && !stripeEmbeddedEnabled() {
		return dto.Fail[dto.StripePayLinkData]("Stripe checkout is unavailable")
	}
	if req.SuccessURL != "" && common.ValidateRedirectURL(req.SuccessURL) != nil {
		return dto.Fail[dto.StripePayLinkData]("Success redirect URL is not in the trusted domain list")
	}

	if req.CancelURL != "" && common.ValidateRedirectURL(req.CancelURL) != nil {
		return dto.Fail[dto.StripePayLinkData]("Cancel redirect URL is not in the trusted domain list")
	}

	plan, err := model.GetSubscriptionPlanById(req.PlanId)
	if err != nil {
		return dto.Fail[dto.StripePayLinkData](err.Error())
	}
	if !plan.Enabled {
		return dto.Fail[dto.StripePayLinkData]("Subscription plan is not enabled")
	}
	if plan.StripePriceId == "" {
		return dto.Fail[dto.StripePayLinkData]("StripePriceId is not configured for this plan")
	}
	if !strings.HasPrefix(setting.StripeApiSecret, "sk_") && !strings.HasPrefix(setting.StripeApiSecret, "rk_") {
		return dto.Fail[dto.StripePayLinkData]("Invalid Stripe API key")
	}
	if setting.StripeWebhookSecret == "" {
		return dto.Fail[dto.StripePayLinkData]("Webhook is not configured")
	}

	userId := dto.UserID(c)
	user, err := model.GetUserById(userId, false)
	if err != nil {
		return dto.Fail[dto.StripePayLinkData](err.Error())
	}
	if user == nil {
		return dto.Fail[dto.StripePayLinkData]("User does not exist")
	}

	if held, err := model.HasActiveUserSubscriptionForPlan(userId, plan.Id); err != nil {
		return dto.Fail[dto.StripePayLinkData](err.Error())
	} else if held {
		return dto.Fail[dto.StripePayLinkData]("You already hold this plan and it is still active. A plan can be held once at a time; you can add a different plan next to it.")
	}

	if plan.MaxPurchasePerUser > 0 {
		count, err := model.CountUserSubscriptionsByPlan(userId, plan.Id)
		if err != nil {
			return dto.Fail[dto.StripePayLinkData](err.Error())
		}
		if count >= int64(plan.MaxPurchasePerUser) {
			return dto.Fail[dto.StripePayLinkData]("Purchase limit for this plan has been reached")
		}
	}

	reference := fmt.Sprintf("sub-stripe-ref-%d-%d-%s", user.Id, time.Now().UnixMilli(), randstr.String(4))
	referenceId := "sub_ref_" + common.Sha1([]byte(reference))

	checkout, err := genStripeSubscriptionLink(ginCtx, referenceId, user.StripeCustomer, user.Email, plan.StripePriceId, req)
	if err != nil || checkout == nil || checkout.ID == "" || (req.Embedded && checkout.ClientSecret == "") || (!req.Embedded && checkout.URL == "") || checkout.AmountSubtotal <= 0 {
		return dto.Fail[dto.StripePayLinkData]("Failed to start payment")
	}
	scale := stripeCurrencyScale(checkout.Currency)
	if scale == 0 || !strings.EqualFold(string(checkout.Currency), plan.Currency) ||
		!stripeAmountMatches(plan.PriceAmount, checkout.AmountSubtotal, scale) {
		return dto.Fail[dto.StripePayLinkData]("Stripe checkout price is unavailable")
	}

	order := &model.SubscriptionOrder{
		UserId:       userId,
		PlanId:       plan.Id,
		Money:        plan.PriceAmount,
		ChargedMoney: float64(checkout.AmountSubtotal) / float64(scale),
		PaymentCheckout: model.PaymentCheckout{
			CheckoutID: checkout.ID, CheckoutCurrency: string(checkout.Currency), CheckoutMode: string(stripe.CheckoutSessionModeSubscription),
		},
		TradeNo:         referenceId,
		PaymentMethod:   PaymentMethodStripe,
		PaymentProvider: model.PaymentProviderStripe,
		CreateTime:      time.Now().Unix(),
		Status:          common.TopUpStatusPending,
	}
	if err := order.Insert(); err != nil {
		return dto.Fail[dto.StripePayLinkData]("Failed to create order")
	}

	if req.Embedded {
		return dto.Ok(dto.StripePayLinkData{ClientSecret: checkout.ClientSecret, TradeNo: order.TradeNo})
	}
	return dto.Ok(dto.StripePayLinkData{PayLink: checkout.URL, TradeNo: order.TradeNo})
}

func genStripeSubscriptionLink(c *gin.Context, referenceId string, customerId string, email string, priceId string, req dto.SubscriptionStripePayRequest) (*stripe.CheckoutSession, error) {
	wallet := paymentReturnPath(c, "/wallet")
	params := &stripe.CheckoutSessionParams{
		ClientReferenceID: stripe.String(referenceId),
		SubscriptionData: &stripe.CheckoutSessionSubscriptionDataParams{
			Metadata: map[string]string{"wanmo_order": referenceId},
		},
		SuccessURL: stripe.String(cmp.Or(req.SuccessURL, wallet)),
		CancelURL:  stripe.String(cmp.Or(req.CancelURL, wallet)),
		LineItems: []*stripe.CheckoutSessionLineItemParams{
			{
				Price:    stripe.String(priceId),
				Quantity: stripe.Int64(1),
			},
		},
		Mode:            stripe.String(string(stripe.CheckoutSessionModeSubscription)),
		AdaptivePricing: &stripe.CheckoutSessionAdaptivePricingParams{Enabled: stripe.Bool(false)},
	}

	if req.Embedded {
		params.UIMode = stripe.String(string(stripe.CheckoutSessionUIModeEmbedded))
		params.ReturnURL, params.SuccessURL, params.CancelURL = params.SuccessURL, nil, nil
	}
	if "" == customerId {
		if "" != email {
			params.CustomerEmail = stripe.String(email)
		}
		// CustomerCreation is invalid in subscription mode (Stripe creates the
		// customer automatically); only valid in payment mode.
	} else {
		params.Customer = stripe.String(customerId)
	}

	applyStripeManagedPayments(params)

	params.Context = c.Request.Context()
	return (session.Client{B: stripe.GetBackend(stripe.APIBackend), Key: setting.StripeApiSecret}).New(params)
}
