package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"

	"github.com/tidwall/gjson"
)

// extractUpstreamErrorMessage best-effort pulls a human error message out of an
// upstream body that did not fit GeneralErrorResponse. Covers the object shape
// ({"error":{"message":...}}) and the array shape Google's OpenAI-compat endpoint
// returns ([{"error":{"message":...}}]). Returns "" when nothing usable is found.
func extractUpstreamErrorMessage(body []byte) string {
	for _, path := range []string{"error.message", "0.error.message", "message", "0.message"} {
		if v := gjson.GetBytes(body, path); v.Exists() && v.String() != "" {
			return v.String()
		}
	}
	return ""
}

// plainTextErrorBody returns a short one-line text body ("404 page not found"
// from a Go mux, "Bad Gateway" from a proxy) so the classifier can read it. HTML
// and anything long or multi-line stay out of the message.
func plainTextErrorBody(body []byte) string {
	text := strings.TrimSpace(string(body))
	if text == "" || len(text) > 160 || strings.ContainsAny(text, "<\n") {
		return ""
	}
	return text
}

func MidjourneyErrorWrapper(code int, desc string) *taskdto.MidjourneyResponse {
	return &taskdto.MidjourneyResponse{
		Code:        code,
		Description: common.PublicErrorText(desc),
	}
}

func MidjourneyErrorWithStatusCodeWrapper(code int, desc string, statusCode int) *taskdto.MidjourneyResponseWithStatusCode {
	return &taskdto.MidjourneyResponseWithStatusCode{
		StatusCode: statusCode,
		Response:   *MidjourneyErrorWrapper(code, desc),
	}
}

//// OpenAIErrorWrapper wraps an error into an OpenAIErrorWithStatusCode
//func OpenAIErrorWrapper(err error, code string, statusCode int) *dto.OpenAIErrorWithStatusCode {
//	text := err.Error()
//	lowerText := strings.ToLower(text)
//	if !strings.HasPrefix(lowerText, "get file base64 from url") && !strings.HasPrefix(lowerText, "mime type is not supported") {
//		if strings.Contains(lowerText, "post") || strings.Contains(lowerText, "dial") || strings.Contains(lowerText, "http") {
//			common.SysLog(fmt.Sprintf("error: %s", text))
//			text = "请求上游地址失败"
//		}
//	}
//	openAIError := dto.OpenAIError{
//		Message: text,
//		Type:    "new_api_error",
//		Code:    code,
//	}
//	return &dto.OpenAIErrorWithStatusCode{
//		Error:      openAIError,
//		StatusCode: statusCode,
//	}
//}
//
//func OpenAIErrorWrapperLocal(err error, code string, statusCode int) *dto.OpenAIErrorWithStatusCode {
//	openaiErr := OpenAIErrorWrapper(err, code, statusCode)
//	openaiErr.LocalError = true
//	return openaiErr
//}

func ClaudeErrorWrapper(err error, code string, statusCode int) *dto.ClaudeErrorWithStatusCode {
	text := common.PublicError(err).Error()
	lowerText := strings.ToLower(text)
	if !strings.HasPrefix(lowerText, "get file base64 from url") {
		if strings.Contains(lowerText, "post") || strings.Contains(lowerText, "dial") || strings.Contains(lowerText, "http") {
			common.SysLog(common.LogText("error: %s", text))
			text = "request to the upstream address failed"
		}
	}
	claudeError := types.ClaudeError{
		Message: text,
		Type:    "new_api_error",
	}
	return &dto.ClaudeErrorWithStatusCode{
		Error:      claudeError,
		StatusCode: statusCode,
	}
}

func ClaudeErrorWrapperLocal(err error, code string, statusCode int) *dto.ClaudeErrorWithStatusCode {
	claudeErr := ClaudeErrorWrapper(err, code, statusCode)
	claudeErr.LocalError = true
	return claudeErr
}

