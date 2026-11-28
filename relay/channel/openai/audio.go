package openai

import (
	"bytes"
	"io"
	"math"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

func OpenaiTTSHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) *dto.Usage {
	// the status code has been judged before, if there is a body reading failure,
	// it should be regarded as a non-recoverable error, so it should not return err for external retry.
	// Analogous to nginx's load balancing, it will only retry if it can't be requested or
	// if the upstream returns a specific status code, once the upstream has already written the header,
	// the subsequent failure of the response body should be regarded as a non-recoverable error,
	// and can be terminated directly.
	defer service.CloseResponseBodyGracefully(resp)
	usage := &dto.Usage{}
	usage.PromptTokens = info.GetEstimatePromptTokens()
	usage.TotalTokens = info.GetEstimatePromptTokens()
	for k, v := range resp.Header {
		if !service.ShouldCopyUpstreamHeader(c, k, v) {
			continue
		}
		c.Writer.Header().Set(k, v[0])
	}
	c.Writer.WriteHeader(resp.StatusCode)

	if info.IsStream {
		_ = helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
			if reported := parseTranscriptionUsage([]byte(data)); reported != nil {
				usage = reported
				usage.CompletionTokenDetails.TextTokens = 0
				usage.CompletionTokenDetails.AudioTokens = usage.CompletionTokens
			}
			if err := helper.StringData(c, data); err != nil {
				sr.Error(err)
			}
		})
	} else {
		common.SetContextKey(c, constant.ContextKeyLocalCountTokens, true)
		// 读取响应体到缓冲区
		bodyBytes, err := io.ReadAll(resp.Body)
		if err != nil {
			logger.LogError(c, common.LogText("failed to read TTS response body: %v", err))
			c.Writer.WriteHeaderNow()
			return usage
		}

		// 写入响应到客户端
		c.Writer.WriteHeaderNow()
		_, err = c.Writer.Write(bodyBytes)
		if err != nil {
			logger.LogError(c, common.LogText("failed to write TTS response: %v", err))
		}

		// 计算音频时长并更新 usage
		audioFormat := "mp3" // 默认格式
		if audioReq, ok := info.Request.(*dto.AudioRequest); ok && audioReq.ResponseFormat != "" {
			audioFormat = strings.ToLower(audioReq.ResponseFormat)
		}

		var duration float64
		var durationErr error

		if audioFormat == "pcm" {
			// PCM 格式没有文件头，根据 OpenAI TTS 的 PCM 参数计算时长
			// 采样率: 24000 Hz, 位深度: 16-bit (2 bytes), 声道数: 1
			const sampleRate = 24000
			const bytesPerSample = 2
			const channels = 1
			duration = float64(len(bodyBytes)) / float64(sampleRate*bytesPerSample*channels)
		} else {
			ext := "." + audioFormat
			reader := bytes.NewReader(bodyBytes)
			duration, durationErr = common.GetAudioDuration(c.Request.Context(), reader, ext)
		}

		usage.PromptTokensDetails.TextTokens = usage.PromptTokens

		if durationErr != nil {
			logger.LogWarn(c, common.LogText("failed to get audio duration: %v", durationErr))
			// 如果无法获取时长，则设置保底的 CompletionTokens，根据body大小计算
			sizeInKB := float64(len(bodyBytes)) / 1000.0
			estimatedTokens := common.QuotaRound(math.Ceil(sizeInKB)) // 粗略估算每KB约等于1 token
			usage.CompletionTokens = estimatedTokens
			usage.CompletionTokenDetails.AudioTokens = estimatedTokens
		} else if duration > 0 {
			// 计算 token: ceil(duration) / 60.0 * 1000，即每分钟 1000 tokens。
			// duration 解析自上游返回的音频元数据，饱和转换防止 int 回绕。
			completionTokens, clamp := common.QuotaRoundChecked(math.Ceil(duration) / 60.0 * 1000)
			if clamp != nil && info.QuotaClamp == nil {
				info.QuotaClamp = clamp
			}
			usage.CompletionTokens = completionTokens
			usage.CompletionTokenDetails.AudioTokens = completionTokens
		}
		usage.TotalTokens = common.QuotaRound(float64(usage.PromptTokens) + float64(usage.CompletionTokens))
	}

	return usage
}

func OpenaiSTTHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo, responseFormat string) (*types.NewAPIError, *dto.Usage) {
	defer service.CloseResponseBodyGracefully(resp)

	estimated := max(info.GetEstimatePromptTokens(), 0)
	usage := &dto.Usage{
		PromptTokens: estimated, TotalTokens: estimated,
		PromptTokensDetails: dto.InputTokenDetails{AudioTokens: estimated},
	}
	common.SetContextKey(c, constant.ContextKeyLocalCountTokens, true)
	if strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		info.IsStream = true
		if apiErr := helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
			if reported := parseTranscriptionUsage([]byte(data)); reported != nil {
				usage = reported
				common.SetContextKey(c, constant.ContextKeyLocalCountTokens, false)
			}
			if err := helper.StringData(c, data); err != nil {
				sr.Stop(err)
			}
		}); apiErr != nil {
			return apiErr, nil
		}
		return nil, usage
	}

	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError), nil
	}
	service.IOCopyBytesGracefully(c, resp, responseBody)

	if reported := parseTranscriptionUsage(responseBody); reported != nil {
		common.SetContextKey(c, constant.ContextKeyLocalCountTokens, false)
		return nil, reported
	}
	return nil, usage
}

// parseTranscriptionUsage accepts OpenAI's singular input_token_details and
// the plural spelling used by compatible providers.
func parseTranscriptionUsage(responseBody []byte) *dto.Usage {
	var response struct {
		Usage *struct {
			dto.Usage
			Type              string                 `json:"type"`
			InputTokenDetails *dto.InputTokenDetails `json:"input_token_details"`
		} `json:"usage"`
	}
	if common.Unmarshal(responseBody, &response) != nil || response.Usage == nil || response.Usage.Type == "duration" {
		return nil
	}

	usage := &response.Usage.Usage
	if details := response.Usage.InputTokenDetails; details != nil {
		usage.PromptTokensDetails = *details
	} else if usage.InputTokensDetails != nil {
		usage.PromptTokensDetails = *usage.InputTokensDetails
	}
	validZero := response.Usage.Type == "tokens" &&
		min(usage.PromptTokens, usage.InputTokens, usage.CompletionTokens, usage.OutputTokens, usage.TotalTokens) >= 0
	usage.PromptTokens = common.QuotaRound(float64(max(usage.PromptTokens, usage.InputTokens, 0)))
	usage.CompletionTokens = common.QuotaRound(float64(max(usage.CompletionTokens, usage.OutputTokens, 0)))
	if usage.PromptTokens == 0 && usage.CompletionTokens == 0 {
		usage.PromptTokens = common.QuotaRound(float64(max(usage.TotalTokens, 0)))
		if usage.PromptTokens == 0 && !validZero {
			return nil
		}
	}
	usage.PromptTokensDetails.AudioTokens = min(max(usage.PromptTokensDetails.AudioTokens, 0), usage.PromptTokens)
	usage.PromptTokensDetails.TextTokens = usage.PromptTokens - usage.PromptTokensDetails.AudioTokens
	usage.CompletionTokenDetails.TextTokens = usage.CompletionTokens
	usage.TotalTokens = common.QuotaRound(max(float64(usage.TotalTokens), float64(usage.PromptTokens)+float64(usage.CompletionTokens)))
	return usage
}
