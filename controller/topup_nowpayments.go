package controller

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/gin-gonic/gin"
	"github.com/go-fuego/fuego"
	"github.com/shopspring/decimal"
	"github.com/thanhpk/randstr"
	"gorm.io/gorm"
)

const (
	PaymentMethodNowPayments    = "nowpayments"
	NowPaymentsSignatureHeader  = "x-nowpayments-sig"
	NowPaymentsApiBaseProd      = "https://api.nowpayments.io/v1"
	NowPaymentsApiBaseSandbox   = "https://api-sandbox.nowpayments.io/v1"
	NowPaymentsTopUpRefPrefix   = "ref_"
	NowPaymentsSubOrderRefPrefx = "subref_"
)

// Crypto fee pass-through: NowPayments charges a percentage service fee plus a
// flat per-tx network (gas) fee. The flat network fee only matters on the $1
// test tier, where it would otherwise wipe out the merchant; on larger top-ups
// the percentage alone covers it, so the flat buffer is NOT added there (it would
// read as an absurd ~50% fee on a small buy and a needless charge on a large one).
const (
	nowPaymentsFeePercent      = 0.01 // service fee share, all amounts
	nowPaymentsFeeFlatUSD      = 0.50 // flat network-fee buffer, $1 tier only
	nowPaymentsFlatFeeMaxMoney = 1.0  // apply the flat buffer only at/below this
)

func applyNowPaymentsFeeSurcharge(baseMoney float64, currency string) float64 {
	surcharged := baseMoney * (1 + nowPaymentsFeePercent)
	if strings.EqualFold(currency, "USD") && baseMoney <= nowPaymentsFlatFeeMaxMoney {
		surcharged += nowPaymentsFeeFlatUSD
	}
	return surcharged
}

func nowPaymentsApiBase() string {
	if setting.NowPaymentsSandbox {
		return NowPaymentsApiBaseSandbox
	}
	return NowPaymentsApiBaseProd
}

func RequestNowPaymentsAmount(c fuego.ContextWithBody[dto.NowPaymentsPayRequest]) (*dto.Response[string], error) {
	if !isNowPaymentsTopUpEnabled() {
		return dto.Fail[string]("NowPayments payment is disabled")
	}
	req, err := c.Body()
	if err != nil {
		return dto.Fail[string]("Invalid parameters")
	}
	group := dto.GinCtx(c).GetString("group")
	_, invoicePrice, err := nowPaymentsQuote(dto.UserID(c), req.Amount, group, setting.NowPaymentsCurrency)
	if err != nil {
		return dto.Fail[string](err.Error())
	}
	return dto.Ok(strconv.FormatFloat(invoicePrice, 'f', 2, 64))
}

func RequestNowPaymentsPay(c fuego.ContextWithBody[dto.NowPaymentsPayRequest]) (*dto.Response[dto.NowPaymentsPayData], error) {
	ginCtx := dto.GinCtx(c)
	if !isNowPaymentsTopUpEnabled() {
		return dto.Fail[dto.NowPaymentsPayData]("NowPayments payment is disabled")
	}
	req, err := c.Body()
	if err != nil {
		return dto.Fail[dto.NowPaymentsPayData]("Invalid parameters")
	}
	if req.PaymentMethod != PaymentMethodNowPayments {
		return dto.Fail[dto.NowPaymentsPayData]("Payment channel is not supported")
	}

	if req.SuccessURL != "" && common.ValidateRedirectURL(req.SuccessURL) != nil {
		return dto.Fail[dto.NowPaymentsPayData]("Success redirect URL is not in the trusted domain list")
	}
	if req.CancelURL != "" && common.ValidateRedirectURL(req.CancelURL) != nil {
		return dto.Fail[dto.NowPaymentsPayData]("Cancel redirect URL is not in the trusted domain list")
	}

	id := dto.UserID(c)
	currency := setting.NowPaymentsCurrency
	credit, invoicePrice, err := nowPaymentsQuote(id, req.Amount, ginCtx.GetString("group"), currency)
	if err != nil {
		return dto.Fail[dto.NowPaymentsPayData](err.Error())
	}

	reference := fmt.Sprintf("nowpayments-ref-%d-%d-%s", id, time.Now().UnixMilli(), randstr.String(4))
	referenceID := NowPaymentsTopUpRefPrefix + common.Sha1([]byte(reference))
	invoiceID, link, err := genNowPaymentsInvoice(ginCtx, referenceID, invoicePrice, currency, req.SuccessURL, req.CancelURL, "Wallet top-up")
	if err != nil {
		logger.LogWarn(ginCtx.Request.Context(), fmt.Sprintf("NowPayments invoice creation failed trade_no=%s", referenceID))
		return dto.Fail[dto.NowPaymentsPayData]("Failed to start payment")
	}

	topUp := &model.TopUp{
		UserId:          id,
		Amount:          credit,
		Money:           float64(credit),
		ChargedMoney:    invoicePrice,
		TradeNo:         referenceID,
		PaymentMethod:   PaymentMethodNowPayments,
		PaymentProvider: model.PaymentProviderNowPayments,
		CreateTime:      time.Now().Unix(),
		Status:          common.TopUpStatusPending,
		InvoiceUrl:      link,
		PaymentCheckout: model.PaymentCheckout{
			CheckoutID: invoiceID, CheckoutCurrency: currency,
		},
	}
	if err = topUp.Insert(); err != nil {
		return dto.Fail[dto.NowPaymentsPayData]("Failed to create order")
	}
	return dto.Ok(dto.NowPaymentsPayData{PayLink: link})
}

