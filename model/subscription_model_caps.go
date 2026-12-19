package model

import (
	"errors"
	"math"
	"regexp"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

type SubscriptionModelCap struct {
	CapKey         string   `json:"cap_key"`
	Label          string   `json:"label"`
	Models         []string `json:"models"`
	MaxQuota       int64    `json:"max_quota"`
	MaxRequests    int64    `json:"max_requests,omitempty"`
	OverflowPolicy string   `json:"overflow_policy"`
}

type SubscriptionModelCapUsage struct {
	SubscriptionModelCap
	QuotaUsed    int64 `json:"quota_used"`
	RequestCount int64 `json:"request_count"`
	ResetTime    int64 `json:"reset_time"`
}

type UserSubscriptionModelUsage struct {
	Id                 int    `json:"id"`
	UserSubscriptionId int    `json:"user_subscription_id" gorm:"uniqueIndex:idx_sub_cap_period,priority:1"`
	CapKey             string `json:"cap_key" gorm:"type:varchar(64);uniqueIndex:idx_sub_cap_period,priority:2"`
	PeriodKey          int64  `json:"period_key" gorm:"uniqueIndex:idx_sub_cap_period,priority:3"`
	QuotaUsed          int64  `json:"quota_used"`
	RequestCount       int64  `json:"request_count"`
	CreatedAt          int64  `json:"created_at" gorm:"autoCreateTime"`
	UpdatedAt          int64  `json:"updated_at" gorm:"autoUpdateTime"`
}

var subscriptionCapKey = regexp.MustCompile(`^[a-z0-9_-]{1,64}$`)

func ParseSubscriptionModelCaps(value string) ([]SubscriptionModelCap, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	if len(value) > 65536 || !strings.HasPrefix(strings.TrimSpace(value), "[") {
		return nil, errors.New("model caps must be a JSON array of at most 64 KiB")
	}
	var caps []SubscriptionModelCap
	if err := common.UnmarshalJsonStr(value, &caps); err != nil {
		return nil, errors.New("invalid model caps JSON")
	}
	keys, patterns := map[string]bool{}, map[string]bool{}
	for i := range caps {
		c := &caps[i]
		if !subscriptionCapKey.MatchString(c.CapKey) || keys[c.CapKey] || len(c.Label) > 128 || len(c.Models) == 0 || c.MaxQuota < 0 || c.MaxQuota > common.MaxWalletQuota || c.MaxRequests < 0 || c.MaxRequests > common.MaxWalletQuota {
			return nil, errors.New("invalid or duplicate model cap")
		}
		keys[c.CapKey] = true
		if c.OverflowPolicy == "" {
			c.OverflowPolicy = "block"
		}
		if c.OverflowPolicy != "block" && c.OverflowPolicy != "wallet" {
			return nil, errors.New("invalid model cap overflow policy")
		}
		for _, pattern := range c.Models {
			if pattern == "" || len(pattern) > 256 || strings.TrimSpace(pattern) != pattern || strings.Contains(strings.TrimSuffix(pattern, "*"), "*") || patterns[pattern] {
				return nil, errors.New("invalid or ambiguous model cap pattern")
			}
			patterns[pattern] = true
		}
	}
	return caps, nil
}

// Exact matches outrank prefixes; the longest prefix wins, with * as default.
func MatchSubscriptionModelCap(caps []SubscriptionModelCap, model string) *SubscriptionModelCap {
	var best *SubscriptionModelCap
	score := -1
	for i := range caps {
		for _, pattern := range caps[i].Models {
			if prefix, ok := strings.CutSuffix(pattern, "*"); ok {
				if strings.HasPrefix(model, prefix) && len(prefix) > score {
					best, score = &caps[i], len(prefix)
				}
			} else if pattern == model {
				return &caps[i]
			}
		}
	}
	return best
}

func AdjustSubscriptionRequest(requestID string, delta int64) error {
	_, err := adjustSubscriptionRequest(requestID, delta, false, false)
	return err
}

// SettleSubscriptionRequest applies a post-request settlement delta while
// honoring period binding, model caps, and wallet overflow. When wallet
// overflow is disabled and a positive delta exceeds the remaining allowance,
// it saturates the remaining subscription/cap quota and returns the applied
// subscription delta instead of failing and leaving the plan unexhausted.
func SettleSubscriptionRequest(requestID string, delta int64) (int64, error) {
	return adjustSubscriptionRequest(requestID, delta, false, true)
}

// The request record binds late settlements and refunds to their original period.
func adjustSubscriptionRequest(requestID string, delta int64, refund bool, capOverrun bool) (int64, error) {
	var walletUser int
	var applied int64
	var uncovered int64
	var subId int
	err := DB.Transaction(func(tx *gorm.DB) error {
		var record SubscriptionPreConsumeRecord
		if err := lockForUpdate(tx).Where("request_id = ?", requestID).First(&record).Error; err != nil {
			return err
		}
		if record.Status == "refunded" {
			if refund {
				return nil
			}
			return errors.New("subscription request already refunded")
		}
		if refund {
			delta = -record.PreConsumed
		}
		if delta < -record.PreConsumed || delta > common.MaxQuota || (delta > 0 && record.PreConsumed > math.MaxInt64-delta) {
			return errors.New("subscription adjustment out of range")
		}
		var sub UserSubscription
		if err := lockForUpdate(tx).First(&sub, record.UserSubscriptionId).Error; err != nil {
			return err
		}
		subId = sub.Id
		current := record.Status != "reset" && (record.PeriodKey == 0 || record.PeriodKey == max(sub.LastResetTime, sub.StartTime))
		available := int64(math.MaxInt64) - sub.AmountUsed
		if sub.AmountTotal > 0 {
			available = min(available, max(0, sub.AmountTotal-sub.AmountUsed))
		}
		var usage UserSubscriptionModelUsage
		if record.CapKey != "" && record.Status != "reset" {
			if err := lockForUpdate(tx).Where("user_subscription_id = ? AND cap_key = ? AND period_key = ?", sub.Id, record.CapKey, record.PeriodKey).First(&usage).Error; err != nil {
				return err
			}
			if usage.QuotaUsed < 0 {
				return errors.New("invalid subscription model usage")
			}
			available = min(available, math.MaxInt64-usage.QuotaUsed)
			if record.CapMaxQuota > 0 {
				available = min(available, max(0, record.CapMaxQuota-usage.QuotaUsed))
			}
		}
		if !current {
			available = 0
		}
		walletDelta := int64(0)
		if delta > available {
			caps, err := ParseSubscriptionModelCaps(sub.ModelCapsJSON)
			if err != nil {
				return err
			}
			allow := sub.AllowWalletOverflow
			for _, cap := range caps {
				if cap.CapKey == record.CapKey && cap.OverflowPolicy != "wallet" {
					allow = false
				}
			}
			if !allow {
				if !capOverrun {
					return errors.New("subscription model cap or total quota exceeded")
				}
				uncovered = delta - available
				delta = available
			} else {
				walletDelta = delta - available
			}
		} else if delta < 0 {
			walletDelta = -min(-delta, record.WalletConsumed)
		}
		if walletDelta != 0 {
			query := tx.Model(&User{}).Where("id = ?", sub.UserId)
			if walletDelta > 0 {
				query = query.Where("quota >= ?", walletDelta)
			} else {
				query = query.Where("quota <= ?", common.MaxWalletQuota+walletDelta)
			}
			result := query.UpdateColumn("quota", gorm.Expr("quota - ?", walletDelta))
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return errors.New("wallet quota insufficient")
			}
			walletUser = sub.UserId
		}
		subDelta := delta - walletDelta
		if current {
			newUsed := max(0, sub.AmountUsed+subDelta)
			applied = newUsed - sub.AmountUsed
			sub.AmountUsed = newUsed
			if err := tx.Save(&sub).Error; err != nil {
				return err
			}
		}
		if usage.Id != 0 {
			usage.QuotaUsed = max(0, usage.QuotaUsed+subDelta)
			if refund {
				usage.RequestCount = max(0, usage.RequestCount-1)
			}
			if err := tx.Save(&usage).Error; err != nil {
				return err
			}
		}
		record.WalletConsumed += walletDelta
		record.PreConsumed += delta
		if refund {
			record.Status = "refunded"
		}
		return tx.Save(&record).Error
	})
	if err == nil && walletUser > 0 {
		_ = invalidateUserCache(walletUser)
	}
	if err == nil && uncovered > 0 {
		common.SysLog(common.LogText("subscription %d exhausted at settlement, %d quota of the final delta uncovered", subId, uncovered))
	}
	return applied, err
}
