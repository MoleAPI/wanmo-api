package controller

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
)

func emailLinkError(c *gin.Context, code, message string) {
	common.ApiErrorStatus(c, http.StatusOK, common.NewMessage(message), gin.H{"error": gin.H{"code": code}})
}

func StartEmailLink(c *gin.Context) {
	startEmailLink(c, common.SendEmail)
}

func startEmailLink(c *gin.Context, send func(string, string, string) error) {
	if !service.EmailLinkEnabled() {
		emailLinkError(c, "email_link_disabled", "Email link login is disabled.")
		return
	}
	var req dto.EmailLinkRequest
	if common.DecodeJsonBody(c.Request.Body, &req) != nil || len(req.Locale) > 35 || len(req.AffCode) > 64 {
		emailLinkError(c, "email_link_invalid", "Invalid parameters")
		return
	}
	email, err := service.ValidateAccountEmail(req.Email)
	if err != nil {
		emailLinkError(c, "email_link_invalid", "Invalid email address.")
		return
	}
	req.Email = email
	middleware.CheckEmailRecipientRateLimit(c, email)
	if c.IsAborted() {
		return
	}
	common.OptionMapRWMutex.RLock()
	base := strings.TrimRight(strings.TrimSpace(system_setting.FrontendAddress), "/")
	allowSignup := common.RegisterEnabled
	common.OptionMapRWMutex.RUnlock()
	origin, err := url.Parse(base)
	if err != nil || origin.Scheme != "https" || origin.Hostname() == "" || origin.User != nil || origin.RawQuery != "" || origin.Fragment != "" || origin.Path != "" {
		emailLinkError(c, "email_link_disabled", "Email link login is disabled.")
		return
	}
	ip := publicClientIp(c)
	allowSignup = allowSignup && !service.RegistrationNetworkFlagged(ip)
	ipHash := common.RegisterIpHash(ip)
	token, flow, err := model.StartEmailLink(email)
	if err != nil {
		common.ApiErrorMsg(c, "Please try again later.")
		return
	}
	queued, _ := dispatchAccountEmail(c, email, func(address, _, _ string) {
		secret, code, signup, err := service.PrepareEmailLink(token, req, ipHash, allowSignup)
		if err != nil {
			return
		}
		subject, html := emailLinkMail(req.Locale, base, secret, code, signup)
		if html == "" || send(subject, address, html) != nil {
			common.SysLog("Could not send login email")
		}
	})
	if !queued.Success {
		common.ApiErrorMsg(c, "Please try again later.")
		return
	}
	common.ApiSuccess(c, gin.H{"flow_token": token, "expires_at": flow.ExpiresAt.Unix()})
}

func VerifyEmailLink(c *gin.Context) {
	if !service.EmailLinkEnabled() {
		emailLinkError(c, "email_link_disabled", "Email link login is disabled.")
		return
	}
	var req dto.EmailLinkVerifyRequest
	if common.DecodeJsonBody(c.Request.Body, &req) != nil || len(req.FlowToken) != 43 || len(req.LinkSecret) > 128 || len(req.Code) > 64 {
		emailLinkError(c, "email_link_invalid", "Invalid login link or verification code.")
		return
	}
	result, err := service.CompleteEmailLink(req, c.ClientIP(), c.Request.UserAgent())
	switch {
	case errors.Is(err, model.ErrRegistrationIPLimit):
		c.JSON(http.StatusOK, registrationIPLimitResponse())
	case errors.Is(err, model.ErrAuthFlowExpired):
		emailLinkError(c, "email_link_expired", "Login email expired. Request a new one.")
	case errors.Is(err, service.ErrEmailLinkAttempts):
		emailLinkError(c, "email_link_code_attempts", service.ErrEmailLinkAttempts.Error())
	case errors.Is(err, model.ErrUserSessionLimit), errors.Is(err, model.ErrUserSessionIssuanceLimit):
		writeAuthSessionError(c, err)
	case err != nil:
		emailLinkError(c, "email_link_invalid", "Invalid login link or verification code.")
	case result.Challenge != nil:
		setAuthNoStore(c)
		common.ApiSuccess(c, result.Challenge)
	default:
		writeLoginResponse(c, &result.User, result.Bundle)
	}
}
