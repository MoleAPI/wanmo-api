package service

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	relaytypes "github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"

	"github.com/bytedance/gopkg/util/gopool"

	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
)

type TokenDetails struct {
	TextTokens  int
	AudioTokens int
}

type QuotaInfo struct {
	InputDetails  TokenDetails
	OutputDetails TokenDetails
	ModelName     string
	UsePrice      bool
	ModelPrice    float64
	ModelRatio    float64
	GroupRatio    float64
}

func hasCustomModelRatio(modelName string, currentRatio float64) bool {
	defaultRatio, exists := ratio_setting.GetDefaultModelRatioMap()[modelName]
	if !exists {
		return true
	}
	return currentRatio != defaultRatio
}

func calculateAudioQuota(info QuotaInfo) (int, *common.QuotaClamp) {
	completion := ratio_setting.GetCompletionRatio(info.ModelName)
	audio := ratio_setting.GetAudioRatio(info.ModelName)
	audioCompletion := ratio_setting.GetAudioCompletionRatio(info.ModelName)
	prices := []float64{info.GroupRatio, info.ModelRatio, completion, audio, audioCompletion}
	if info.UsePrice {
		prices = []float64{info.GroupRatio, info.ModelPrice, common.QuotaPerUnit}
	}
	for _, price := range prices {
		if price < 0 || math.IsNaN(price) || math.IsInf(price, 0) {
			common.SysError(common.LogText("invalid audio price: %g", price))
			return 0, nil
		}
	}
	if info.UsePrice {
		modelPrice := decimal.NewFromFloat(info.ModelPrice)
		quotaPerUnit := decimal.NewFromFloat(common.QuotaPerUnit)
		groupRatio := decimal.NewFromFloat(info.GroupRatio)

		quota := modelPrice.Mul(quotaPerUnit).Mul(groupRatio)
		return common.QuotaFromDecimalChecked(decimal.Max(quota, decimal.Zero))
	}

	completionRatio := decimal.NewFromFloat(completion)
	audioRatio := decimal.NewFromFloat(audio)
	audioCompletionRatio := decimal.NewFromFloat(audioCompletion)

	groupRatio := decimal.NewFromFloat(info.GroupRatio)
	modelRatio := decimal.NewFromFloat(info.ModelRatio)
	ratio := groupRatio.Mul(modelRatio)

	inputTextTokens := decimal.NewFromInt(int64(info.InputDetails.TextTokens))
	outputTextTokens := decimal.NewFromInt(int64(info.OutputDetails.TextTokens))
	inputAudioTokens := decimal.NewFromInt(int64(info.InputDetails.AudioTokens))
	outputAudioTokens := decimal.NewFromInt(int64(info.OutputDetails.AudioTokens))

	quota := decimal.Zero
	quota = quota.Add(inputTextTokens)
	quota = quota.Add(outputTextTokens.Mul(completionRatio))
	quota = quota.Add(inputAudioTokens.Mul(audioRatio))
	quota = quota.Add(outputAudioTokens.Mul(audioRatio).Mul(audioCompletionRatio))

	quota = quota.Mul(ratio)

	// Preserve the legacy minimum for a priced request.
	if ratio.IsPositive() && quota.IsZero() {
		quota = decimal.NewFromInt(1)
	}

	return common.QuotaFromDecimalChecked(decimal.Max(quota, decimal.Zero))
}

