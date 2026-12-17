package gemini

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
)

func buildUsageFromGeminiMetadata(metadata *dto.GeminiUsageMetadata, fallbackPromptTokens int) dto.Usage {
	usage := relayconvert.UsageFromGeminiMetadata(metadata, fallbackPromptTokens)
	if usage == nil {
		return dto.Usage{}
	}
	return *usage
}

func attachEstimatedGeminiBillingUsage(usage *dto.Usage) *dto.Usage {
	if usage != nil && usage.BillingUsage == nil {
		usage.BillingUsage = dto.NewEstimatedGeminiChatBillingUsage(usage)
	}
	return usage
}

// patchGeminiZeroCompletionUsage estimates completion tokens locally when upstream
// usageMetadata was billable but reported zero completion tokens even though output
// content was actually received. Typical case: the client aborts a stream before the
// final chunk that carries candidatesTokenCount, leaving prompt-only metadata; without
// this patch the output side would settle at zero quota.
func patchGeminiZeroCompletionUsage(c *gin.Context, info *relaycommon.RelayInfo, usage *dto.Usage, responseText string, inlineOutput geminiInlineOutput) {
	if usage == nil || usage.CompletionTokens > 0 {
		return
	}
	inlineTokens, _ := inlineOutput.estimate()
	if responseText == "" && inlineTokens == 0 {
		return
	}
	estimated := service.ResponseText2Usage(c, responseText, info.UpstreamModelName, usage.PromptTokens)
	usage.CompletionTokens = estimated.CompletionTokens
	usedInline := inlineOutput.fillZeroCompletion(usage)
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	// Settlement prefers BillingUsage, so fill the missing completion in the
	// original upstream dialect without discarding cache or modality details.
	if usage.BillingUsage != nil {
		usage.BillingUsage = dto.CloneBillingUsageWithEstimatedCompletion(usage.BillingUsage, usage.CompletionTokens)
		if usedInline && usage.BillingUsage.GeminiUsageMetadata != nil {
			// Settlement sums every AUDIO entry, so the inline estimate replaces
			// any upstream AUDIO entry (or clears it when only images were estimated).
			metadata := usage.BillingUsage.GeminiUsageMetadata
			metadata.CandidatesTokensDetails = slices.DeleteFunc(metadata.CandidatesTokensDetails, func(detail dto.GeminiPromptTokensDetails) bool {
				return strings.EqualFold(strings.TrimSpace(detail.Modality), "AUDIO")
			})
			if audioTokens := usage.CompletionTokenDetails.AudioTokens; audioTokens > 0 {
				metadata.CandidatesTokensDetails = append(metadata.CandidatesTokensDetails, dto.GeminiPromptTokensDetails{Modality: "AUDIO", TokenCount: audioTokens})
			}
		}
	} else {
		usage.BillingUsage = dto.NewEstimatedGeminiChatBillingUsage(usage)
	}
}

func geminiResponseUsageText(response *dto.GeminiChatResponse) string {
	if response == nil {
		return ""
	}
	var text strings.Builder
	for _, candidate := range response.Candidates {
		for _, part := range candidate.Content.Parts {
			if part.Text != "" {
				text.WriteString(part.Text)
			}
			// Function calls are most of an agent turn's output.
			if part.FunctionCall != nil {
				text.WriteString(part.FunctionCall.FunctionName)
				args, _ := common.Marshal(part.FunctionCall.Arguments)
				text.Write(args)
			}
		}
	}
	return text.String()
}

// geminiGroundingCounter accumulates Google Search grounding across one
// upstream response (every stream frame and candidate). Gemini 3 bills each
// unique non-empty search query ("we ignore the empty web search queries when
// counting unique queries", ai.google.dev/gemini-api/docs/google-search);
// Gemini 2.5 and older bill once per grounded prompt, counted here when the
// response carries any search query. Both quantities are recorded and the
// tool price table decides which one costs money for a model. Image-search
// queries count like web-search queries; Google documents no separate rule.
// Google documents no response field holding the billed count, so the unique
// query set is the best available evidence, not a guaranteed match.
type geminiGroundingCounter struct {
	queries map[string]struct{}
}

func (g *geminiGroundingCounter) observe(response *dto.GeminiChatResponse) {
	for _, candidate := range response.Candidates {
		metadata := candidate.GroundingMetadata
		if metadata == nil {
			continue
		}
		for _, query := range slices.Concat(metadata.WebSearchQueries, metadata.ImageSearchQueries) {
			query = strings.TrimSpace(query)
			if query == "" {
				continue
			}
			if g.queries == nil {
				g.queries = make(map[string]struct{})
			}
			g.queries[query] = struct{}{}
		}
	}
}

func (g *geminiGroundingCounter) commit(info *relaycommon.RelayInfo) {
	if len(g.queries) == 0 {
		return
	}
	info.SetBillableToolCount(dto.BuildInToolGoogleSearch, len(g.queries))
	info.SetBillableToolCount(relaycommon.GoogleSearchGroundedPromptTool, 1)
}

func observeGeminiFinishReason(info *relaycommon.RelayInfo, response *dto.GeminiChatResponse) {
	if len(response.Candidates) == 0 && response.PromptFeedback != nil &&
		response.PromptFeedback.BlockReason != nil && *response.PromptFeedback.BlockReason != "" {
		info.ObserveFinishReason("prompt_blocked:" + *response.PromptFeedback.BlockReason)
		return
	}
	for _, candidate := range response.Candidates {
		if candidate.FinishReason != nil && *candidate.FinishReason != "FINISH_REASON_UNSPECIFIED" {
			info.ObserveFinishReason(*candidate.FinishReason)
		}
	}
}

