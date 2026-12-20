package controller

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/go-fuego/fuego"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/require"
)

type registrationIPLock struct {
	Bucket string `gorm:"primaryKey;size:2"`
}

func TestEmailLinkOption(t *testing.T) {
	db := setupManageUserTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Option{}, &model.SystemTask{}))
	options, enabled := common.OptionMap, common.EmailLinkLoginEnabled
	t.Cleanup(func() { common.OptionMap, common.EmailLinkLoginEnabled = options, enabled })
	common.OptionMap = map[string]string{}
	for _, value := range []string{"true", "false"} {
		require.NoError(t, model.UpdateOption("EmailLinkLoginEnabled", value))
		status, err := GetStatus(fuego.NewMockContext[any, any](nil, nil))
		require.NoError(t, err)
		require.Equal(t, value == "true", status.Data.EmailLinkLogin)
		data, err := common.Marshal(status.Data)
		require.NoError(t, err)
		require.True(t, bytes.Contains(data, []byte(`"email_link_login":`+value)))
	}
}

func TestEmailLinkLogin(t *testing.T) {
	db := setupManageUserTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.UserAttribution{}, &model.TermsAcceptance{}))
	previous, reg, base, quota, domain, alias := common.EmailLinkLoginEnabled, common.RegisterEnabled, system_setting.FrontendAddress, common.QuotaForNewUser, common.EmailDomainRestrictionEnabled, common.EmailAliasRestrictionEnabled
	t.Cleanup(func() {
		common.EmailLinkLoginEnabled, common.RegisterEnabled, system_setting.FrontendAddress, common.QuotaForNewUser, common.EmailDomainRestrictionEnabled, common.EmailAliasRestrictionEnabled = previous, reg, base, quota, domain, alias
	})
	common.EmailLinkLoginEnabled, common.RegisterEnabled, system_setting.FrontendAddress, common.QuotaForNewUser, common.EmailDomainRestrictionEnabled, common.EmailAliasRestrictionEnabled = true, true, "https://example.com", 250000, false, false
	options := common.OptionMap
	common.OptionMap = map[string]string{"RegisterIPMaxAccounts": "0"}
	t.Cleanup(func() { common.OptionMap = options })
	middleware.EmailRecipientRateLimit()
	var mail string
	engine := gin.New()
	engine.RemoteIPHeaders = middleware.ClientIPHeaders()
	requestedIP, _, err := net.SplitHostPort(httptest.NewRequest(http.MethodPost, "/", nil).RemoteAddr)
	require.NoError(t, err)
	engine.POST("/start", func(c *gin.Context) { startEmailLink(c, func(_, _, html string) error { mail = html; return nil }) })
	engine.POST("/verify", VerifyEmailLink)
	type response struct {
		Success bool
		Error   struct{ Code string }
		Data    dto.RegisterData
	}
	post := func(path string, body any) response {
		t.Helper()
		data, err := common.Marshal(body)
		require.NoError(t, err)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		if path == "/start" {
			req.RemoteAddr = net.JoinHostPort(net.IPv6loopback.String(), "1")
			req.Header.Set(engine.RemoteIPHeaders[0], requestedIP)
		}
		engine.ServeHTTP(rec, req)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, WaitForAccountEmails(ctx))
		require.Equal(t, http.StatusOK, rec.Code)
		var out response
		require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &out))
		if out.Data.AccessToken == "" {
			require.Empty(t, rec.Result().Cookies())
		} else {
			require.NotZero(t, len(rec.Result().Cookies()))
		}
		return out
	}
	address := func() string { return strings.ToLower(common.GetRandomString(12)) + "@example.com" }
	notice := model.TermsShown{Version: "2026-01-02", Locale: "en", Text: "By signing up you accept the terms."}
	start := func(email string, delivered bool) dto.EmailLinkVerifyRequest {
		t.Helper()
		mail = ""
		res := post("/start", gin.H{
			"email": email, "locale": "zh-CN",
			"terms_version": notice.Version, "terms_locale": notice.Locale, "terms_text": notice.Text,
			"attribution": &dto.AttributionPayload{First: &dto.AttributionTouch{UTMSource: "sample"}},
		})
		require.True(t, res.Success)
		require.Len(t, res.Data.FlowToken, 43)
		require.InDelta(t, time.Now().Add(15*time.Minute).Unix(), res.Data.ExpiresAt, 5)
		require.Equal(t, delivered, mail != "")
		proof := dto.EmailLinkVerifyRequest{FlowToken: res.Data.FlowToken}
		if delivered {
			link := regexp.MustCompile(`/zh-CN/auth/email-link#l=([\w-]{43})"`).FindStringSubmatch(mail)
			code := regexp.MustCompile(`>([0-9]{6})<`).FindStringSubmatch(mail)
			require.Len(t, link, 2)
			require.Len(t, code, 2)
			proof.LinkSecret, proof.Code = link[1], code[1]
			flow, err := model.GetAuthFlow(proof.FlowToken, model.AuthFlowMatch{Purpose: model.AuthFlowPurposeEmailLink})
			require.NoError(t, err)
			require.False(t, strings.Contains(mail, proof.FlowToken) || strings.Contains(flow.Payload, proof.LinkSecret))
		}
		return proof
	}
	viaCode := func(p dto.EmailLinkVerifyRequest) dto.EmailLinkVerifyRequest { p.LinkSecret = ""; return p }
	viaLink := func(p dto.EmailLinkVerifyRequest) dto.EmailLinkVerifyRequest { p.Code = ""; return p }
	verify := func(p dto.EmailLinkVerifyRequest) response { return post("/verify", p) }
	checkSession := func(res response) int {
		t.Helper()
		require.True(t, res.Success)
		id, err := service.ParseAccessToken(res.Data.AccessToken)
		require.NoError(t, err)
		_, _, err = service.ValidateLoginSession(id)
		require.NoError(t, err)
		return id.UserID
	}
	email := address()
	common.EmailLinkLoginEnabled = false
	require.Equal(t, "email_link_disabled", post("/start", dto.EmailLinkRequest{Email: email}).Error.Code)
	require.Equal(t, "email_link_disabled", verify(dto.EmailLinkVerifyRequest{}).Error.Code)
	common.EmailLinkLoginEnabled = true
	first := start(email, true)
	require.Contains(t, mail, "$0.50")
	var count int64
	require.NoError(t, db.Model(&model.User{}).Count(&count).Error)
	require.Zero(t, count)
	missing := viaLink(first)
	missing.FlowToken = ""
	require.Equal(t, "email_link_invalid", verify(missing).Error.Code)
	require.Equal(t, "email_link_invalid", verify(first).Error.Code)
	require.NoError(t, db.Model(&model.TermsAcceptance{}).Count(&count).Error)
	require.Zero(t, count)
	id := checkSession(verify(viaLink(first)))
	checkTerms := func(uid int) {
		t.Helper()
		row, err := model.LatestTermsAcceptance(uid)
		require.NoError(t, err)
		require.NotNil(t, row)
		require.Equal(t, model.TermsSourceRegister, row.Source)
		require.Equal(t, notice, model.TermsShown{Version: row.Version, Locale: row.Locale, Text: row.Text})
	}
	checkTerms(id)
	require.Equal(t, "email_link_invalid", verify(viaLink(first)).Error.Code)
	require.Equal(t, "email_link_invalid", verify(viaCode(first)).Error.Code)
	var user model.User
	require.NoError(t, db.First(&user, id).Error)
	require.Empty(t, user.Password)
	require.Equal(t, 250000, user.Quota)
	require.True(t, user.GetSetting().QuotaWarningEnabled)
	require.Equal(t, email, user.Email)
	require.Empty(t, user.RegisterIp)
	require.True(t, user.RegisterIpHash == common.RegisterIpHash(requestedIP))
	var attribution model.UserAttribution
	require.NoError(t, db.Where("user_id = ?", id).First(&attribution).Error)
	require.Equal(t, "sample", attribution.FirstUTMSource)
	require.Equal(t, "email_link", attribution.SignupMethod)
	common.RegisterEnabled = false
	second := start(email, true)
	require.NotContains(t, mail, "$0.50")
	require.Equal(t, id, checkSession(verify(viaCode(second))))
	require.Equal(t, "email_link_invalid", verify(viaCode(second)).Error.Code)
	require.NoError(t, db.Create(&model.TwoFA{UserId: id, IsEnabled: true, Secret: common.GetRandomString(32)}).Error)
	challenge := verify(viaLink(start(email, true)))
	require.True(t, challenge.Success && challenge.Data.RequireVerification)
	require.NotEmpty(t, challenge.Data.FlowToken)
	require.Empty(t, challenge.Data.AccessToken)
	payload, err := common.Marshal(dto.EmailLinkRequest{Email: email})
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/start?email=another", bytes.NewReader(payload)))
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	start(address(), false)
	for _, role := range []int{common.RoleAdminUser, common.RoleRootUser} {
		u := model.User{Email: address(), Username: common.GetRandomString(12), AffCode: common.GetRandomString(6), Role: role, Status: common.UserStatusEnabled}
		require.NoError(t, db.Create(&u).Error)
		start(u.Email, false)
	}
	common.RegisterEnabled = true
	unregistered := address()
	pending := start(unregistered, true)
	common.RegisterEnabled = false
	require.False(t, verify(viaCode(pending)).Success)
	require.NoError(t, db.Model(&model.User{}).Where("email = ?", unregistered).Count(&count).Error)
	require.Zero(t, count)
	common.RegisterEnabled = true
	require.False(t, verify(viaCode(pending)).Success)
	common.OptionMap["RegisterIPMaxAccounts"] = "1"
	require.NoError(t, db.AutoMigrate(&registrationIPLock{}))
	limited := address()
	require.Equal(t, "registration_ip_limit", verify(viaCode(start(limited, true))).Error.Code)
	require.NoError(t, db.Model(&model.User{}).Where("email = ?", limited).Count(&count).Error)
	require.Zero(t, count)
	repeated := address()
	old := start(repeated, true)
	newer := start(repeated, true)
	require.False(t, verify(viaLink(old)).Success)
	require.NoError(t, db.Model(&model.AuthFlow{}).Where("purpose = ?", model.AuthFlowPurposeEmailLink).Update("expires_at", time.Now().Add(-time.Minute)).Error)
	require.Equal(t, "email_link_expired", verify(viaCode(newer)).Error.Code)
	require.Equal(t, "email_link_expired", verify(viaLink(newer)).Error.Code)
	changed := address()
	candidate := model.User{Email: changed, Username: common.GetRandomString(12), AffCode: common.GetRandomString(6)}
	require.NoError(t, db.Create(&candidate).Error)
	promotion := start(changed, true)
	require.NoError(t, db.Model(&candidate).Update("role", common.RoleAdminUser).Error)
	require.False(t, verify(viaLink(promotion)).Success)
	wrong := start(address(), true)
	attempt := viaCode(wrong)
	attempt.Code = "000000"
	if attempt.Code == wrong.Code {
		attempt.Code = "111111"
	}
	for i := 1; i <= 4; i++ {
		require.Equal(t, "email_link_invalid", verify(attempt).Error.Code)
	}
	require.Equal(t, "email_link_code_attempts", verify(attempt).Error.Code)
	require.False(t, verify(viaLink(wrong)).Success)
	require.False(t, verify(viaCode(wrong)).Success)
	require.NoError(t, db.Model(&model.TermsAcceptance{}).Count(&count).Error)
	require.EqualValues(t, 1, count)
	common.OptionMap["RegisterIPMaxAccounts"] = "0"
	checkTerms(checkSession(verify(viaCode(start(address(), true)))))
	notice = model.TermsShown{}
	legacyID := checkSession(verify(viaLink(start(address(), true))))
	legacy, err := model.LatestTermsAcceptance(legacyID)
	require.NoError(t, err)
	require.Nil(t, legacy)
}

