package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func upstreamFault(status int, code any, message string) *types.NewAPIError {
	return types.WithOpenAIError(types.OpenAIError{Message: message, Type: "upstream_error", Code: code}, status)
}

func TestClassifyFault(t *testing.T) {
	previousCodes := operation_setting.AutomaticDisableStatusCodesToString()
	require.NoError(t, operation_setting.AutomaticDisableStatusCodesFromString("401,403"))
	t.Cleanup(func() {
		require.NoError(t, operation_setting.AutomaticDisableStatusCodesFromString(previousCodes))
	})

	singleKey := FaultContext{ChannelID: 7, Model: "model-a", DeclaredModels: 2}
	multiKey := FaultContext{ChannelID: 7, Model: "model-a", DeclaredModels: 2, IsMultiKey: true, UsingKeyIndex: 1}

	cases := []struct {
		name       string
		err        *types.NewAPIError
		rc         FaultContext
		scope      FaultScope
		immediate  bool
		contextCap bool
	}{
		{name: "no error", err: nil, scope: ScopeNone},

		// T3-1 / T3-2: request-side faults never count against anything.
		{name: "T3-1 invalid request 400", err: upstreamFault(http.StatusBadRequest, "invalid_request_error", "messages[0].content is required"), scope: ScopeClient},
		{name: "T3-2 content_filter 400", err: upstreamFault(http.StatusBadRequest, "content_filter", "The response was filtered due to the prompt triggering content management policy"), scope: ScopeClient},
		{name: "T3-2 moderation 422", err: upstreamFault(http.StatusUnprocessableEntity, nil, "Request rejected: inappropriate content"), scope: ScopeClient},
		{name: "moderation inside a 500", err: upstreamFault(http.StatusInternalServerError, nil, "PROHIBITED_CONTENT"), scope: ScopeClient},

		// T3-3: refused images and GIFs are the request's fault under 400/413/422 only.
		{name: "T3-3 GIF frame size 400", err: upstreamFault(http.StatusBadRequest, nil, "Invalid image: GIF frame size exceeds limit"), scope: ScopeClient},
		{name: "image too large 413", err: upstreamFault(http.StatusRequestEntityTooLarge, nil, "image too large"), scope: ScopeClient},
		{name: "image dimensions 422", err: upstreamFault(http.StatusUnprocessableEntity, nil, "image dimensions exceed 8000x8000"), scope: ScopeClient},
		{name: "image wording under 500 is the upstream", err: upstreamFault(http.StatusInternalServerError, nil, "invalid image decoder state"), scope: ScopeModel},

		// T3-4: a prompt the lane cannot take teaches the lane's ceiling.
		{name: "T3-4 prompt too long 413", err: upstreamFault(http.StatusRequestEntityTooLarge, nil, "prompt is too long: 250000 tokens > 200000 maximum"), scope: ScopeClient, contextCap: true},

		// T3-5: our own refusals.
		{name: "T3-5 local quota", err: types.NewErrorWithStatusCode(errors.New("user quota is not enough"), types.ErrorCodeInsufficientUserQuota, http.StatusForbidden, types.ErrOptionWithSkipRetry()), scope: ScopeLocal},

		// T3-6 / T3-7: the model, not the channel, is gone (F4).
		{name: "T3-6 404 model_not_found", err: upstreamFault(http.StatusNotFound, "model_not_found", "The model `model-a` does not exist"), rc: singleKey, scope: ScopeModel, immediate: true},
		{name: "T3-7 reseller text on 200", err: upstreamFault(http.StatusOK, nil, "当前分组下未开放或找不到该模型"), rc: singleKey, scope: ScopeModel, immediate: true},
		{name: "reseller model text on 400 is not a client fault", err: upstreamFault(http.StatusBadRequest, nil, "当前分组下未开放或找不到该模型"), rc: singleKey, scope: ScopeModel, immediate: true},
		{name: "400 model unavailable reclassified to channel:model_mapped_error", err: upstreamFault(http.StatusBadRequest, nil, "Model 'model-a' not found. Available models: model-b"), rc: singleKey, scope: ScopeModel, immediate: true},
		{name: "410 naming the model", err: upstreamFault(http.StatusGone, nil, "model-a has reached its end of life"), rc: singleKey, scope: ScopeModel, immediate: true},
		{name: "unsupported_model code", err: upstreamFault(http.StatusBadRequest, "unsupported_model", "unsupported"), rc: singleKey, scope: ScopeModel, immediate: true},
		{name: "404 route gone stays channel-fatal", err: upstreamFault(http.StatusNotFound, nil, "404 page not found"), rc: singleKey, scope: ScopeChannel, immediate: true},
		{name: "wrong endpoint for the model stays a client fault", err: upstreamFault(http.StatusNotFound, nil, "models/model-a is not found for API version v1beta, or is not supported for generateContent"), rc: singleKey, scope: ScopeClient},

		// T3-8 / T3-9: a dead credential is the key's fault on a multi-key channel.
		{name: "T3-8 single key 401", err: upstreamFault(http.StatusUnauthorized, "invalid_api_key", "Incorrect API key provided"), rc: singleKey, scope: ScopeChannel, immediate: true},
		{name: "T3-9 multi key 401", err: upstreamFault(http.StatusUnauthorized, "invalid_api_key", "Incorrect API key provided"), rc: multiKey, scope: ScopeKey, immediate: true},
		{name: "Google dead key on 400", err: upstreamFault(http.StatusBadRequest, "INVALID_ARGUMENT", "API key not valid. Please pass a valid API key."), rc: multiKey, scope: ScopeKey, immediate: true},

		// T3-10: a spent balance.
		{name: "T3-10 402 single key", err: upstreamFault(http.StatusPaymentRequired, nil, "payment required"), rc: singleKey, scope: ScopeChannel, immediate: true},
		{name: "T3-10 drained wallet multi key", err: upstreamFault(http.StatusForbidden, nil, "上游账户余额不足"), rc: multiKey, scope: ScopeKey, immediate: true},

		// T3-11: capacity only cools.
		{name: "T3-11 429 rpm", err: upstreamFault(http.StatusTooManyRequests, "rate_limit_exceeded", "Rate limit reached for requests per min"), scope: ScopeCapacity},
		{name: "bare 429", err: upstreamFault(http.StatusTooManyRequests, nil, "too many"), scope: ScopeCapacity},
		{name: "refilling minute window", err: upstreamFault(http.StatusForbidden, nil, "free tier rate limit (5 rpm)"), scope: ScopeCapacity},
		{name: "first-byte deadline", err: types.NewError(errors.New("no first byte"), types.ErrorCodeChannelResponseTimeExceeded, types.ErrOptionWithStatusCode(http.StatusTooManyRequests)), scope: ScopeCapacity},
		{name: "transport timeout", err: types.NewError(fmt.Errorf("do request: %w", context.DeadlineExceeded), types.ErrorCodeDoRequestFailed), scope: ScopeCapacity},

		{name: "canned reply", err: types.NewError(errors.New("provider notice"), types.ErrorCodeChannelCannedReply), scope: ScopeChannel, immediate: true},
		{name: "host-wide throttle", err: upstreamFault(http.StatusServiceUnavailable, nil, "平台正在进行保护性限流"), scope: ScopeProvider},
		{name: "5xx counts against the model first", err: upstreamFault(http.StatusBadGateway, nil, "bad gateway"), rc: singleKey, scope: ScopeModel},
		{name: "status-code fallback", err: upstreamFault(http.StatusForbidden, nil, "forbidden"), scope: ScopeChannel},
		{name: "nothing to say about the upstream", err: upstreamFault(http.StatusConflict, nil, "conflict"), scope: ScopeNone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			decision := ClassifyFault(tc.err, tc.rc)
			assert.Equal(t, tc.scope, decision.Scope)
			assert.Equal(t, tc.immediate, decision.Immediate)
			assert.Equal(t, tc.contextCap, decision.ContextCap)
			if tc.err != nil {
				assert.NotEmpty(t, decision.Signature)
				assert.NotEmpty(t, decision.Reason)
			}
		})
	}
}

// The signature identifies the rule, never the upstream text, so repeated
// failures of one kind de-duplicate and the reason never echoes the request.
func TestClassifyFaultSignatureIgnoresMessageText(t *testing.T) {
	first := ClassifyFault(upstreamFault(http.StatusNotFound, "model_not_found", "The model `secret prompt a` does not exist"), FaultContext{})
	second := ClassifyFault(upstreamFault(http.StatusNotFound, "model_not_found", "The model `other text b` does not exist"), FaultContext{})
	assert.Equal(t, "404|model_not_found|model:unavailable", first.Signature)
	assert.Equal(t, first.Signature, second.Signature)
	assert.NotContains(t, first.Reason, "secret prompt")
}
