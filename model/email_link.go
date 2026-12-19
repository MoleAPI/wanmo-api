package model

import (
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// StartEmailLink supersedes all earlier challenges, including ones still queued for delivery.
func StartEmailLink(email string) (token string, flow *AuthFlow, err error) {
	scope := common.GenerateHMAC("email-link:" + email)
	err = DB.Transaction(func(tx *gorm.DB) error {
		return withNormalizedEmailLock(tx, email, func(tx *gorm.DB) error {
			now := time.Now()
			if err := tx.Model(&AuthFlow{}).Where("purpose = ? AND session_id = ? AND consumed_at IS NULL", AuthFlowPurposeEmailLink, scope).Update("consumed_at", now).Error; err != nil {
				return err
			}
			token, flow, err = CreateAuthFlowWithTx(tx, AuthFlowCreate{Purpose: AuthFlowPurposeEmailLink, SessionId: scope, Payload: "{}", ExpiresAt: now.Add(15 * time.Minute)})
			return err
		})
	})
	return
}