// calculateRealtimeQuota evaluates cumulative usage with the same pricing used
// for both reservation and final settlement.
func calculateRealtimeQuota(info *relaycommon.RelayInfo, usage *dto.RealtimeUsage) (int, *billingexpr.TieredResult) {
	var usedVars map[string]bool
	if snap := info.TieredBillingSnapshot; snap != nil {
		usedVars = billingexpr.UsedVarsByHash(snap.ExprString, snap.ExprHash)
	}
	hasTokens := usage.InputTokens > 0 || usage.OutputTokens > 0 || usage.TotalTokens > 0
	normalized := &dto.Usage{
		PromptTokens: usage.InputTokens, CompletionTokens: usage.OutputTokens, TotalTokens: usage.TotalTokens,
		PromptTokensDetails: usage.InputTokenDetails, CompletionTokenDetails: usage.OutputTokenDetails,
	}
	if ok, quota, result := TryTieredSettle(info, BuildTieredTokenParams(normalized, false, usedVars)); ok {
		if !hasTokens && result != nil && !isFixedPriceSettlement(info, result) {
			return 0, result
		}
		return quota, result
	}
	if !info.PriceData.UsePrice && !hasTokens {
		return 0, nil
	}
	quota, clamp := calculateAudioQuota(QuotaInfo{
		InputDetails:  audioQuotaTokenDetails(usage.InputTokens, usage.InputTokenDetails.AudioTokens),
		OutputDetails: audioQuotaTokenDetails(usage.OutputTokens, usage.OutputTokenDetails.AudioTokens),
		ModelName:     info.GetBillingModelName(), UsePrice: info.PriceData.UsePrice, ModelPrice: info.PriceData.ModelPrice,
		ModelRatio: info.PriceData.ModelRatio, GroupRatio: info.PriceData.GroupRatioInfo.GroupRatio,
	})
	noteQuotaClamp(info, clamp)
	return quota, nil
}

func audioQuotaTokenDetails(total, audio int) TokenDetails {
	total = max(total, 0)
	audio = min(max(audio, 0), total)
	return TokenDetails{TextTokens: total - audio, AudioTokens: audio}
}

// PreWssConsumeQuota reserves the running cost and returns it for reporting.
func PreWssConsumeQuota(ctx *gin.Context, relayInfo *relaycommon.RelayInfo, usage *dto.RealtimeUsage) (int, error) {
	quota, _ := calculateRealtimeQuota(relayInfo, usage)
	if relayInfo.QuotaClamp != nil {
		return 0, relaytypes.NewErrorWithStatusCode(relayInfo.QuotaClamp, relaytypes.ErrorCodeInsufficientUserQuota, http.StatusForbidden)
	}
	if relayInfo.Billing == nil && quota > 0 {
		if apiErr := PreConsumeBilling(ctx, quota, relayInfo); apiErr != nil {
			return 0, apiErr
		}
	} else if relayInfo.Billing != nil {
		if err := relayInfo.Billing.Reserve(quota); err != nil {
			return 0, err
		}
	}
	return quota, nil
}

