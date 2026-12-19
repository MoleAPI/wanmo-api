package service

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResetStatusCode(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name             string
		statusCode       int
		statusCodeConfig string
		expectedCode     int
	}{
		{
			name:             "map string value",
			statusCode:       429,
			statusCodeConfig: `{"429":"503"}`,
			expectedCode:     503,
		},
		{
			name:             "map int value",
			statusCode:       429,
			statusCodeConfig: `{"429":503}`,
			expectedCode:     503,
		},
		{
			name:             "skip invalid string value",
			statusCode:       429,
			statusCodeConfig: `{"429":"bad-code"}`,
			expectedCode:     429,
		},
		{
			name:             "skip status code 200",
			statusCode:       200,
			statusCodeConfig: `{"200":503}`,
			expectedCode:     200,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			newAPIError := &types.NewAPIError{
				StatusCode: tc.statusCode,
			}
			ResetStatusCode(newAPIError, tc.statusCodeConfig)
			require.Equal(t, tc.expectedCode, newAPIError.StatusCode)
		})
	}
}

func TestRelayErrorHandlerTruncatesInvalidJSONBodyInLog(t *testing.T) {
	withDebugEnabled(t, false)

	body := strings.Repeat("b", common.LocalLogContentLimit+256)
	var logBuffer bytes.Buffer

	common.LogWriterMu.Lock()
	oldWriter := gin.DefaultErrorWriter
	gin.DefaultErrorWriter = &logBuffer
	common.LogWriterMu.Unlock()
	t.Cleanup(func() {
		common.LogWriterMu.Lock()
		gin.DefaultErrorWriter = oldWriter
		common.LogWriterMu.Unlock()
	})

	resp := &http.Response{
		StatusCode: http.StatusInternalServerError,
		Body:       io.NopCloser(strings.NewReader(body)),
	}

	newAPIError := RelayErrorHandler(context.Background(), resp, false)

	require.NotNil(t, newAPIError)
	require.Contains(t, newAPIError.Error(), body)
	require.True(t, SetPublicUpstreamError(newAPIError))
	require.NotContains(t, newAPIError.ToOpenAIError().Message, body)
	require.Contains(t, logBuffer.String(), "[truncated")
	require.Contains(t, logBuffer.String(), fmt.Sprintf("original_length=%d", len(body)))
	require.NotContains(t, logBuffer.String(), strings.Repeat("b", common.LocalLogContentLimit+1))
}

func TestRelayErrorHandlerKeepsStructuredErrorMessage(t *testing.T) {
	message := strings.Repeat("c", common.LocalLogContentLimit+256)
	body := `{"message":"` + message + `"}`
	resp := &http.Response{
		StatusCode: http.StatusInternalServerError,
		Body:       io.NopCloser(strings.NewReader(body)),
	}

	newAPIError := RelayErrorHandler(context.Background(), resp, false)

	require.NotNil(t, newAPIError)
	require.Equal(t, message, newAPIError.Error())
}

func TestRelayErrorHandlerKeepsOpenAIErrorMessage(t *testing.T) {
	message := strings.Repeat("d", common.LocalLogContentLimit+256)
	body := `{"error":{"message":"` + message + `","type":"server_error","code":"server_error"}}`
	resp := &http.Response{
		StatusCode: http.StatusInternalServerError,
		Body:       io.NopCloser(strings.NewReader(body)),
	}

	newAPIError := RelayErrorHandler(context.Background(), resp, false)

	require.NotNil(t, newAPIError)
	require.Equal(t, message, newAPIError.Error())
}

func TestRelayErrorHandlerKeepsInvalidJSONBodyInDebugLog(t *testing.T) {
	withDebugEnabled(t, true)

	body := strings.Repeat("e", common.LocalLogContentLimit+256)
	var logBuffer bytes.Buffer

	common.LogWriterMu.Lock()
	oldWriter := gin.DefaultErrorWriter
	gin.DefaultErrorWriter = &logBuffer
	common.LogWriterMu.Unlock()
	t.Cleanup(func() {
		common.LogWriterMu.Lock()
		gin.DefaultErrorWriter = oldWriter
		common.LogWriterMu.Unlock()
	})

	resp := &http.Response{
		StatusCode: http.StatusInternalServerError,
		Body:       io.NopCloser(strings.NewReader(body)),
	}

	newAPIError := RelayErrorHandler(context.Background(), resp, false)

	require.NotNil(t, newAPIError)
	require.NotContains(t, logBuffer.String(), "[truncated")
	require.Contains(t, logBuffer.String(), body)
}

func withDebugEnabled(t *testing.T, enabled bool) {
	t.Helper()

	oldDebug := common.DebugEnabled
	common.DebugEnabled = enabled
	t.Cleanup(func() {
		common.DebugEnabled = oldDebug
	})
}

func TestPublicUpstreamErrorSeparatesProviderDetails(t *testing.T) {
	const private = "sk-private-fragment https://provider.internal/jobs bare-provider.internal"
	for _, tc := range []struct {
		name         string
		status, want int
		publicCode   string
		detail       string
	}{
		{"unauthorized", 401, 503, "upstream_unavailable", ""},
		{"forbidden with top-level error fields", 403, 503, "upstream_unavailable", ""},
		{"rate limited", 429, 429, "rate_limit_exceeded", ""},
		{"server fault", 500, 503, "upstream_unavailable", ""},
		{"bad gateway", 502, 503, "upstream_unavailable", ""},
		{"timeout", 504, 504, "upstream_timeout", ""},
		{"bad request with private fields", 400, 400, "invalid_request", "invalid value at "},
		{"actionable constraint", 400, 400, "invalid_parameter_value", "n must be 1: "},
		{"merchant window", 404, 429, "rate_limit_exceeded", "inference request per min rate reached "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := tc.detail + private
			upstream := types.OpenAIError{Message: raw, Type: "private-type", Code: "private-code", Param: "private-param"}
			var payload any = map[string]any{"error": upstream}
			if tc.status == http.StatusForbidden {
				payload = upstream
			}
			body, err := common.Marshal(payload)
			require.NoError(t, err)
			apiErr := RelayErrorHandler(context.Background(), &http.Response{
				StatusCode: tc.status,
				Body:       io.NopCloser(bytes.NewReader(body)),
			}, false)
			require.NotNil(t, apiErr)
			require.True(t, SetPublicUpstreamError(apiErr))
			assert.Equal(t, tc.status, apiErr.StatusCode)
			assert.Equal(t, raw, apiErr.Error())
			assert.Equal(t, types.ErrorCode("private-code"), apiErr.GetErrorCode())
			assert.Equal(t, tc.want, apiErr.PublicStatusCode())
			public := apiErr.ToOpenAIError()
			assert.Equal(t, tc.publicCode, public.Code)
			assert.Equal(t, public.Message, apiErr.ToClaudeError().Message)
			encoded, err := common.Marshal(public)
			require.NoError(t, err)
			for _, marker := range []string{"sk-private-fragment", "provider.internal", "private-type", "private-code", "private-param"} {
				assert.NotContains(t, string(encoded), marker)
			}
		})
	}
}

func TestPublicTaskFailureMessage(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"", "The task failed. Please check the request and try again."},
		{"https://queue.internal/?token=sk-private-fragment", "The task failed. Please check the request and try again."},
		{"Invalid API key sk-private-fragment", "The upstream service is temporarily unavailable. Please try again later."},
		{"DataInspectionFailed: https://queue.internal", "The request was blocked by the provider's safety policy. Revise the content and try again."},
	} {
		assert.Equal(t, tc.want, PublicTaskFailureMessage(tc.raw))
	}
}
