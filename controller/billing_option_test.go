package controller

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	relaydto "github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/go-fuego/fuego"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLaneCacheTextUsageUsesRuntimePricesAndFinalRetryGroup(t *testing.T) {
	preserveLanePricingConfig(t)
	db := modelManagementDB(t, "sqlite", "")
	require.NoError(t, db.AutoMigrate(&model.Token{}, &model.Log{}))
	previousUsable, previousAuto := setting.UserUsableGroups2JSONString(), setting.AutoGroups2JsonString()
	previousLogs, previousBatch, previousUnit := common.LogConsumeEnabled, common.BatchUpdateEnabled, common.QuotaPerUnit
	common.LogConsumeEnabled, common.BatchUpdateEnabled, common.QuotaPerUnit = false, false, 500000
	t.Cleanup(func() {
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(previousUsable))
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(previousAuto))
		common.LogConsumeEnabled, common.BatchUpdateEnabled, common.QuotaPerUnit = previousLogs, previousBatch, previousUnit
	})
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"lane-first":"First","lane-final":"Final"}`))
	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["lane-first","lane-final"]`))
	channel := model.Channel{Name: "synthetic-cache-lane", Type: constant.ChannelTypeOpenAI, Key: "synthetic-channel-key", Models: "lane-text", Group: "lane-final", Status: common.ChannelStatusEnabled}
	require.NoError(t, db.Create(&channel).Error)
	require.NoError(t, channel.AddAbilities(db))
	for i, tc := range []struct {
		name                   string
		format                 types.RelayFormat
		semantic, cache, write string
		override               bool
		want                   int
	}{
		{"anthropic independent input", types.RelayFormatClaude, "anthropic", "0.1", "1.25", false, 1492},
		{"anthropic override on retry", types.RelayFormatClaude, "anthropic", "0.1", "1.25", true, 933},
		{"chat inclusive totals", types.RelayFormatOpenAI, "openai", "0.1", "1.25", false, 1572},
		{"responses inclusive totals", types.RelayFormatOpenAIResponses, "openai", "0.1", "1.25", false, 1572},
		{"responses override on retry", types.RelayFormatOpenAIResponses, "openai", "0.1", "1.25", true, 983},
		{"anthropic explicit free cache", types.RelayFormatClaude, "anthropic", "0", "0", false, 1040},
		{"chat explicit free cache", types.RelayFormatOpenAI, "openai", "0", "0", false, 1040},
		{"anthropic missing cache uses defaults", types.RelayFormatClaude, "anthropic", "", "", false, 1780},
		{"responses missing cache uses defaults", types.RelayFormatOpenAIResponses, "openai", "", "", false, 1860},
	} {
		t.Run(tc.name, func(t *testing.T) {
			overrides := "{}"
			if tc.override {
				overrides = `{"member":{"lane-final":0.25}}`
			}
			require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
				"group_ratio_setting.group_ratio": `{"lane-first":0.8,"lane-final":0.4}`, "group_ratio_setting.group_group_ratio": overrides,
				"billing_setting.billing_mode": "{}", "billing_setting.billing_expr": "{}",
			}))
			require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"lane-text":2}`))
			require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(`{"lane-text":3}`))
			cache, creation := "{}", "{}"
			if tc.cache != "" {
				cache = `{"lane-text":` + tc.cache + `}`
			}
			if tc.write != "" {
				creation = `{"lane-text":` + tc.write + `}`
			}
			require.NoError(t, ratio_setting.UpdateCacheRatioByJSONString(cache))
			require.NoError(t, ratio_setting.UpdateCreateCacheRatioByJSONString(creation))
			user := model.User{Username: fmt.Sprintf("synthetic-cache-user-%d", i), Group: "member", Quota: 1000000, AffCode: fmt.Sprintf("synthetic-cache-aff-%d", i)}
			require.NoError(t, db.Create(&user).Error)
			token := model.Token{UserId: user.Id, Key: fmt.Sprintf("synthetic-cache-token-%d", i), RemainQuota: 1000000}
			require.NoError(t, db.Create(&token).Error)
			ctx := newPinRetryContext()
			common.SetContextKey(ctx, constant.ContextKeyUserGroup, "member")
			common.SetContextKey(ctx, constant.ContextKeyTokenAutoGroups, []string{"lane-first", "lane-final"})
			common.SetContextKey(ctx, constant.ContextKeyTokenCrossGroupRetry, true)
			common.SetContextKey(ctx, constant.ContextKeyAutoGroup, "lane-first")
			info := &relaycommon.RelayInfo{UserId: user.Id, TokenId: token.Id, TokenKey: token.Key, UserGroup: "member", UsingGroup: "lane-first", TokenGroup: "auto", OriginModelName: "lane-text", RelayFormat: tc.format, StartTime: time.Now(), ChannelMeta: &relaycommon.ChannelMeta{}}
			price, err := helper.ModelPriceHelper(ctx, info, 1000, &types.TokenCountMeta{})
			require.NoError(t, err)
			require.False(t, price.UsePrice)
			require.Nil(t, info.TieredBillingSnapshot)
			assert.Equal(t, 2.0, price.ModelRatio)
			assert.Equal(t, 3.0, price.CompletionRatio)
			assert.Equal(t, 0.8, price.GroupRatioInfo.GroupRatio)
			assert.InDelta(t, price.CacheCreation5mRatio*1.6, price.CacheCreation1hRatio, 1e-12)
			assert.Equal(t, price.CacheCreationRatio*2, price.CacheCreation12hRatio)
			selected, retryErr := getChannel(ctx, info, &service.RetryParam{Ctx: ctx, TokenGroup: "auto", ModelName: "lane-text"})
			require.Nil(t, retryErr)
			require.NotNil(t, selected)
			defer service.ReleaseLane(selected)
			info.InitChannelMeta(ctx)
			assert.Equal(t, "lane-final", info.UsingGroup)
			wantGroup := 0.4
			if tc.override {
				wantGroup = 0.25
			}
			assert.Equal(t, wantGroup, info.PriceData.GroupRatioInfo.GroupRatio)
			assert.Equal(t, tc.override, info.PriceData.GroupRatioInfo.HasSpecialRatio)
			usage := &relaydto.Usage{PromptTokens: 1700, CompletionTokens: 100, TotalTokens: 1800, UsageSemantic: tc.semantic, PromptTokensDetails: relaydto.InputTokenDetails{CachedTokens: 400, CachedCreationTokens: 300}}
			if tc.semantic == "anthropic" {
				usage.PromptTokens, usage.TotalTokens = 1000, 1100
				usage.ClaudeCacheCreation5mTokens, usage.ClaudeCacheCreation1hTokens = 100, 200
			} else {
				usage.PromptTokensDetails.CacheWriteTokens = 300
				usage.PromptTokensDetails.CacheWriteTokensDetails = &relaydto.CacheWriteTokenDetails{TTL30mTokens: 100, TTL12hTokens: 200}
			}
			service.PostTextConsumeQuota(ctx, info, usage, nil)
			value, found := common.GetContextKey(ctx, constant.ContextKeyConsumeLog)
			require.True(t, found)
			consumed, ok := value.(*model.RecordConsumeLogParams)
			require.True(t, ok)
			assert.Equal(t, tc.want, consumed.Quota)
			assert.Equal(t, "lane-final", consumed.Group)
			require.NoError(t, db.First(&user, user.Id).Error)
			require.NoError(t, db.First(&token, token.Id).Error)
			assert.Equal(t, 1000000-tc.want, user.Quota)
			assert.Equal(t, 1000000-tc.want, token.RemainQuota)
		})
	}
}

func TestUpdateOptionRejectsInvalidTaskBillingExpressions(t *testing.T) {
	const pluginKey = "billing-save-probe"
	const modelName = "billing-save-model"
	source := `
