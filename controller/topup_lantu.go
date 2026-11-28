package controller

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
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
)

const (
	lanTuAPIBase           = "https://api.ltzf.cn"
	lanTuNativePath        = "/api/wxpay/native"
	lanTuJumpH5Path        = "/api/wxpay/jump_h5"
	lanTuQueryPath         = "/api/wxpay/get_pay_order"
	lanTuQueryInterval     = 5 * time.Second
	lanTuResponseBodyLimit = 64 << 10
)

var (
	lanTuHTTPClient = &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	// shortcut: query throttling is process-local, use Redis if the provider requires a cluster-wide limit.
	lanTuQueryMu   sync.Mutex
	lanTuLastQuery = map[string]time.Time{}
)

type lanTuConfig struct {
	mchID     string
	secretKey string
}

type lanTuPayRequest struct {
	Amount int64  `json:"amount"`
	Client string `json:"client"`
}

type lanTuAPIResponse struct {
	Code int             `json:"code"`
	Data json.RawMessage `json:"data"`
}

type lanTuNativeData struct {
	CodeURL   string `json:"code_url"`
	QRCodeURL string `json:"QRcode_url"`
}

type lanTuQueryResponse struct {
	Code int            `json:"code"`
	Data lanTuQueryData `json:"data"`
}

type lanTuQueryData struct {
	MchID      string `json:"mch_id"`
	OutTradeNo string `json:"out_trade_no"`
	PayNo      string `json:"pay_no"`
	TotalFee   string `json:"total_fee"`
	PayStatus  int    `json:"pay_status"`
}

func getLanTuConfig() *lanTuConfig {
	mchID := strings.TrimSpace(setting.LantuMchID)
	secretKey := strings.TrimSpace(setting.LantuSecretKey)
	if mchID == "" || secretKey == "" {
		return nil
	}
	return &lanTuConfig{mchID: mchID, secretKey: secretKey}
}

func normalizeLanTuClient(userAgent string, requested string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(requested)) {
	case "native":
		return "native", nil
	case "h5":
		return "h5", nil
	case "":
		mobileAgent := strings.ToLower(userAgent)
		if strings.Contains(mobileAgent, "mobile") || strings.Contains(mobileAgent, "android") ||
			strings.Contains(mobileAgent, "iphone") || strings.Contains(mobileAgent, "ipad") ||
			strings.Contains(mobileAgent, "micromessenger") {
			return "h5", nil
		}
		return "native", nil
	default:
		return "", errors.New("unsupported client")
	}
}

func lanTuQuote(userID int, group string, requested int64) (int64, float64, error) {
	if !isLanTuTopUpEnabled() {
		return 0, 0, errors.New("Lantu payment is disabled")
	}
	if requested < getLanTuMinTopUp() {
		return 0, 0, errors.New("Top-up amount is too low")
	}
	if err := checkTopUpQuota(userID, requested); err != nil {
		return 0, 0, err
	}
	amount := requested
	if operation_setting.GetQuotaDisplayType() == operation_setting.QuotaDisplayTypeTokens {
		units := decimal.NewFromInt(requested).Div(decimal.NewFromFloat(common.QuotaPerUnit))
		if !units.Equal(units.Truncate(0)) {
			return 0, 0, errors.New("Token top-up amount must correspond to whole credit units")
		}
		amount = units.IntPart()
	}
	if group == "" {
		var err error
		group, err = model.GetUserGroup(userID, true)
		if err != nil {
			return 0, 0, errors.New("Failed to get user group")
		}
	}
	price := getPayMoney(requested, group)
	if price < 0.01 || math.IsNaN(price) || math.IsInf(price, 0) {
		return 0, 0, errors.New("Invalid top-up amount")
	}
	return amount, price, nil
}

func RequestLanTuAmount(c fuego.ContextWithBody[dto.AmountRequest]) (*dto.Response[string], error) {
	req, err := c.Body()
	if err != nil {
		return dto.Fail[string]("Invalid parameters")
	}
	_, price, err := lanTuQuote(dto.UserID(c), dto.GinCtx(c).GetString("group"), req.Amount)
	if err != nil {
		return dto.Fail[string](err.Error())
	}
	return dto.Ok(strconv.FormatFloat(price, 'f', 2, 64))
}

