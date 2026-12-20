package controller

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/Calcium-Ion/go-epay/epay"
	"github.com/gin-gonic/gin"
	"github.com/go-fuego/fuego"
	"github.com/shopspring/decimal"
)

func GetTopUpInfo(c fuego.ContextNoBody) (*dto.Response[dto.TopUpInfoData], error) {
	complianceConfirmed := operation_setting.IsPaymentComplianceConfirmed()

	enableEpay := isEpayTopUpEnabled()
	stripeEnabled := isStripeTopUpEnabled()
	payMethods := make([]map[string]string, 0, len(operation_setting.PayMethods))
	hasStripe := false
	for _, method := range operation_setting.PayMethods {
		switch {
		case method["type"] == model.PaymentMethodStripe && stripeEnabled:
			hasStripe = true
			payMethods = append(payMethods, method)
		case enableEpay && isEpayMethod(method["type"]):
			payMethods = append(payMethods, method)
		}
	}
	enableLanTu := isLanTuTopUpEnabled()
	if enableLanTu {
		payMethods = append(payMethods, map[string]string{
			"name": "Lantu (WeChat Pay)", "type": model.PaymentMethodLanTu,
			"color": "#07C160", "min_topup": strconv.FormatInt(getLanTuMinTopUp(), 10), "price_currency": "CNY",
		})
	}

	if stripeEnabled && !hasStripe {
		stripeMethod := map[string]string{
			"name":      "Stripe",
			"type":      "stripe",
			"color":     "rgba(var(--semi-purple-5), 1)",
			"min_topup": strconv.Itoa(setting.StripeMinTopUp),
		}
		payMethods = append(payMethods, stripeMethod)
	}

	// Waffo Pancake is displayed above the standard Waffo gateway.
	enableWaffoPancake := isWaffoPancakeTopUpEnabled()
	if enableWaffoPancake {
		hasWaffoPancake := false
		for _, method := range payMethods {
			if method["type"] == model.PaymentMethodWaffoPancake {
				hasWaffoPancake = true
				break
			}
		}

		if !hasWaffoPancake {
			payMethods = append(payMethods, map[string]string{
				"name":      "Waffo Pancake",
				"type":      model.PaymentMethodWaffoPancake,
				"color":     "#F97316",
				"min_topup": strconv.Itoa(setting.WaffoPancakeMinTopUp),
			})
		}
	}

	enableWaffo := isWaffoTopUpEnabled()
	if enableWaffo {
		hasWaffo := false
		for _, method := range payMethods {
			if method["type"] == "waffo" {
				hasWaffo = true
				break
			}
		}
		if !hasWaffo {
			waffoMethod := map[string]string{
				"name":      "Waffo (Global Payment)",
				"type":      model.PaymentMethodWaffo,
				"color":     "rgba(var(--semi-blue-5), 1)",
				"min_topup": strconv.Itoa(setting.WaffoMinTopUp),
			}
			payMethods = append(payMethods, waffoMethod)
		}
	}

	var waffoPayMethods interface{}
	if enableWaffo {
		waffoPayMethods = setting.GetWaffoPayMethods()
	}

	enableNowPayments := isNowPaymentsTopUpEnabled()
	if enableNowPayments {
		hasNowPayments := false
		for _, method := range payMethods {
			if method["type"] == model.PaymentMethodNowPayments {
				hasNowPayments = true
				break
			}
		}
		if !hasNowPayments {
			payMethods = append(payMethods, map[string]string{
				"name":           "Crypto (NowPayments)",
				"type":           model.PaymentMethodNowPayments,
				"color":          "rgba(var(--semi-orange-5), 1)",
				"min_topup":      strconv.FormatInt(getNowPaymentsMinTopup(), 10),
				"price_currency": setting.NowPaymentsCurrency,
			})
		}
	}

	enableDeloPay := isDeloPayTopUpEnabled()
	if enableDeloPay {
		hasDeloPay := false
		for _, method := range payMethods {
			if method["type"] == model.PaymentMethodDeloPay {
				hasDeloPay = true
				break
			}
		}
		if !hasDeloPay {
			payMethods = append(payMethods, map[string]string{
				"name":      "PayPal",
				"type":      model.PaymentMethodDeloPay,
				"color":     "rgba(var(--semi-indigo-5), 1)",
				"min_topup": strconv.Itoa(setting.DeloPayMinTopUp),
			})
		}
	}

	enableFreemius := isFreemiusTopUpEnabled() && setting.FreemiusAllowedFor(dto.UserID(c))
	freemiusAmounts := []int{}
	if enableFreemius {
		for amount := range setting.GetFreemiusTopUpPlans() {
			freemiusAmounts = append(freemiusAmounts, amount)
		}
		slices.Sort(freemiusAmounts)
		payMethods = append(payMethods, map[string]string{
			"name":      "PayPal",
			"type":      model.PaymentMethodFreemius,
			"color":     "rgba(var(--semi-indigo-5), 1)",
			"min_topup": strconv.Itoa(freemiusAmounts[0]),
		})
	}
	freemiusSubscriptionPlans := []int{}
	if enableFreemius && setting.FreemiusSubscriptionEnabled {
		for planId := range setting.GetFreemiusSubscriptionPlans() {
			freemiusSubscriptionPlans = append(freemiusSubscriptionPlans, planId)
		}
		slices.Sort(freemiusSubscriptionPlans)
	}

	enableDigistore := isDigistoreTopUpEnabled() && setting.DigistoreAllowedFor(dto.UserID(c))
	digistoreAmounts := []int{}
	if enableDigistore {
		for amount := range setting.GetDigistoreTopUpProducts() {
			digistoreAmounts = append(digistoreAmounts, amount)
		}
		slices.Sort(digistoreAmounts)
		payMethods = append(payMethods, map[string]string{
			"name":      "Digistore24",
			"type":      model.PaymentMethodDigistore,
			"color":     "rgba(var(--semi-blue-5), 1)",
			"min_topup": strconv.Itoa(digistoreAmounts[0]),
		})
	}
	digistoreSubscriptionPlans := []int{}
	if enableDigistore && setting.DigistoreSubscriptionEnabled {
		for planId := range setting.GetDigistoreSubscriptionProducts() {
			digistoreSubscriptionPlans = append(digistoreSubscriptionPlans, planId)
		}
		slices.Sort(digistoreSubscriptionPlans)
	}

	data := dto.TopUpInfoData{
		AmountBonus:                   operation_setting.GetTopupBonusMapForAPI(),
		PartnerInvoiceFeePercent:      operation_setting.GetPartnerInvoiceFeePercent(),
		PartnerInvoiceWaiveMinUSD:     operation_setting.GetPartnerInvoiceWaiveMinUSD(),
		EnableOnlineTopup:             enableEpay,
		EnableStripeTopup:             stripeEnabled,
		GuestTopUp:                    guestTopUpEnabled(),
		GuestTopUpMaxUSD:              max(0, setting.CardTopUpNewAccountCapUSD),
		EnableCreemTopup:              isCreemTopUpEnabled(),
		EnableLanTuTopup:              enableLanTu,
		EnableWaffoTopup:              enableWaffo,
		EnableWaffoPancakeTopup:       enableWaffoPancake,
		EnableNowPaymentsTopup:        enableNowPayments,
		EnableDeloPayTopup:            enableDeloPay,
		EnableFreemiusTopup:           enableFreemius,
		FreemiusAmounts:               freemiusAmounts,
		FreemiusSubscriptionPlans:     freemiusSubscriptionPlans,
		EnableDigistoreTopup:          enableDigistore,
		DigistoreAmounts:              digistoreAmounts,
		DigistoreSubscriptionPlans:    digistoreSubscriptionPlans,
		EnableRedemption:              complianceConfirmed,
		PaymentComplianceConfirmed:    complianceConfirmed,
		PaymentComplianceTermsVersion: operation_setting.CurrentComplianceTermsVersion,
		WaffoPayMethods:               waffoPayMethods,
		CreemProducts:                 setting.CreemProducts,
		CreemFeeFixed:                 setting.CreemFeeFixed,
		CreemFeePercent:               setting.CreemFeePercent,
		CreemFeeThreshold:             setting.CreemFeeThreshold,
		DeloPayFeeThreshold:           setting.DeloPayFeeThreshold,
		PayMethods:                    payMethods,
		MinTopup:                      operation_setting.MinTopUp,
		StripeMinTopup:                int(getStripeMinTopup()),
		LanTuMinTopup:                 int(getLanTuMinTopUp()),
		WaffoMinTopup:                 setting.WaffoMinTopUp,
		WaffoPancakeMinTopup:          setting.WaffoPancakeMinTopUp,
		NowPaymentsMinTopup:           int(getNowPaymentsMinTopup()),
		DeloPayMinTopup:               setting.DeloPayMinTopUp,
		DeloPayFeeFixed:               setting.DeloPayFeeFixed,
		DeloPayFeePercent:             setting.DeloPayFeePercent,
		AmountOptions:                 operation_setting.GetPaymentSetting().AmountOptions,
		Discount:                      operation_setting.GetPaymentSetting().AmountDiscount,
		TopUpLink:                     common.TopUpLink,
	}
	return dto.Ok(data)
}

