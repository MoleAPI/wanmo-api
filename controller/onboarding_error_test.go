package controller

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestOnboardingErrorCodes(t *testing.T) {
	require.NoError(t, i18n.Init())
	user, token := setupResponsesWSRequestTest(t)
	frontend := system_setting.FrontendAddress
	t.Cleanup(func() { system_setting.FrontendAddress = frontend })
	system_setting.FrontendAddress = "https://example.com/"
	oldPrice := ratio_setting.ModelPrice2JSONString()
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(oldPrice)) })
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"gpt-4o":0.001}`))
	db := model.DB
	require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.Ability{}, &model.Log{}))
	require.NoError(t, db.Model(user).Updates(map[string]any{"quota": 0, "setting": `{"billing_preference":"wallet_only"}`}).Error)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("unexpected upstream request")
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer upstream.Close()
	channel := model.Channel{Name: "sample", Key: common.GetRandomString(20), Type: constant.ChannelTypeOpenAI, Status: common.ChannelStatusEnabled, Models: "gpt-4o", Group: "default", BaseURL: &upstream.URL}
	require.NoError(t, db.Create(&channel).Error)
	ability := model.Ability{ChannelId: channel.Id, Model: "gpt-4o", Group: "default", Enabled: true}
	require.NoError(t, db.Create(&ability).Error)
	defer db.Where("channel_id = ?", channel.Id).Delete(&model.Ability{})
	defer db.Delete(&channel)
	r := gin.New()
	r.POST("/v1/chat/completions", middleware.TokenAuth(), middleware.Distribute(), func(c *gin.Context) { Relay(c, types.RelayFormatOpenAI) })
	r.GET("/api/user/self", middleware.UserAuth(), func(c *gin.Context) { t.Fatal("anonymous access") })
	r.POST("/api/user/register", middleware.TurnstileCheck(), fuegoWithBody(Register))
	check := func(method, path string, status int, code string) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hello"}]}`))
		req.Header.Set("Accept-Language", "en")
		req.Header.Set("Content-Type", "application/json")
		if strings.HasPrefix(path, "/v1/") {
			req.Header.Set("Authorization", "Bearer "+token.Key)
		}
		r.ServeHTTP(rec, req)
		var result struct {
			Error   struct{ Code, Type, Message string }
			Message string
		}
		require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &result))
		t.Log(rec.Code, result.Error.Code, result.Error.Type, result.Error.Message, result.Message)
		require.Equal(t, status, rec.Code)
		require.Equal(t, code, result.Error.Code)
		if code == "insufficient_user_quota" {
			require.Equal(t, "new_api_error", result.Error.Type)
			require.Contains(t, result.Error.Message, "Insufficient balance. Top up at https://example.com/billing")
		}
	}
	check("GET", "/api/user/self", 401, "AUTH_UNAUTHORIZED")
	reg, turn := common.RegisterEnabled, common.TurnstileCheckEnabled
	defer func() { common.RegisterEnabled, common.TurnstileCheckEnabled = reg, turn }()
	common.RegisterEnabled, common.TurnstileCheckEnabled = false, true
	check("POST", "/api/user/register", 200, "turnstile_failed")
	common.TurnstileCheckEnabled = false
	check("POST", "/api/user/register", 200, "registration_closed")
	for _, tc := range []struct {
		state, status int
		code          string
	}{
		{common.TokenStatusDisabled, 401, "token_disabled"},
		{common.TokenStatusExpired, 401, "token_expired"},
		{common.TokenStatusExhausted, 402, "token_quota_exhausted"},
		{common.TokenStatusEnabled, 403, "insufficient_user_quota"},
	} {
		require.NoError(t, db.Model(token).Update("status", tc.state).Error)
		check("POST", "/v1/chat/completions", tc.status, tc.code)
	}
}