func countGeminiBillableFunctionCalls(info *relaycommon.RelayInfo, response *dto.GeminiChatResponse) {
	if info == nil || response == nil {
		return
	}
	for _, candidate := range response.Candidates {
		for _, part := range candidate.Content.Parts {
			if part.FunctionCall == nil {
				continue
			}
			if part.FunctionCall.WillContinue != nil && *part.FunctionCall.WillContinue {
				continue
			}
			info.CountBillableToolCall(dto.BuildInCallFunctionCall, part.FunctionCall.FunctionName)
		}
	}
}

func buildUsageFromGeminiResponse(c *gin.Context, info *relaycommon.RelayInfo, response *dto.GeminiChatResponse) dto.Usage {
	metadata := response.GetUsageMetadata()
	var inlineOutput geminiInlineOutput
	inlineOutput.observe(response)
	var usage *dto.Usage
	if dto.HasGeminiUsageMetadataTokens(metadata) {
		mapped := buildUsageFromGeminiMetadata(metadata, info.GetEstimatePromptTokens())
		usage = &mapped
		if usage.CompletionTokens == 0 {
			patchGeminiZeroCompletionUsage(c, info, usage, geminiResponseUsageText(response), inlineOutput)
		}
	} else {
		usage = service.ResponseText2Usage(c, geminiResponseUsageText(response), info.GetUpstreamModelName(), info.GetEstimatePromptTokens())
		if inlineOutput.fillZeroCompletion(usage) {
			usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
		}
	}
	if usage.CompletionTokenDetails.ImageTokens <= 0 {
		applyGeminiImageOutputUsage(c, info, usage, geminiImageOutputTokens(info, response))
	}
	return *attachEstimatedGeminiBillingUsage(usage)
}

const (
	// geminiInlineImageCompletionTokens is the completion estimate for one
	// inline image when upstream reports no completion tokens and dimensions
	// cannot be decoded.
	geminiInlineImageCompletionTokens = 1400
	// geminiAudioTokensPerSecond is Gemini's audio token rate: "Audio tokens
	// correspond to 25 tokens per second of audio"
	// (ai.google.dev/gemini-api/docs/pricing).
	geminiAudioTokensPerSecond = 25
)

// geminiInlineOutput estimates the completion tokens of inline media when
// upstream usageMetadata does not report them. Decodable image/* parts are
// priced by geminiImageOutputTokens using exact dimension tiers; non-decodable
// valid base64 image/* parts fall back to geminiInlineImageCompletionTokens.
// PCM audio (audio/l16 or audio/pcm with a rate, as Gemini TTS returns) counts
// geminiAudioTokensPerSecond from the 16-bit sample count.
type geminiInlineOutput struct {
	images int
	audio  time.Duration
}

func (o *geminiInlineOutput) observe(response *dto.GeminiChatResponse) {
	if response == nil {
		return
	}
	for _, candidate := range response.Candidates {
		for _, part := range candidate.Content.Parts {
			if part.Thought || part.InlineData == nil {
				continue
			}
			mediaType, params, err := mime.ParseMediaType(part.InlineData.MimeType)
			if err != nil {
				continue
			}
			if strings.HasPrefix(mediaType, "image/") {
				data := strings.TrimSpace(part.InlineData.Data)
				if data == "" {
					continue
				}
				if decodedLen, bErr := base64.StdEncoding.ValidateString(data); bErr != nil || decodedLen == 0 {
					continue
				}
				if cfg, _, _, dErr := service.DecodeBase64ImageData(data); dErr == nil && cfg.Width > 0 && cfg.Height > 0 {
					// Handled with exact dimension-based token tiers by geminiImageOutputTokens.
					continue
				}
				o.images++
				continue
			}
			o.audio += geminiPCMDuration(mediaType, params, part.InlineData.Data)
		}
	}
}

// geminiImageOutputTokens maps delivered image dimensions to the model's
// output token tiers. Division avoids overflowing on untrusted dimensions.
func geminiImageOutputTokens(info *relaycommon.RelayInfo, response *dto.GeminiChatResponse) float64 {
	upstream := strings.ToLower(info.GetUpstreamModelName())
	original := strings.ToLower(info.OriginModelName)
	var tokens float64
	for _, candidate := range response.Candidates {
		for _, part := range candidate.Content.Parts {
			if part.Thought || part.InlineData == nil || part.InlineData.Data == "" ||
				!strings.HasPrefix(strings.ToLower(part.InlineData.MimeType), "image/") {
				continue
			}
			config, _, _, err := service.DecodeBase64ImageData(part.InlineData.Data)
			if err != nil || config.Width <= 0 || config.Height <= 0 {
				continue
			}
			count := geminiImageTokensForDimensions(upstream, config.Width, config.Height)
			if count == 0 {
				count = geminiImageTokensForDimensions(original, config.Width, config.Height)
			}
			if count == 0 {
				// shortcut: unknown compatible models keep the historic per-image estimate until their token tiers are known.
				count = 1400
			}
			tokens += float64(count)
		}
	}
	return tokens
}

func geminiImageTokensForDimensions(model string, width, height int) int {
	switch {
	case strings.Contains(model, "gemini-3.1-flash-lite-image"):
		return 1120
	case strings.Contains(model, "gemini-3.1-flash-image"), strings.Contains(model, "nano-banana-2"):
		switch {
		case width <= 600_000/height:
			return 747
		case width <= 2_500_000/height:
			return 1120
		case width <= 10_000_000/height:
			return 1680
		default:
			return 2520
		}
	case strings.Contains(model, "gemini-3-pro-image"), strings.Contains(model, "nano-banana-pro"):
		if width <= 10_000_000/height {
			return 1120
		}
		return 2000
	case strings.Contains(model, "gemini-2.5-flash-image"), strings.Contains(model, "nano-banana"):
		return 1290
	}
	return 0
}