func GetEpayClient() *epay.Client {
	if !validHostedPaymentURL(operation_setting.PayAddress) || operation_setting.EpayId == "" {
		return nil
	}
	config := &epay.Config{
		PartnerID: operation_setting.EpayId,
		Key:       operation_setting.EpayKey,
	}
	if paymentSetting := operation_setting.GetPaymentSetting(); paymentSetting.EpaySignType == operation_setting.EpaySignTypeRSA {
		config.SignType = epay.SignTypeRSA
		config.MerchantPrivateKey = paymentSetting.EpayMerchantPrivateKey
		config.PlatformPublicKey = paymentSetting.EpayPlatformPublicKey
	} else if operation_setting.EpayKey == "" {
		return nil
	}
	withUrl, err := epay.NewClient(config, operation_setting.PayAddress)
	if err != nil {
		return nil
	}
	return withUrl
}

func isEpayMethod(method string) bool {
	switch method {
	case "", model.PaymentMethodStripe, model.PaymentMethodCreem, model.PaymentMethodLanTu,
		model.PaymentMethodWaffo, model.PaymentMethodWaffoPancake, model.PaymentMethodNowPayments,
		model.PaymentMethodBalance, model.PaymentMethodDeloPay, model.PaymentMethodFreemius, model.PaymentMethodDigistore:
		return false
	}
	return true
}

