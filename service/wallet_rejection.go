package service

import (
	"errors"
	"html"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	relaytypes "github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
)

func walletRejection(c *gin.Context, info *relaycommon.RelayInfo, opts ...relaytypes.NewAPIErrorOptions) *relaytypes.NewAPIError {
	lang := i18n.LangEn
	if c != nil && c.Request != nil {
		if preferred := i18n.ParseAcceptLanguage(c.GetHeader("Accept-Language")); preferred != "" {
			lang = preferred
		}
	}
	key := i18n.MsgWalletRejected
	if c != nil && cameFromFreeFailover(c, info) {
		key = i18n.MsgFreeFallbackRejected
	}
	link := "/billing"
	common.OptionMapRWMutex.RLock()
	base, err := url.Parse(strings.TrimRight(strings.TrimSpace(system_setting.FrontendAddress), "/"))
	common.OptionMapRWMutex.RUnlock()
	if err == nil && base.Scheme == "https" && base.Hostname() != "" && !strings.EqualFold(base.Hostname(), "localhost") && common.ParseIP(base.Hostname()) == nil && base.User == nil && base.RawQuery == "" && base.Fragment == "" {
		link = base.JoinPath("billing").String()
	}
	message := i18n.Translate(lang, key, map[string]any{"Link": link})
	if info.UserSetting.QuotaWarningEnabled && info.UserId > 0 {
		id, email, settings := info.UserId, info.UserEmail, info.UserSetting
		gopool.Go(func() {
			if err := sendWalletRejection(id, email, settings, lang, link, NotifyUser); err != nil {
				common.SysError(common.LogText("failed to notify user %d of insufficient balance", id))
			}
		})
	}
	result := relaytypes.NewErrorWithStatusCode(errors.New(message), relaytypes.ErrorCodeInsufficientUserQuota, http.StatusForbidden, append(opts, relaytypes.ErrOptionWithSkipRetry())...)
	// The configured storefront link is public. Do not run it through upstream URL masking.
	result.SetPublicError(http.StatusForbidden, relaytypes.OpenAIError{Type: string(result.GetErrorType()), Code: result.GetErrorCode(), Message: message})
	return result
}

var walletRejectionLimit common.InMemoryRateLimiter

func sendWalletRejection(id int, email string, settings types.UserSetting, lang, link string, send func(int, string, types.UserSetting, dto.Notify) error) error {
	common.OptionMapRWMutex.RLock()
	enabled := common.QuotaRemindEnabled
	common.OptionMapRWMutex.RUnlock()
	if !enabled || !settings.QuotaWarningEnabled {
		return nil
	}
	if settings.NotifyType == "" || settings.NotifyType == types.NotifyTypeEmail {
		// Only this transactional notice may use the sign-in address.
		if settings.NotificationEmail == "" {
			settings.NotificationEmail = email
		}
		if settings.NotificationEmail == "" {
			return nil
		}
	}
	const window = 24 * time.Hour
	key := "quota_rejected:" + strconv.Itoa(id)
	if common.RedisEnabled {
		ok, err := common.RedisSetNX(key, "1", window)
		if err != nil || !ok {
			return err
		}
	} else {
		walletRejectionLimit.Init(window)
		if !walletRejectionLimit.Request(key, 1, int64(window/time.Second)) {
			return nil
		}
	}
	if settings.Language != "" {
		lang = settings.Language
	}
	title := i18n.Translate(lang, i18n.MsgWalletRejectedTitle)
	body := i18n.Translate(lang, i18n.MsgWalletRejectedBody)
	if settings.NotifyType == types.NotifyTypeBark || settings.NotifyType == types.NotifyTypeGotify {
		body += " " + link
	} else {
		safe := html.EscapeString(link)
		body += "<br><a href='" + safe + "'>" + safe + "</a>"
	}
	return send(id, email, settings, dto.NewNotify(dto.NotifyTypeQuotaExceed, title, body, []any{link}))
}