func applyGeminiImageOutputUsage(c *gin.Context, info *relaycommon.RelayInfo, usage *dto.Usage, estimated float64) {
	if estimated <= 0 || usage.CompletionTokenDetails.ImageTokens > 0 {
		return
	}
	bound := func(value float64) int {
		count, clamp := common.QuotaRoundChecked(value)
		if clamp != nil && info.QuotaClamp == nil {
			info.QuotaClamp = clamp
		}
		return count
	}
	imageTokens := bound(estimated)
	details := &usage.CompletionTokenDetails
	details.ImageTokens = imageTokens
	nonImage := float64(max(details.TextTokens, 0)) + float64(max(details.AudioTokens, 0)) + float64(max(details.ReasoningTokens, 0))
	clone := dto.CloneBillingUsage(usage.BillingUsage)
	if clone == nil || clone.GeminiUsageMetadata == nil || clone.Estimated {
		// Locally counted completion was derived from returned text only.
		nonImage = max(nonImage, float64(usage.CompletionTokens))
	}
	usage.CompletionTokens = bound(max(float64(usage.CompletionTokens), nonImage+float64(imageTokens)))
	usage.TotalTokens = bound(max(float64(usage.TotalTokens), float64(max(usage.PromptTokens, 0))+float64(usage.CompletionTokens)))

	// Keep the provider's input and cache metadata intact. Billing prefers
	// this snapshot over the top-level counters when it reads img_o.
	if clone != nil && clone.GeminiUsageMetadata != nil {
		metadata := clone.GeminiUsageMetadata
		metadata.CandidatesTokenCount = max(usage.CompletionTokens-max(details.ReasoningTokens, 0), 0)
		metadata.TotalTokenCount = usage.TotalTokens
		metadata.CandidatesTokensDetails = slices.DeleteFunc(metadata.CandidatesTokensDetails, func(detail dto.GeminiPromptTokensDetails) bool {
			return strings.EqualFold(strings.TrimSpace(detail.Modality), "IMAGE")
		})
		metadata.CandidatesTokensDetails = append(metadata.CandidatesTokensDetails, dto.GeminiPromptTokensDetails{Modality: "IMAGE", TokenCount: imageTokens})
		clone.Estimated = true
		usage.BillingUsage = clone
	} else {
		usage.BillingUsage = dto.NewEstimatedGeminiChatBillingUsage(usage)
	}
	common.SetContextKey(c, constant.ContextKeyLocalCountTokens, true)
}

func (o geminiInlineOutput) audioTokens() int {
	if o.audio <= 0 {
		return 0
	}
	secs := int64(o.audio / time.Second)
	rem := int64(o.audio % time.Second)
	remTokens := (rem*geminiAudioTokensPerSecond + int64(time.Second) - 1) / int64(time.Second)
	return common.QuotaFromFloat(float64(secs)*geminiAudioTokensPerSecond + float64(remTokens))
}

func (o geminiInlineOutput) estimate() (completionTokens int, audioTokens int) {
	audioTokens = o.audioTokens()
	completionTokens = common.QuotaFromFloat(float64(o.images)*geminiInlineImageCompletionTokens + float64(audioTokens))
	audioTokens = min(audioTokens, completionTokens)
	return completionTokens, audioTokens
}

// fillZeroCompletion uses the inline estimate when usage has no completion
// tokens, recording the audio part as audio output so tiered expressions price
// it with ao. It reports whether the estimate was applied.
func (o geminiInlineOutput) fillZeroCompletion(usage *dto.Usage) bool {
	completionTokens, audioTokens := o.estimate()
	if completionTokens == 0 || usage.CompletionTokens != 0 {
		return false
	}
	usage.CompletionTokens = completionTokens
	usage.CompletionTokenDetails.AudioTokens = audioTokens
	return true
}

// geminiPCMDuration returns the length of base64 16-bit PCM audio, or 0 when
// the mediaType is not PCM, its rate or channel count is implausible, or the
// data is not valid base64 holding whole 16-bit samples.
func geminiPCMDuration(mediaType string, params map[string]string, data string) time.Duration {
	if mediaType != "audio/l16" && mediaType != "audio/pcm" {
		return 0
	}
	rate, err := strconv.Atoi(params["rate"])
	if err != nil || rate < 8000 || rate > 192000 {
		return 0
	}
	channels := 1
	if value, ok := params["channels"]; ok {
		channels, err = strconv.Atoi(value)
		if err != nil || channels < 1 || channels > 8 {
			return 0
		}
	}
	decodedLen, err := base64.StdEncoding.ValidateString(data)
	if err != nil || decodedLen == 0 {
		return 0
	}
	pcmBytes := int64(decodedLen)
	bytesPerSecond := int64(rate * channels * 2)
	if pcmBytes%int64(channels*2) != 0 {
		return 0
	}
	return time.Duration(pcmBytes/bytesPerSecond)*time.Second +
		time.Duration(pcmBytes%bytesPerSecond)*time.Second/time.Duration(bytesPerSecond)
}

func responseGeminiChat2OpenAI(c *gin.Context, response *dto.GeminiChatResponse) *dto.OpenAITextResponse {
	return relayconvert.ResponseGeminiChat2OpenAI(helper.GetResponseID(c), common.GetTimestamp(), response)
}

func streamResponseGeminiChat2OpenAI(geminiResponse *dto.GeminiChatResponse) (*dto.ChatCompletionsStreamResponse, bool) {
	return relayconvert.StreamResponseGeminiChat2OpenAI(geminiResponse)
}