func verifyEpayCallback(c *gin.Context) *epay.VerifyRes {
	if !isEpayWebhookEnabled() {
		return nil
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10)
	if err := c.Request.ParseForm(); err != nil {
		return nil
	}
	form := c.Request.Form
	if c.Request.Method == http.MethodPost {
		form = c.Request.PostForm
	}
	params := make(map[string]string, len(form))
	for key, values := range form {
		if len(values) != 1 {
			return nil
		}
		params[key] = values[0]
	}
	client := GetEpayClient()
	if client == nil || params["pid"] == "" || params["pid"] != client.Config.PartnerID {
		return nil
	}
	verified, err := client.Verify(params)
	if err != nil || verified == nil || !verified.VerifyStatus {
		return nil
	}
	return verified
}

func validHostedPaymentURL(raw string) bool {
	parsed, err := url.Parse(raw)
	return err == nil && parsed.Scheme == "https" && parsed.Hostname() != "" && parsed.User == nil
}

// paymentMoneyMatches compares a gateway's decimal amount with the two-decimal checkout price.
func paymentMoneyMatches(expected float64, actual string) bool {
	if expected < 0.01 || math.IsNaN(expected) || math.IsInf(expected, 0) || len(actual) > 32 {
		return false
	}
	for _, digit := range actual {
		if digit != '.' && (digit < '0' || digit > '9') {
			return false
		}
	}
	amount, err := decimal.NewFromString(actual)
	return err == nil && amount.Equal(decimal.RequireFromString(strconv.FormatFloat(expected, 'f', 2, 64)))
}

func getPayMoney(amount int64, group string) float64 {
	if math.IsNaN(operation_setting.Price) || math.IsInf(operation_setting.Price, 0) {
		return 0
	}
	dAmount := decimal.NewFromInt(amount)
	// 充值金额以"展示类型"为准：
	// - USD/CNY: 前端传 amount 为金额单位；TOKENS: 前端传 tokens，需要换成 USD 金额
	if operation_setting.GetQuotaDisplayType() == operation_setting.QuotaDisplayTypeTokens {
		dQuotaPerUnit := decimal.NewFromFloat(common.QuotaPerUnit)
		dAmount = dAmount.Div(dQuotaPerUnit)
	}

	topupGroupRatio := common.GetTopupGroupRatio(group)
	if topupGroupRatio == 0 {
		topupGroupRatio = 1
	}

	if math.IsNaN(topupGroupRatio) || math.IsInf(topupGroupRatio, 0) {
		return 0
	}
	dTopupGroupRatio := decimal.NewFromFloat(topupGroupRatio)
	dPrice := decimal.NewFromFloat(operation_setting.Price)
	// apply optional preset discount by the original request amount (if configured), default 1.0
	discount := 1.0
	if ds, ok := operation_setting.GetPaymentSetting().AmountDiscount[int(amount)]; ok {
		if ds > 0 && !math.IsInf(ds, 0) {
			discount = ds
		}
	}
	dDiscount := decimal.NewFromFloat(discount)

	payMoney := dAmount.Mul(dPrice).Mul(dTopupGroupRatio).Mul(dDiscount)

	return payMoney.InexactFloat64()
}

