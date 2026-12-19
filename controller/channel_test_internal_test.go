package controller

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/channelprobe"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relaydto "github.com/QuantumNous/new-api/relaykit/dto"
	relaytypes "github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/go-fuego/fuego"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestGetChannelDefaultBaseURLsUsesBuiltInDefaults(t *testing.T) {
	originalBaseURLs := constant.ChannelBaseURLs
	constant.ChannelBaseURLs = append([]string(nil), originalBaseURLs...)
	constant.ChannelBaseURLs[constant.ChannelTypeDeepSeek] = "https://deepseek.server.example"
	t.Cleanup(func() {
		constant.ChannelBaseURLs = originalBaseURLs
	})

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/channel/default_base_urls", nil)
	GetChannelDefaultBaseURLs(c)

	require.Equal(t, http.StatusOK, recorder.Code)
	var response struct {
		Success bool           `json:"success"`
		Data    map[int]string `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	require.True(t, response.Success)
	assert.Equal(t, "https://deepseek.server.example", response.Data[constant.ChannelTypeDeepSeek])
	assert.Equal(t, "https://api.openai.com", response.Data[constant.ChannelTypeOpenAI])
	assert.NotContains(t, response.Data, constant.ChannelTypeAzure)
	assert.NotContains(t, response.Data, constant.ChannelTypeNewAPI)
	assert.NotContains(t, response.Data, constant.ChannelTypeTaskPlugin)
}

func TestValidateChannelProxy(t *testing.T) {
	tests := []struct {
		name    string
		proxy   string
		wantErr bool
	}{
		{name: "empty"},
		{name: "http", proxy: "http://proxy.example:8080"},
		{name: "https", proxy: "https://proxy.example:8443"},
		{name: "socks5", proxy: "socks5://proxy.example"},
		{name: "socks5h", proxy: "socks5h://proxy.example:1080/"},
		{name: "unsupported", proxy: "ftp://proxy.example", wantErr: true},
		{name: "path", proxy: "socks5://proxy.example:1080/path", wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			setting, err := common.Marshal(dto.ChannelSettings{Proxy: test.proxy})
			require.NoError(t, err)
			channel := &model.Channel{
				Type:    constant.ChannelTypeOpenAI,
				Setting: common.GetPointer(string(setting)),
			}

			err = validateChannel(channel, false)

			if test.wantErr {
				require.ErrorContains(t, err, "invalid channel proxy")
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestValidateChannelRequiresNewAPIBaseURL(t *testing.T) {
	tests := []struct {
		name    string
		baseURL *string
		wantErr bool
	}{
		{name: "missing", wantErr: true},
		{name: "blank", baseURL: common.GetPointer("  "), wantErr: true},
		{name: "configured", baseURL: common.GetPointer("https://new-api.example")},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			channel := &model.Channel{
				Type:    constant.ChannelTypeNewAPI,
				BaseURL: test.baseURL,
			}

			err := validateChannel(channel, false)

			if test.wantErr {
				require.ErrorContains(t, err, "New API channel base URL cannot be empty")
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestNewAPIChannelRegistration(t *testing.T) {
	apiType, ok := common.ChannelType2APIType(constant.ChannelTypeNewAPI)

	require.True(t, ok)
	assert.Equal(t, constant.APITypeNewAPI, apiType)
	assert.Equal(t, "New API", constant.GetChannelTypeName(constant.ChannelTypeNewAPI))
	require.Greater(t, len(constant.ChannelBaseURLs), constant.ChannelTypeNewAPI)
	assert.Empty(t, constant.ChannelBaseURLs[constant.ChannelTypeNewAPI])
}

func TestResponsesCompactChannelSupport(t *testing.T) {
	tests := []struct {
		name        string
		channelType int
		apiType     int
		want        bool
	}{
		{name: "OpenAI", channelType: constant.ChannelTypeOpenAI, apiType: constant.APITypeOpenAI, want: true},
		{name: "Azure", channelType: constant.ChannelTypeAzure, apiType: constant.APITypeOpenAI, want: true},
		{name: "Codex", channelType: constant.ChannelTypeCodex, apiType: constant.APITypeCodex, want: true},
		{name: "Advanced Custom", channelType: constant.ChannelTypeAdvancedCustom, apiType: constant.APITypeAdvancedCustom, want: true},
		{name: "Sub2API", channelType: constant.ChannelTypeSub2API, apiType: constant.APITypeSub2API, want: true},
		{name: "New API", channelType: constant.ChannelTypeNewAPI, apiType: constant.APITypeNewAPI, want: true},
		{name: "Anthropic", channelType: constant.ChannelTypeAnthropic, apiType: constant.APITypeAnthropic, want: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, common.SupportsResponsesCompact(test.channelType, test.apiType))
		})
	}
}

func TestMultiprotocolGatewayEndpointTypes(t *testing.T) {
	want := []constant.EndpointType{
		constant.EndpointTypeOpenAI,
		constant.EndpointTypeOpenAIResponse,
		constant.EndpointTypeOpenAIResponseCompact,
		constant.EndpointTypeAnthropic,
		constant.EndpointTypeGemini,
		constant.EndpointTypeOpenAIAlphaSearch,
	}

	assert.Equal(t, want, common.GetEndpointTypesByChannelType(constant.ChannelTypeNewAPI, "gpt-5"))
	assert.Equal(t, want, common.GetEndpointTypesByChannelType(constant.ChannelTypeSub2API, "gpt-5"))
}

func TestCopyChannelRejectsInvalidLegacyProxySettings(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	settingBytes, err := common.Marshal(dto.ChannelSettings{
		Proxy: "socks5://proxy.example/legacy-path",
	})
	require.NoError(t, err)
	setting := string(settingBytes)
	origin := &model.Channel{
		Type:    constant.ChannelTypeOpenAI,
		Name:    "legacy proxy channel",
		Key:     "test-key",
		Models:  "gpt-test",
		Group:   "default",
		Setting: &setting,
	}
	require.NoError(t, db.Create(origin).Error)

	gin.SetMode(gin.TestMode)
	engine := gin.New()
	channelRouter := dto.NewRouter(nil, engine.Group("/api/channel"), "Channel")
	dto.PostP(channelRouter, "/copy/:id", CopyChannel)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/channel/copy/%d", origin.Id), nil)
	engine.ServeHTTP(recorder, request)

	assert.Contains(t, recorder.Body.String(), "invalid channel settings")
	var channelCount int64
	require.NoError(t, db.Model(&model.Channel{}).Count(&channelCount).Error)
	assert.Equal(t, int64(1), channelCount)
}

func TestDeleteChannelResetsProxyCacheWhenPreReadFails(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Log{}, &model.AuditLog{}))
	service.ResetProxyClientCache()
	t.Cleanup(service.ResetProxyClientCache)

	proxyURL := "http://proxy.example:8080"
	beforeDelete, err := service.GetHttpClientWithProxy(proxyURL)
	require.NoError(t, err)

	gin.SetMode(gin.TestMode)
	engine := gin.New()
	channelRouter := dto.NewRouter(nil, engine.Group("/api/channel"), "Channel")
	dto.Delete(channelRouter, "/:id", DeleteChannel)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodDelete, "/api/channel/999999", nil)
	engine.ServeHTTP(recorder, request)

	assert.Contains(t, recorder.Body.String(), `"success":true`)
	afterDelete, err := service.GetHttpClientWithProxy(proxyURL)
	require.NoError(t, err)
	assert.NotSame(t, beforeDelete, afterDelete)
}

func TestDeleteChannelBatchReportsAndAuditsActualDeletedCount(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Log{}, &model.AuditLog{}))
	channel := &model.Channel{Name: "existing", Key: "test-key"}
	require.NoError(t, db.Create(channel).Error)

	requestBody, err := common.Marshal(ChannelBatch{Ids: []int{channel.Id, 999999}})
	require.NoError(t, err)
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	channelRouter := dto.NewRouter(nil, engine.Group("/api/channel"), "Channel")
	dto.PostB(channelRouter, "/batch", DeleteChannelBatch)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/api/channel/batch", bytes.NewReader(requestBody))
	request.Header.Set("Content-Type", "application/json")
	engine.ServeHTTP(recorder, request)

	var response struct {
		Success bool  `json:"success"`
		Data    int64 `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	assert.True(t, response.Success)
	assert.Equal(t, int64(1), response.Data)

	var auditLog model.AuditLog
	require.NoError(t, db.Order("id desc").First(&auditLog).Error)
	var auditData struct {
		Operation struct {
			Params map[string]any `json:"params"`
		} `json:"op"`
	}
	encodedAudit, err := common.Marshal(auditLog.Other)
	require.NoError(t, err)
	require.NoError(t, common.Unmarshal(encodedAudit, &auditData))
	assert.Equal(t, float64(1), auditData.Operation.Params["count"])
}

func TestSettleTestQuotaUsesTieredBilling(t *testing.T) {
	info := &relaycommon.RelayInfo{
		TieredBillingSnapshot: &billingexpr.BillingSnapshot{
			BillingMode:   "tiered_expr",
			ExprString:    `param("stream") == true ? tier("stream", p * 3) : tier("base", p * 2)`,
			ExprHash:      billingexpr.ExprHashString(`param("stream") == true ? tier("stream", p * 3) : tier("base", p * 2)`),
			GroupRatio:    1,
			EstimatedTier: "stream",
			QuotaPerUnit:  common.QuotaPerUnit,
			ExprVersion:   1,
		},
		BillingRequestInput: &billingexpr.RequestInput{
			Body: []byte(`{"stream":true}`),
		},
	}

	quota, result := settleTestQuota(info, types.PriceData{
		ModelRatio:      1,
		CompletionRatio: 2,
	}, &relaydto.Usage{
		PromptTokens: 1000,
	})

	require.Equal(t, 1500, quota)
	require.NotNil(t, result)
	require.Equal(t, "stream", result.MatchedTier)
}

func TestBuildTestLogOtherInjectsTieredInfo(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())

	info := &relaycommon.RelayInfo{
		TieredBillingSnapshot: &billingexpr.BillingSnapshot{
			BillingMode: "tiered_expr",
			ExprString:  `tier("base", p * 2)`,
		},
		ChannelMeta: &relaycommon.ChannelMeta{},
	}
	priceData := types.PriceData{
		GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1},
	}
	usage := &relaydto.Usage{
		PromptTokensDetails: relaydto.InputTokenDetails{
			CachedTokens: 12,
		},
	}

	requestRules := []billingexpr.RequestRuleTrace{{
		Cond:       `param("service_tier") == "fast"`,
		Multiplier: 2,
		Matched:    true,
	}}
	other := buildTestLogOther(ctx, info, priceData, usage, &billingexpr.TieredResult{
		MatchedTier:  "base",
		RequestRules: requestRules,
	})

	fields := other.Snapshot()
	require.Equal(t, "tiered_expr", fields["billing_mode"])
	require.Equal(t, "base", fields["matched_tier"])
	require.Equal(t, requestRules, fields["request_rules"])
	require.NotEmpty(t, fields["expr_b64"])
}