const nowPaymentsBodyLimit = 64 << 10

var nowPaymentsHTTPClient = &http.Client{
	Timeout:       20 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func genNowPaymentsInvoice(c *gin.Context, referenceID string, money float64, currency, successURL, cancelURL, description string) (string, string, error) {
	if successURL == "" {
		successURL = paymentReturnPath(c, "/usage-logs")
	}
	if cancelURL == "" {
		cancelURL = paymentReturnPath(c, "/wallet")
	}

	body := dto.NowPaymentsInvoiceRequest{
		PriceAmount:      money,
		PriceCurrency:    strings.ToLower(currency),
		OrderId:          referenceID,
		OrderDescription: description,
		IpnCallbackURL:   common.BuildURL(service.GetCallbackAddress(), "/api/nowpayments/webhook"),
		SuccessURL:       successURL,
		CancelURL:        cancelURL,
		IsFixedRate:      setting.NowPaymentsIsFixedRate,
		IsFeePaidByUser:  setting.NowPaymentsFeePaidByUser,
	}
	jsonData, err := common.Marshal(body)
	if err != nil {
		return "", "", err
	}
	req, err := http.NewRequestWithContext(c.Request.Context(), http.MethodPost, nowPaymentsApiBase()+"/invoice", bytes.NewReader(jsonData))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	var invoice dto.NowPaymentsInvoiceResponse
	if err := doNowPaymentsRequest(req, &invoice); err != nil {
		return "", "", err
	}
	invoiceID := common.JsonRawMessageToString(invoice.Id)
	if id, err := strconv.ParseInt(invoiceID, 10, 64); err != nil || id <= 0 {
		return "", "", errors.New("NowPayments invoice identifier is invalid")
	}
	link, err := url.Parse(invoice.InvoiceURL)
	if err != nil || link.Scheme != "https" || link.User != nil ||
		(link.Hostname() != "nowpayments.io" && !strings.HasSuffix(link.Hostname(), ".nowpayments.io")) ||
		(invoice.OrderId != "" && invoice.OrderId != referenceID) ||
		(invoice.PriceCurrency != "" && !strings.EqualFold(invoice.PriceCurrency, currency)) ||
		(len(invoice.PriceAmount) != 0 && !paymentMoneyMatches(money, common.JsonRawMessageToString(invoice.PriceAmount))) {
		return "", "", errors.New("NowPayments invoice did not match order")
	}
	return invoiceID, link.String(), nil
}

func doNowPaymentsRequest(req *http.Request, result any) error {
	req.Header.Set("x-api-key", setting.NowPaymentsApiKey)
	resp, err := nowPaymentsHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("NowPayments returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, nowPaymentsBodyLimit+1))
	if err != nil || len(body) > nowPaymentsBodyLimit {
		return errors.New("invalid NowPayments response")
	}
	return common.Unmarshal(body, result)
}

func verifyNowPaymentsSignature(canonical []byte, sig, secret string) bool {
	if strings.TrimSpace(secret) == "" || strings.TrimSpace(sig) == "" {
		return false
	}
	mac := hmac.New(sha512.New, []byte(strings.TrimSpace(secret)))
	mac.Write(canonical)
	expected := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(strings.ToLower(strings.TrimSpace(sig))), []byte(expected))
}

func NowPaymentsWebhook(c *gin.Context) {
	ctx := c.Request.Context()
	callerIp := c.ClientIP()

	if setting.NowPaymentsIpnSecret == "" {
		logger.LogWarn(ctx, fmt.Sprintf("NowPayments webhook IPN secret is not configured, rejecting request client_ip=%s", callerIp))
		c.AbortWithStatus(http.StatusForbidden)
		return
	}

	bodyBytes, err := io.ReadAll(io.LimitReader(c.Request.Body, nowPaymentsBodyLimit+1))
	if err != nil {
		logger.LogError(ctx, fmt.Sprintf("NowPayments webhook failed to read payload client_ip=%s error=%q", callerIp, err.Error()))
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}

	if len(bodyBytes) > nowPaymentsBodyLimit {
		c.AbortWithStatus(http.StatusRequestEntityTooLarge)
		return
	}
	signature := c.GetHeader(NowPaymentsSignatureHeader)
	if signature == "" {
		logger.LogWarn(ctx, fmt.Sprintf("NowPayments webhook missing signature client_ip=%s", callerIp))
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}

	canonical, err := common.CanonicalPaymentJSON(bodyBytes)
	if err != nil || !verifyNowPaymentsSignature(canonical, signature, setting.NowPaymentsIpnSecret) {
		logger.LogWarn(ctx, fmt.Sprintf("NowPayments webhook signature verification failed client_ip=%s", callerIp))
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}

	var event dto.NowPaymentsWebhookEvent
	if err = common.Unmarshal(canonical, &event); err != nil {
		logger.LogError(ctx, fmt.Sprintf("NowPayments webhook failed to parse payload client_ip=%s error=%q", callerIp, err.Error()))
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}

	logger.LogInfo(ctx, fmt.Sprintf("NowPayments webhook received event order_id=%s status=%s pay_currency=%s actually_paid=%v client_ip=%s",
		event.OrderId, event.PaymentStatus, event.PayCurrency, event.ActuallyPaid, callerIp))

	if event.OrderId == "" {
		logger.LogWarn(ctx, fmt.Sprintf("NowPayments webhook missing order_id client_ip=%s", callerIp))
		c.Status(http.StatusOK)
		return
	}

	handleNowPaymentsEvent(c, &event, callerIp)
}

func handleNowPaymentsEvent(c *gin.Context, event *dto.NowPaymentsWebhookEvent, callerIp string) {
	status := settleNowPaymentsEvent(c.Request.Context(), event, "webhook client_ip="+callerIp)
	if status >= http.StatusBadRequest {
		c.AbortWithStatus(status)
		return
	}
	c.Status(status)
}

// settleNowPaymentsEvent applies one NowPayments payment state to its order and
// returns the HTTP status the webhook would answer with. The reconcile poller
// feeds it the same shape read back from GET /v1/payment/{id}, so an order
// whose IPN never arrived settles by exactly the rules an IPN would have used.
func settleNowPaymentsEvent(ctx context.Context, event *dto.NowPaymentsWebhookEvent, source string) int {
	ref := event.OrderId
	if ref == "" || event.PaymentId <= 0 {
		return http.StatusBadRequest
	}
	LockOrder(ref)
	defer UnlockOrder(ref)

	paymentID := strconv.FormatInt(event.PaymentId, 10)
	isSubscription := strings.HasPrefix(ref, NowPaymentsSubOrderRefPrefx)
	var order *model.TopUp
	if isSubscription {
		sub, err := model.FindSubscriptionOrderByTradeNo(ref)
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return http.StatusServiceUnavailable
		}
		if sub != nil {
			order = &model.TopUp{Money: sub.Money, ChargedMoney: sub.ChargedMoney, PaymentProvider: sub.PaymentProvider,
				ProviderPaymentId: sub.ProviderPaymentId, PaymentCheckout: sub.PaymentCheckout, Status: sub.Status}
		}
	} else {
		var err error
		order, err = model.FindTopUpByTradeNo(ref)
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return http.StatusServiceUnavailable
		}
	}
	if order == nil || order.PaymentProvider != model.PaymentProviderNowPayments {
		return http.StatusOK
	}
	if !nowPaymentsInvoiceMatches(order, event) {
		logger.LogWarn(ctx, fmt.Sprintf("NowPayments invoice did not match order trade_no=%s %s", ref, source))
		return http.StatusBadRequest
	}
	if order.ProviderPaymentId == "" && event.ActuallyPaid == 0 &&
		(event.PaymentStatus == "waiting" || event.PaymentStatus == "confirming") {
		// An unpaid invoice can have several attempts as the buyer changes coins.
		return http.StatusOK
	}
	if order.ProviderPaymentId == "" {
		var err error
		if isSubscription {
			err = model.SetSubscriptionOrderProviderPaymentId(ref, paymentID)
		} else {
			err = model.SetTopUpProviderPaymentId(ref, paymentID)
		}
		if err != nil {
			return http.StatusServiceUnavailable
		}
	}

	if !isSubscription && event.ActuallyPaid > 0 {
		if err := model.SetTopUpPaidAmount(ref, event.ActuallyPaid); err != nil {
			return http.StatusServiceUnavailable
		}
	}

	switch event.PaymentStatus {
	case "finished", "partially_paid":
		if order.Status != common.TopUpStatusPending || strings.TrimSpace(event.PayCurrency) == "" ||
			!withinUnderpaymentTolerance(event) {
			return http.StatusOK
		}
		if isSubscription {
			if err := model.CompleteSubscriptionOrder(ref, common.GetJsonString(event), model.PaymentProviderNowPayments, ""); err != nil {
				return http.StatusServiceUnavailable
			}
		} else if err := model.RechargeNowPayments(ref, event.PayCurrency, event.ActuallyPaid); err != nil {
			return http.StatusServiceUnavailable
		}
	case "refunded":
		if !isSubscription {
			if _, err := model.ReverseTopUp(model.TopUpReversalInput{
				Reference: ref, Provider: model.PaymentProviderNowPayments, OrderId: paymentID,
			}); err != nil {
				return http.StatusServiceUnavailable
			}
			return http.StatusOK
		}
		fallthrough
	case "failed", "expired":
		if order.Status != common.TopUpStatusPending {
			return http.StatusOK
		}
		if isSubscription {
			if err := model.ExpireSubscriptionOrder(ref, model.PaymentProviderNowPayments); err != nil {
				return http.StatusServiceUnavailable
			}
		} else {
			status := common.TopUpStatusFailed
			if event.PaymentStatus == "expired" {
				status = common.TopUpStatusExpired
			}
			if err := model.UpdatePendingTopUpStatus(ref, model.PaymentProviderNowPayments, status); err != nil && !errors.Is(err, model.ErrTopUpStatusInvalid) {
				return http.StatusServiceUnavailable
			}
		}
	}
	return http.StatusOK
}