func getMinTopup() int64 {
	return getConfiguredMinTopUp(operation_setting.MinTopUp)
}

func getConfiguredMinTopUp(minTopup int) int64 {
	if operation_setting.GetQuotaDisplayType() == operation_setting.QuotaDisplayTypeTokens {
		dMinTopup := decimal.NewFromInt(int64(minTopup))
		dQuotaPerUnit := decimal.NewFromFloat(common.QuotaPerUnit)
		quota, err := common.WalletQuotaFromDecimalStrict(dMinTopup.Mul(dQuotaPerUnit))
		if err != nil {
			return common.MaxWalletQuota
		}
		minTopup = quota
	}
	return int64(minTopup)
}

func normalizeCurrencyTopUpAmount(amount int64) (int64, error) {
	if amount <= 0 {
		return 0, errors.New("Invalid top-up amount")
	}
	if operation_setting.GetQuotaDisplayType() != operation_setting.QuotaDisplayTypeTokens {
		return amount, nil
	}
	quotaPerUnit := common.QuotaPerUnit
	if quotaPerUnit <= 0 || math.IsNaN(quotaPerUnit) || math.IsInf(quotaPerUnit, 0) {
		return 0, errors.New("Invalid top-up amount")
	}
	units := decimal.NewFromInt(amount).Div(decimal.NewFromFloat(quotaPerUnit))
	if !units.Equal(units.Truncate(0)) {
		return 0, errors.New("Token top-up amount must correspond to whole credit units")
	}
	if units.LessThan(decimal.NewFromInt(1)) || !units.BigInt().IsInt64() {
		return 0, errors.New("Invalid top-up amount")
	}
	return units.IntPart(), nil
}

func getTopUpQuota(amount int64) (int, error) {
	if common.QuotaPerUnit <= 0 || math.IsNaN(common.QuotaPerUnit) || math.IsInf(common.QuotaPerUnit, 0) {
		return 0, model.ErrInvalidTopUpQuota
	}
	quota := decimal.NewFromInt(amount)
	if operation_setting.GetQuotaDisplayType() == operation_setting.QuotaDisplayTypeTokens {
		quotaPerUnit := decimal.NewFromFloat(common.QuotaPerUnit)
		quota = decimal.NewFromInt(quota.Div(quotaPerUnit).IntPart()).Mul(quotaPerUnit)
	} else {
		quota = quota.Mul(decimal.NewFromFloat(common.QuotaPerUnit))
	}
	return common.WalletQuotaFromDecimalStrict(quota)
}

func getMaxTopUpAmount() int64 {
	if common.QuotaPerUnit <= 0 || math.IsNaN(common.QuotaPerUnit) || math.IsInf(common.QuotaPerUnit, 0) {
		return 0
	}
	quotaPerUnit := decimal.NewFromFloat(common.QuotaPerUnit)
	maxStoredAmount := decimal.NewFromInt(common.MaxWalletQuota).
		Div(quotaPerUnit).
		Floor()
	if operation_setting.GetQuotaDisplayType() == operation_setting.QuotaDisplayTypeTokens {
		return maxStoredAmount.Add(decimal.NewFromInt(1)).
			Mul(quotaPerUnit).
			Ceil().
			Sub(decimal.NewFromInt(1)).
			IntPart()
	}
	return maxStoredAmount.IntPart()
}

func validateCreditedQuota(quota decimal.Decimal) (int, error) {
	value, err := common.WalletQuotaFromDecimalStrict(quota)
	if err != nil {
		return 0, errors.New("top-up quota exceeds the representable range")
	}
	if value <= 0 {
		return 0, errors.New("top-up quota must be greater than 0")
	}
	return value, nil
}