func handleStream(c *gin.Context, info *relaycommon.RelayInfo, resp *dto.ChatCompletionsStreamResponse) error {
	streamData, err := common.Marshal(resp)
	if err != nil {
		return fmt.Errorf("failed to marshal stream response: %w", err)
	}
	err = openai.HandleStreamFormat(c, info, string(streamData), info.ChannelSetting.ForceFormat, info.ChannelSetting.ThinkingToContent)
	if err != nil {
		return fmt.Errorf("failed to handle stream format: %w", err)
	}
	return nil
}

func handleFinalStream(c *gin.Context, info *relaycommon.RelayInfo, resp *dto.ChatCompletionsStreamResponse) error {
	streamData, err := common.Marshal(resp)
	if err != nil {
		return fmt.Errorf("failed to marshal stream response: %w", err)
	}
	openai.HandleFinalResponse(c, info, string(streamData), resp.Id, resp.Created, resp.Model, resp.GetSystemFingerprint(), resp.Usage, false)
	return nil
}

func geminiStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response, callback func(data string, geminiResponse *dto.GeminiChatResponse) bool) (*dto.Usage, *types.NewAPIError) {
	var usage = &dto.Usage{}
	var imageOutputTokens float64
	var inlineOutput geminiInlineOutput
	var hasBillableUsageMetadata bool
	var streamErr error
	var accumulatedUsageMetadata *dto.GeminiUsageMetadata
	var grounding geminiGroundingCounter
	responseText := strings.Builder{}

	if streamErr := helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
		var geminiResponse dto.GeminiChatResponse
		if err := common.UnmarshalJsonStr(data, &geminiResponse); err != nil {
			streamErr = fmt.Errorf("unmarshal Gemini stream response: %w", err)
			sr.Stop(streamErr)
			return
		}

		if len(geminiResponse.Candidates) == 0 && geminiResponse.PromptFeedback != nil && geminiResponse.PromptFeedback.BlockReason != nil {
			info.PerformanceBusinessRejection = true
			common.SetContextKey(c, constant.ContextKeyAdminRejectReason, fmt.Sprintf("gemini_block_reason=%s", *geminiResponse.PromptFeedback.BlockReason))
		}
		info.ObserveResponseModel(ojson.Get(data, "modelVersion").Str)
		for _, candidate := range geminiResponse.Candidates {
			if candidate.FinishReason == nil || *candidate.FinishReason == "" || *candidate.FinishReason == "FINISH_REASON_UNSPECIFIED" {
				continue
			}
			switch *candidate.FinishReason {
			case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "IMAGE_SAFETY", "IMAGE_PROHIBITED_CONTENT", "IMAGE_RECITATION":
				info.PerformanceBusinessRejection = true
			}
			info.StreamStatus.MarkCompleted()
		}

		// Commit on every frame so a client abort keeps the queries seen so far.
		grounding.observe(&geminiResponse)
		grounding.commit(info)
		countGeminiBillableFunctionCalls(info, &geminiResponse)
		observeGeminiFinishReason(info, &geminiResponse)

		// 统计图片和音频输出
		inlineOutput.observe(&geminiResponse)
		responseText.WriteString(geminiResponseUsageText(&geminiResponse))

		// 更新使用量统计
		if metadata := geminiResponse.GetUsageMetadata(); dto.HasGeminiUsageMetadataTokens(metadata) {
			accumulatedUsageMetadata = dto.MergeGeminiUsageMetadataNonZero(accumulatedUsageMetadata, metadata)
			mappedUsage := buildUsageFromGeminiMetadata(accumulatedUsageMetadata, info.GetEstimatePromptTokens())
			*usage = mappedUsage
			hasBillableUsageMetadata = true
		}

		if usage.CompletionTokenDetails.ImageTokens <= 0 {
			imageOutputTokens += geminiImageOutputTokens(info, &geminiResponse)
		}

		if !callback(data, &geminiResponse) {
			if isGeminiDownstreamStop(c, info) {
				sr.Stop(nil)
				return
			}
			streamErr = errors.New("Gemini stream callback stopped")
			sr.Stop(streamErr)
		}
	}); streamErr != nil {
		return nil, streamErr
	}
	info.StreamStatus.RequireTerminal()

	if !hasBillableUsageMetadata {
		if info.ReceivedResponseCount > 0 {
			usage = service.ResponseText2Usage(c, responseText.String(), info.UpstreamModelName, info.GetEstimatePromptTokens())
		} else {
			usage = &dto.Usage{}
		}
		if inlineOutput.fillZeroCompletion(usage) {
			usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
			common.SetContextKey(c, constant.ContextKeyLocalCountTokens, true)
		}
	} else {
		patchGeminiZeroCompletionUsage(c, info, usage, responseText.String(), inlineOutput)
	}
	applyGeminiImageOutputUsage(c, info, usage, imageOutputTokens)
	attachEstimatedGeminiBillingUsage(usage)

	if streamErr != nil {
		return usage, types.NewOpenAIError(streamErr, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	if info.StreamStatus != nil && !info.StreamStatus.IsNormalEnd() {
		logger.LogWarn(c, common.LogText("Gemini stream ended unexpectedly: %s", info.StreamStatus.Summary()))
	}

	return usage, nil
}

func isGeminiDownstreamStop(c *gin.Context, info *relaycommon.RelayInfo) bool {
	if c != nil && c.Request != nil && c.Request.Context().Err() != nil {
		return true
	}
	return info != nil && info.StreamStatus != nil &&
		info.StreamStatus.EndReason == relaycommon.StreamEndReasonClientGone
}

func GeminiChatStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	id := helper.GetResponseID(c)
	createAt := common.GetTimestamp()
	finishReason := constant.FinishReasonStop
	sawToolCall := false
	finishEmitted := false
	toolCallIndexByChoice := make(map[int]map[string]int)
	nextToolCallIndexByChoice := make(map[int]int)
	sawOutput := false

	usage, err := geminiStreamHandler(c, info, resp, func(data string, geminiResponse *dto.GeminiChatResponse) bool {
		response, isStop := streamResponseGeminiChat2OpenAI(geminiResponse)
		for choiceIdx := range response.Choices {
			delta := &response.Choices[choiceIdx].Delta
			if len(delta.ToolCalls) > 0 || strings.TrimSpace(delta.GetContentString()) != "" ||
				strings.TrimSpace(delta.GetReasoningContent()) != "" {
				sawOutput = true
			}
		}

		response.Id = id
		response.Created = createAt
		response.Model = info.UpstreamModelName

		hasUpstreamFinish := isStop
		upstreamNonStopReason := ""
		hasDelta := false
		for choiceIdx := range response.Choices {
			choice := &response.Choices[choiceIdx]
			if choice.FinishReason != nil && *choice.FinishReason != "" {
				hasUpstreamFinish = true
				if upstreamNonStopReason == "" {
					upstreamNonStopReason = *choice.FinishReason
				}
				choice.FinishReason = nil
			}
			choiceKey := choice.Index
			if len(choice.Delta.ToolCalls) > 0 {
				sawToolCall = true
			}
			for toolIdx := range choice.Delta.ToolCalls {
				tool := &choice.Delta.ToolCalls[toolIdx]
				if tool.ID == "" {
					continue
				}
				m := toolCallIndexByChoice[choiceKey]
				if m == nil {
					m = make(map[string]int)
					toolCallIndexByChoice[choiceKey] = m
				}
				if idx, ok := m[tool.ID]; ok {
					tool.SetIndex(idx)
					continue
				}
				idx := nextToolCallIndexByChoice[choiceKey]
				nextToolCallIndexByChoice[choiceKey] = idx + 1
				m[tool.ID] = idx
				tool.SetIndex(idx)
			}
			if choice.Delta.GetContentString() != "" ||
				choice.Delta.GetReasoningContent() != "" ||
				len(choice.Delta.ToolCalls) > 0 ||
				len(choice.Delta.Annotations) > 0 {
				hasDelta = true
			}
		}

		if upstreamNonStopReason != "" {
			finishReason = upstreamNonStopReason
		} else if sawToolCall && finishReason == constant.FinishReasonStop {
			finishReason = constant.FinishReasonToolCalls
		}

		logger.LogDebug(c, "info.SendResponseCount = %d", info.SendResponseCount)
		if info.SendResponseCount == 0 && (hasDelta || hasUpstreamFinish) {
			// send first response
			emptyResponse := helper.GenerateStartEmptyResponse(id, createAt, info.UpstreamModelName, nil)
			// Claude message_start is emitted from this first OpenAI chunk.
			// Carry upstream usage when the current Gemini frame provided it.
			emptyResponse.Usage = response.Usage
			if response.IsToolCall() {
				if len(emptyResponse.Choices) > 0 && len(response.Choices) > 0 {
					toolCalls := response.Choices[0].Delta.ToolCalls
					copiedToolCalls := make([]dto.ToolCallResponse, len(toolCalls))
					for idx := range toolCalls {
						copiedToolCalls[idx] = toolCalls[idx]
						copiedToolCalls[idx].Function.Arguments = ""
					}
					emptyResponse.Choices[0].Delta.ToolCalls = copiedToolCalls
				}
				err := handleStream(c, info, emptyResponse)
				if err != nil {
					logger.LogError(c, err.Error())
				}
				response.ClearToolCalls()
			} else {
				err := handleStream(c, info, emptyResponse)
				if err != nil {
					logger.LogError(c, err.Error())
				}
			}
		}

		if hasDelta && !finishEmitted {
			err := handleStream(c, info, response)
			if err != nil {
				logger.LogError(c, err.Error())
			}
		}
		if hasUpstreamFinish && !finishEmitted {
			if info.RelayFormat != types.RelayFormatClaude {
				_ = handleStream(c, info, helper.GenerateStopResponse(id, createAt, info.UpstreamModelName, finishReason))
				finishEmitted = true
			}
		}
		return true
	})

	if err != nil {
		return usage, err
	}

	// Bytes are already committed, so this cannot fail over (mirrors the OpenAI
	// adapter's post-start case): surface it as an error so it is logged and not
	// billed as a good reply, and let the client resend.
	if !sawOutput && info.RelayFormat != types.RelayFormatGemini &&
		operation_setting.GetMonitorSetting().DisableOnEmptyResponse {
		// Cannot fail over, but it is still an empty answer from this lane.
		service.RecordEmptyResponseFailure(info.ChannelId)
		return usage, types.NewOpenAIError(
			errors.New("the upstream provider returned an empty reply after the response had already started, so it could not be retried automatically. Send the message again"),
			types.ErrorCodeChannelEmptyResponse, http.StatusServiceUnavailable,
			types.ErrOptionWithSkipRetry(), types.ErrOptionWithSkipDisable())
	}

	// The relay closed the stream before Gemini's terminal chunk (finishReason and
	// usage): only the thinking reached the client (a Vertex relay, 2026-10-07), and it
	// was logged a success while the client saw no finish reason. Bytes are committed,
	// so no failover; end with an error the client can show, unbilled.
	if sawOutput && info.RelayFormat != types.RelayFormatGemini && info.StreamStatus != nil &&
		info.StreamStatus.EndReason == relaycommon.StreamEndReasonEOF &&
		info.StreamStatus.ResponseOutcome() == string(relaycommon.ResponseOutcomeUnknown) {
		openai.SendPendingThinkClose(c, info, id, createAt)
		return usage, types.NewOpenAIError(
			errors.New("the provider ended this reply before it finished, so it was not charged. Send it again"),
			types.ErrorCodeBadResponse, http.StatusBadGateway,
			types.ErrOptionWithSkipRetry(), types.ErrOptionWithStreamTruncated())
	}

	if info.RelayFormat != types.RelayFormatClaude && info.SendResponseCount > 0 && !finishEmitted && !isGeminiDownstreamStop(c, info) {
		_ = handleStream(c, info, helper.GenerateStopResponse(id, createAt, info.UpstreamModelName, finishReason))
	}

	response := helper.GenerateFinalUsageResponse(id, createAt, info.UpstreamModelName, *usage)
	if info.RelayFormat == types.RelayFormatClaude && info.ClaudeConvertInfo != nil && !info.ClaudeConvertInfo.Done {
		response = helper.GenerateStopResponse(id, createAt, info.UpstreamModelName, finishReason)
		response.Usage = usage
	}
	openai.SendPendingThinkClose(c, info, id, createAt)
	handleErr := handleFinalStream(c, info, response)
	if handleErr != nil {
		common.SysLog(common.LogText("send final response failed: %s", handleErr.Error()))
	}
	return usage, nil
}

func GeminiChatHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	service.CloseResponseBodyGracefully(resp)
	logger.LogDebug(c, "Gemini response body: %s", common.ElideBase64(string(responseBody)))
	var geminiResponse dto.GeminiChatResponse
	err = common.Unmarshal(responseBody, &geminiResponse)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	info.ObserveResponseModel(ojson.GetBytes(responseBody, "modelVersion").Str)
	var grounding geminiGroundingCounter
	grounding.observe(&geminiResponse)
	grounding.commit(info)
	countGeminiBillableFunctionCalls(info, &geminiResponse)
	observeGeminiFinishReason(info, &geminiResponse)
	if len(geminiResponse.Candidates) == 0 {
		usage := buildUsageFromGeminiResponse(c, info, &geminiResponse)

		var newAPIError *types.NewAPIError
		if geminiResponse.PromptFeedback != nil && geminiResponse.PromptFeedback.BlockReason != nil {
			info.PerformanceBusinessRejection = true
			common.SetContextKey(c, constant.ContextKeyAdminRejectReason, fmt.Sprintf("gemini_block_reason=%s", *geminiResponse.PromptFeedback.BlockReason))
			newAPIError = types.NewOpenAIError(
				errors.New("request blocked by Gemini API: "+*geminiResponse.PromptFeedback.BlockReason),
				types.ErrorCodePromptBlocked,
				http.StatusBadRequest,
			)
		} else {
			common.SetContextKey(c, constant.ContextKeyAdminRejectReason, "gemini_empty_candidates")
			newAPIError = types.NewOpenAIError(
				errors.New("empty response from Gemini API"),
				types.ErrorCodeEmptyResponse,
				http.StatusInternalServerError,
			)
		}

		service.ResetStatusCode(newAPIError, c.GetString("status_code_mapping"))
		service.SetPublicUpstreamError(newAPIError)

		switch info.RelayFormat {
		case types.RelayFormatClaude:
			c.JSON(newAPIError.PublicStatusCode(), gin.H{
				"type":  "error",
				"error": newAPIError.ToClaudeError(common.UpstreamAddresses(c)...),
			})
		default:
			c.JSON(newAPIError.PublicStatusCode(), gin.H{
				"error": newAPIError.ToOpenAIError(common.UpstreamAddresses(c)...),
			})
		}
		return &usage, nil
	}
	fullTextResponse := responseGeminiChat2OpenAI(c, &geminiResponse)
	fullTextResponse.Model = info.UpstreamModelName
	usage := buildUsageFromGeminiResponse(c, info, &geminiResponse)

	// Image payloads are valid output even when no text was returned.
	var imageCount int
	for _, candidate := range geminiResponse.Candidates {
		for _, part := range candidate.Content.Parts {
			if !part.Thought && part.InlineData != nil && part.InlineData.Data != "" && strings.HasPrefix(strings.ToLower(part.InlineData.MimeType), "image/") {
				imageCount++
			}
		}
	}

	fullTextResponse.Usage = usage

	// Same rule as the OpenAI adapter: a candidate made only of thought parts
	// (MAX_TOKENS after thinking ate the budget) or a safety stop converts to
	// empty content and reached the client as a billable 200. Images are real
	// output with no text, so they are exempt. A content block is the prompt's
	// doing and never counts against the lane; everything else (a budget spent
	// on thought, a malformed call, no candidates at all) feeds the empty
	// response counter like the OpenAI adapter does, so a lane that answers
	// nothing on every long request can still be pulled.
	if imageCount == 0 && info.RelayFormat != types.RelayFormatGemini &&
		operation_setting.GetMonitorSetting().DisableOnEmptyResponse &&
		!openai.OpenAIResponseHasOutput(fullTextResponse) {
		reason, filtered := geminiEmptyReason(&geminiResponse)
		return nil, types.NewOpenAIError(
			fmt.Errorf("%s (finishReason=%s)", openai.EmptyResponseMessage(filtered), reason),
			types.ErrorCodeChannelEmptyResponse, http.StatusTooManyRequests,
			openai.EmptyResponseOptions(info, filtered)...)
	}

	switch info.RelayFormat {
	case types.RelayFormatOpenAI:
		responseBody, err = common.Marshal(fullTextResponse)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
	case types.RelayFormatClaude:
		convertResult, err := service.ConvertResponse(c, info, types.RelayFormatClaude, fullTextResponse)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		claudeRespStr, err := common.Marshal(convertResult.Value)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		responseBody = claudeRespStr
	case types.RelayFormatGemini:
		break
	}

	service.IOCopyBytesGracefully(c, resp, responseBody)

	return &usage, nil
}

func GeminiEmbeddingHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	responseBody, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return nil, types.NewOpenAIError(readErr, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}

	var geminiResponse dto.GeminiBatchEmbeddingResponse
	if jsonErr := common.Unmarshal(responseBody, &geminiResponse); jsonErr != nil {
		return nil, types.NewOpenAIError(jsonErr, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}

	// convert to openai format response
	openAIResponse := dto.OpenAIEmbeddingResponse{
		Object: "list",
		Data:   make([]dto.OpenAIEmbeddingResponseItem, 0, len(geminiResponse.Embeddings)),
		Model:  info.UpstreamModelName,
	}

	for i, embedding := range geminiResponse.Embeddings {
		openAIResponse.Data = append(openAIResponse.Data, dto.OpenAIEmbeddingResponseItem{
			Object:    "embedding",
			Embedding: embedding.Values,
			Index:     i,
		})
	}

	// calculate usage
	// https://ai.google.dev/gemini-api/docs/pricing?hl=zh-cn#text-embedding-004
	// Google has not yet clarified how embedding models will be billed
	// refer to openai billing method to use input tokens billing
	// https://platform.openai.com/docs/guides/embeddings#what-are-embeddings
	var usage *dto.Usage
	if upstream := geminiResponse.UsageMetadata.GeminiUsageMetadata(); upstream != nil {
		upstreamUsage := buildUsageFromGeminiMetadata(upstream, info.GetEstimatePromptTokens())
		usage = &upstreamUsage
	} else {
		usage = service.ResponseText2Usage(c, "", info.UpstreamModelName, info.GetEstimatePromptTokens())
	}
	openAIResponse.Usage = *usage

	jsonResponse, jsonErr := common.Marshal(openAIResponse)
	if jsonErr != nil {
		return nil, types.NewOpenAIError(jsonErr, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}

	service.IOCopyBytesGracefully(c, resp, jsonResponse)
	return usage, nil
}

func GeminiImageHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)
	var upstream dto.GeminiImageResponse
	if err := common.DecodeJsonBody(resp.Body, &upstream); err != nil {
		return nil, types.NewErrorWithStatusCode(errors.New(i18n.T(c, i18n.MsgRelayImagenInvalidReply)), types.ErrorCodeBadResponseBody, http.StatusBadGateway)
	}
	format := info.RelayFormat
	if info.GetChannelType() != constant.ChannelTypeVertexAi || strings.HasPrefix(info.RequestURLPath, "/v1/completions") {
		format = types.RelayFormatOpenAIImage
	}
	images := make([]dto.ImageData, 0, len(upstream.Predictions))
	var markdown []string
	filtered := 0
	for _, prediction := range upstream.Predictions {
		if prediction.RaiFilteredReason != "" {
			filtered++
			continue
		}
		payload := strings.TrimSpace(prediction.BytesBase64Encoded)
		if payload == "" {
			continue
		}
		images = append(images, dto.ImageData{B64Json: payload})
		if format == types.RelayFormatOpenAI {
			mime := "image/png"
			switch prediction.MimeType {
			case "image/jpeg", "image/webp":
				mime = prediction.MimeType
			}
			markdown = append(markdown, "![image](data:"+mime+";base64,"+payload+")")
		}
	}
	if len(images) == 0 && filtered > 0 && filtered == len(upstream.Predictions) {
		return nil, types.NewErrorWithStatusCode(errors.New(i18n.T(c, i18n.MsgRelayImagenFiltered)), types.ErrorCodeBadResponseBody, http.StatusUnprocessableEntity, types.ErrOptionWithSkipRetry())
	}
	if len(images) > dto.MaxImageN {
		return nil, types.NewErrorWithStatusCode(errors.New(i18n.T(c, i18n.MsgRelayImagenInvalidReply)), types.ErrorCodeBadResponseBody, http.StatusBadGateway)
	}
	if len(images) == 0 {
		return nil, types.NewErrorWithStatusCode(errors.New(i18n.T(c, i18n.MsgRelayImagenEmpty)), types.ErrorCodeBadResponseBody, http.StatusBadGateway)
	}
	info.UpdateImageCount(int64(len(images)))
	// Imagen reports no token usage. Preserve the existing estimate of 258 tokens per image.
	tokens := 258 * len(images)
	usage := &dto.Usage{PromptTokens: tokens, TotalTokens: tokens}
	now := common.GetTimestamp()
	var reply any
	if info.IsStream {
		helper.SetEventStreamHeaders(c)
		info.SetFirstResponseTime()
	}
	switch format {
	case types.RelayFormatOpenAI:
		id := helper.GetResponseID(c)
		content := strings.Join(markdown, "\n")
		if info.IsStream {
			chunk := helper.GenerateStartEmptyResponse(id, now, info.OriginModelName, nil)
			chunk.Choices[0].Delta.Content = &content
			if helper.ObjectData(c, chunk) == nil && helper.ObjectData(c, helper.GenerateStopResponse(id, now, info.OriginModelName, "stop")) == nil {
				if info.ShouldIncludeUsage {
					_ = helper.ObjectData(c, helper.GenerateFinalUsageResponse(id, now, info.OriginModelName, *usage))
				}
				helper.Done(c)
			}
			return usage, nil
		}
		reply = dto.OpenAITextResponse{
			Id: id, Created: now, Model: info.OriginModelName, Object: "chat.completion", Usage: *usage,
			Choices: []dto.OpenAITextResponseChoice{{Message: dto.Message{Role: "assistant", Content: content}, FinishReason: "stop"}},
		}
	case types.RelayFormatOpenAIResponses:
		reply = imagenResponsesReply(c, info, now, images, tokens)
		if info.IsStream {
			return usage, nil
		}
	default:
		if info.IsStream {
			for _, image := range images {
				event := dto.ResponsesStreamResponse{Type: "image_generation.completed"}
				data, err := common.Marshal(gin.H{"type": event.Type, "created_at": now, "b64_json": image.B64Json})
				if err != nil || helper.ResponseChunkData(c, event, string(data)) != nil {
					return usage, nil
				}
			}
			helper.Done(c)
			return usage, nil
		}
		reply = dto.ImageResponse{Created: now, Data: images}
	}
	data, err := common.Marshal(reply)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	c.Header("Content-Type", "application/json")
	service.IOCopyBytesGracefully(c, nil, data)
	return usage, nil
}

