package model

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// Keep guest credentials and signup data out of public order and invoice responses.
type GuestTopUp struct {
	TradeNo       string `json:"-" gorm:"primaryKey;size:64"`
	Email         string `json:"-" gorm:"index;size:64"`
	IPHash        string `json:"-" gorm:"index;size:128"`
	Locale        string `json:"-" gorm:"size:35"`
	Signup        string `json:"-" gorm:"type:text"`
	TargetID      int    `json:"-"`
	CreatedUserID int    `json:"-"`
	AuthVersion   int64  `json:"-"`
	ClaimHash     string `json:"-" gorm:"size:64"`
	ClaimedAt     int64  `json:"-"`
}

func LockGuestOrder(tx *gorm.DB, ref string, order *TopUp, guest *GuestTopUp) error {
	if err := lockForUpdate(tx).Where("trade_no = ?", ref).Take(order).Error; err != nil {
		return err
	}
	return tx.Where("trade_no = ?", ref).Take(guest).Error
}

func GuestClaimHash(token string) string {
	digest := sha256.Sum256([]byte(token))
	return hex.EncodeToString(digest[:])
}

// Reserve the amount before contacting the processor. Parallel checkouts for the
// same email share a lock even before there is a user row to lock.
func (g *GuestTopUp) Reserve(order *TopUp, capUSD float64) error {
	quota, err := order.prepareQuota()
	if err != nil {
		return err
	}
	if g.TargetID != 0 {
		if err := ValidateTopUpQuotaCapacity(g.TargetID, quota, order.PublicBonusRate); err != nil {
			return err
		}
	} else {
		credited, err := publicTopUpQuota(quota, order.PublicBonusRate)
		if err != nil || common.QuotaForNewUser > common.MaxWalletQuota-credited {
			return ErrTopUpQuotaLimitExceeded
		}
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		if g.IPHash != "" {
			if err := lockRegistrationBucket(tx, g.IPHash); err != nil {
				return err
			}
		}
		if err := lockRegistrationBucket(tx, GuestClaimHash(g.Email)); err != nil {
			return err
		}
		pending := func() *gorm.DB {
			return tx.Model(&GuestTopUp{}).Where("trade_no IN (?)", tx.Model(&TopUp{}).Select("trade_no").Where("status = ? AND create_time > ?", common.TopUpStatusPending, common.GetTimestamp()-86400))
		}
		if g.IPHash != "" && g.TargetID == 0 {
			var reserved int64
			if err := pending().Where("ip_hash = ? AND target_id = 0 AND email <> ?", g.IPHash, g.Email).Distinct("email").Count(&reserved).Error; err != nil {
				return err
			}
			if err := checkRegistrationSlots(tx, g.IPHash, false, reserved); err != nil {
				return err
			}
		}
		if capUSD > 0 {
			var committed, open float64
			if g.TargetID != 0 {
				var err error
				committed, err = cardMoneyCommitted(tx, g.TargetID)
				if err != nil {
					return err
				}
			}
			matching := pending().Select("trade_no").Where("email = ?", g.Email)
			if err := tx.Model(&TopUp{}).Select("COALESCE(SUM(money),0)").Where("trade_no IN (?)", matching).Scan(&open).Error; err != nil {
				return err
			}
			if committed+open+order.Money > capUSD {
				return ErrTopUpQuotaLimitExceeded
			}
		}
		if err := tx.Create(order).Error; err != nil {
			return err
		}
		return tx.Create(g).Error
	})
}

func resolveGuestTopUp(tx *gorm.DB, order *TopUp) (signup EmailSignup, created User, locale string, err error) {
	var g GuestTopUp
	if err = lockForUpdate(tx).Where("trade_no = ?", order.TradeNo).Take(&g).Error; err != nil {
		return
	}
	// A registration completed during checkout wins. Never transfer a login grant.
	if g.IPHash != "" {
		if err = lockRegistrationBucket(tx, g.IPHash); err != nil {
			return
		}
	}
	if err = lockNormalizedEmail(tx, g.Email); err != nil {
		return
	}
	recipient, lookup := getUniqueUserByEmail(tx, g.Email)
	switch {
	case lookup == nil:
		if recipient.Status != common.UserStatusEnabled || (g.TargetID != 0 && recipient.Id != g.TargetID) {
			err = ErrTopUpStatusInvalid
			return
		}
		order.UserId = recipient.Id
	case errors.Is(lookup, ErrEmailNotFound) && g.TargetID == 0:
		if err = common.Unmarshal([]byte(g.Signup), &signup); err != nil {
			return
		}
		if signup.Email != g.Email || signup.Email == "" {
			err = ErrTopUpStatusInvalid
			return
		}
		if err = signup.Insert(tx, &created); err != nil {
			return
		}
		order.UserId = created.Id
		g.CreatedUserID = created.Id
		g.AuthVersion = created.AuthVersion
		locale = g.Locale
	default:
		err = lookup
		return
	}
	g.Signup = ""
	g.IPHash = ""
	err = tx.Save(&g).Error
	return
}