func validateTopUpQuota(amount int64) (int, error) {
	quota, err := getTopUpQuota(amount)
	if err == nil && quota > 0 {
		return quota, nil
	}
	maxAmount := getMaxTopUpAmount()
	if maxAmount > 0 && amount > maxAmount {
		return 0, fmt.Errorf("a single top-up cannot exceed %d", maxAmount)
	}
	return 0, common.NewMessage("Invalid top-up amount")
}

// checkCreditedQuota mirrors checkTopUpQuota for gateways that price the order
// in money rather than in a top-up amount.
func checkCreditedQuota(userId int, quota decimal.Decimal) error {
	creditedQuota, err := validateCreditedQuota(quota)
	if err != nil {
		return err
	}
	return model.ValidateTopUpQuotaCapacity(userId, creditedQuota)
}

// checkTopUpQuota rejects an order whose credited quota is unrepresentable or
// would push the wallet past the ceiling, before the buyer is sent to the
// gateway. Settlement repeats the check atomically.
func checkTopUpQuota(userId int, amount int64) error {
	creditedQuota, err := validateTopUpQuota(amount)
	if err != nil {
		return err
	}
	return model.ValidateTopUpQuotaCapacity(userId, creditedQuota)
}

func paymentError(c *gin.Context, err error) {
	err = common.PublicError(err)
	body := gin.H{"message": "error", "data": err.Error()}
	var message *common.Message
	if errors.As(err, &message) {
		maps.Copy(body, message.Fields())
	}
	c.JSON(http.StatusOK, body)
}

func rejectInvalidTopUpQuota(c *gin.Context, userId int, amount int64) bool {
	if err := checkTopUpQuota(userId, amount); err != nil {
		paymentError(c, err)
		return true
	}
	return false
}

func RequestEpay(c fuego.ContextWithBody[dto.EpayRequest]) (*dto.Response[dto.EpayPayResponse], error) {
	if !isEpayTopUpEnabled() {
		return dto.Fail[dto.EpayPayResponse]("Online payment is disabled")
	}
	req, err := c.Body()
	if err != nil {
		return dto.Fail[dto.EpayPayResponse]("Invalid parameters")
	}
	if req.Amount < getMinTopup() {
		return dto.Fail[dto.EpayPayResponse](fmt.Sprintf("Top-up amount cannot be less than %v", getMinTopup()))
	}

	amount, err := normalizeCurrencyTopUpAmount(req.Amount)
	if err != nil {
		return dto.Fail[dto.EpayPayResponse](err.Error())
	}
	id := dto.UserID(c)
	if err := checkTopUpQuota(id, req.Amount); err != nil {
		return dto.Fail[dto.EpayPayResponse](err.Error())
	}
	group, err := model.GetUserGroup(id, true)
	if err != nil {
		return dto.Fail[dto.EpayPayResponse]("Failed to get user group")
	}
	payMoney, invoiceFeeRate, err := partnerInvoicePrice(id, getPayMoney(req.Amount, group), amount, req.NeedInvoice)
	if err != nil {
		return dto.Fail[dto.EpayPayResponse](err.Error())
	}
	if payMoney < 0.01 || math.IsNaN(payMoney) || math.IsInf(payMoney, 0) {
		return dto.Fail[dto.EpayPayResponse]("Top-up amount is too low")
	}

	if !isEpayMethod(req.PaymentMethod) || !operation_setting.ContainsPayMethod(req.PaymentMethod) {
		return dto.Fail[dto.EpayPayResponse]("Payment method does not exist")
	}

	callBackAddress := service.GetCallbackAddress()
	returnURL := paymentReturnPath(dto.GinCtx(c), "/usage-logs")
	notifyURL := common.BuildURL(callBackAddress, "/api/user/epay/notify")
	if !validHostedPaymentURL(returnURL) || !validHostedPaymentURL(notifyURL) {
		return dto.Fail[dto.EpayPayResponse]("Callback URL configuration error")
	}
	returnUrl, _ := url.Parse(returnURL)
	notifyUrl, _ := url.Parse(notifyURL)
	tradeNo := fmt.Sprintf("%s%d", common.GetRandomString(6), time.Now().Unix())
	tradeNo = fmt.Sprintf("USR%dNO%s", id, tradeNo)
	client := GetEpayClient()
	if client == nil {
		return dto.Fail[dto.EpayPayResponse]("Payment information has not been configured by administrator")
	}
	uri, params, err := client.Purchase(&epay.PurchaseArgs{
		Type:           req.PaymentMethod,
		ServiceTradeNo: tradeNo,
		Name:           fmt.Sprintf("TUC%d", req.Amount),
		Money:          strconv.FormatFloat(payMoney, 'f', 2, 64),
		Device:         epay.PC,
		NotifyUrl:      notifyUrl,
		ReturnUrl:      returnUrl,
	})
	if err != nil {
		return dto.Fail[dto.EpayPayResponse]("Failed to start payment")
	}
	topUp := &model.TopUp{
		UserId:          id,
		Amount:          amount,
		Money:           payMoney,
		TradeNo:         tradeNo,
		PaymentMethod:   req.PaymentMethod,
		PaymentProvider: model.PaymentProviderEpay,
		NeedInvoice:     req.NeedInvoice,
		InvoiceFeeRate:  invoiceFeeRate,
		CreateTime:      time.Now().Unix(),
		Status:          common.TopUpStatusPending,
	}
	err = topUp.Insert()
	if err != nil {
		return dto.Fail[dto.EpayPayResponse]("Failed to create order")
	}
	return dto.Ok(dto.EpayPayResponse{Params: params, Url: uri})
}

