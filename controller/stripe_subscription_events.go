package controller

import (
	"errors"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/stripe/stripe-go/v81"
)

// Stripe moved the subscription and price references in the Basil API version.
// Read both shapes because the endpoint version can differ from the Go SDK.
func stripeSubscriptionEvent(event stripe.Event) error {
	var data struct {
		ID                  string
		Metadata            map[string]string
		TestClock           string `json:"test_clock"`
		BillingReason       string `json:"billing_reason"`
		Status              string
		Currency            string
		AmountPaid          int64 `json:"amount_paid"`
		PaidOutOfBand       bool  `json:"paid_out_of_band"`
		Subscription        string
		SubscriptionDetails struct{ Metadata map[string]string } `json:"subscription_details"`
		Parent              struct {
			Details struct {
				Subscription string
				Metadata     map[string]string
			} `json:"subscription_details"`
		}
		Lines struct {
			HasMore bool `json:"has_more"`
			Data    []struct {
				Price   struct{ ID string }
				Pricing struct {
					Details struct{ Price string } `json:"price_details"`
				}
				Period struct{ Start, End int64 }
			}
		}
	}
	if err := common.Unmarshal(event.Data.Raw, &data); err != nil {
		return err
	}
	if event.Type == stripe.EventTypeCustomerSubscriptionDeleted {
		return model.EndStripeSubscription(data.Metadata["wanmo_order"], data.ID)
	}
	if data.BillingReason != "subscription_cycle" {
		return nil
	}
	ref, id := data.Parent.Details.Metadata["wanmo_order"], data.Parent.Details.Subscription
	if id == "" {
		ref, id = data.SubscriptionDetails.Metadata["wanmo_order"], data.Subscription
	}
	if ref == "" {
		return nil
	}
	if data.ID == "" || id == "" || data.Status != "paid" || data.PaidOutOfBand || data.Lines.HasMore || len(data.Lines.Data) != 1 {
		return errors.New("unexpected Stripe renewal invoice")
	}
	order, err := model.FindSubscriptionOrderByTradeNo(ref)
	if err != nil {
		return err
	}
	if order.PaymentProvider != model.PaymentProviderStripe || order.ProviderPaymentId != id || order.Status != common.TopUpStatusSuccess ||
		!strings.EqualFold(data.Currency, order.CheckoutCurrency) || !stripeAmountMatches(order.Money, data.AmountPaid, stripeCurrencyScale(stripe.Currency(data.Currency))) {
		return errors.New("Stripe renewal does not match its original order")
	}
	line := data.Lines.Data[0]
	price := line.Pricing.Details.Price
	if price == "" {
		price = line.Price.ID
	}
	// A signed Stripe test clock can be ahead of the application clock.
	simulated := !event.Livemode && data.TestClock != ""
	return model.RenewStripeSubscription(order, price, data.ID, line.Period.Start, line.Period.End, simulated)
}
