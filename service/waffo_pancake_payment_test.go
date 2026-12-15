package service

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestWaffoPancakeCheckoutRejectsDifferentAmountOrCurrency(t *testing.T) {
	event := &WaffoPancakeWebhookEvent{Data: WaffoPancakeWebhookData{OrderID: "order", Amount: "12.50", Currency: "USD"}}
	assert.NoError(t, validatePancakeCheckout(event, 12.50))
	event.Data.Amount = "12.49"
	assert.Error(t, validatePancakeCheckout(event, 12.50))
	event.Data.Amount, event.Data.Currency = "12.50", "EUR"
	assert.Error(t, validatePancakeCheckout(event, 12.50))
}