// tradeNo lock
var orderLocks sync.Map
var createLock sync.Mutex

// refCountedMutex 带引用计数的互斥锁，确保最后一个使用者才从 map 中删除
type refCountedMutex struct {
	mu       sync.Mutex
	refCount int
}

// LockOrder 尝试对给定订单号加锁
func LockOrder(tradeNo string) {
	createLock.Lock()
	var rcm *refCountedMutex
	if v, ok := orderLocks.Load(tradeNo); ok {
		rcm = v.(*refCountedMutex)
	} else {
		rcm = &refCountedMutex{}
		orderLocks.Store(tradeNo, rcm)
	}
	rcm.refCount++
	createLock.Unlock()
	rcm.mu.Lock()
}

// UnlockOrder 释放给定订单号的锁
func UnlockOrder(tradeNo string) {
	v, ok := orderLocks.Load(tradeNo)
	if !ok {
		return
	}
	rcm := v.(*refCountedMutex)
	rcm.mu.Unlock()

	createLock.Lock()
	rcm.refCount--
	if rcm.refCount == 0 {
		orderLocks.Delete(tradeNo)
	}
	createLock.Unlock()
}

func EpayNotify(c *gin.Context) {
	verified := verifyEpayCallback(c)
	if verified == nil {
		c.String(http.StatusOK, "fail")
		return
	}
	if verified.TradeStatus != epay.StatusTradeSuccess {
		c.String(http.StatusOK, "success")
		return
	}

	tradeNo := verified.ServiceTradeNo
	LockOrder(tradeNo)
	defer UnlockOrder(tradeNo)
	order := model.GetTopUpByTradeNo(tradeNo)
	if order == nil || order.PaymentProvider != model.PaymentProviderEpay || !paymentMoneyMatches(order.Money, verified.Money) {
		c.String(http.StatusOK, "fail")
		return
	}
	alreadyDone, err := model.RechargeEpay(tradeNo, verified.Type, c.ClientIP())
	if err != nil {
		logger.LogWarn(c.Request.Context(), fmt.Sprintf("Epay top-up settlement failed trade_no=%s", order.TradeNo))
		c.String(http.StatusOK, "fail")
		return
	}
	if !alreadyDone {
		if err := model.CreditReferralCommission(order.UserId, order.Money, "epay", order.Id); err != nil {
			logger.LogError(c.Request.Context(), fmt.Sprintf("Epay referral commission failed user_id=%d", order.UserId))
		}
	}
	c.String(http.StatusOK, "success")
}

