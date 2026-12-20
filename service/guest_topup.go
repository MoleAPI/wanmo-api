package service

import (
	"crypto/subtle"
	"errors"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"gorm.io/gorm"
)

// ClaimGuestTopUp returns payment status only to the holder of the original order secret.
func ClaimGuestTopUp(ref, token, ip, agent string, expire func(string) bool) (status string, paid bool, login *EmailLinkResult, err error) {
	status = "login_required"
	if ref == "" || len(ref) > 64 || len(token) != 43 {
		return
	}
	var result EmailLinkResult
	var checkoutID string
	err = model.DB.Transaction(func(tx *gorm.DB) error {
		var guest model.GuestTopUp
		var order model.TopUp
		// Read payment and grant in the same order as settlement. A webhook can
		// change both while the customer is polling.
		if err := model.LockGuestOrder(tx, ref, &order, &guest); err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		if guest.TradeNo != ref || subtle.ConstantTimeCompare([]byte(guest.ClaimHash), []byte(model.GuestClaimHash(token))) != 1 {
			return nil
		}
		if order.Status == common.TopUpStatusPending {
			status = "pending"
			if expire != nil && order.UserId == 0 && order.PaymentProvider == model.PaymentProviderStripe && order.ProviderPaymentId == "" && order.PaidAmount == 0 {
				checkoutID = order.CheckoutID
			}
			return nil
		}
		paid = order.Status == common.TopUpStatusSuccess && order.CompleteTime > 0
		if expire != nil {
			if paid {
				status = "pending"
			}
			return nil
		}
		now := time.Now().Unix()
		if !paid || guest.CreatedUserID == 0 || order.UserId != guest.CreatedUserID || guest.ClaimedAt != 0 ||
			now < order.CompleteTime || now-order.CompleteTime >= 1800 || !EmailLinkEnabled() {
			return nil
		}
		// Redeem and issue in one transaction. Failed session creation leaves the grant usable.
		change := tx.Model(&guest).Where("claimed_at = 0").Update("claimed_at", now)
		if change.Error != nil || change.RowsAffected != 1 {
			return change.Error
		}
		state, err := model.LockUserVerificationState(tx, order.UserId)
		if err != nil {
			return err
		}
		if state.Status != common.UserStatusEnabled || state.Role != common.RoleCommonUser || state.AuthVersion != guest.AuthVersion || state.HasPassword {
			return nil
		}
		methods, err := securityVerificationPolicy(VerificationScopeLogin, *state)
		if err != nil || len(methods) > 0 {
			return err
		}
		if err := tx.Omit("password", "access_token").First(&result.User, order.UserId).Error; err != nil {
			return err
		}
		if model.NormalizeEmail(result.User.Email) != guest.Email {
			return nil
		}
		return result.startSession(tx, state, "guest_topup", ip, agent)
	})
	// Do not hold a row lock across Stripe I/O. Settlement can win the race.
	if err == nil && checkoutID != "" && expire(checkoutID) {
		err = model.UpdatePendingTopUpStatus(ref, model.PaymentProviderStripe, common.TopUpStatusExpired)
		if errors.Is(err, model.ErrTopUpStatusInvalid) {
			// The expiration webhook may have already released this order.
			order, lookupErr := model.FindTopUpByTradeNo(ref)
			if lookupErr == nil && order.Status == common.TopUpStatusExpired {
				err = nil
			}
		}
		if err == nil {
			status = "cancelled"
		}
	}
	if err == nil && result.Bundle != nil {
		return "ok", true, &result, nil
	}
	return
}