func TestResolveChannelTestUserIDUsesRequestUser(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Set("id", 2)

	userID, err := resolveChannelTestUserID(ctx)

	require.NoError(t, err)
	require.Equal(t, 2, userID)
}

func TestChannelTestIntervalMinutesSpreadsAcrossWindow(t *testing.T) {
	// max <= min degrades to the fixed interval
	assert.Equal(t, 15, channelTestIntervalMinutes(1, 15, 0))
	assert.Equal(t, 15, channelTestIntervalMinutes(1, 15, 15))

	// every result sits inside [min,max] and is stable for a given id
	seen := map[int]int{}
	for id := 1; id <= 200; id++ {
		got := channelTestIntervalMinutes(id, 10, 15)
		assert.GreaterOrEqual(t, got, 10)
		assert.LessOrEqual(t, got, 15)
		assert.Equal(t, got, channelTestIntervalMinutes(id, 10, 15), "must not vary per call")
		seen[got]++
	}

	// the point of the window: siblings must not all land on one value
	assert.Greater(t, len(seen), 1, "ids collapsed onto a single interval")
}

func TestSelectChannelsForAutomaticTestHonorsPerChannelInterval(t *testing.T) {
	now := common.GetTimestamp()
	withInterval := func(minutes int, testTime int64) *model.Channel {
		channel := &model.Channel{Status: common.ChannelStatusAutoDisabled, TestTime: testTime}
		channel.SetSetting(relaydto.ChannelSettings{AutoTestIntervalMinutes: minutes})
		return channel
	}

	cases := []struct {
		name    string
		channel *model.Channel
		want    bool
	}{
		{
			name:    "no interval set is always due",
			channel: &model.Channel{Status: common.ChannelStatusAutoDisabled, TestTime: now},
			want:    true,
		},
		{
			name:    "never tested is due even with an interval",
			channel: withInterval(180, 0),
			want:    true,
		},
		{
			name:    "tested inside the interval is skipped",
			channel: withInterval(180, now-60*60),
			want:    false,
		},
		{
			name:    "tested past the interval is due again",
			channel: withInterval(180, now-181*60),
			want:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, channelDueForScheduledTest(tc.channel))

			selected := selectChannelsForAutomaticTest([]*model.Channel{tc.channel}, "", false)
			assert.Equal(t, tc.want, len(selected) == 1)
		})
	}
}