func PostWssConsumeQuota(ctx *gin.Context, relayInfo *relaycommon.RelayInfo, modelName string,
	usage *dto.RealtimeUsage, extraContent []*common.Message) {

	ctx.Set("user_rate_limit_actual_tokens", min(int64(common.MaxQuota), ctx.GetInt64("user_rate_limit_actual_tokens")+int64(min(common.MaxQuota, max(0, usage.InputTokens)))+int64(min(common.MaxQuota, max(0, usage.OutputTokens)))))
	quota, tieredResult := calculateRealtimeQuota(relayInfo, usage)
	modelName = relayInfo.GetBillingModelName()
	fixedPriceBilling := relayInfo.PriceData.UsePrice || isFixedPriceSettlement(relayInfo, tieredResult)
	useTimeSeconds := time.Now().Unix() - relayInfo.StartTime.Unix()

	tokenName := ctx.GetString("token_name")
	completionRatio := ratio_setting.GetCompletionRatio(modelName)
	audioRatio := ratio_setting.GetAudioRatio(modelName)
	audioCompletionRatio := ratio_setting.GetAudioCompletionRatio(modelName)

	modelRatio := relayInfo.PriceData.ModelRatio
	groupRatio := relayInfo.PriceData.GroupRatioInfo.GroupRatio
	modelPrice := relayInfo.PriceData.ModelPrice
	usePrice := relayInfo.PriceData.UsePrice

	var logContent []*common.Message
	if !usePrice {
		logContent = append(logContent, common.NewMessage("Model ratio {{model_ratio}}, completion ratio {{completion_ratio}}, audio ratio {{audio_ratio}}, audio completion ratio {{audio_completion_ratio}}, group ratio {{group_ratio}}", map[string]any{
			"model_ratio":            fmt.Sprintf("%.2f", modelRatio),
			"completion_ratio":       fmt.Sprintf("%.2f", completionRatio),
			"audio_ratio":            fmt.Sprintf("%.2f", audioRatio),
			"audio_completion_ratio": fmt.Sprintf("%.2f", audioCompletionRatio),
			"group_ratio":            fmt.Sprintf("%.2f", groupRatio),
		}))
	} else {
		logContent = append(logContent, common.NewMessage("Model price {{model_price}}, group ratio {{group_ratio}}", map[string]any{
			"model_price": fmt.Sprintf("%.2f", modelPrice),
			"group_ratio": fmt.Sprintf("%.2f", groupRatio),
		}))
	}

	// record all the consume log even if quota is 0
	if usage.TotalTokens <= 0 && usage.InputTokens <= 0 && usage.OutputTokens <= 0 && !fixedPriceBilling && quota == 0 {
		logContent = append(logContent, common.NewMessage("Possibly an upstream timeout"))
		logger.LogError(ctx, common.LogText("total tokens is 0, cannot consume quota, userId %d, channelId %d, tokenId %d, model %s， pre-consumed quota %d",
			relayInfo.UserId, relayInfo.ChannelId, relayInfo.TokenId, modelName, relayInfo.FinalPreConsumedQuota))
	} else {
		model.UpdateUserUsedQuotaAndRequestCount(relayInfo.UserId, quota)
		model.UpdateChannelUsedQuota(relayInfo.ChannelId, quota)
	}

	if err := SettleBilling(ctx, relayInfo, quota); err != nil {
		logger.LogError(ctx, common.LogText("error settling billing: %s", err.Error()))
	}

	logModel := modelName
	logContent = append(logContent, extraContent...)
	other := GenerateWssOtherInfo(ctx, relayInfo, usage, modelRatio, groupRatio,
		completionRatio, audioRatio, audioCompletionRatio, modelPrice, relayInfo.PriceData.GroupRatioInfo.GroupSpecialRatio)
	if tieredResult != nil {
		InjectTieredBillingInfo(other, relayInfo, tieredResult)
	}
	attachQuotaSaturation(ctx, relayInfo, other)
	model.RecordConsumeLog(ctx, relayInfo.UserId, model.RecordConsumeLogParams{
		ChannelId:        relayInfo.ChannelId,
		PromptTokens:     usage.InputTokens,
		CompletionTokens: usage.OutputTokens,
		ModelName:        logModel,
		TokenName:        tokenName,
		Quota:            quota,
		Content:          logContent,
		TokenId:          relayInfo.TokenId,
		UseTimeSeconds:   int(useTimeSeconds),
		IsStream:         relayInfo.IsStream,
		Group:            relayInfo.UsingGroup,
		Other:            other,
	})
}

func CalcOpenRouterCacheCreateTokens(usage dto.Usage, priceData types.PriceData) int {
	if priceData.CacheCreationRatio == 1 {
		return 0
	}
	quotaPrice := priceData.ModelRatio / common.QuotaPerUnit
	promptCacheCreatePrice := quotaPrice * priceData.CacheCreationRatio
	promptCacheReadPrice := quotaPrice * priceData.CacheRatio
	completionPrice := quotaPrice * priceData.CompletionRatio

	cost, _ := usage.Cost.(float64)
	totalPromptTokens := float64(usage.PromptTokens)
	completionTokens := float64(usage.CompletionTokens)
	promptCacheReadTokens := float64(usage.PromptTokensDetails.CachedTokens)

	value := (cost -
		totalPromptTokens*quotaPrice +
		promptCacheReadTokens*(quotaPrice-promptCacheReadPrice) -
		completionTokens*completionPrice) /
		(promptCacheCreatePrice - quotaPrice)
	quota, clamp := common.QuotaRoundChecked(value)
	if clamp != nil {
		return -1
	}
	return quota
}