func TestEmailLinkConcurrentAttempts(t *testing.T) {
	db := setupManageUserTestDB(t)
	previous, reg := common.EmailLinkLoginEnabled, common.RegisterEnabled
	t.Cleanup(func() { common.EmailLinkLoginEnabled, common.RegisterEnabled = previous, reg })
	common.EmailLinkLoginEnabled, common.RegisterEnabled = true, true
	if db.Dialector.Name() == "sqlite" {
		pool, err := db.DB()
		require.NoError(t, err)
		pool.SetMaxOpenConns(1)
	}
	email := strings.ToLower(common.GetRandomString(10)) + "@example.com"
	token, _, err := model.StartEmailLink(email)
	require.NoError(t, err)
	link, _, _, err := service.PrepareEmailLink(token, dto.EmailLinkRequest{Email: email}, "", true)
	require.NoError(t, err)
	var wg sync.WaitGroup
	failures := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := service.CompleteEmailLink(dto.EmailLinkVerifyRequest{FlowToken: token, Code: "invalid"}, "", "")
			failures <- err
		}()
	}
	wg.Wait()
	close(failures)
	locked, wrong := 0, 0
	for err := range failures {
		if errors.Is(err, service.ErrEmailLinkAttempts) {
			locked++
		} else if errors.Is(err, model.ErrAuthFlowInvalid) {
			wrong++
		} else {
			require.ErrorIs(t, err, model.ErrAuthFlowConsumed)
		}
	}
	require.Equal(t, 1, locked)
	require.Equal(t, 4, wrong)
	_, err = service.CompleteEmailLink(dto.EmailLinkVerifyRequest{FlowToken: token, LinkSecret: link}, "", "")
	require.ErrorIs(t, err, model.ErrAuthFlowConsumed)
	// Racing both proofs may create only one session and one account.
	require.NoError(t, db.AutoMigrate(&model.UserAttribution{}))
	token, _, err = model.StartEmailLink(email)
	require.NoError(t, err)
	link, code, _, err := service.PrepareEmailLink(token, dto.EmailLinkRequest{Email: email}, "", true)
	require.NoError(t, err)
	results := make(chan error, 2)
	for _, proof := range []dto.EmailLinkVerifyRequest{{FlowToken: token, LinkSecret: link}, {FlowToken: token, Code: code}} {
		go func() { _, err := service.CompleteEmailLink(proof, "", ""); results <- err }()
	}
	a, b := <-results, <-results
	require.True(t, (a == nil && errors.Is(b, model.ErrAuthFlowConsumed)) || (b == nil && errors.Is(a, model.ErrAuthFlowConsumed)))
	var sessions int64
	require.NoError(t, db.Model(&model.UserSession{}).Count(&sessions).Error)
	require.Equal(t, int64(1), sessions)
	options := common.OptionMap
	common.OptionMap = map[string]string{"RegisterIPMaxAccounts": "1"}
	t.Cleanup(func() { common.OptionMap = options })
	require.NoError(t, db.AutoMigrate(&registrationIPLock{}))
	start := make(chan struct{})
	for range 2 {
		address := strings.ToLower(common.GetRandomString(12)) + "@example.com"
		tok, _, err := model.StartEmailLink(address)
		require.NoError(t, err)
		_, otp, _, err := service.PrepareEmailLink(tok, dto.EmailLinkRequest{Email: address}, common.RegisterIpHash("shared"), true)
		require.NoError(t, err)
		go func() {
			<-start
			_, err := service.CompleteEmailLink(dto.EmailLinkVerifyRequest{FlowToken: tok, Code: otp}, "", "")
			results <- err
		}()
	}
	close(start)
	a, b = <-results, <-results
	if a != nil {
		a, b = b, a
	}
	require.NoError(t, a)
	require.ErrorIs(t, b, model.ErrRegistrationIPLimit)
}