func TestSelectChannelsForAutomaticTestPassiveRecoveryOnlyUsesAutoDisabled(t *testing.T) {
	channels := []*model.Channel{
		{Id: 1, Status: common.ChannelStatusEnabled},
		{Id: 2, Status: common.ChannelStatusAutoDisabled},
		{Id: 3, Status: common.ChannelStatusManuallyDisabled},
	}

	selected := selectChannelsForAutomaticTest(channels, operation_setting.ChannelTestModePassiveRecovery, false)

	require.Len(t, selected, 1)
	require.Equal(t, 2, selected[0].Id)
}

func TestPassiveRecoveryHonorsDisabledOnlyAndProbeBackoff(t *testing.T) {
	monitor := operation_setting.GetMonitorSetting()
	saved, savedRedis := *monitor, common.RedisEnabled
	common.RedisEnabled = false
	monitor.ChannelProbeBackoffFloor = 1
	monitor.ChannelProbeBackoffBaseSeconds = 60
	monitor.ChannelProbeBackoffMaxSeconds = 240
	const backoffID = 987612
	service.ResetProbeFailures(backoffID)
	t.Cleanup(func() { service.ResetProbeFailures(backoffID); *monitor = saved; common.RedisEnabled = savedRedis })
	service.RecordProbeFailure(backoffID)
	channels := []*model.Channel{
		{Id: 987610, Status: common.ChannelStatusEnabled},
		{Id: 987611, Status: common.ChannelStatusAutoDisabled},
		{Id: backoffID, Status: common.ChannelStatusAutoDisabled, TestTime: common.GetTimestamp()},
		{Id: 987613, Status: common.ChannelStatusManuallyDisabled},
	}
	for _, tc := range []struct {
		mode         string
		disabledOnly bool
	}{{operation_setting.ChannelTestModePassiveRecovery, false}, {operation_setting.ChannelTestModeScheduledAll, true}} {
		monitor.AutoTestDisabledChannelsOnly = tc.disabledOnly
		selected := selectChannelsForAutomaticTest(channels, tc.mode, false)
		require.Len(t, selected, 1)
		assert.Equal(t, 987611, selected[0].Id)
		assert.Equal(t, common.ChannelStatusAutoDisabled, selected[0].Status)
		channels[2].TestTime = common.GetTimestamp() - 61
		selected = selectChannelsForAutomaticTest(channels, tc.mode, false)
		require.Len(t, selected, 2)
		assert.Equal(t, backoffID, selected[1].Id)
		channels[2].TestTime = common.GetTimestamp()
	}
}

