package service

import (
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAutoGroupFailoverMaxRatioDefaultAndOptionOverride(t *testing.T) {
	assert.Equal(t, float64(3), common.AutoGroupFailoverMaxRatio)

	db := setupChannelSelectAutoGroupsTest(t)
	require.NoError(t, db.AutoMigrate(&model.Option{}, &model.SystemTask{}))
	savedMaxRatio := common.AutoGroupFailoverMaxRatio
	common.OptionMapRWMutex.Lock()
	savedOptionMap := common.OptionMap
	common.OptionMap = map[string]string{}
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		common.AutoGroupFailoverMaxRatio = savedMaxRatio
		common.OptionMapRWMutex.Lock()
		common.OptionMap = savedOptionMap
		common.OptionMapRWMutex.Unlock()
	})

	require.NoError(t, model.UpdateOption("AutoGroupFailoverMaxRatio", "0"))
	assert.Equal(t, float64(0), common.AutoGroupFailoverMaxRatio)

	require.NoError(t, model.UpdateOption("AutoGroupFailoverMaxRatio", "4.5"))
	assert.Equal(t, 4.5, common.AutoGroupFailoverMaxRatio)

	// Invalid / non-finite / negative values must not overwrite the active cap.
	for _, invalid := range []string{"-1", "NaN", "+Inf", "not-a-number"} {
		require.NoError(t, model.UpdateOption("AutoGroupFailoverMaxRatio", invalid))
		assert.Equal(t, 4.5, common.AutoGroupFailoverMaxRatio, "value=%s", invalid)
	}
}