func TestEmailLinkCodeLimitAcrossFlows(t *testing.T) {
	for _, backend := range []string{"memory", "redis", "failover"} {
		t.Run(backend, func(t *testing.T) {
			db := setupManageUserTestDB(t)
			previous := common.EmailLinkLoginEnabled
			common.EmailLinkLoginEnabled = true
			t.Cleanup(func() { common.EmailLinkLoginEnabled = previous })
			var clock *miniredis.Miniredis
			if backend != "memory" {
				clock = miniredis.RunT(t)
				old := common.RDB
				client := redis.NewClient(&redis.Options{Addr: clock.Addr()})
				common.RedisEnabled, common.RDB = true, client
				t.Cleanup(func() { common.RDB = old; _ = client.Close() })
			}
			account := func() string {
				email := strings.ToLower(common.GetRandomString(12)) + "@example.com"
				user := model.User{Username: common.GetRandomString(12), Email: email, AffCode: common.GetRandomString(6), Role: common.RoleCommonUser, Status: common.UserStatusEnabled}
				require.NoError(t, db.Create(&user).Error)
				return email
			}
			start := func(email string) dto.EmailLinkVerifyRequest {
				token, _, err := model.StartEmailLink(email)
				require.NoError(t, err)
				link, code, _, err := service.PrepareEmailLink(token, dto.EmailLinkRequest{Email: email}, "", false)
				require.NoError(t, err)
				return dto.EmailLinkVerifyRequest{FlowToken: token, LinkSecret: link, Code: code}
			}
			verify := func(p dto.EmailLinkVerifyRequest, code string) error {
				if code != "" {
					p.LinkSecret = ""
				}
				p.Code = code
				_, err := service.CompleteEmailLink(p, "", "")
				return err
			}
			email := account()
			success := start(email)
			require.NoError(t, verify(success, success.Code))
			for i, n := range []int{4, 4, 2} {
				if backend == "failover" {
					common.RedisEnabled = i != 1
				}
				p := start(email)
				bad := "000000"
				if p.Code == bad {
					bad = "111111"
				}
				for range n {
					require.ErrorIs(t, verify(p, bad), model.ErrAuthFlowInvalid)
				}
				if n == 2 {
					require.ErrorIs(t, verify(p, p.Code), service.ErrEmailLinkAttempts)
					require.NoError(t, verify(p, ""))
				}
				if clock != nil {
					clock.FastForward(10 * time.Minute)
				}
			}
			fresh := start(email)
			fresh.LinkSecret = ""
			payload, err := common.Marshal(fresh)
			require.NoError(t, err)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/verify", bytes.NewReader(payload))
			VerifyEmailLink(c)
			require.Equal(t, http.StatusOK, rec.Code)
			require.True(t, strings.Contains(rec.Body.String(), `"code":"email_link_code_attempts"`))
			other := start(account())
			require.NoError(t, verify(other, other.Code))
			if backend == "failover" {
				common.RedisEnabled = false
				require.ErrorIs(t, verify(fresh, fresh.Code), service.ErrEmailLinkAttempts)
			}
			if backend == "redis" {
				clock.FastForward(29 * time.Minute)
				require.ErrorIs(t, verify(fresh, fresh.Code), service.ErrEmailLinkAttempts)
				clock.FastForward(time.Minute)
				after := start(email)
				require.NoError(t, verify(after, after.Code))
			}
		})
	}
}

func TestStatusSignupRewards(t *testing.T) {
	enabled := common.ReferralCommissionEnabled
	t.Cleanup(func() { common.ReferralCommissionEnabled = enabled })
	common.ReferralCommissionEnabled = true
	a, b, c, d := common.QuotaForNewUser, common.QuotaForInvitee, common.QuotaForInviter, common.ReferralCommissionPercent
	t.Cleanup(func() {
		common.QuotaForNewUser, common.QuotaForInvitee, common.QuotaForInviter, common.ReferralCommissionPercent = a, b, c, d
	})
	common.QuotaForNewUser, common.QuotaForInvitee, common.QuotaForInviter, common.ReferralCommissionPercent = 110, 0, 330, 12.5
	status, err := GetStatus(fuego.NewMockContext[any, any](nil, nil))
	require.NoError(t, err)
	data, err := common.Marshal(status.Data)
	require.NoError(t, err)
	for _, want := range []string{`"quota_for_new_user":110`, `"quota_for_invitee":0`, `"quota_for_inviter":330`, `"referral_commission_percent":12.5`} {
		require.Contains(t, string(data), want)
	}
}