func PostAudioConsumeQuota(ctx *gin.Context, relayInfo *relaycommon.RelayInfo, usage *dto.Usage, extraContent []*common.Message) {
	if usage == nil {
		usage = &dto.Usage{PromptTokens: relayInfo.GetEstimatePromptTokens(), TotalTokens: relayInfo.GetEstimatePromptTokens()}
	}

	ctx.Set("user_rate_limit_actual_tokens", min(int64(common.MaxQuota), ctx.GetInt64("user_rate_limit_actual_tokens")+int64(min(common.MaxQuota, max(0, usage.PromptTokens)))+int64(min(common.MaxQuota, max(0, usage.CompletionTokens)))))
	var tieredUsedVars map[string]bool
	if snap := relayInfo.TieredBillingSnapshot; snap != nil {
		tieredUsedVars = billingexpr.UsedVarsByHash(snap.ExprString, snap.ExprHash)
	}
	var tieredResult *billingexpr.TieredResult
	tieredOk, tieredQuota, tieredRes := TryTieredSettle(relayInfo, BuildTieredTokenParams(usage, false, tieredUsedVars))
	if tieredOk {
		tieredResult = tieredRes
	}
	fixedPriceBilling := relayInfo.PriceData.UsePrice || tieredOk && isFixedPriceSettlement(relayInfo, tieredRes)

	useTimeSeconds := time.Now().Unix() - relayInfo.StartTime.Unix()
	tokenName := ctx.GetString("token_name")
	billingModelName := relayInfo.GetBillingModelName()
	completionRatio := ratio_setting.GetCompletionRatio(billingModelName)
	audioRatio := ratio_setting.GetAudioRatio(billingModelName)
	audioCompletionRatio := ratio_setting.GetAudioCompletionRatio(billingModelName)

	modelRatio := relayInfo.PriceData.ModelRatio
	groupRatio := relayInfo.PriceData.GroupRatioInfo.GroupRatio
	modelPrice := relayInfo.PriceData.ModelPrice
	usePrice := relayInfo.PriceData.UsePrice

	quota := tieredQuota
	if !tieredOk {
		var clamp *common.QuotaClamp
		quota, clamp = calculateAudioQuota(QuotaInfo{
			InputDetails:  audioQuotaTokenDetails(usage.PromptTokens, usage.PromptTokensDetails.AudioTokens),
			OutputDetails: audioQuotaTokenDetails(usage.CompletionTokens, usage.CompletionTokenDetails.AudioTokens),
			ModelName:     billingModelName, UsePrice: usePrice, ModelPrice: modelPrice, ModelRatio: modelRatio, GroupRatio: groupRatio,
		})
		noteQuotaClamp(relayInfo, clamp)
	}

	totalTokens := usage.TotalTokens
	var logContent []*common.Message
	if !usePrice {
		logContent = append(logContent, common.NewMessage("Model ratio {{model_ratio}}, completion ratio {{completion_ratio}}, audio ratio {{audio_ratio}}, audio completion ratio {{audio_completion_ratio}}, group ratio {{group_ratio}}", map[string]any{
			"model_ratio":            fmt.Sprintf("%.2f", modelRatio),
			"completion_ratio":       fmt.Sprintf("%.2f", completionRatio),
			"audio_ratio":            fmt.Sprintf("%.2f", audioRatio),
			"audio_completion_ratio": fmt.Sprintf("%.2f", audioCompletionRatio),
			"group_ratio":            fmt.Sprintf("%.2f", groupRatio),
		}))
	} else {
		logContent = append(logContent, common.NewMessage("Model price {{model_price}}, group ratio {{group_ratio}}", map[string]any{
			"model_price": fmt.Sprintf("%.2f", modelPrice),
			"group_ratio": fmt.Sprintf("%.2f", groupRatio),
		}))
	}

	// record all the consume log even if quota is 0
	if totalTokens == 0 && !fixedPriceBilling {
		// in this case, must be some error happened
		// we cannot just return, because we may have to return the pre-consumed quota
		quota = 0
		logContent = append(logContent, common.NewMessage("Possibly an upstream timeout"))
		logger.LogError(ctx, common.LogText("total tokens is 0, cannot consume quota, userId %d, channelId %d, tokenId %d, model %s， pre-consumed quota %d",
			relayInfo.UserId, relayInfo.ChannelId, relayInfo.TokenId, billingModelName, relayInfo.FinalPreConsumedQuota))
	} else {
		model.UpdateUserUsedQuotaAndRequestCount(relayInfo.UserId, quota)
		model.UpdateChannelUsedQuota(relayInfo.ChannelId, quota)
	}

	if err := SettleBilling(ctx, relayInfo, quota); err != nil {
		logger.LogError(ctx, common.LogText("error settling billing: %s", err.Error()))
	}

	logModel := billingModelName
	logContent = append(logContent, extraContent...)
	other := GenerateAudioOtherInfo(ctx, relayInfo, usage, modelRatio, groupRatio,
		completionRatio, audioRatio, audioCompletionRatio, modelPrice, relayInfo.PriceData.GroupRatioInfo.GroupSpecialRatio)
	if tieredResult != nil {
		InjectTieredBillingInfo(other, relayInfo, tieredResult)
	}
	attachQuotaSaturation(ctx, relayInfo, other)
	model.RecordConsumeLog(ctx, relayInfo.UserId, model.RecordConsumeLogParams{
		ChannelId:        relayInfo.ChannelId,
		PromptTokens:     usage.PromptTokens,
		CompletionTokens: usage.CompletionTokens,
		ModelName:        logModel,
		TokenName:        tokenName,
		Quota:            quota,
		Content:          logContent,
		TokenId:          relayInfo.TokenId,
		UseTimeSeconds:   int(useTimeSeconds),
		IsStream:         relayInfo.IsStream,
		Group:            relayInfo.UsingGroup,
		Other:            other,
	})
	relayInfo.PerformanceOutputTokens = int64(usage.CompletionTokens)
	relayInfo.PerformanceInputTokens = int64(usage.PromptTokens)
	relayInfo.PerformanceCacheReadTokens = int64(usage.PromptTokensDetails.CachedTokens)
}

