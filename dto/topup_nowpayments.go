package dto

import (
	"math"
	"strconv"

	"github.com/QuantumNous/new-api/common"
)

type NowPaymentsPayRequest struct {
	Amount        int64  `json:"amount"`
	PaymentMethod string `json:"payment_method"`
	SuccessURL    string `json:"success_url,omitempty"`
	CancelURL     string `json:"cancel_url,omitempty"`
}

type NowPaymentsPayData struct {
	PayLink string `json:"pay_link"`
}

type NowPaymentsInvoiceRequest struct {
	PriceAmount      float64 `json:"price_amount"`
	PriceCurrency    string  `json:"price_currency"`
	OrderId          string  `json:"order_id"`
	OrderDescription string  `json:"order_description"`
	IpnCallbackURL   string  `json:"ipn_callback_url"`
	SuccessURL       string  `json:"success_url"`
	CancelURL        string  `json:"cancel_url"`
	IsFixedRate      bool    `json:"is_fixed_rate"`
	IsFeePaidByUser  bool    `json:"is_fee_paid_by_user"`
}

type NowPaymentsInvoiceResponse struct {
	Id            common.RawMessage `json:"id"`
	InvoiceURL    string            `json:"invoice_url"`
	OrderId       string            `json:"order_id"`
	PriceAmount   common.RawMessage `json:"price_amount"`
	PriceCurrency string            `json:"price_currency"`
}

type NowPaymentsWebhookEvent struct {
	PaymentId        int64   `json:"payment_id"`
	PaymentStatus    string  `json:"payment_status"`
	PayAddress       string  `json:"pay_address"`
	PriceAmount      float64 `json:"price_amount"`
	PriceAmountText  string  `json:"-"`
	PriceCurrency    string  `json:"price_currency"`
	PayAmount        float64 `json:"pay_amount"`
	PayCurrency      string  `json:"pay_currency"`
	OrderId          string  `json:"order_id"`
	OrderDescription string  `json:"order_description"`
	ActuallyPaid     float64 `json:"actually_paid"`
	OutcomeAmount    float64 `json:"outcome_amount"`
	OutcomeCurrency  string  `json:"outcome_currency"`
	InvoiceId        int64   `json:"invoice_id"`
	SubscriptionId   int64   `json:"subscription_id"`
}

// UnmarshalJSON accepts the numeric and quoted numeric forms used by the
// provider's webhook and payment lookup.
func (event *NowPaymentsWebhookEvent) UnmarshalJSON(data []byte) error {
	type fields NowPaymentsWebhookEvent
	wire := struct {
		*fields
		PaymentID    common.RawMessage `json:"payment_id"`
		InvoiceID    common.RawMessage `json:"invoice_id"`
		PriceAmount  common.RawMessage `json:"price_amount"`
		PayAmount    common.RawMessage `json:"pay_amount"`
		ActuallyPaid common.RawMessage `json:"actually_paid"`
	}{fields: (*fields)(event)}
	if err := common.Unmarshal(data, &wire); err != nil {
		return err
	}
	for _, id := range []struct {
		raw common.RawMessage
		out *int64
	}{{wire.PaymentID, &event.PaymentId}, {wire.InvoiceID, &event.InvoiceId}} {
		if len(id.raw) == 0 || string(id.raw) == "null" {
			continue
		}
		value, err := strconv.ParseInt(common.JsonRawMessageToString(id.raw), 10, 64)
		if err != nil || value < 0 {
			return common.NewMessage("Invalid parameters")
		}
		*id.out = value
	}
	for _, amount := range []struct {
		raw common.RawMessage
		out *float64
	}{{wire.PriceAmount, &event.PriceAmount}, {wire.PayAmount, &event.PayAmount}, {wire.ActuallyPaid, &event.ActuallyPaid}} {
		if len(amount.raw) == 0 || string(amount.raw) == "null" {
			continue
		}
		value, err := strconv.ParseFloat(common.JsonRawMessageToString(amount.raw), 64)
		if err != nil || value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
			return common.NewMessage("Invalid parameters")
		}
		*amount.out = value
	}
	event.PriceAmountText = common.JsonRawMessageToString(wire.PriceAmount)
	return nil
}