func RequestLanTuPay(c *gin.Context) {
	config := getLanTuConfig()
	if config == nil {
		lanTuCheckoutError(c, "Lantu payment is disabled")
		return
	}
	var req lanTuPayRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		lanTuCheckoutError(c, "Invalid parameters")
		return
	}
	client, err := normalizeLanTuClient(c.Request.UserAgent(), req.Client)
	if err != nil {
		lanTuCheckoutError(c, "Invalid parameters")
		return
	}
	userID := c.GetInt("id")
	amount, payMoney, err := lanTuQuote(userID, c.GetString("group"), req.Amount)
	if err != nil {
		lanTuCheckoutError(c, err.Error())
		return
	}
	payMoneyText := strconv.FormatFloat(payMoney, 'f', 2, 64)
	payMoney, _ = strconv.ParseFloat(payMoneyText, 64)
	callbackURL := common.BuildURL(service.GetCallbackAddress(), "/api/user/lantu/notify")
	returnURL := paymentReturnPath(c, "/wallet")
	if !validLanTuPayLink(callbackURL, false) || (client == "h5" && !validLanTuPayLink(returnURL, false)) {
		lanTuCheckoutError(c, "Callback URL configuration error")
		return
	}
	tradeNo := "LT" + rand.Text()
	topUp := &model.TopUp{
		UserId:          userID,
		Amount:          amount,
		Money:           payMoney,
		TradeNo:         tradeNo,
		PaymentMethod:   model.PaymentMethodLanTu,
		PaymentProvider: model.PaymentProviderLanTu,
		CreateTime:      time.Now().Unix(),
		Status:          common.TopUpStatusPending,
	}
	if err := topUp.Insert(); err != nil {
		logger.LogError(c.Request.Context(), fmt.Sprintf("Lantu order insert failed user_id=%d trade_no=%s", userID, tradeNo))
		lanTuCheckoutError(c, "Failed to create order")
		return
	}

	signedParams := map[string]string{
		"mch_id":       config.mchID,
		"out_trade_no": tradeNo,
		"total_fee":    payMoneyText,
		"body":         "Wallet top-up",
		"timestamp":    strconv.FormatInt(time.Now().Unix(), 10),
		"notify_url":   callbackURL,
	}
	form := url.Values{}
	for key, value := range signedParams {
		form.Set(key, value)
	}
	form.Set("sign", common.GenerateLanTuSignature(signedParams, config.secretKey))
	form.Set("time_expire", "5m")
	path := lanTuNativePath
	if client == "h5" {
		path = lanTuJumpH5Path
		form.Set("return_url", returnURL)
		form.Set("quit_url", returnURL)
	}

	payLink, payLinkKind, err := createLanTuOrder(c.Request.Context(), path, form)
	if err != nil {
		logger.LogWarn(c.Request.Context(), fmt.Sprintf("Lantu checkout failed trade_no=%s", tradeNo))
		lanTuCheckoutError(c, "Failed to start payment")
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"message": "success",
		"data": gin.H{
			"pay_link":      payLink,
			"pay_link_kind": payLinkKind,
			"pay_money":     payMoneyText,
			"trade_no":      tradeNo,
			"client":        client,
		},
	})
}

func lanTuCheckoutError(c *gin.Context, message string) {
	c.JSON(http.StatusOK, gin.H{"message": "error", "data": message})
}

func getLanTuMinTopUp() int64 {
	return getConfiguredMinTopUp(setting.LantuMinTopUp)
}

func createLanTuOrder(ctx context.Context, path string, form url.Values) (string, string, error) {
	var response lanTuAPIResponse
	if err := lanTuPostForm(ctx, path, form, &response); err != nil {
		return "", "", err
	}
	if response.Code != 0 {
		return "", "", errors.New("upstream rejected order")
	}

	if path == lanTuJumpH5Path {
		var payLink string
		if err := common.Unmarshal(response.Data, &payLink); err != nil || !validLanTuPayLink(payLink, false) {
			return "", "", errors.New("invalid upstream payment link")
		}
		return payLink, "url", nil
	}

	var data lanTuNativeData
	if err := common.Unmarshal(response.Data, &data); err != nil {
		return "", "", errors.New("invalid upstream payment response")
	}
	if validLanTuPayLink(data.QRCodeURL, false) {
		return data.QRCodeURL, "qr_image", nil
	}
	if validLanTuPayLink(data.CodeURL, true) {
		return data.CodeURL, "qr_text", nil
	}
	return "", "", errors.New("invalid upstream payment link")
}

func validLanTuPayLink(raw string, allowWeChat bool) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	if allowWeChat && parsed.Scheme == "weixin" {
		return true
	}
	return parsed.Scheme == "https" && parsed.Hostname() != "" && parsed.User == nil
}

func lanTuPostForm(ctx context.Context, path string, form url.Values, result any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, lanTuAPIBase+path, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := lanTuHTTPClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("upstream http status %d", response.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(response.Body, lanTuResponseBodyLimit+1))
	if err != nil {
		return err
	}
	if len(body) > lanTuResponseBodyLimit {
		return errors.New("upstream response too large")
	}
	if err := common.Unmarshal(body, result); err != nil {
		return errors.New("invalid upstream response")
	}
	return nil
}

func LanTuPayNotify(c *gin.Context) {
	result := "FAIL"
	if completeLanTuCallback(c) {
		result = "SUCCESS"
	}
	c.String(http.StatusOK, result)
}