func PreConsumeTokenQuota(relayInfo *relaycommon.RelayInfo, quota int) error {
	if quota < 0 {
		return errors.New("quota cannot be negative")
	}
	if relayInfo.IsPlayground {
		return nil
	}
	// 原子预扣：检查与扣减在同一操作中完成，并发请求不可能同时通过检查后超扣。
	reserved, err := model.TryReserveTokenQuota(relayInfo.TokenId, relayInfo.TokenKey, quota, relayInfo.TokenUnlimited)
	if err != nil {
		return err
	}
	if !reserved {
		remainQuota := 0
		if token, tokenErr := model.GetTokenByKey(relayInfo.TokenKey, false); tokenErr == nil && token != nil {
			remainQuota = token.RemainQuota
		}
		return fmt.Errorf("token quota is not enough, token remain quota: %s, need quota: %s", logger.FormatQuota(remainQuota), logger.FormatQuota(quota))
	}
	return nil
}

type postConsumeQuotaResult struct {
	FundingApplied bool
	TokenApplied   bool
}

func PostConsumeQuota(relayInfo *relaycommon.RelayInfo, quota int, preConsumedQuota int, sendEmail bool) error {
	_, err := postConsumeQuotaWithResult(relayInfo, quota, preConsumedQuota, sendEmail)
	return err
}