func nowPaymentsInvoiceMatches(order *model.TopUp, event *dto.NowPaymentsWebhookEvent) bool {
	currency := order.CheckoutCurrency
	if currency == "" {
		currency = "USD"
	}
	if !strings.EqualFold(event.PriceCurrency, currency) ||
		(order.ProviderPaymentId != "" && order.ProviderPaymentId != strconv.FormatInt(event.PaymentId, 10)) ||
		(order.CheckoutID != "" && order.CheckoutID != strconv.FormatInt(event.InvoiceId, 10)) {
		return false
	}
	if order.ChargedMoney > 0 {
		return paymentMoneyMatches(order.ChargedMoney, event.PriceAmountText)
	}
	// Older invoices used an unrounded surcharge and did not store its total.
	expected := applyNowPaymentsFeeSurcharge(order.Money, currency)
	return event.PriceAmount > 0 && math.Abs(expected-event.PriceAmount) <= 0.005
}

func fetchNowPaymentsPayment(paymentID string) (*dto.NowPaymentsWebhookEvent, error) {
	id, err := strconv.ParseInt(paymentID, 10, 64)
	if err != nil || id <= 0 || setting.NowPaymentsApiKey == "" {
		return nil, errors.New("invalid NowPayments lookup")
	}
	req, err := http.NewRequest(http.MethodGet, nowPaymentsApiBase()+"/payment/"+strconv.FormatInt(id, 10), nil)
	if err != nil {
		return nil, err
	}
	var event dto.NowPaymentsWebhookEvent
	if err := doNowPaymentsRequest(req, &event); err != nil {
		return nil, err
	}
	if event.PaymentId != id {
		return nil, errors.New("NowPayments lookup returned a different payment")
	}
	return &event, nil
}