func TestOutOfCreditCoolsHostAndSkipsSiblingLanes(t *testing.T) {
	fixture := setupModelHealthTest(t, false)
	operation_setting.GetMonitorSetting().ProviderCooldownSeconds = 60
	failing := modelHealthChannel(t, "empty-wallet-host", "wallet-model", "default", "")
	sibling := modelHealthChannel(t, "sibling-wallet-lane", "wallet-model", "default", "")
	require.NoError(t, fixture.db.Model(sibling).Update("base_url", failing.GetBaseURL()).Error)
	healthy := modelHealthChannel(t, "other-wallet-host", "wallet-model", "default", "")
	events := make(chan service.IMSChannelEvent, 8)
	webhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var evt service.IMSChannelEvent
		if common.DecodeJson(r.Body, &evt) != nil {
			w.WriteHeader(400)
			return
		}
		events <- evt
		w.WriteHeader(http.StatusNoContent)
	}))
	defer webhook.Close()
	common.OptionMapRWMutex.Lock()
	savedOptions := common.OptionMap
	common.OptionMap = map[string]string{operation_setting.IMSWebhookURLOptionKey: webhook.URL}
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		common.OptionMapRWMutex.Lock()
		common.OptionMap = savedOptions
		common.OptionMapRWMutex.Unlock()
	})
	ctx := newPinRetryContext()
	ctx.Set("original_model", "wallet-model")
	common.SetContextKey(ctx, constant.ContextKeyChannelBaseUrl, failing.GetBaseURL())
	apiErr := relaytypes.WithOpenAIError(relaytypes.OpenAIError{Message: "insufficient user quota", Type: "upstream_error"}, http.StatusForbidden)
	require.True(t, service.ClassifyUpstreamError(apiErr).OutOfCredit)
	processChannelError(ctx, *relaytypes.NewChannelError(failing.Id, failing.Type, failing.Name, false, "", true), apiErr, nil)
	select {
	case evt := <-events:
		assert.Equal(t, "out_of_credit", evt.EventType)
		assert.True(t, evt.OutOfCredit)
		assert.True(t, evt.ProviderScope)
		assert.Equal(t, failing.Id, evt.ChannelID)
	case <-time.After(3 * time.Second):
		t.Fatal("relay did not dispatch the host-wide out-of-credit event")
	}
	assert.True(t, service.HostCooled(service.UpstreamHostOf(failing.GetBaseURL())))
	assert.False(t, service.HostCooled(service.UpstreamHostOf(healthy.GetBaseURL())))
	info := &relaycommon.RelayInfo{OriginModelName: "wallet-model", UsingGroup: "default", TokenGroup: "default", ChannelMeta: &relaycommon.ChannelMeta{}, LastError: apiErr}
	retry := &service.RetryParam{Ctx: ctx, TokenGroup: "default", ModelName: "wallet-model"}
	selected, err := getChannel(ctx, info, retry, map[int]bool{failing.Id: true})
	require.Nil(t, err)
	require.NotNil(t, selected)
	assert.Equal(t, healthy.Id, selected.Id)
	service.ReleaseLane(selected)
	// The first-attempt shortcut must also skip the cooled host.
	info.ChannelMeta = nil
	ctx.Set("channel_id", sibling.Id)
	common.SetContextKey(ctx, constant.ContextKeyChannelBaseUrl, failing.GetBaseURL())
	selected, err = getChannel(ctx, info, retry, map[int]bool{failing.Id: true})
	require.Nil(t, err)
	require.NotNil(t, selected)
	assert.Equal(t, healthy.Id, selected.Id)
	service.ReleaseLane(selected)
	// Even with no other host left, do not retry a wallet known to be empty.
	info.ChannelMeta = &relaycommon.ChannelMeta{}
	selected, err = getChannel(ctx, info, retry, map[int]bool{failing.Id: true, healthy.Id: true})
	assert.Nil(t, selected)
	assert.NotNil(t, err)
	require.Eventually(t, func() bool {
		stored, loadErr := model.GetChannelById(failing.Id, true)
		return loadErr == nil && stored.Status == common.ChannelStatusAutoDisabled
	}, 3*time.Second, 10*time.Millisecond)
}

func TestScopeProviderCoolsHostWithoutDisablingChannel(t *testing.T) {
	setupModelHealthTest(t, false)
	operation_setting.GetMonitorSetting().ProviderCooldownSeconds = 60
	channel := modelHealthChannel(t, "scope-provider-host", "provider-model", "default", "")
	ctx := newPinRetryContext()
	ctx.Set("original_model", "provider-model")
	common.SetContextKey(ctx, constant.ContextKeyChannelBaseUrl, channel.GetBaseURL())
	apiErr := relaytypes.WithOpenAIError(relaytypes.OpenAIError{Message: "平台正在进行保护性限流", Type: "upstream_error"}, http.StatusServiceUnavailable)
	require.Equal(t, service.ScopeProvider, service.ClassifyFault(apiErr, service.FaultContext{ChannelID: channel.Id, Model: "provider-model"}).Scope)
	processChannelError(ctx, *relaytypes.NewChannelError(channel.Id, channel.Type, channel.Name, false, "", true), apiErr, nil)
	assert.True(t, service.HostCooled(service.UpstreamHostOf(channel.GetBaseURL())))
	stored, err := model.GetChannelById(channel.Id, true)
	require.NoError(t, err)
	assert.Equal(t, common.ChannelStatusEnabled, stored.Status)
}

func TestSelectChannelsForAutomaticTestScheduledSkipsManualDisabled(t *testing.T) {
	channels := []*model.Channel{
		{Id: 1, Status: common.ChannelStatusEnabled},
		{Id: 2, Status: common.ChannelStatusAutoDisabled},
		{Id: 3, Status: common.ChannelStatusManuallyDisabled},
	}

	selected := selectChannelsForAutomaticTest(channels, operation_setting.ChannelTestModeScheduledAll, false)

	require.Len(t, selected, 2)
	require.Equal(t, 1, selected[0].Id)
	require.Equal(t, 2, selected[1].Id)
}

func TestSelectChannelsForAutomaticTestAutoBanOnlyUsesEligibleChannels(t *testing.T) {
	autoBanEnabled := 1
	autoBanDisabled := 0
	channels := []*model.Channel{
		{Id: 1, Status: common.ChannelStatusEnabled, AutoBan: &autoBanEnabled},
		{Id: 2, Status: common.ChannelStatusEnabled, AutoBan: &autoBanDisabled},
		{Id: 3, Status: common.ChannelStatusAutoDisabled, AutoBan: &autoBanEnabled},
		{Id: 4, Status: common.ChannelStatusManuallyDisabled, AutoBan: &autoBanEnabled},
		{Id: 5, Status: common.ChannelStatusEnabled},
	}

	selected := selectChannelsForAutomaticTest(channels, operation_setting.ChannelTestModeAutoBanOnly, false)

	require.Len(t, selected, 2)
	require.Equal(t, 1, selected[0].Id)
	require.Equal(t, 3, selected[1].Id)
}