func RelayErrorHandler(ctx context.Context, resp *http.Response, showBodyWhenFail bool) (newApiErr *types.NewAPIError) {
	newApiErr = types.InitOpenAIError(types.ErrorCodeBadResponseStatusCode, resp.StatusCode)

	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return
	}
	CloseResponseBodyGracefully(resp)
	var errResponse dto.GeneralErrorResponse
	responseBodyText := string(responseBody)
	responseBodyPreview := common.LocalLogPreview(responseBodyText)
	buildErrWithBody := func(message string) error {
		if message == "" {
			return fmt.Errorf("bad response status code %d, body: %s", resp.StatusCode, responseBodyText)
		}
		return fmt.Errorf("bad response status code %d, message: %s, body: %s", resp.StatusCode, message, responseBodyText)
	}

	err = common.Unmarshal(responseBody, &errResponse)
	if err != nil {
		if showBodyWhenFail {
			newApiErr.Err = buildErrWithBody("")
		} else {
			logger.LogError(ctx, fmt.Sprintf("bad response status code %d, body: %s", resp.StatusCode, responseBodyPreview))
			// Body did not fit GeneralErrorResponse (e.g. Google returns a
			// [{"error":{"message":...}}] array on its OpenAI-compat endpoint). Pull
			// the real upstream message out of the raw body so the operator sees the
			// actual cause instead of a bare "bad response status code".
			if msg := extractUpstreamErrorMessage(responseBody); msg != "" {
				newApiErr = types.NewOpenAIError(errors.New(msg), types.ErrorCodeBadResponseStatusCode, resp.StatusCode)
			} else if text := plainTextErrorBody(responseBody); text != "" {
				newApiErr = types.NewOpenAIError(errors.New(text), types.ErrorCodeBadResponseStatusCode, resp.StatusCode)
			} else {
				newApiErr.Err = buildErrWithBody("")
			}
		}
		return
	}

	if oaiError := errResponse.TryToOpenAIError(); oaiError != nil {
		newApiErr = types.WithOpenAIError(*oaiError, resp.StatusCode)
		if showBodyWhenFail {
			newApiErr.Err = buildErrWithBody(newApiErr.Error())
		}
		return
	}
	message := errResponse.ToMessage()
	if message == "" {
		// The body parsed as JSON but carried no usable error message; log the
		// raw body so the upstream failure remains diagnosable.
		logger.LogError(ctx, common.LogText("bad response status code %d with empty error message, body: %s", resp.StatusCode, responseBodyPreview))
	}
	newApiErr = types.NewOpenAIError(errors.New(message), types.ErrorCodeBadResponseStatusCode, resp.StatusCode)
	if showBodyWhenFail || message == "" {
		newApiErr.Err = buildErrWithBody(newApiErr.Error())
	}
	return
}

// SetPublicUpstreamError preserves the raw error for retry decisions and admin logs.
func SetPublicUpstreamError(err *types.NewAPIError) bool {
	if err == nil || (RelayErrorSource(err) == "local" && err.GetErrorCode() != types.ErrorCodeGetChannelFailed) {
		return false
	}
	raw := err.Error() + " " + string(err.GetErrorCode())
	switch relayErr := err.RelayError.(type) {
	case types.OpenAIError:
		raw += " " + relayErr.Type
	case types.ClaudeError:
		raw += " " + relayErr.Type
	}
	status, public := PublicUpstreamError(err.StatusCode, raw)
	if err.GetErrorCode() == types.ErrorCodeViolationFeeGrokCSAM {
		status, public = PublicUpstreamError(http.StatusUnavailableForLegalReasons, "")
		public.Code = string(types.ErrorCodeViolationFeeGrokCSAM)
	} else if ClassifyUpstreamError(err).Window > 0 && err.StatusCode < http.StatusInternalServerError {
		status, public = PublicUpstreamError(http.StatusTooManyRequests, "")
	}
	if message, ok := MatchedUpstreamUserMessage(err); ok {
		public.Message = message
	}
	err.SetPublicError(status, public)
	return true
}

// PublicUpstreamError selects a gateway-owned message. Provider text, codes, and
// parameter values are inputs to classification only.
func PublicUpstreamError(status int, raw string) (int, types.OpenAIError) {
	lower := strings.ToLower(raw)
	for _, marker := range []string{
		"invalid_api_key", "authentication_error", "authfailure.", "invalid api key",
		"api key not valid", "invalid token", "billing_error", "insufficient_quota",
		"insufficient balance", "credit balance", "arrearage", "account_overdue", "余额不足", "欠费",
	} {
		if strings.Contains(lower, marker) {
			status = http.StatusServiceUnavailable
			break
		}
	}
	switch status {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusUnprocessableEntity:
		if strings.Contains(lower, "content policy") || strings.Contains(lower, "content_filter") ||
			strings.Contains(lower, "datainspectionfailed") || strings.Contains(lower, "taskpromptpolicyviolation") ||
			strings.Contains(lower, "涉敏") {
			status = http.StatusUnavailableForLegalReasons
		}
	}

	public := types.OpenAIError{Type: "invalid_request_error", Code: "invalid_request"}
	switch status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		switch {
		case strings.Contains(lower, "context length"), strings.Contains(lower, "context_length_exceeded"):
			public.Code, public.Param = "context_length_exceeded", "messages"
			public.Message = "The request exceeds the model's context length. Reduce the input or maximum output tokens."
		case strings.Contains(lower, "model_not_found"), strings.Contains(lower, "modelnotfound"), strings.Contains(lower, "模型不存在"):
			public.Code, public.Param = "model_not_found", "model"
			public.Message = "The requested model is unavailable or is not supported by this endpoint."
			status = http.StatusNotFound
		case strings.Contains(lower, "enable_thinking") && strings.Contains(lower, "non-streaming"):
			public.Code, public.Param = "invalid_parameter_value", "enable_thinking"
			public.Message = "Set enable_thinking=false for a non-streaming request, or set stream=true."
		case strings.Contains(lower, "n must be 1"), strings.Contains(lower, "only supports n=1"):
			public.Code, public.Param = "invalid_parameter_value", "n"
			public.Message = "This model only supports n=1."
		default:
			public.Message = "The upstream service rejected the request. Check the request parameters and model compatibility."
		}
	case http.StatusNotFound, http.StatusGone:
		status = http.StatusNotFound
		public.Code, public.Message = "resource_not_found", "The requested model or resource is unavailable."
	case http.StatusMethodNotAllowed:
		status = http.StatusBadRequest
		public.Code, public.Message = "unsupported_operation", "The requested operation is not supported by this model."
	case http.StatusRequestTimeout, http.StatusGatewayTimeout, 524:
		status = http.StatusGatewayTimeout
		public.Type, public.Code = "server_error", "upstream_timeout"
		public.Message = "The upstream service timed out. Please try again later."
	case http.StatusConflict:
		public.Code, public.Message = "upstream_conflict", "The upstream service reported a conflict. Please try again."
	case http.StatusRequestEntityTooLarge:
		public.Code, public.Message = "request_too_large", "The request is too large for the upstream service."
	case http.StatusTooManyRequests:
		public.Type, public.Code = "rate_limit_error", "rate_limit_exceeded"
		public.Message = "The upstream service is busy. Please try again later."
	case http.StatusUnavailableForLegalReasons:
		status = http.StatusUnprocessableEntity
		public.Code, public.Message = "content_policy_violation", "The request was blocked by the provider's safety policy. Revise the content and try again."
	default:
		status = http.StatusServiceUnavailable
		public.Type, public.Code = "server_error", "upstream_unavailable"
		public.Message = "The upstream service is temporarily unavailable. Please try again later."
	}
	return status, public
}

