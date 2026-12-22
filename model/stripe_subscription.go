package model

import (
	"errors"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// Only the exact subscription bound during checkout can be changed. A new
// purchase of the same tier may already exist when an old event arrives.
func EndStripeSubscription(ref, id string) error {
	if ref == "" {
		return nil
	}
	order, err := FindSubscriptionOrderByTradeNo(ref)
	if err != nil {
		return err
	}
	if id == "" || order.PaymentProvider != PaymentProviderStripe || order.ProviderPaymentId != id {
		return errors.New("unmatched Stripe cancellation")
	}
	var sub UserSubscription
	if err := DB.Where("provider_subscription_id = ? AND user_id = ? AND plan_id = ?", id, order.UserId, order.PlanId).First(&sub).Error; err != nil {
		return err
	}
	if sub.Status == "cancelled" {
		return nil
	}
	_, err = AdminInvalidateUserSubscription(sub.Id)
	return err
}

func RenewStripeSubscription(order *SubscriptionOrder, price, invoice string, start, end int64, simulated bool) error {
	plan, err := GetSubscriptionPlanById(order.PlanId)
	if err != nil {
		return err
	}
	if price == "" || price != plan.StripePriceId || start <= 0 || end <= start || invoice == "" || order.ProviderPaymentId == "" {
		return errors.New("invalid Stripe renewal period or price")
	}
	now := GetDBTimestamp()
	if start > now && !simulated {
		return errors.New("Stripe renewal period has not started")
	}
	if end <= now {
		return nil
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		var sub UserSubscription
		if err := lockForUpdate(tx).Where("provider_subscription_id = ? AND user_id = ? AND plan_id = ?", order.ProviderPaymentId, order.UserId, order.PlanId).First(&sub).Error; err != nil {
			return err
		}
		// A retry or an older invoice must never reset spent quota again.
		if sub.Status == "cancelled" || end <= sub.EndTime {
			return nil
		}
		if sub.Status != "active" && sub.Status != "expired" {
			return errors.New("subscription cannot renew")
		}
		sub.Status = "active"
		sub.EndTime = end
		sub.AmountUsed = 0
		sub.LastResetTime = start
		sub.NextResetTime = calcNextResetTime(time.Unix(start, 0), plan, end)
		if err := tx.Save(&sub).Error; err != nil {
			return err
		}
		renewal := SubscriptionOrder{
			TradeNo: "stripe_renewal:" + invoice, UserId: order.UserId, PlanId: order.PlanId,
			Money: order.Money, ChargedMoney: order.ChargedMoney, PaymentProvider: PaymentProviderStripe,
			PaymentMethod: PaymentProviderStripe, Status: common.TopUpStatusSuccess, CreateTime: now, CompleteTime: now,
			ProviderPaymentId: invoice, PaymentCheckout: PaymentCheckout{CheckoutCurrency: order.CheckoutCurrency, CheckoutMode: "subscription"},
		}
		if err := tx.Create(&renewal).Error; err != nil {
			return err
		}
		_, err := upsertSubscriptionTopUpTx(tx, &renewal)
		return err
	})
}