func postConsumeQuotaWithResult(relayInfo *relaycommon.RelayInfo, quota int, preConsumedQuota int, sendEmail bool) (result postConsumeQuotaResult, err error) {

	// 1) Consume from wallet quota OR subscription item
	if relayInfo != nil && relayInfo.BillingSource == BillingSourceSubscription {
		if relayInfo.SubscriptionId == 0 {
			return result, errors.New("subscription id is missing")
		}
		delta := int64(quota)
		if delta != 0 {
			var subErr error
			if relayInfo.RequestId != "" {
				subErr = model.AdjustSubscriptionRequest(relayInfo.RequestId, delta)
			} else {
				subErr = model.PostConsumeUserSubscriptionDelta(relayInfo.SubscriptionId, delta)
			}
			if subErr != nil {
				return result, subErr
			}
			relayInfo.SubscriptionPostDelta += delta
		}
	} else {
		// Wallet
		if quota > 0 {
			err = model.DecreaseUserQuota(relayInfo.UserId, quota, false)
		} else {
			err = model.IncreaseUserQuota(relayInfo.UserId, -quota, false)
		}
		if err != nil {
			return result, err
		}
	}
	result.FundingApplied = true

	if !relayInfo.IsPlayground {
		if quota > 0 {
			err = model.DecreaseTokenQuota(relayInfo.TokenId, relayInfo.TokenKey, quota)
		} else {
			err = model.IncreaseTokenQuota(relayInfo.TokenId, relayInfo.TokenKey, -quota)
		}
		if err != nil {
			return result, err
		}
		result.TokenApplied = true
	}

	if sendEmail {
		if (quota + preConsumedQuota) != 0 {
			checkAndSendQuotaNotify(relayInfo)
		}
	}

	return result, nil
}

// A newly registered user has no selected threshold channel yet. Only a
// rejected request should notify them, even if the trial is below the site threshold.
func thresholdNotifyEnabled(settings types.UserSetting) bool {
	return common.QuotaRemindEnabled && settings.QuotaWarningEnabled && settings.NotifyType != ""
}

func checkAndSendQuotaNotify(relayInfo *relaycommon.RelayInfo) {
	if relayInfo == nil {
		return
	}
	gopool.Go(func() {
		userSetting := relayInfo.UserSetting
		if !thresholdNotifyEnabled(userSetting) {
			return
		}
		threshold := common.QuotaRemindThreshold
		if userSetting.QuotaWarningThreshold != 0 {
			threshold = int(userSetting.QuotaWarningThreshold)
		}
		// The settled balance, not this request's estimate, so concurrent requests that cross together still remind.
		balance, err := model.GetSettledUserQuota(relayInfo.UserId)
		if err != nil || balance >= threshold {
			return
		}
		// One warning per low-balance episode: latch on first send, cleared
		// only when the user's quota increases (see ClearQuotaWarnLatch).
		if !acquireQuotaWarnLatch(relayInfo.UserId) {
			return
		}
		lang := userSetting.Language
		prompt := i18n.Translate(lang, i18n.MsgNotifyQuotaLowTitle)
		content, values := quotaNotifyContent(lang, userSetting.NotifyType, prompt, logger.FormatQuota(balance))
		if err := NotifyUser(relayInfo.UserId, relayInfo.UserEmail, userSetting, dto.NewNotify(dto.NotifyTypeQuotaExceed, prompt, content, values)); err != nil {
			common.SysError(common.LogText("failed to send quota notify to user %d: %s", relayInfo.UserId, err.Error()))
		}
	})
}