func nowPaymentsQuote(userID int, requested int64, group, currency string) (int64, float64, error) {
	if requested < getNowPaymentsMinTopup() || requested > getConfiguredMinTopUp(10000) {
		return 0, 0, errors.New("Invalid top-up amount")
	}
	credit, err := normalizeCurrencyTopUpAmount(requested)
	if err != nil {
		return 0, 0, err
	}
	if err := checkTopUpQuota(userID, requested); err != nil {
		return 0, 0, err
	}
	if group == "" {
		group, err = model.GetUserGroup(userID, true)
		if err != nil {
			return 0, 0, errors.New("Failed to get user group")
		}
	}
	ratio := common.GetTopupGroupRatio(group)
	if ratio == 0 {
		ratio = 1
	}
	discount := operation_setting.GetPaymentSetting().AmountDiscount[int(requested)]
	if discount <= 0 {
		discount = 1
	}
	base := float64(credit) * setting.NowPaymentsUnitPrice * ratio * discount
	total, err := nowPaymentsInvoiceTotal(base, currency)
	if err != nil {
		return 0, 0, err
	}
	return credit, total, nil
}

func nowPaymentsInvoiceTotal(base float64, currency string) (float64, error) {
	if base <= 0 || math.IsNaN(base) || math.IsInf(base, 0) || len(currency) != 3 {
		return 0, errors.New("Invalid top-up amount")
	}
	for _, digit := range strings.ToLower(currency) {
		if digit < 'a' || digit > 'z' {
			return 0, errors.New("Invalid payment currency")
		}
	}
	total := applyNowPaymentsFeeSurcharge(base, currency)
	if total < 0.01 || total > 99999999 {
		return 0, errors.New("Invalid top-up amount")
	}
	return decimal.NewFromFloat(total).Round(2).InexactFloat64(), nil
}