func TestRunChannelTestWorkersHonorsConfiguredConcurrency(t *testing.T) {
	originalInterval := common.RequestInterval
	common.RequestInterval = 0
	t.Cleanup(func() { common.RequestInterval = originalInterval })

	channels := []*model.Channel{
		{Id: 1, Status: common.ChannelStatusEnabled},
		{Id: 2, Status: common.ChannelStatusEnabled},
		{Id: 3, Status: common.ChannelStatusEnabled},
		{Id: 4, Status: common.ChannelStatusEnabled},
	}
	started := make(chan struct{}, len(channels))
	release := make(chan struct{})
	var active atomic.Int32
	var maxActive atomic.Int32
	progress := make([]int, 0, len(channels)+1)
	summaryResult := make(chan channelTestSummary, 1)

	go func() {
		summaryResult <- runChannelTestWorkers(
			context.Background(),
			channels,
			2,
			func(_ context.Context, _ *model.Channel) channelTestSummary {
				current := active.Add(1)
				defer active.Add(-1)
				for {
					observed := maxActive.Load()
					if current <= observed || maxActive.CompareAndSwap(observed, current) {
						break
					}
				}
				started <- struct{}{}
				<-release
				return channelTestSummary{Tested: 1, Succeeded: 1}
			},
			func(processed, _ int) {
				progress = append(progress, processed)
			},
		)
	}()

	<-started
	<-started
	select {
	case <-started:
		t.Fatal("started more channel tests than the configured concurrency")
	default:
	}
	close(release)

	summary := <-summaryResult

	assert.Equal(t, int32(2), maxActive.Load())
	assert.Equal(t, channelTestSummary{Tested: 4, Succeeded: 4}, summary)
	assert.Equal(t, []int{0, 1, 2, 3, 4}, progress)
}

func TestRunChannelTestWorkersStopsAfterCancellation(t *testing.T) {
	originalInterval := common.RequestInterval
	common.RequestInterval = 0
	t.Cleanup(func() { common.RequestInterval = originalInterval })

	ctx, cancel := context.WithCancel(context.Background())
	channels := []*model.Channel{
		{Id: 1, Status: common.ChannelStatusEnabled},
		{Id: 2, Status: common.ChannelStatusEnabled},
		{Id: 3, Status: common.ChannelStatusEnabled},
		{Id: 4, Status: common.ChannelStatusEnabled},
	}
	started := make(chan struct{}, len(channels))
	progress := make([]int, 0, 1)
	summaryResult := make(chan channelTestSummary, 1)

	go func() {
		summaryResult <- runChannelTestWorkers(
			ctx,
			channels,
			2,
			func(ctx context.Context, _ *model.Channel) channelTestSummary {
				started <- struct{}{}
				<-ctx.Done()
				return channelTestSummary{Tested: 1, Succeeded: 1}
			},
			func(processed, _ int) {
				progress = append(progress, processed)
			},
		)
	}()

	<-started
	<-started
	cancel()

	summary := <-summaryResult

	select {
	case <-started:
		t.Fatal("started another channel test after cancellation")
	default:
	}
	assert.Equal(t, channelTestSummary{Tested: 2, Succeeded: 2}, summary)
	assert.Equal(t, []int{0}, progress)
}

func TestTestAllChannelsRejectsExistingActiveTask(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.SystemTask{}, &model.SystemTaskLock{}))

	existing, err := model.CreateSystemTask(model.SystemTaskTypeChannelTest, nil, nil)
	require.NoError(t, err)

	_, err = TestAllChannels(fuego.NewMockContext[any, any](nil, nil))

	require.Error(t, err)
	require.Contains(t, err.Error(), "already running or pending")
	require.NotEmpty(t, existing.TaskID)
}

// modelHealthFixture serves the model health routes over the IMS test
// database, on the master node, with a fake clock and the model probe behind
// an httptest upstream that counts the requests per model.
type modelHealthFixture struct {
	db       *gorm.DB
	engine   *gin.Engine
	now      int64
	hits     sync.Map // model -> *atomic.Int32
	failures sync.Map // model -> bool: the upstream fails this model
}

func (f *modelHealthFixture) hitCount(modelName string) int32 {
	value, ok := f.hits.Load(modelName)
	if !ok {
		return 0
	}
	return value.(*atomic.Int32).Load()
}