func checkAndSendSubscriptionQuotaNotify(relayInfo *relaycommon.RelayInfo) {
	gopool.Go(func() {
		if relayInfo == nil {
			return
		}
		if relayInfo.SubscriptionId == 0 || relayInfo.SubscriptionAmountTotal <= 0 {
			return
		}

		userSetting := relayInfo.UserSetting
		if !thresholdNotifyEnabled(userSetting) {
			return
		}
		threshold := common.QuotaRemindThreshold
		if userSetting.QuotaWarningThreshold != 0 {
			threshold = int(userSetting.QuotaWarningThreshold)
		}

		usedAfter := relayInfo.SubscriptionAmountUsedAfterPreConsume + relayInfo.SubscriptionPostDelta
		remaining := relayInfo.SubscriptionAmountTotal - usedAfter
		if remaining >= int64(threshold) {
			return
		}

		if !acquireSubscriptionWarnLatch(relayInfo.SubscriptionId) {
			return
		}

		lang := userSetting.Language
		prompt := i18n.Translate(lang, i18n.MsgNotifySubscriptionQuotaLowTitle)
		content, values := quotaNotifyContent(lang, userSetting.NotifyType, prompt, logger.FormatQuota(int(remaining)))
		if err := NotifyUser(relayInfo.UserId, relayInfo.UserEmail, relayInfo.UserSetting, dto.NewNotify(dto.NotifyTypeQuotaExceed, prompt, content, values)); err != nil {
			common.SysError(common.LogText("failed to send subscription quota notify to user %d: %s", relayInfo.UserId, err.Error()))
		}
	})
}

// quotaWarnLatchTTL is a safety-net expiry: the latch is normally cleared the
// moment a user's quota increases (ClearQuotaWarnLatch on top-up), so this only
// caps how long a warning stays suppressed if a clear is ever missed.
const quotaWarnLatchTTL = 30 * 24 * time.Hour

func quotaWarnLatchKey(userId int) string {
	return fmt.Sprintf("quota_warned:%d", userId)
}

func subscriptionWarnLatchKey(subscriptionId int) string {
	return fmt.Sprintf("subscription_quota_warned:%d", subscriptionId)
}

// acquireQuotaWarnLatch returns true exactly once per low-balance episode: the
// first caller sets the latch and sends, later callers are suppressed until the
// latch is cleared on top-up (or the safety-net TTL expires). Without Redis the
// latch cannot persist, so we fall back to always-send (the notify limiter still
// caps volume) rather than silently dropping warnings.
func acquireQuotaWarnLatch(userId int) bool {
	if !common.RedisEnabled {
		return true
	}
	ok, err := common.RedisSetNX(quotaWarnLatchKey(userId), "1", quotaWarnLatchTTL)
	if err != nil {
		common.SysError(fmt.Sprintf("quota warn latch failed for user %d: %s", userId, err.Error()))
		return true
	}
	return ok
}

func acquireSubscriptionWarnLatch(subscriptionId int) bool {
	if !common.RedisEnabled {
		return true
	}
	ok, err := common.RedisSetNX(subscriptionWarnLatchKey(subscriptionId), "1", quotaWarnLatchTTL)
	if err != nil {
		common.SysError(fmt.Sprintf("subscription quota warn latch failed for subscription %d: %s", subscriptionId, err.Error()))
		return true
	}
	return ok
}

// ClearQuotaWarnLatch re-arms the low-balance warning for a user, called when
// their quota increases so the next drain can warn once more.
func ClearQuotaWarnLatch(userId int) {
	if !common.RedisEnabled {
		return
	}
	_ = common.RedisDel(quotaWarnLatchKey(userId))
}

// quotaNotifyContent renders a low-quota notice in the user's saved language.
// Bark and Gotify get plain text; email and webhook get HTML with the top-up
// link. values stay in the notify payload for webhook receivers.
func quotaNotifyContent(lang string, notifyType string, prompt string, remaining string) (string, []any) {
	switch notifyType {
	case types.NotifyTypeBark:
		// Bark推送使用简短文本，不支持HTML
		return i18n.Translate(lang, i18n.MsgNotifyQuotaLowBark, map[string]any{"Prompt": prompt, "Quota": remaining}), []any{prompt, remaining}
	case types.NotifyTypeGotify:
		return i18n.Translate(lang, i18n.MsgNotifyQuotaLowGotify, map[string]any{"Prompt": prompt, "Quota": remaining}), []any{prompt, remaining}
	default:
		topUpLink := PaymentReturnURL("/wallet")
		return i18n.Translate(lang, i18n.MsgNotifyQuotaLowEmail, map[string]any{"Prompt": prompt, "Quota": remaining, "Link": topUpLink}), []any{prompt, remaining, topUpLink, topUpLink}
	}
}