func TestAutoGroupFailoverMaxRatioPaidAndFreeBoundaries(t *testing.T) {
	db := setupChannelSelectAutoGroupsTest(t)
	savedMaxRatio := common.AutoGroupFailoverMaxRatio
	t.Cleanup(func() {
		common.AutoGroupFailoverMaxRatio = savedMaxRatio
	})

	const modelName = "v6-lane-model"
	createChannelSelectAutoGroupsChannel(t, db, 3101, "s00-free-lane", modelName)
	createChannelSelectAutoGroupsChannel(t, db, 3102, "s00-free-backup", modelName)
	createChannelSelectAutoGroupsChannel(t, db, 3103, "s01-g1-lane", modelName)
	createChannelSelectAutoGroupsChannel(t, db, 3104, "s02-g1-lane", modelName)
	createChannelSelectAutoGroupsChannel(t, db, 3105, "s03-g1-lane", modelName)
	createChannelSelectAutoGroupsChannel(t, db, 3106, "s04-g1-lane", modelName)
	model.InitChannelCache()

	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{
		"s00-free-lane": "v6-lane-model via s00-free",
		"s00-free-backup": "v6-lane-model via s00-free-2",
		"s01-g1-lane": "v6-lane-model via s01-g1",
		"s02-g1-lane": "v6-lane-model via s02-g1",
		"s03-g1-lane": "v6-lane-model via s03-g1",
		"s04-g1-lane": "v6-lane-model via s04-g1"
	}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{
		"s00-free-lane": 0,
		"s00-free-backup": 0,
		"s01-g1-lane": 0.35,
		"s02-g1-lane": 0.50,
		"s03-g1-lane": 1.00,
		"s04-g1-lane": 1.20
	}`))

	gin.SetMode(gin.TestMode)

	t.Run("paid anchor allows <=3x and caps >3x", func(t *testing.T) {
		common.AutoGroupFailoverMaxRatio = 3
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["s01-g1-lane","s02-g1-lane","s03-g1-lane","s04-g1-lane"]`))

		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		common.SetContextKey(ctx, constant.ContextKeyUserGroup, "default")
		common.SetContextKey(ctx, constant.ContextKeyTokenCrossGroupRetry, true)

		retry := 0
		param := &RetryParam{Ctx: ctx, TokenGroup: "auto", ModelName: modelName, RequestPath: "/v1/chat/completions", Retry: &retry}

		ch, grp, err := CacheGetRandomSatisfiedChannel(param)
		require.NoError(t, err)
		require.NotNil(t, ch)
		assert.Equal(t, "s01-g1-lane", grp)

		// 0.50 <= 0.35*3 (1.05): allowed
		param.IncreaseRetry()
		ch, grp, err = CacheGetRandomSatisfiedChannel(param, map[int]bool{3103: true})
		require.NoError(t, err)
		require.NotNil(t, ch)
		assert.Equal(t, "s02-g1-lane", grp)

		// 1.00 <= 0.35*3 (1.05): allowed
		param.IncreaseRetry()
		ch, grp, err = CacheGetRandomSatisfiedChannel(param, map[int]bool{3103: true, 3104: true})
		require.NoError(t, err)
		require.NotNil(t, ch)
		assert.Equal(t, "s03-g1-lane", grp)

		// 1.20 > 0.35*3 (1.05): blocked with price-capped marker
		param.IncreaseRetry()
		ch, _, err = CacheGetRandomSatisfiedChannel(param, map[int]bool{3103: true, 3104: true, 3105: true})
		require.NoError(t, err)
		assert.Nil(t, ch)
		assert.True(t, common.GetContextKeyBool(ctx, constant.ContextKeyAutoGroupPriceCapped))
	})

	t.Run("free 0-ratio anchor allows free sibling and blocks silent failover to paid lane", func(t *testing.T) {
		common.AutoGroupFailoverMaxRatio = 3
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["s00-free-lane","s00-free-backup","s01-g1-lane","s04-g1-lane"]`))

		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		common.SetContextKey(ctx, constant.ContextKeyUserGroup, "default")
		common.SetContextKey(ctx, constant.ContextKeyTokenCrossGroupRetry, true)

		retry := 0
		param := &RetryParam{Ctx: ctx, TokenGroup: "auto", ModelName: modelName, RequestPath: "/v1/chat/completions", Retry: &retry}

		first, _, err := CacheGetRandomSatisfiedChannel(param)
		require.NoError(t, err)
		require.NotNil(t, first)
		assert.Contains(t, []int{3101, 3102}, first.Id)

		// Second draw must still allow the sibling 0-ratio free lane.
		param.IncreaseRetry()
		second, _, err := CacheGetRandomSatisfiedChannel(param, map[int]bool{first.Id: true})
		require.NoError(t, err)
		require.NotNil(t, second)
		assert.Contains(t, []int{3101, 3102}, second.Id)
		assert.NotEqual(t, first.Id, second.Id)
		assert.False(t, common.GetContextKeyBool(ctx, constant.ContextKeyAutoGroupPriceCapped))

		// Once all free lanes fail, failing over to any paid lane (0.35 or 1.20) must be blocked.
		param.IncreaseRetry()
		third, _, err := CacheGetRandomSatisfiedChannel(param, map[int]bool{3101: true, 3102: true})
		require.NoError(t, err)
		assert.Nil(t, third)
		assert.True(t, common.GetContextKeyBool(ctx, constant.ContextKeyAutoGroupPriceCapped))
	})

	t.Run("cap disabled when AutoGroupFailoverMaxRatio is 0", func(t *testing.T) {
		common.AutoGroupFailoverMaxRatio = 0
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["s00-free-lane","s04-g1-lane"]`))

		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		common.SetContextKey(ctx, constant.ContextKeyUserGroup, "default")
		common.SetContextKey(ctx, constant.ContextKeyTokenCrossGroupRetry, true)

		retry := 0
		param := &RetryParam{Ctx: ctx, TokenGroup: "auto", ModelName: modelName, RequestPath: "/v1/chat/completions", Retry: &retry}

		first, grp, err := CacheGetRandomSatisfiedChannel(param)
		require.NoError(t, err)
		require.NotNil(t, first)
		assert.Equal(t, "s00-free-lane", grp)

		param.IncreaseRetry()
		second, grp, err := CacheGetRandomSatisfiedChannel(param, map[int]bool{3101: true})
		require.NoError(t, err)
		require.NotNil(t, second)
		assert.Equal(t, "s04-g1-lane", grp)
		assert.False(t, common.GetContextKeyBool(ctx, constant.ContextKeyAutoGroupPriceCapped))
	})
}