func setupModelHealthTest(t *testing.T, breakerEnabled bool) *modelHealthFixture {
	t.Helper()
	database, engine, _ := setupIMSIntegrationTest(t, nil)
	require.NoError(t, database.AutoMigrate(&model.ChannelDiagnostic{}))
	require.NoError(t, database.Exec("DELETE FROM channel_diagnostics").Error)
	suffix := filepath.Base(t.TempDir())
	root := &model.User{Username: "model-health-root-" + suffix, AffCode: "mh-" + suffix, Role: common.RoleRootUser, Status: common.UserStatusEnabled}
	require.NoError(t, database.Create(root).Error)
	t.Cleanup(func() { require.NoError(t, database.Unscoped().Delete(root).Error) })
	common.IsMasterNode = true
	previousAutoDisable := common.AutomaticDisableChannelEnabled
	common.AutomaticDisableChannelEnabled = true
	monitor := operation_setting.GetMonitorSetting()
	previousMonitor := *monitor
	monitor.ModelBreakerEnabled = breakerEnabled
	monitor.ChannelStatusNotifyEnabled = false
	monitor.ModelReenableProbePasses = 2
	monitor.ModelProbationSeconds = 900
	monitor.ModelProbeBaseSeconds = 300
	monitor.ModelProbeMaxSeconds = 21600
	monitor.ModelProbeBudgetPerCycle = 20

	fixture := &modelHealthFixture{db: database, engine: engine, now: 1_800_000_000}
	restoreClock := service.SetModelBreakerClock(func() int64 { return fixture.now })
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		modelName := r.URL.Query().Get("model")
		counter, _ := fixture.hits.LoadOrStore(modelName, &atomic.Int32{})
		counter.(*atomic.Int32).Add(1)
		if failing, _ := fixture.failures.Load(modelName); failing == true {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	previousProbe := testModelAvailability
	testModelAvailability = func(ctx context.Context, channel *model.Channel, testUserID int, modelName string) testResult {
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, upstream.URL+"/v1/chat/completions?model="+modelName, nil)
		if err != nil {
			return testResult{localErr: err}
		}
		response, err := upstream.Client().Do(request)
		if err != nil {
			return testResult{localErr: err}
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusOK {
			apiErr := relaytypes.WithOpenAIError(relaytypes.OpenAIError{Message: "upstream failed", Type: "upstream_error"}, response.StatusCode)
			return testResult{localErr: apiErr, newAPIError: apiErr}
		}
		return testResult{}
	}
	t.Cleanup(func() {
		testModelAvailability = previousProbe
		upstream.Close()
		restoreClock()
		*monitor = previousMonitor
		common.AutomaticDisableChannelEnabled = previousAutoDisable
	})

	engine.GET("/api/channel/:id/model-health", fuegoNoBody(GetChannelModelHealth))
	engine.GET("/api/channel/health/summary", fuegoWithParams(GetChannelHealthSummary))
	engine.POST("/api/channel/:id/model/retest", fuegoWithBody(RetestChannelModel))
	engine.POST("/api/channel/:id/model/status", fuegoWithBody(SetChannelModelStatus))
	return fixture
}

// modelHealthChannelSeq gives every channel of these tests its own id, so
// the breaker's in-process windows and locks never carry over between cases.
var modelHealthChannelSeq atomic.Int32

func modelHealthChannel(t *testing.T, name string, models string, group string, tag string) *model.Channel {
	t.Helper()
	baseURL := "https://" + name + ".example"
	ban := 1
	channel := &model.Channel{Id: 80_000 + int(modelHealthChannelSeq.Add(1)), Name: name, Type: 1, Key: "sk-" + name, Status: common.ChannelStatusEnabled, Models: models, Group: group, BaseURL: &baseURL, AutoBan: &ban}
	if tag != "" {
		channel.Tag = &tag
	}
	require.NoError(t, channel.Insert())
	return channel
}

func pauseModelAt(t *testing.T, channelID int, modelName string, at int64) channelprobe.ModelState {
	t.Helper()
	var paused channelprobe.ModelState
	_, err := model.SaveProbeState(channelID, model.ProbeStateAutomatic, func(state *channelprobe.State) error {
		paused = state.Pause(modelName, "confirmed", at, channelprobe.Failure{OccurredAt: at, StatusCode: http.StatusInternalServerError}, service.ModelProbePolicy())
		return nil
	})
	require.NoError(t, err)
	return paused
}

func storedModelState(t *testing.T, channelID int, modelName string) channelprobe.ModelState {
	t.Helper()
	channel, err := model.GetChannelById(channelID, true)
	require.NoError(t, err)
	return channelprobe.StateFromOtherInfo(channel.OtherInfo).Models[modelName]
}

func loadAllChannels(t *testing.T) []*model.Channel {
	t.Helper()
	channels, err := model.GetAllChannels(0, 0, true, false)
	require.NoError(t, err)
	return channels
}

func modelAbilityEnabled(t *testing.T, db *gorm.DB, channelID int, modelName string) bool {
	t.Helper()
	var ability model.Ability
	require.NoError(t, db.Where("channel_id = ? AND model = ?", channelID, modelName).First(&ability).Error)
	return ability.Enabled
}

// T3-14, T3-20 and R4: a paused model comes back after two passing probes
// at its due times and enters probation, which then settles; a paid image
// model is never probed (passive recovery) and a manually disabled model is
// never picked.
func TestModelAutoHealthChecksRecovery(t *testing.T) {
	fixture := setupModelHealthTest(t, true)
	text := modelHealthChannel(t, "text-lane", "model-a,model-b", "default", "")
	image := modelHealthChannel(t, "image-lane", "gpt-image-1", "default", "")
	manual := modelHealthChannel(t, "manual-lane", "model-x", "default", "")

	paused := pauseModelAt(t, text.Id, "model-a", fixture.now)
	// Paused long before, so both are due at every run below.
	pauseModelAt(t, image.Id, "gpt-image-1", fixture.now-3600)
	pauseModelAt(t, manual.Id, "model-x", fixture.now-3600)
	_, err := model.SaveProbeState(manual.Id, model.ProbeStateManual, func(state *channelprobe.State) error {
		state.ManualDisable("model-x", "vendor recall", 1, fixture.now)
		return nil
	})
	require.NoError(t, err)
	require.False(t, modelAbilityEnabled(t, fixture.db, text.Id, "model-a"))

	// model-a is not due yet: nothing is probed.
	summary := runModelAutoHealthChecks(context.Background(), loadAllChannels(t), 0)
	assert.Equal(t, 0, summary.ModelTested)
	assert.Equal(t, 1, summary.ModelPassive)

	fixture.now = paused.NextProbeAt
	summary = runModelAutoHealthChecks(context.Background(), loadAllChannels(t), 0)
	assert.Equal(t, 1, summary.ModelTested)
	assert.Equal(t, 1, summary.ModelPassive)
	first := storedModelState(t, text.Id, "model-a")
	assert.True(t, first.AutoPaused, "one pass is not enough")
	assert.Equal(t, 1, first.PassStreak)
	assert.Greater(t, first.NextProbeAt, fixture.now)

	fixture.now = first.NextProbeAt
	summary = runModelAutoHealthChecks(context.Background(), loadAllChannels(t), 0)
	assert.Equal(t, 1, summary.ModelRecovered)
	recovered := storedModelState(t, text.Id, "model-a")
	assert.False(t, recovered.AutoPaused)
	assert.Equal(t, channelprobe.StatusRecovering, recovered.Status)
	assert.Equal(t, fixture.now+900, recovered.ProbationUntil)
	assert.Equal(t, 1, recovered.Strikes, "strikes stay through probation")
	assert.True(t, modelAbilityEnabled(t, fixture.db, text.Id, "model-a"))

	fixture.now = recovered.ProbationUntil
	summary = runModelAutoHealthChecks(context.Background(), loadAllChannels(t), 0)
	assert.Equal(t, 1, summary.ModelSettled)
	settled := storedModelState(t, text.Id, "model-a")
	assert.Equal(t, channelprobe.StatusHealthy, settled.Status)
	assert.Equal(t, 0, settled.Strikes)

	assert.Equal(t, int32(2), fixture.hitCount("model-a"))
	assert.Equal(t, int32(0), fixture.hitCount("gpt-image-1"), "a paid image model is never probed")
	assert.Equal(t, int32(0), fixture.hitCount("model-x"), "a manually disabled model is never probed")
	assert.True(t, storedModelState(t, image.Id, "gpt-image-1").AutoPaused)
	assert.True(t, storedModelState(t, manual.Id, "model-x").ManualDisabled)

	var audits int64
	require.NoError(t, fixture.db.Model(&model.AuditLog{}).Where("action = ?", "channel.model_auto_recover").Count(&audits).Error)
	assert.Equal(t, int64(1), audits)

	response := serveIMSRequest(t, fixture.engine, http.MethodGet, fmt.Sprintf("/api/channel/%d/model-health", image.Id), nil)
	require.Equal(t, true, response["success"], response)
	models := response["data"].(map[string]any)["models"].([]any)
	require.Len(t, models, 1)
	item := models[0].(map[string]any)
	assert.Equal(t, "passive_recovery", item["probe_mode"])
	assert.Equal(t, true, item["auto_paused"])
	assert.Equal(t, float64(1), item["strikes"])
	for _, key := range []string{"pass_streak", "probation_until", "manual_disabled", "last_failure", "today", "days"} {
		assert.Contains(t, item, key)
	}
	assert.Len(t, item["days"], 7)
}

// A probe result whose model changed while the probe ran is dropped: an
// operator's manual disable in the meantime wins over a passing probe.
func TestModelAutoHealthChecksDropStaleResults(t *testing.T) {
	fixture := setupModelHealthTest(t, true)
	channel := modelHealthChannel(t, "race-lane", "model-a,model-b", "default", "")
	paused := pauseModelAt(t, channel.Id, "model-a", fixture.now)
	fixture.now = paused.NextProbeAt
	snapshot := loadAllChannels(t)

	_, err := model.SaveProbeState(channel.Id, model.ProbeStateManual, func(state *channelprobe.State) error {
		state.ManualDisable("model-a", "operator", 1, fixture.now)
		return nil
	})
	require.NoError(t, err)
	monitor := operation_setting.GetMonitorSetting()
	monitor.ModelReenableProbePasses = 1
	runModelAutoHealthChecks(context.Background(), snapshot, 0)

	state := storedModelState(t, channel.Id, "model-a")
	assert.True(t, state.ManualDisabled)
	assert.Equal(t, channelprobe.StatusManualDisabled, state.Status)
	assert.False(t, modelAbilityEnabled(t, fixture.db, channel.Id, "model-a"))
}

// The operator routes: manual_disable holds until manual_enable, clear_auto
// drops a pause, a retest pass recovers a paused model but never a manually
// disabled one, a retest failure pauses, and every change is audited.
func TestChannelModelStatusRoutes(t *testing.T) {
	fixture := setupModelHealthTest(t, true)
	channel := modelHealthChannel(t, "ops-lane", "model-a,model-b", "default", "")
	post := func(path string, body any) map[string]any {
		return serveIMSRequest(t, fixture.engine, http.MethodPost, fmt.Sprintf("/api/channel/%d%s", channel.Id, path), body)
	}

	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{name: "unknown action", body: map[string]any{"model": "model-a", "action": "pause"}},
		{name: "undeclared model", body: map[string]any{"model": "model-z", "action": "manual_disable"}},
		{name: "reason too long", body: map[string]any{"model": "model-a", "action": "manual_disable", "reason": strings.Repeat("x", 201)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, false, post("/model/status", tc.body)["success"])
		})
	}

	response := post("/model/status", map[string]any{"model": "model-a", "action": "manual_disable", "reason": "vendor recall"})
	require.Equal(t, true, response["success"], response)
	assert.False(t, modelAbilityEnabled(t, fixture.db, channel.Id, "model-a"))
	assert.True(t, modelAbilityEnabled(t, fixture.db, channel.Id, "model-b"))

	// A passing retest leaves the manual disable alone.
	response = post("/model/retest", map[string]any{"model": "model-a"})
	require.Equal(t, true, response["success"], response)
	assert.True(t, storedModelState(t, channel.Id, "model-a").ManualDisabled)

	response = post("/model/status", map[string]any{"model": "model-a", "action": "manual_enable"})
	require.Equal(t, true, response["success"], response)
	assert.True(t, modelAbilityEnabled(t, fixture.db, channel.Id, "model-a"))
	assert.Equal(t, channelprobe.StatusHealthy, storedModelState(t, channel.Id, "model-a").Status)

	// A failing retest pauses; clear_auto brings it back.
	fixture.failures.Store("model-b", true)
	response = post("/model/retest", map[string]any{"model": "model-b"})
	require.Equal(t, true, response["success"], response)
	assert.True(t, storedModelState(t, channel.Id, "model-b").AutoPaused)
	assert.False(t, modelAbilityEnabled(t, fixture.db, channel.Id, "model-b"))
	response = post("/model/status", map[string]any{"model": "model-b", "action": "clear_auto"})
	require.Equal(t, true, response["success"], response)
	assert.False(t, storedModelState(t, channel.Id, "model-b").AutoPaused)
	assert.True(t, modelAbilityEnabled(t, fixture.db, channel.Id, "model-b"))

	// A passing retest recovers a paused model at once.
	fixture.failures.Store("model-b", false)
	pauseModelAt(t, channel.Id, "model-b", fixture.now)
	response = post("/model/retest", map[string]any{"model": "model-b"})
	require.Equal(t, true, response["success"], response)
	assert.Equal(t, channelprobe.StatusHealthy, storedModelState(t, channel.Id, "model-b").Status)
	assert.True(t, modelAbilityEnabled(t, fixture.db, channel.Id, "model-b"))

	var actions []string
	require.NoError(t, fixture.db.Model(&model.AuditLog{}).Where("action LIKE ?", "channel.model_%").Order("id").Pluck("action", &actions).Error)
	assert.Equal(t, []string{
		"channel.model_manual_disable", "channel.model_manual_retest", "channel.model_manual_enable",
		"channel.model_manual_retest", "channel.model_clear_auto", "channel.model_manual_retest",
	}, actions)
}

