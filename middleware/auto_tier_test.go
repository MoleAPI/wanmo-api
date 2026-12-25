package middleware

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"net/http/httptest"
	"testing"
)

func TestAutoTierIsolation(t *testing.T) {
	tiers, err := common.Marshal(ratio_setting.GetGroupTiersCopy())
	require.NoError(t, err)
	prices := ratio_setting.GroupRatio2JSONString()
	usable := setting.UserUsableGroups2JSONString()
	t.Cleanup(func() {
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(usable))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(prices))
		require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{ratio_setting.GroupTierOptionKey: string(tiers)}))
	})
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{ratio_setting.GroupTierOptionKey: `{"auto-free":{"tier":"free","public":true},"auto-economy":{"tier":"relay","public":true},"auto-standard":{"tier":"discount","public":true},"auto-official":{"tier":"default","public":true}}`}))
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"auto-free":"Free","auto-economy":"Economy","auto-standard":"Standard","auto-official":"Official"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"auto-free":0,"auto-economy":0.2,"auto-standard":0.8,"auto-official":1}`))
	for _, group := range []string{"auto-free", "auto-economy", "auto-standard", "auto-official"} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
		c.Set(autoTierPin, group)
		common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
		common.SetContextKey(c, constant.ContextKeyTokenGroup, group)
		common.SetContextKey(c, constant.ContextKeyUsingGroup, group)
		ch := &model.Channel{Status: common.ChannelStatusEnabled, Group: group}
		name := "demo"
		if group == "auto-free" {
			require.False(t, acceptsAutoTier(c, ch, name))
			name += ":free"
		}
		require.True(t, acceptsAutoTier(c, ch, name), group)
		ch.Status = 2
		require.False(t, acceptsAutoTier(c, ch, name))
		backup := &model.Channel{Id: 2, Status: common.ChannelStatusEnabled, Group: group}
		require.True(t, acceptsAutoTier(c, backup, name))
		backup.Group = "other"
		require.NotNil(t, SetupContextForSelectedChannel(c, backup, name))
		backup.Group = group
		c.Set("auto_group", "other")
		require.False(t, acceptsAutoTier(c, backup, name))
		c.Request.Header.Set("X-Group", "other")
		Distribute()(c)
		require.Equal(t, 403, c.Writer.Status())
	}
}
