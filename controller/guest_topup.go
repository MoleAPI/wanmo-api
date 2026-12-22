package controller

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
)

func guestTopUpEnabled() bool {
	common.OptionMapRWMutex.RLock()
	enabled := common.RegisterEnabled && common.EmailLinkLoginEnabled
	common.OptionMapRWMutex.RUnlock()
	return enabled && isStripeTopUpEnabled()
}

type guestPayRequest struct {
	dto.StripePayRequest
	dto.EmailLinkRequest
	Embedded bool `json:"embedded"`
}

func RequestGuestStripePay(c *gin.Context) {
	setAuthNoStore(c)
	var req guestPayRequest
	if guestTopUpEnabled() && c.ContentType() == "application/json" && common.DecodeJsonBody(c.Request.Body, &req) == nil {
		if data := createGuestCheckout(c, req); data != nil {
			common.ApiSuccess(c, data)
			return
		}
	}
	common.ApiErrorMsg(c, "Unable to start checkout. Check your details or sign in.")
}

func createGuestCheckout(c *gin.Context, req guestPayRequest) gin.H {
	if req.PaymentMethod != PaymentMethodStripe || len(req.Locale) > 35 || len(req.AffCode) > 64 ||
		(req.SuccessURL != "" && common.ValidateRedirectURL(req.SuccessURL) != nil) ||
		(req.CancelURL != "" && common.ValidateRedirectURL(req.CancelURL) != nil) {
		return nil
	}
	if req.Embedded && !(strings.HasPrefix(setting.StripeApiSecret, "rk_test_") || strings.HasPrefix(setting.StripeApiSecret, "sk_test_")) {
		return nil
	}
	credit, err := stripeTopUpCredit(req.Amount)
	if err != nil {
		return nil
	}
	if _, err := validateTopUpQuota(req.Amount); err != nil {
		return nil
	}
	email, err := service.ValidateAccountEmail(req.Email)
	if err != nil {
		return nil
	}
	req.Email = email
	ip := publicClientIp(c)
	if service.RegistrationNetworkFlagged(ip) || model.CheckRegistrationIP(ip) != nil {
		return nil
	}
	guest := model.GuestTopUp{Email: email, Locale: req.Locale, IPHash: common.RegisterIpHash(ip)}
	capUSD := setting.CardTopUpNewAccountCapUSD
	group := "default"
	user, err := model.GetUniqueUserByEmail(email)
	switch {
	case err == nil:
		if user.Status != common.UserStatusEnabled {
			return nil
		}
		group = user.Group
		guest.TargetID = user.Id
		if user.CreatedAt > 0 && time.Now().Unix()-user.CreatedAt >= 86400 {
			capUSD = 0
		}
	case errors.Is(err, model.ErrEmailNotFound):
		if model.EnsureEmailAvailable(email, 0) != nil {
			return nil
		}
		payload, err := common.Marshal(model.NewEmailSignup(req.EmailLinkRequest, guest.IPHash))
		if err != nil {
			return nil
		}
		guest.Signup = string(payload)
	default:
		return nil
	}
	if capUSD > 0 && float64(credit) > capUSD {
		return nil
	}
	price, err := getStripeTopUpPrice(c.Request.Context())
	if err != nil {
		return nil
	}
	subtotal, err := stripeTopUpSubtotal(req.Amount, credit, group, price.Currency)
	if err != nil {
		return nil
	}
	var secret [32]byte
	rand.Read(secret[:])
	token := base64.RawURLEncoding.EncodeToString(secret[:])
	guest.ClaimHash = model.GuestClaimHash(token)
	guest.TradeNo = "ref_" + rand.Text()
	order := stripeTopUpOrder(0, guest.TradeNo, credit, price.Currency, subtotal)
	if err := guest.Reserve(order, capUSD); err != nil {
		return nil
	}
	checkout, err := startStripeCheckout(c, order, req.StripePayRequest, "", email, price, subtotal, req.Embedded)
	if err != nil {
		if err := model.UpdatePendingTopUpStatus(order.TradeNo, order.PaymentProvider, common.TopUpStatusFailed); err != nil {
			common.SysError("Could not release failed checkout")
		}
		return nil
	}
	bound := model.DB.Model(order).Where("status = ?", common.TopUpStatusPending).Update("checkout_id", checkout.ID)
	if bound.Error != nil || bound.RowsAffected != 1 {
		return nil
	}
	if req.Embedded {
		return gin.H{"trade_no": order.TradeNo, "client_secret": checkout.ClientSecret, "claim_token": token}
	}
	return gin.H{"trade_no": order.TradeNo, "pay_link": checkout.URL, "claim_token": token}
}

func ClaimGuestTopUp(c *gin.Context) {
	setAuthNoStore(c)
	var req struct {
		TradeNo    string `json:"trade_no"`
		ClaimToken string `json:"claim_token"`
		Cancel     bool   `json:"cancel"`
	}
	if c.ContentType() != "application/json" || common.DecodeJsonBody(c.Request.Body, &req) != nil {
		common.ApiSuccess(c, gin.H{"status": "login_required", "paid": false})
		return
	}
	var expire func(string) bool
	if req.Cancel {
		expire = func(id string) bool { return expireGuestStripeSession(c.Request.Context(), id) }
	}
	status, paid, login, err := service.ClaimGuestTopUp(req.TradeNo, req.ClaimToken, c.ClientIP(), c.Request.UserAgent(), expire)
	if err != nil {
		common.SysError("Guest checkout verification unavailable")
	}
	data := gin.H{}
	if login != nil {
		data = loginResponseData(c, &login.User, login.Bundle)
	}
	data["status"], data["paid"] = status, paid
	common.ApiSuccess(c, data)
}

var sendGuestTopUpEmail = func(email, locale string) {
	queued, _ := queueAccountEmail(email, locale, "", func(address, lang, _ string) {
		common.OptionMapRWMutex.RLock()
		base := strings.TrimRight(strings.TrimSpace(system_setting.FrontendAddress), "/")
		common.OptionMapRWMutex.RUnlock()
		origin, err := url.Parse(base)
		if err != nil || origin.Scheme != "https" || origin.Hostname() == "" || origin.User != nil || origin.RawQuery != "" || origin.Fragment != "" || origin.Path != "" {
			common.SysError("Guest checkout login address is unavailable")
			return
		}
		subject, html := guestTopUpMail(lang, base)
		if html == "" || common.SendEmail(subject, address, html) != nil {
			common.SysError("Could not send checkout confirmation")
		}
	})
	if !queued.Success {
		common.SysError("Could not queue checkout confirmation")
	}
}