func PublicTaskFailureMessage(raw string) string {
	_, public := PublicUpstreamError(http.StatusBadRequest, raw)
	if public.Code == "invalid_request" {
		return "The task failed. Please check the request and try again."
	}
	return public.Message
}

func ResetStatusCode(newApiErr *types.NewAPIError, statusCodeMappingStr string) {
	if newApiErr == nil {
		return
	}
	if statusCodeMappingStr == "" || statusCodeMappingStr == "{}" {
		return
	}
	statusCodeMapping := make(map[string]any)
	err := common.Unmarshal([]byte(statusCodeMappingStr), &statusCodeMapping)
	if err != nil {
		return
	}
	if newApiErr.StatusCode == http.StatusOK {
		return
	}
	codeStr := strconv.Itoa(newApiErr.StatusCode)
	if value, ok := statusCodeMapping[codeStr]; ok {
		intCode, ok := parseStatusCodeMappingValue(value)
		if !ok {
			return
		}
		newApiErr.StatusCode = intCode
	}
}

func parseStatusCodeMappingValue(value any) (int, bool) {
	switch v := value.(type) {
	case string:
		if v == "" {
			return 0, false
		}
		statusCode, err := strconv.Atoi(v)
		if err != nil {
			return 0, false
		}
		return statusCode, true
	case float64:
		if v != math.Trunc(v) {
			return 0, false
		}
		return int(v), true
	case int:
		return v, true
	case json.Number:
		statusCode, err := strconv.Atoi(v.String())
		if err != nil {
			return 0, false
		}
		return statusCode, true
	default:
		return 0, false
	}
}

func TaskErrorWrapperLocal(err error, code string, statusCode int) *taskdto.TaskError {
	openaiErr := TaskErrorWrapper(err, code, statusCode)
	openaiErr.LocalError = true
	return openaiErr
}

// TaskErrorWrapper masks the upstream addresses of the task channel in network
// errors; see common.MaskSensitiveInfo.
func TaskErrorWrapper(err error, code string, statusCode int, upstreamURLs ...string) *taskdto.TaskError {
	text := common.PublicError(err).Error()
	lowerText := strings.ToLower(err.Error())
	if strings.Contains(lowerText, "post") || strings.Contains(lowerText, "dial") || strings.Contains(lowerText, "http") {
		common.SysLog(common.LogText("error: %s", common.MaskSensitiveInfo(err.Error(), upstreamURLs...)))
		//text = "请求上游地址失败"
		text = common.MaskSensitiveInfo(text, upstreamURLs...)
	}
	//避免暴露内部错误
	taskError := &taskdto.TaskError{
		Code:       code,
		Message:    text,
		StatusCode: statusCode,
		Error:      err,
	}

	return taskError
}

// TaskErrorFromAPIError 将 PreConsumeBilling 返回的 NewAPIError 转换为 TaskError。
// Skip-retry errors (insufficient user quota, our own DB/validation failures)
// are user/local faults: mark them LocalError so the task retry loop neither
// fails over to sibling channels nor records a channel error (which counted
// toward auto-disable and buried the real message behind a later attempt's).
func TaskErrorFromAPIError(apiErr *types.NewAPIError) *taskdto.TaskError {
	if apiErr == nil {
		return nil
	}
	return &taskdto.TaskError{
		Code:       string(apiErr.GetErrorCode()),
		Message:    common.PublicError(apiErr.Err).Error(),
		StatusCode: apiErr.StatusCode,
		Error:      apiErr.Err,
		LocalError: types.IsSkipRetryError(apiErr),
	}
}