// imagenResponsesReply emits the stream as items become available, or returns the completed JSON reply.
func imagenResponsesReply(c *gin.Context, info *relaycommon.RelayInfo, now int64, images []dto.ImageData, tokens int) *dto.OpenAIResponsesResponse {
	response := dto.OpenAIResponsesResponse{
		ID: "resp_" + common.GetUUID(), Object: "response", CreatedAt: dto.IntValue(now),
		Model: info.OriginModelName, Status: []byte(`"in_progress"`), Output: []dto.ResponsesOutput{},
	}
	sequence := 0
	send := func(event dto.ResponsesStreamResponse) bool {
		event.SequenceNumber = &sequence
		data, err := common.Marshal(event)
		sequence++
		return err == nil && helper.ResponseChunkData(c, event, string(data)) == nil
	}
	if info.IsStream && !send(dto.ResponsesStreamResponse{Type: "response.created", Response: &response}) {
		return nil
	}
	for i, image := range images {
		item := dto.ResponsesOutput{Type: dto.ResponsesOutputTypeImageGenerationCall, ID: "ig_" + common.GetUUID(), Status: "in_progress"}
		if info.IsStream && !send(dto.ResponsesStreamResponse{Type: "response.output_item.added", OutputIndex: &i, Item: &item}) {
			return nil
		}
		item.Status, item.Result = "completed", image.B64Json
		response.Output = append(response.Output, item)
		if info.IsStream && !send(dto.ResponsesStreamResponse{Type: "response.output_item.done", OutputIndex: &i, Item: &item}) {
			return nil
		}
	}
	response.Status = []byte(`"completed"`)
	response.Usage = &dto.Usage{InputTokens: tokens, TotalTokens: tokens}
	if info.IsStream {
		send(dto.ResponsesStreamResponse{Type: "response.completed", Response: &response})
		return nil
	}
	return &response
}