func completeLanTuCallback(c *gin.Context) bool {
	config := getLanTuConfig()
	if config == nil {
		return false
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, lanTuResponseBodyLimit)
	if err := c.Request.ParseForm(); err != nil {
		return false
	}
	form := c.Request.PostForm
	signed := make(map[string]string, 7)
	for _, name := range []string{"code", "timestamp", "mch_id", "order_no", "out_trade_no", "pay_no", "total_fee"} {
		if len(form[name]) != 1 || form.Get(name) == "" || strings.ContainsAny(form.Get(name), "&=") {
			return false
		}
		signed[name] = form.Get(name)
	}
	if signed["code"] != "0" || signed["mch_id"] != config.mchID ||
		len(form["sign"]) != 1 || !common.VerifyLanTuSignature(signed, form.Get("sign"), config.secretKey) {
		return false
	}

	tradeNo := signed["out_trade_no"]
	LockOrder(tradeNo)
	defer UnlockOrder(tradeNo)
	topUp := model.GetTopUpByTradeNo(tradeNo)
	if topUp == nil || topUp.PaymentProvider != model.PaymentProviderLanTu ||
		!paymentMoneyMatches(topUp.Money, signed["total_fee"]) {
		return false
	}
	if topUp.Status == common.TopUpStatusSuccess {
		return topUp.ProviderPaymentId == "" || topUp.ProviderPaymentId == signed["pay_no"]
	}
	if topUp.Status != common.TopUpStatusPending || !reserveLanTuQuery(tradeNo, time.Now()) {
		return false
	}
	order, err := queryLanTuOrder(c.Request.Context(), config, topUp)
	if err != nil || order.PayStatus != 1 || order.PayNo != signed["pay_no"] {
		return false
	}
	if err := model.RechargeLanTu(tradeNo, order.PayNo, c.ClientIP()); err != nil {
		logger.LogWarn(c.Request.Context(), fmt.Sprintf("Lantu settlement failed trade_no=%s", tradeNo))
		return false
	}
	forgetLanTuQuery(tradeNo)
	return true
}

func GetLanTuOrderStatus(c *gin.Context) {
	tradeNo := c.Query("trade_no")
	userID := c.GetInt("id")
	topUp := model.GetTopUpByTradeNo(tradeNo)
	if topUp == nil || topUp.PaymentProvider != model.PaymentProviderLanTu || topUp.UserId != userID {
		lanTuCheckoutError(c, "Order not found")
		return
	}

	config := getLanTuConfig()
	if config != nil && topUp.Status == common.TopUpStatusPending && reserveLanTuQuery(tradeNo, time.Now()) {
		LockOrder(tradeNo)
		defer UnlockOrder(tradeNo)
		topUp = model.GetTopUpByTradeNo(tradeNo)
		if topUp == nil || topUp.PaymentProvider != model.PaymentProviderLanTu || topUp.UserId != userID {
			lanTuCheckoutError(c, "Order not found")
			return
		}
		if topUp.Status == common.TopUpStatusPending {
			order, err := queryLanTuOrder(c.Request.Context(), config, topUp)
			if err == nil && order.PayStatus == 1 {
				if err := model.RechargeLanTu(tradeNo, order.PayNo, c.ClientIP()); err == nil {
					topUp.Status = common.TopUpStatusSuccess
				}
			}
		}
		if topUp.Status != common.TopUpStatusPending {
			forgetLanTuQuery(tradeNo)
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"message": "success",
		"data":    gin.H{"trade_no": tradeNo, "status": topUp.Status},
	})
}

func queryLanTuOrder(ctx context.Context, config *lanTuConfig, topUp *model.TopUp) (*lanTuQueryData, error) {
	signedParams := map[string]string{
		"mch_id":       config.mchID,
		"out_trade_no": topUp.TradeNo,
		"timestamp":    strconv.FormatInt(time.Now().Unix(), 10),
	}
	form := url.Values{}
	for key, value := range signedParams {
		form.Set(key, value)
	}
	form.Set("sign", common.GenerateLanTuSignature(signedParams, config.secretKey))

	var response lanTuQueryResponse
	if err := lanTuPostForm(ctx, lanTuQueryPath, form, &response); err != nil {
		return nil, err
	}
	if response.Code != 0 || response.Data.MchID != config.mchID ||
		response.Data.OutTradeNo != topUp.TradeNo || !paymentMoneyMatches(topUp.Money, response.Data.TotalFee) ||
		(response.Data.PayStatus != 0 && response.Data.PayStatus != 1) ||
		(response.Data.PayStatus == 1 && (response.Data.PayNo == "" || len(response.Data.PayNo) > 64)) {
		return nil, errors.New("upstream order verification failed")
	}
	return &response.Data, nil
}

func reserveLanTuQuery(tradeNo string, now time.Time) bool {
	lanTuQueryMu.Lock()
	defer lanTuQueryMu.Unlock()
	for order, lastQuery := range lanTuLastQuery {
		if !now.Before(lastQuery.Add(lanTuQueryInterval)) {
			delete(lanTuLastQuery, order)
		}
	}
	if _, reserved := lanTuLastQuery[tradeNo]; reserved {
		return false
	}
	lanTuLastQuery[tradeNo] = now
	return true
}

func forgetLanTuQuery(tradeNo string) {
	lanTuQueryMu.Lock()
	delete(lanTuLastQuery, tradeNo)
	lanTuQueryMu.Unlock()
}