// GET /api/channel/health/summary pages through the channels of a tag prefix
// with their model counts, and caps page_size at 100.
func TestChannelHealthSummary(t *testing.T) {
	fixture := setupModelHealthTest(t, true)
	first := modelHealthChannel(t, "ims-one", "model-a,model-b", "default", "ims-0001")
	modelHealthChannel(t, "ims-two", "model-c", "default", "ims-0002")
	modelHealthChannel(t, "other", "model-d", "default", "imsx")
	pauseModelAt(t, first.Id, "model-a", fixture.now)
	_, err := model.SaveProbeState(first.Id, model.ProbeStateManual, func(state *channelprobe.State) error {
		state.ManualDisable("model-b", "", 1, fixture.now)
		return nil
	})
	require.NoError(t, err)

	response := serveIMSRequest(t, fixture.engine, http.MethodGet, "/api/channel/health/summary?tag_prefix=ims-&page=1&page_size=1", nil)
	require.Equal(t, true, response["success"], response)
	data := response["data"].(map[string]any)
	assert.Equal(t, float64(2), data["total"])
	items := data["items"].([]any)
	require.Len(t, items, 1)
	item := items[0].(map[string]any)
	assert.Equal(t, float64(first.Id), item["channel_id"])
	assert.Equal(t, "ims-0001", item["tag"])
	assert.Equal(t, float64(common.ChannelStatusEnabled), item["status"])
	assert.Equal(t, map[string]any{"total": float64(2), "auto_paused": float64(1), "manual_disabled": float64(1)}, item["models"])

	response = serveIMSRequest(t, fixture.engine, http.MethodGet, "/api/channel/health/summary?page_size=101", nil)
	assert.Equal(t, false, response["success"])
}