type GeminiModelsResponse struct {
	Models        []dto.GeminiModel `json:"models"`
	NextPageToken string            `json:"nextPageToken"`
}

func FetchGeminiModels(baseURL, apiKey string, setting dto.ChannelSettings) ([]string, error) {
	client, err := service.GetHttpClientWithProxySettings(setting.Proxy, setting)
	if err != nil {
		return nil, fmt.Errorf("failed to create HTTP client: %v", err)
	}

	allModels := make([]string, 0)
	nextPageToken := ""
	maxPages := 100 // Safety limit to prevent infinite loops

	for range maxPages {
		url := fmt.Sprintf("%s/v1beta/models", baseURL)
		if nextPageToken != "" {
			url = fmt.Sprintf("%s?pageToken=%s", url, nextPageToken)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		request, err := http.NewRequestWithContext(ctx, "GET", url, nil)
		if err != nil {
			cancel()
			return nil, fmt.Errorf("failed to create request: %v", err)
		}

		request.Header.Set("x-goog-api-key", apiKey)

		response, err := client.Do(request)
		if err != nil {
			cancel()
			return nil, fmt.Errorf("request failed: %v", err)
		}

		if response.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(response.Body)
			response.Body.Close()
			cancel()
			return nil, fmt.Errorf("server returned error %d: %s", response.StatusCode, string(body))
		}

		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		cancel()
		if err != nil {
			return nil, fmt.Errorf("failed to read response: %v", err)
		}

		var modelsResponse GeminiModelsResponse
		if err = common.Unmarshal(body, &modelsResponse); err != nil {
			return nil, fmt.Errorf("failed to parse response: %v", err)
		}

		for _, model := range modelsResponse.Models {
			modelNameValue, ok := model.Name.(string)
			if !ok {
				continue
			}
			modelName := strings.TrimPrefix(modelNameValue, "models/")
			allModels = append(allModels, modelName)
		}

		nextPageToken = modelsResponse.NextPageToken
		if nextPageToken == "" {
			break
		}
	}

	return allModels, nil
}

// Finish reasons that mean the content was refused: the prompt's doing, not the
// lane's. Everything else on an empty candidate is the lane's fault.
var geminiContentFilteredReasons = map[string]bool{
	"SAFETY":             true,
	"RECITATION":         true,
	"BLOCKLIST":          true,
	"PROHIBITED_CONTENT": true,
	"SPII":               true,
	"IMAGE_SAFETY":       true,
}

// geminiEmptyReason names why a reply came back without output and whether
// that reason is a content block.
func geminiEmptyReason(resp *dto.GeminiChatResponse) (string, bool) {
	if resp == nil {
		return "none", false
	}
	if resp.PromptFeedback != nil && resp.PromptFeedback.BlockReason != nil && *resp.PromptFeedback.BlockReason != "" {
		return "blocked:" + *resp.PromptFeedback.BlockReason, true
	}
	for _, cand := range resp.Candidates {
		if cand.FinishReason == nil || *cand.FinishReason == "" {
			continue
		}
		return *cand.FinishReason, geminiContentFilteredReasons[*cand.FinishReason]
	}
	return "none", false
}
