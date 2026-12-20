package service

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	relaytypes "github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/require"
)

func TestWalletRejectionLanguage(t *testing.T) {
	u := setupAuthSessionTestDB(t)
	old := system_setting.FrontendAddress
	t.Cleanup(func() { system_setting.FrontendAddress = old })
	system_setting.FrontendAddress = "https://example.com/"
	info := &relaycommon.RelayInfo{UserId: u.Id, UsingGroup: "default", UserSetting: types.UserSetting{BillingPreference: "wallet_only"}}
	for _, tc := range []struct {
		header, want string
		balance      int
	}{
		{"", "Insufficient balance", 0}, {"en", "Insufficient balance", 1}, {"zh-CN,en;q=0.8", "余额不足", 0}, {"zh-TW", "餘額不足", 1}, {"fr", "Insufficient balance", 1},
	} {
		require.NoError(t, model.DB.Model(u).Update("quota", tc.balance).Error)
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "https://other.example.com/v1/chat/completions", nil)
		c.Request.Header.Set("Accept-Language", tc.header)
		apiErr := PreConsumeBilling(c, 2, info)
		require.NotNil(t, apiErr)
		require.Equal(t, http.StatusForbidden, apiErr.StatusCode)
		require.Equal(t, relaytypes.ErrorCodeInsufficientUserQuota, apiErr.GetErrorCode())
		require.False(t, SetPublicUpstreamError(apiErr))
		msg := apiErr.ToOpenAIError().Message
		require.Equal(t, msg, apiErr.ToClaudeError().Message)
		require.Equal(t, relaytypes.ErrorCodeInsufficientUserQuota, apiErr.ToOpenAIError().Code)
		require.Contains(t, msg, tc.want)
		require.Contains(t, msg, "https://example.com/billing")
		require.NotContains(t, msg, "other.example.com")
		balance, err := model.GetUserQuota(u.Id, true)
		require.NoError(t, err)
		require.Equal(t, tc.balance, balance)
		require.Nil(t, info.Billing)
	}
}

func TestWalletRejectionNotice(t *testing.T) {
	old, redisOn, db := common.QuotaRemindEnabled, common.RedisEnabled, common.RDB
	t.Cleanup(func() { common.QuotaRemindEnabled, common.RedisEnabled, common.RDB = old, redisOn, db })
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { client.Close() })
	common.RedisEnabled, common.RDB = true, client
	common.QuotaRemindEnabled = true
	settings := types.UserSetting{QuotaWarningEnabled: true}
	require.False(t, thresholdNotifyEnabled(settings))
	const link = "https://example.com/billing"
	const address = "reader@example.com"
	calls := 0
	send := func(id int, email string, s types.UserSetting, n dto.Notify) error {
		calls++
		require.Equal(t, address, s.NotificationEmail)
		require.Equal(t, dto.NotifyTypeQuotaExceed, n.Type)
		require.Contains(t, n.Content, "not sent")
		require.Contains(t, n.Content, link)
		return nil
	}
	attempt := func(id int) { require.NoError(t, sendWalletRejection(id, address, settings, "en", link, send)) }
	attempt(1)
	attempt(1)
	require.Equal(t, 1, calls)
	require.Empty(t, settings.NotificationEmail)
	server.FastForward(24*time.Hour - time.Second)
	attempt(1)
	require.Equal(t, 1, calls)
	server.FastForward(time.Second)
	attempt(1)
	require.Equal(t, 2, calls)
	settings.NotifyType = types.NotifyTypeEmail
	require.True(t, thresholdNotifyEnabled(settings))
	settings.QuotaWarningEnabled = false
	attempt(2)
	settings.QuotaWarningEnabled = true
	common.QuotaRemindEnabled = false
	attempt(3)
	require.Equal(t, 2, calls)
	common.QuotaRemindEnabled = true
	for _, shared := range []bool{true, false} {
		common.RedisEnabled = shared
		var sent atomic.Int32
		var wg sync.WaitGroup
		id := int(time.Now().UnixNano())
		for range 16 {
			wg.Go(func() {
				err := sendWalletRejection(id, address, settings, "en", link, func(int, string, types.UserSetting, dto.Notify) error { sent.Add(1); return nil })
				if err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		require.EqualValues(t, 1, sent.Load())
	}
}