export const meta = {
  apiVersion: 1, key: "billing-save-probe", name: "Billing Save Probe", version: "1.0.0", author: {name: "Test"},
  models: ["billing-save-model"], fetchMode: "per_task",
  usageSchema: {seconds: {type: "number", unit: "second"}}
};
export function buildSubmitRequest() { return {}; }
export function parseSubmitResponse() { return {}; }
export function buildQueryRequest() { return {}; }
export function parseTaskResult() { return {}; }
`
	_, err := jsplugin.DefaultRegistry.Register(source, jsplugin.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { jsplugin.DefaultRegistry.Unregister(pluginKey) })

	tests := []struct {
		name       string
		expression string
		errorText  string
	}{
		{
			name:       "invalid syntax",
			expression: `tier("base",`,
			errorText:  "expr compile error",
		},
		{
			name:       "undeclared usage key",
			expression: `tier("base", u("clips") * 0.1)`,
			errorText:  `usage key "clips" is not declared`,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			expressions, marshalErr := common.Marshal(map[string]string{modelName: testCase.expression})
			require.NoError(t, marshalErr)
			ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ginCtx.Request = httptest.NewRequest(http.MethodPut, "/api/option/", nil)
			ctx := fuego.NewMockContext[dto.OptionUpdateRequest, any](dto.OptionUpdateRequest{
				Key:   "billing_setting.billing_expr",
				Value: string(expressions),
			}, nil)
			ctx.CommonCtx = ginCtx

			payload, handlerErr := UpdateOption(ctx)

			require.NoError(t, handlerErr)
			assert.False(t, payload.Success)
			assert.Contains(t, payload.Message, modelName)
			assert.Contains(t, payload.Message, testCase.errorText)
		})
	}
}

func TestUpdateOptionRejectsUsageExpressionWithoutTaskPlugin(t *testing.T) {
	const modelName = "billing-save-model-without-plugin"
	expressions, err := common.Marshal(map[string]string{
		modelName: `u("mode") == "std" ? 1 : 2`,
	})
	require.NoError(t, err)
	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ginCtx.Request = httptest.NewRequest(http.MethodPut, "/api/option/", nil)
	ctx := fuego.NewMockContext[dto.OptionUpdateRequest, any](dto.OptionUpdateRequest{
		Key:   "billing_setting.billing_expr",
		Value: string(expressions),
	}, nil)
	ctx.CommonCtx = ginCtx

	payload, handlerErr := UpdateOption(ctx)

	require.NoError(t, handlerErr)
	assert.False(t, payload.Success)
	assert.Contains(t, payload.Message, modelName)
	assert.Contains(t, payload.Message, "mode")
	assert.Contains(t, payload.Message, "no task plugin usage schema")
}

func TestUpdateOptionAliasBillingExprUsesPluginSchema(t *testing.T) {
	database := modelManagementDB(t, "sqlite", "")
	require.NoError(t, database.AutoMigrate(&model.Log{}))
	const pluginKey = "billing-alias-probe"
	source := `
export const meta = {
  apiVersion: 1, key: "billing-alias-probe", name: "Billing Alias Probe", version: "1.0.0", author: {name: "Test"},
  models: ["declared-model"], fetchMode: "per_task",
  usageSchema: {seconds: {type: "number", unit: "second"}, image_count: {type: "number", unit: "count"}},
  usageProfiles: [{models: ["declared-model"], schema: {seconds: {type: "number", unit: "second"}}}]
};
export function buildSubmitRequest() { return {}; }
export function parseSubmitResponse() { return {}; }
export function buildQueryRequest() { return {}; }
export function parseTaskResult() { return {}; }
`
	_, err := jsplugin.DefaultRegistry.Register(source, jsplugin.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { jsplugin.DefaultRegistry.Unregister(pluginKey) })

	mapping := `{"alias-model":"declared-model"}`
	require.NoError(t, model.DB.Create(&model.Channel{
		Id:           1,
		Type:         54,
		Key:          "key-1",
		Status:       common.ChannelStatusEnabled,
		Name:         "ch-1",
		Group:        "default",
		Models:       "alias-model,declared-model",
		ModelMapping: &mapping,
	}).Error)
	model.InitChannelCache()

	saved := map[string]string{}
	require.NoError(t, config.GlobalConfig.SaveToDB(func(key, value string) error {
		saved[key] = value
		return nil
	}))
	t.Cleanup(func() {
		require.NoError(t, config.GlobalConfig.LoadFromDB(saved))
	})

	putExpr := func(modelName, expression string) dto.MessageResponse {
		t.Helper()
		expressions, marshalErr := common.Marshal(map[string]string{modelName: expression})
		require.NoError(t, marshalErr)
		ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ginCtx.Request = httptest.NewRequest(http.MethodPut, "/api/option/", nil)
		ctx := fuego.NewMockContext[dto.OptionUpdateRequest, any](dto.OptionUpdateRequest{
			Key:   "billing_setting.billing_expr",
			Value: string(expressions),
		}, nil)
		ctx.CommonCtx = ginCtx
		payload, handlerErr := UpdateOption(ctx)
		require.NoError(t, handlerErr)
		return payload
	}

	accepted := putExpr("alias-model", `u("seconds")`)
	assert.True(t, accepted.Success, accepted.Message)

	rejectedKey := putExpr("alias-model", `u("image_count")`)
	assert.False(t, rejectedKey.Success)
	assert.Contains(t, rejectedKey.Message, `usage key "image_count" is not declared`)

	rejectedDeclared := putExpr("declared-model", `u("image_count")`)
	assert.False(t, rejectedDeclared.Success)
	assert.Contains(t, rejectedDeclared.Message, `usage key "image_count" is not declared`)

	unresolvable := putExpr("unknown-alias-model", `u("seconds")`)
	assert.False(t, unresolvable.Success)
	assert.Contains(t, unresolvable.Message, "no task plugin usage schema")
}

// Covers configuration persistence, validation, reservation and reconciliation
// through the same public entry points used by the relay.
func TestPreConsumePolicyDatabaseMatrix(t *testing.T) {
	previousConfig := config.GlobalConfig.ExportAllConfigs()
	previousUnit, previousBatch := common.QuotaPerUnit, common.BatchUpdateEnabled
	common.QuotaPerUnit, common.BatchUpdateEnabled = 500000, false
	t.Cleanup(func() {
		require.NoError(t, config.GlobalConfig.LoadFromDB(previousConfig))
		common.QuotaPerUnit, common.BatchUpdateEnabled = previousUnit, previousBatch
	})
	for _, dialect := range []struct{ kind, env string }{{"sqlite", ""}, {"mysql", "TEST_MYSQL_DSN"}, {"postgres", "TEST_POSTGRES_DSN"}} {
		t.Run(dialect.kind, func(t *testing.T) {
			if dialect.env != "" && os.Getenv(dialect.env) == "" {
				t.Skip("set " + dialect.env + " to run this database")
			}
			db := modelManagementDB(t, dialect.kind, os.Getenv(dialect.env))
			require.NoError(t, db.AutoMigrate(&model.Token{}))
			for key, value := range map[string]string{
				"quota_setting.trust_quota_usd":        "10.5",
				"quota_setting.pre_consume_multiplier": "1.5",
			} {
				var response struct{ Success bool }
				require.NoError(t, common.Unmarshal(updateOptionRequest(t, key, value).Body.Bytes(), &response))
				require.True(t, response.Success)
				var saved model.Option
				require.NoError(t, db.Where(&model.Option{Key: key}).First(&saved).Error)
				assert.Equal(t, value, saved.Value)
			}
			var savedOptions []model.Option
			require.NoError(t, db.Find(&savedOptions).Error)
			stored := map[string]string{}
			for _, option := range savedOptions {
				stored[option.Key] = option.Value
			}
			for range 2 {
				operation_setting.GetQuotaSetting().TrustQuotaUSD = 10
				operation_setting.GetQuotaSetting().PreConsumeMultiplier = 1
				require.NoError(t, config.GlobalConfig.LoadFromDB(stored))
				assert.Equal(t, 10.5, operation_setting.GetQuotaSetting().TrustQuotaUSD)
				assert.Equal(t, 1.5, operation_setting.GetQuotaSetting().PreConsumeMultiplier)
			}
			for _, tc := range []struct{ key, value string }{
				{"trust_quota_usd", "-1"}, {"trust_quota_usd", "NaN"}, {"trust_quota_usd", "+Inf"},
				{"pre_consume_multiplier", "0"}, {"pre_consume_multiplier", "-0.5"},
				{"pre_consume_multiplier", "NaN"}, {"pre_consume_multiplier", "Inf"},
				{"pre_consume_multiplier", "1e309"}, {"pre_consume_multiplier", ""},
			} {
				key := "quota_setting." + tc.key
				var response struct{ Success bool }
				require.NoError(t, common.Unmarshal(updateOptionRequest(t, key, tc.value).Body.Bytes(), &response))
				assert.False(t, response.Success, "%s=%q", key, tc.value)
				var saved model.Option
				require.NoError(t, db.Where(&model.Option{Key: key}).First(&saved).Error)
				assert.Equal(t, stored[key], saved.Value, "invalid saves must preserve the previous value")
			}
			require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
				"billing_setting.billing_mode":    `{"policy-model":"tiered_expr"}`,
				"billing_setting.billing_expr":    `{"policy-model":"tier(\"base\", p * 3 + c * 15)"}`,
				"group_ratio_setting.group_ratio": `{"default":1}`,
			}))
			cases := []struct {
				name                  string
				threshold, multiplier float64
				wallet, token         int
				force, unlimited      bool
				wantHeld              int
			}{
				{"above threshold", 10, 1, 5500000, 5500000, false, false, 0},
				{"custom threshold", 20, 1, 5500000, 5500000, false, false, 1500},
				{"zero disables bypass", 0, 1, 5500000, 5500000, false, false, 1500},
				{"wallet equals threshold", 10, 1, 5000000, 5500000, false, false, 1500},
				{"token equals threshold", 10, 1, 5500000, 5000000, false, false, 1500},
				{"fractional threshold", 10.5, 1, 5250001, 5250001, false, false, 0},
				{"unlimited token", 10, 1, 5500000, 0, false, true, 0},
				{"forced reservation", 10, 1, 5500000, 5500000, true, false, 1500},
				{"half input cost", 0, 0.5, 100000, 100000, false, false, 750},
				{"fractional multiple refunds excess", 0, 2.5, 100000, 100000, false, false, 3750},
			}
			for i, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					require.NoError(t, model.UpdateOption("quota_setting.trust_quota_usd", strconv.FormatFloat(tc.threshold, 'f', -1, 64)))
					require.NoError(t, model.UpdateOption("quota_setting.pre_consume_multiplier", strconv.FormatFloat(tc.multiplier, 'f', -1, 64)))
					user := model.User{Username: fmt.Sprintf("policy-user-%d", i), Quota: tc.wallet, Group: "default", AffCode: fmt.Sprintf("policy-aff-%d", i)}
					require.NoError(t, db.Create(&user).Error)
					token := model.Token{UserId: user.Id, Key: fmt.Sprintf("policy-token-%d", i), RemainQuota: tc.token, UnlimitedQuota: tc.unlimited}
					require.NoError(t, db.Create(&token).Error)
					ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
					ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
					ctx.Set("token_quota", tc.token)
					info := &relaycommon.RelayInfo{UserId: user.Id, TokenId: token.Id, TokenKey: token.Key, TokenUnlimited: tc.unlimited, ForcePreConsume: tc.force, OriginModelName: "policy-model", UserGroup: "default", UsingGroup: "default", BillingRequestInput: &billingexpr.RequestInput{}}
					info.UserSetting.BillingPreference = "wallet_only"
					price, err := helper.ModelPriceHelper(ctx, info, 1000, &types.TokenCountMeta{MaxTokens: 10000})
					require.NoError(t, err)
					require.Nil(t, service.PreConsumeBilling(ctx, price.QuotaToPreConsume, info))
					assert.Equal(t, tc.wantHeld, info.FinalPreConsumedQuota)
					require.NoError(t, db.First(&user, user.Id).Error)
					assert.Equal(t, tc.wallet-tc.wantHeld, user.Quota)
					if !tc.unlimited {
						require.NoError(t, db.First(&token, token.Id).Error)
						assert.Equal(t, tc.token-tc.wantHeld, token.RemainQuota)
					}
					_, actual, _ := service.TryTieredSettle(info, billingexpr.TokenParams{P: 1000, C: 100, Len: 1000})
					assert.Equal(t, 2250, actual)
					require.NoError(t, info.Billing.Settle(actual))
					require.NoError(t, info.Billing.Settle(actual))
					require.NoError(t, db.First(&user, user.Id).Error)
					assert.Equal(t, tc.wallet-actual, user.Quota)
					if !tc.unlimited {
						require.NoError(t, db.First(&token, token.Id).Error)
						assert.Equal(t, tc.token-actual, token.RemainQuota)
					}
				})
			}
		})
	}
}

func TestPreConsumeMultiplierRejectsInvalidRuntimeAndOverflow(t *testing.T) {
	previous := config.GlobalConfig.ExportAllConfigs()
	t.Cleanup(func() { require.NoError(t, config.GlobalConfig.LoadFromDB(previous)) })
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"billing_setting.billing_mode":    `{"policy-overflow":"tiered_expr"}`,
		"billing_setting.billing_expr":    `{"policy-overflow":"tier(\"base\", p * 3)"}`,
		"group_ratio_setting.group_ratio": `{"default":1}`,
	}))
	for _, multiplier := range []float64{0, -0.5, math.NaN(), math.Inf(1), math.MaxFloat64} {
		operation_setting.GetQuotaSetting().PreConsumeMultiplier = multiplier
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{OriginModelName: "policy-overflow", UserGroup: "default", UsingGroup: "default", BillingRequestInput: &billingexpr.RequestInput{}}
		_, err := helper.ModelPriceHelper(ctx, info, 1000, &types.TokenCountMeta{})
		require.Error(t, err)
		assert.Nil(t, info.Billing)
	}
}
