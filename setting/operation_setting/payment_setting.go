package operation_setting

import (
	"errors"
	"math"
	"strconv"
	"strings"

	"github.com/Calcium-Ion/go-epay/epay"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/config"
)

type PaymentSetting struct {
	AmountBonus               map[int]float64 `json:"amount_bonus"`
	PartnerInvoiceFeePercent  float64         `json:"partner_invoice_fee_percent"`
	PartnerInvoiceWaiveMinUSD float64         `json:"partner_invoice_waive_min_usd"`
	AmountOptions             []int           `json:"amount_options"`
	AmountDiscount            map[int]float64 `json:"amount_discount"` // 充值金额对应的折扣，例如 100 元 0.9 表示 100 元充值享受 9 折优惠

	ComplianceConfirmed    bool   `json:"compliance_confirmed"`
	ComplianceTermsVersion string `json:"compliance_terms_version"`
	ComplianceConfirmedAt  int64  `json:"compliance_confirmed_at"`
	ComplianceConfirmedBy  int    `json:"compliance_confirmed_by"`
	ComplianceConfirmedIP  string `json:"compliance_confirmed_ip"`

	// 易支付签名方式：MD5 使用 EpayKey；RSA 使用商户私钥签名请求、平台公钥验证回调。
	EpaySignType           string `json:"epay_sign_type"`
	EpayMerchantPrivateKey string `json:"epay_merchant_private_key"`
	EpayPlatformPublicKey  string `json:"epay_platform_public_key"`
}

const CurrentComplianceTermsVersion = "v1"

const (
	EpaySignTypeMD5 = "MD5"
	EpaySignTypeRSA = "RSA"

	EpaySignTypeOptionKey           = "payment_setting.epay_sign_type"
	EpayMerchantPrivateKeyOptionKey = "payment_setting.epay_merchant_private_key"
	EpayPlatformPublicKeyOptionKey  = "payment_setting.epay_platform_public_key"
)

// 默认配置
var paymentSetting = PaymentSetting{
	AmountBonus:               map[int]float64{},
	PartnerInvoiceFeePercent:  0.05,
	PartnerInvoiceWaiveMinUSD: 1000,
	AmountOptions:             []int{10, 20, 50, 100, 200, 500},
	AmountDiscount:            map[int]float64{},
	// 没有保存过签名方式的站点按 MD5 运行，升级后行为不变。
	EpaySignType: EpaySignTypeMD5,
}

func init() {
	// 注册到全局配置管理器
	config.GlobalConfig.Register("payment_setting", &paymentSetting)
}

func GetPaymentSetting() *PaymentSetting {
	return &paymentSetting
}

func validTopupBonusRate(rate float64) bool {
	return !math.IsNaN(rate) && !math.IsInf(rate, 0) && rate >= 0 && rate <= 1
}

func GetTopupBonusRateChecked(amount int64) (float64, error) {
	common.OptionMapRWMutex.RLock()
	defer common.OptionMapRWMutex.RUnlock()
	matched, rate := -1, 0.0
	for tier, bonus := range paymentSetting.AmountBonus {
		if tier >= 0 && int64(tier) <= amount && tier > matched {
			matched, rate = tier, bonus
		}
	}
	if !validTopupBonusRate(rate) {
		return 0, errors.New("Invalid parameters")
	}
	return rate, nil
}

func GetTopupBonusMapForAPI() map[int]float64 {
	common.OptionMapRWMutex.RLock()
	defer common.OptionMapRWMutex.RUnlock()
	result := make(map[int]float64)
	for tier, rate := range paymentSetting.AmountBonus {
		if tier >= 0 && validTopupBonusRate(rate) {
			result[tier] = rate
		}
	}
	return result
}

func GetPartnerInvoiceFeePercent() float64 {
	common.OptionMapRWMutex.RLock()
	defer common.OptionMapRWMutex.RUnlock()
	rate := paymentSetting.PartnerInvoiceFeePercent
	if math.IsNaN(rate) || math.IsInf(rate, 0) || rate < 0 || rate > 0.5 {
		return 0.05
	}
	return rate
}

func GetPartnerInvoiceWaiveMinUSD() float64 {
	common.OptionMapRWMutex.RLock()
	defer common.OptionMapRWMutex.RUnlock()
	amount := paymentSetting.PartnerInvoiceWaiveMinUSD
	if math.IsNaN(amount) || math.IsInf(amount, 0) || amount < 0 {
		return 1000
	}
	return amount
}

func ValidatePaymentPricingOption(key, value string) error {
	switch key {
	case "payment_setting.amount_bonus":
		var tiers map[int]float64
		if err := common.UnmarshalJsonStr(value, &tiers); err != nil || tiers == nil {
			return errors.New("Invalid parameters")
		}
		for tier, rate := range tiers {
			if tier < 0 || !validTopupBonusRate(rate) {
				return errors.New("Invalid parameters")
			}
		}
	case "payment_setting.partner_invoice_fee_percent", "payment_setting.partner_invoice_waive_min_usd":
		value, err := strconv.ParseFloat(value, 64)
		if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 ||
			(key == "payment_setting.partner_invoice_fee_percent" && value > 0.5) {
			return errors.New("Invalid parameters")
		}
	}
	return nil
}

func IsPaymentComplianceConfirmed() bool {
	return paymentSetting.ComplianceConfirmed &&
		paymentSetting.ComplianceTermsVersion == CurrentComplianceTermsVersion
}

// ValidateEpaySignOption checks a change to the Epay signing settings against
// the saved ones. While RSA is active, both keys must parse; under MD5 only a
// newly entered key is checked.
func ValidateEpaySignOption(key, value string) error {
	if key != EpaySignTypeOptionKey && key != EpayMerchantPrivateKeyOptionKey && key != EpayPlatformPublicKeyOptionKey {
		return nil
	}
	// Saved values are written under OptionMapRWMutex by the option update path.
	common.OptionMapRWMutex.RLock()
	signType := paymentSetting.EpaySignType
	privateKey := paymentSetting.EpayMerchantPrivateKey
	publicKey := paymentSetting.EpayPlatformPublicKey
	common.OptionMapRWMutex.RUnlock()
	switch key {
	case EpaySignTypeOptionKey:
		if value != EpaySignTypeMD5 && value != EpaySignTypeRSA {
			return common.NewMessage("Epay signature type must be MD5 or RSA")
		}
		signType = value
	case EpayMerchantPrivateKeyOptionKey:
		privateKey = value
	case EpayPlatformPublicKeyOptionKey:
		publicKey = value
	}
	rsaActive := signType == EpaySignTypeRSA
	if rsaActive || (key == EpayMerchantPrivateKeyOptionKey && strings.TrimSpace(value) != "") {
		if _, err := epay.ParseRSAPrivateKey(privateKey); err != nil {
			return common.NewMessage("The Epay merchant private key is missing or invalid")
		}
	}
	if rsaActive || (key == EpayPlatformPublicKeyOptionKey && strings.TrimSpace(value) != "") {
		if _, err := epay.ParseRSAPublicKey(publicKey); err != nil {
			return common.NewMessage("The Epay platform public key is missing or invalid")
		}
	}
	return nil
}