func RequestAmount(c fuego.ContextWithBody[dto.AmountRequest]) (*dto.Response[string], error) {
	req, err := c.Body()
	if err != nil {
		return dto.Fail[string]("Invalid parameters")
	}

	if req.Amount < getMinTopup() {
		return dto.Fail[string](fmt.Sprintf("Top-up amount cannot be less than %v", getMinTopup()))
	}
	id := dto.UserID(c)
	if err := checkTopUpQuota(id, req.Amount); err != nil {
		return dto.Fail[string](err.Error())
	}
	group, err := model.GetUserGroup(id, true)
	if err != nil {
		return dto.Fail[string]("Failed to get user group")
	}
	amountUSD, err := normalizeCurrencyTopUpAmount(req.Amount)
	if err != nil {
		return dto.Fail[string](err.Error())
	}
	payMoney, _, err := partnerInvoicePrice(id, getPayMoney(req.Amount, group), amountUSD, req.NeedInvoice)
	if err != nil {
		return dto.Fail[string](err.Error())
	}
	if payMoney < 0.01 {
		return dto.Fail[string]("Top-up amount is too low")
	}
	return dto.Ok(strconv.FormatFloat(payMoney, 'f', 2, 64))
}

func GetUserTopUps(c fuego.ContextWithParams[dto.TopUpSearchParams]) (*dto.Response[dto.PageData[*model.TopUp]], error) {
	userId := dto.UserID(c)
	pageInfo := dto.PageInfo(c)
	p, _ := dto.ParseParams[dto.TopUpSearchParams](c)

	var (
		topups []*model.TopUp
		total  int64
		err    error
	)
	if p.Keyword != "" {
		topups, total, err = model.SearchUserTopUps(userId, p.Keyword, pageInfo)
	} else {
		topups, total, err = model.GetUserTopUps(userId, pageInfo)
	}
	if err != nil {
		return dto.FailPage[*model.TopUp](err.Error())
	}

	return dto.OkPage(pageInfo, topups, int(total))
}

func GetAllTopUps(c fuego.ContextWithParams[dto.TopUpSearchParams]) (*dto.Response[dto.PageData[*model.TopUp]], error) {
	pageInfo := dto.PageInfo(c)
	p, _ := dto.ParseParams[dto.TopUpSearchParams](c)

	var (
		topups []*model.TopUp
		total  int64
		err    error
	)
	if p.Keyword != "" {
		topups, total, err = model.SearchAllTopUps(p.Keyword, pageInfo)
	} else {
		topups, total, err = model.GetAllTopUps(pageInfo)
	}
	if err != nil {
		return dto.FailPage[*model.TopUp](err.Error())
	}

	return dto.OkPage(pageInfo, topups, int(total))
}

func AdminCompleteTopUp(c fuego.ContextWithBody[dto.AdminCompleteTopupRequest]) (dto.MessageResponse, error) {
	ginCtx := dto.GinCtx(c)
	req, err := c.Body()
	if err != nil || req.TradeNo == "" {
		return dto.FailMsg("Invalid parameters")
	}

	// 订单级互斥，防止并发补单
	LockOrder(req.TradeNo)
	defer UnlockOrder(req.TradeNo)

	if err := model.ManualCompleteTopUp(req.TradeNo, ginCtx.ClientIP()); err != nil {
		return dto.FailMsg(err.Error())
	}
	return dto.Msg("")
}

func applyPartnerInvoiceFee(basePayMoney float64, amountUSD int64, needInvoice bool, enterpriseVerified bool) (float64, float64) {
	if !needInvoice || (enterpriseVerified && float64(amountUSD) >= operation_setting.GetPartnerInvoiceWaiveMinUSD()) {
		return basePayMoney, 0
	}
	rate := operation_setting.GetPartnerInvoiceFeePercent()
	if rate <= 0 {
		return basePayMoney, 0
	}
	money := decimal.NewFromFloat(basePayMoney).Mul(decimal.NewFromInt(1).Add(decimal.NewFromFloat(rate))).RoundCeil(2)
	return money.InexactFloat64(), rate
}

func partnerInvoicePrice(userID int, basePayMoney float64, amountUSD int64, needInvoice bool) (float64, float64, error) {
	if math.IsNaN(basePayMoney) || math.IsInf(basePayMoney, 0) || basePayMoney <= 0 {
		return 0, 0, errors.New("Invalid top-up amount")
	}
	basePayMoney = decimal.NewFromFloat(basePayMoney).Round(2).InexactFloat64()
	var user model.User
	if err := model.DB.Select("enterprise_verified").First(&user, userID).Error; err != nil {
		return 0, 0, err
	}
	money, rate := applyPartnerInvoiceFee(basePayMoney, amountUSD, needInvoice, user.EnterpriseVerified)
	return money, rate, nil
}
