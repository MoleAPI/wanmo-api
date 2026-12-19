package gemini

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func runGeminiChat(t *testing.T, payload dto.GeminiChatResponse) (*httptest.ResponseRecorder, *types.NewAPIError) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	info := &relaycommon.RelayInfo{
		RelayFormat:     types.RelayFormatOpenAI,
		OriginModelName: "gemini-3.8-flash",
		ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gemini-3.8-flash"},
	}
	ms := operation_setting.GetMonitorSetting()
	oldFlag := ms.DisableOnEmptyResponse
	ms.DisableOnEmptyResponse = true
	oldRedis := common.RedisEnabled
	common.RedisEnabled = false
	t.Cleanup(func() {
		ms.DisableOnEmptyResponse = oldFlag
		common.RedisEnabled = oldRedis
	})
	body, err := common.Marshal(payload)
	require.NoError(t, err)
	_, apiErr := GeminiChatHandler(c, info, &http.Response{Body: io.NopCloser(bytes.NewReader(body))})
	return recorder, apiErr
}

func TestGeminiOutputLimit(t *testing.T) {
	oldRedis := common.RedisEnabled
	common.RedisEnabled = false
	t.Cleanup(func() { common.RedisEnabled = oldRedis })
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	ms := operation_setting.GetMonitorSetting()
	oldFlag := ms.DisableOnEmptyResponse
	ms.DisableOnEmptyResponse = true
	t.Cleanup(func() {
		constant.StreamingTimeout = oldTimeout
		ms.DisableOnEmptyResponse = oldFlag
	})
	for _, tc := range []struct{ path, reason string }{
		{"/v1/chat/completions", `"finish_reason":"length"`},
		{"/v1/messages", `"stop_reason":"max_tokens"`},
		{"/v1/responses", `"reason":"max_output_tokens"`},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.path, stream), func(t *testing.T) {
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Request = httptest.NewRequest(http.MethodPost, tc.path, nil)
				info := newGeminiResponsesRelayInfo(stream)
				info.RequestURLPath = tc.path
				if tc.path != "/v1/responses" {
					info.RelayMode = relayconstant.RelayModeChatCompletions
					info.RelayFormat = types.RelayFormatOpenAI
					if tc.path == "/v1/messages" {
						info.RelayFormat = types.RelayFormatClaude
						info.ClaudeConvertInfo = &relaycommon.ClaudeConvertInfo{LastMessagesType: relaycommon.LastMessageTypeNone}
					}
				}
				body := `{"candidates":[{"content":{"role":"model","parts":[{"text":"thinking","thought":true}]},"finishReason":"MAX_TOKENS"}],"usageMetadata":{"promptTokenCount":8,"thoughtsTokenCount":16,"totalTokenCount":24}}`
				if stream {
					// Gemini may report only usage for hidden reasoning.
					body = "data: " + strings.ReplaceAll(body, `{"text":"thinking","thought":true}`, "") + "\n\n"
				}
				raw, apiErr := (&Adaptor{}).DoResponse(c, &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, info)
				require.Nil(t, apiErr)
				usage := raw.(*dto.Usage)
				require.NotNil(t, usage)
				assert.Equal(t, 16, usage.CompletionTokens)
				require.NotNil(t, usage.BillingUsage)
				require.NotNil(t, usage.BillingUsage.GeminiUsageMetadata)
				assert.Equal(t, 16, usage.BillingUsage.GeminiUsageMetadata.ThoughtsTokenCount)
				assert.Equal(t, http.StatusOK, recorder.Code)
				assert.Contains(t, recorder.Body.String(), tc.reason)
			})
		}
	}
}

func TestGeminiChatHandlerMalformedCallIsEmptyReply(t *testing.T) {
	recorder, apiErr := runGeminiChat(t, dto.GeminiChatResponse{
		Candidates: []dto.GeminiChatCandidate{{
			FinishReason: strPtr("MALFORMED_FUNCTION_CALL"),
			Content:      dto.GeminiChatContent{Role: "model"},
		}},
		UsageMetadata: dto.GeminiUsageMetadata{PromptTokenCount: 8, ThoughtsTokenCount: 56, TotalTokenCount: 64},
	})
	require.NotNil(t, apiErr)
	require.Equal(t, types.ErrorCodeChannelEmptyResponse, apiErr.GetErrorCode())
	require.Equal(t, http.StatusTooManyRequests, apiErr.StatusCode)
	require.True(t, types.IsSkipDisableError(apiErr))
	require.Empty(t, recorder.Body.String())
}

func TestGeminiChatHandlerTextCandidatePasses(t *testing.T) {
	recorder, apiErr := runGeminiChat(t, dto.GeminiChatResponse{
		Candidates: []dto.GeminiChatCandidate{{
			FinishReason: strPtr("STOP"),
			Content:      dto.GeminiChatContent{Role: "model", Parts: []dto.GeminiPart{{Text: "ready"}}},
		}},
		UsageMetadata: dto.GeminiUsageMetadata{PromptTokenCount: 8, CandidatesTokenCount: 1, TotalTokenCount: 9},
	})
	require.Nil(t, apiErr)
	require.Contains(t, recorder.Body.String(), "ready")
}

// Image generation answers with inline data and no text: real output, not empty.
func TestGeminiChatHandlerImageCandidatePasses(t *testing.T) {
	_, apiErr := runGeminiChat(t, dto.GeminiChatResponse{
		Candidates: []dto.GeminiChatCandidate{{
			FinishReason: strPtr("STOP"),
			Content: dto.GeminiChatContent{Role: "model", Parts: []dto.GeminiPart{{
				InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: "iVBORw0KGgo="},
			}}},
		}},
	})
	require.Nil(t, apiErr)
}

func strPtr(s string) *string { return &s }