// T3-6 and T3-7 through the relay: a model fault on a two-model channel
// pauses that model only and the channel stays enabled while the breaker is
// on (F4); off, the channel is disabled at once as before.
func TestProcessChannelErrorRoutesModelFaults(t *testing.T) {
	for _, tc := range []struct {
		name       string
		enabled    bool
		err        *relaytypes.NewAPIError
		wantStatus int
		wantPaused bool
	}{
		{
			name: "reseller text on 200, breaker on", enabled: true,
			err:        relaytypes.WithOpenAIError(relaytypes.OpenAIError{Message: "当前分组下未开放或找不到该模型", Type: "upstream_error"}, http.StatusOK),
			wantStatus: common.ChannelStatusEnabled, wantPaused: true,
		},
		{
			name: "model_not_found 404, breaker on", enabled: true,
			err:        relaytypes.WithOpenAIError(relaytypes.OpenAIError{Message: "The model `model-a` does not exist", Type: "invalid_request_error", Code: "model_not_found"}, http.StatusNotFound),
			wantStatus: common.ChannelStatusEnabled, wantPaused: true,
		},
		{
			name: "reseller text on 200, breaker off", enabled: false,
			err:        relaytypes.WithOpenAIError(relaytypes.OpenAIError{Message: "当前分组下未开放或找不到该模型", Type: "upstream_error"}, http.StatusOK),
			wantStatus: common.ChannelStatusAutoDisabled,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := setupModelHealthTest(t, tc.enabled)
			fixture.failures.Store("model-a", true)
			channel := modelHealthChannel(t, "relay-lane", "model-a,model-b", "default", "")
			modelHealthChannel(t, "sibling-lane", "model-a", "default", "")

			recorder := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(recorder)
			ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			ctx.Set("original_model", "model-a")
			ctx.Set(common.RequestIdKey, "req-"+tc.name)
			require.True(t, service.SetPublicUpstreamError(tc.err))
			assert.NotEqual(t, tc.err.Error(), tc.err.ToOpenAIError().Message)
			processChannelError(ctx, *relaytypes.NewChannelError(channel.Id, channel.Type, channel.Name, false, "", true), tc.err, nil)

			require.Eventually(t, func() bool {
				stored, err := model.GetChannelById(channel.Id, true)
				if err != nil || stored.Status != tc.wantStatus {
					return false
				}
				state := channelprobe.StateFromOtherInfo(stored.OtherInfo)
				return state.IsAutoPaused("model-a") == tc.wantPaused
			}, 5*time.Second, 20*time.Millisecond)
			if tc.wantPaused {
				assert.True(t, modelAbilityEnabled(t, fixture.db, channel.Id, "model-b"))
				assert.Equal(t, int32(1), fixture.hitCount("model-a"), "one confirmation probe")
			}
		})
	}
}

func TestChannelProbeOutputLimit(t *testing.T) {
	assert.False(t, isEmptyTestResponseBody([]byte(`{"choices":[{"message":{"content":""},"finish_reason":"length"}]}`), false))
	assert.False(t, isEmptyTestResponseBody([]byte(`data: {"choices":[{"delta":{},"finish_reason":"length"}]}`), true))
	assert.True(t, isEmptyTestResponseBody([]byte(`{"choices":[{"message":{"content":""},"finish_reason":"stop"}]}`), false))
}