func getNowPaymentsMinTopup() int64 {
	return getConfiguredMinTopUp(setting.NowPaymentsMinTopUp)
}

// nowPaymentsUnderpaymentTolerance matches the "payment covering" percentage
// configured on the NowPayments merchant account, so both sides agree on what
// counts as paid.
// Gas and rounding shortfalls are fractions of a percent; 10% let every crypto
// buyer pay 90% of the invoice and still be credited in full.
const nowPaymentsUnderpaymentTolerance = 0.02

// withinUnderpaymentTolerance reports whether a partially paid deposit is close
// enough to the invoice to credit. Overpayments always qualify; a shortfall
// qualifies while it stays inside the tolerance. A zero pay_amount is never
// credited, since it carries no invoice to compare against.
func withinUnderpaymentTolerance(event *dto.NowPaymentsWebhookEvent) bool {
	if event == nil || event.PayAmount <= 0 || event.ActuallyPaid <= 0 || math.IsNaN(event.PayAmount) || math.IsNaN(event.ActuallyPaid) || math.IsInf(event.PayAmount, 0) || math.IsInf(event.ActuallyPaid, 0) {
		return false
	}
	minimum := decimal.NewFromFloat(event.PayAmount).Mul(decimal.NewFromFloat(1 - nowPaymentsUnderpaymentTolerance))
	return decimal.NewFromFloat(event.ActuallyPaid).GreaterThanOrEqual(minimum)
}
