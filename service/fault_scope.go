package service

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
)

// FaultScope names what an upstream failure is evidence against: nothing, the
// request itself, our own gateway, momentary capacity, one model on a channel,
// one key of a channel, the whole channel, or every lane of a host.
type FaultScope string

const (
	// ScopeNone is a success, or an error that says nothing about the upstream.
	ScopeNone FaultScope = "none"
	// ScopeClient is the request's own fault: never disable a channel, key or model.
	ScopeClient FaultScope = "client"
	// ScopeLocal is a refusal by this gateway (quota, sensitive words, request build).
	ScopeLocal FaultScope = "local"
	// ScopeCapacity is a passing capacity state (429, timeout, empty answer): cool only.
	ScopeCapacity FaultScope = "capacity"
	// ScopeModel is a fault of one model on the channel: pause (channel, model).
	ScopeModel FaultScope = "model"
	// ScopeKey is a credential or balance fault of the key in use: disable that key.
	ScopeKey FaultScope = "key"
	// ScopeChannel is fatal to the channel: disable it.
	ScopeChannel FaultScope = "channel"
	// ScopeProvider is shared by every lane of the host right now: cool the host.
	ScopeProvider FaultScope = "provider"
)

// FaultDecision is the scope of one failure and how soon it applies.
type FaultDecision struct {
	Scope FaultScope
	// Immediate applies the scope on first sight (dead credential, spent
	// balance, a model the upstream says is not there); otherwise the failure
	// enters the counting window of its scope.
	Immediate bool
	// Signature is "status|error_code|rule", stable across requests, for
	// de-duplication and escalation.
	Signature string
	// Reason is a fixed sentence naming the rule; it never quotes the upstream
	// text, which can echo the request.
	Reason string
	// ContextCap marks a prompt the lane cannot take: the caller records its
	// size as the lane's learned ceiling (RecordLanePromptCap).
	ContextCap bool
}

// FaultContext is what the caller knows about the attempt that failed.
type FaultContext struct {
	ChannelID      int
	IsMultiKey     bool
	Model          string
	DeclaredModels int
	UsingKeyIndex  int
}

// modelFaultErrorCodes are error codes an upstream uses when the model, not
// the channel, is unavailable. Compared in lowercase.
var modelFaultErrorCodes = []string{
	"model_not_found",
	"unsupported_model",
	"model_not_supported",
	string(types.ErrorCodeChannelModelMappedError),
}

// modelFaultMarkers say on their own that the upstream does not serve the
// requested model. Lowercase.
var modelFaultMarkers = []string{
	"未开放或找不到该模型",
	"no such model",
}

// modelFaultPairedMarkers count as model faults only next to the word "model".
var modelFaultPairedMarkers = []string{
	"does not exist",
	"is not supported",
}

// credentialFaultMarkers name a key the upstream no longer accepts. Lowercase.
var credentialFaultMarkers = []string{
	"账号或令牌状态不允许",
	"invalid api key",
	"invalid_api_key",
	"incorrect api key",
	"api key not valid",
	"api key not found",
	"api key 无效",
	"上游认证失败、密钥无效或账号被限制",
}

// balanceFaultMarkers name a spent balance or a banned account at the
// upstream. Lowercase.
var balanceFaultMarkers = []string{
	"上游账户余额不足",
	"账号处于封禁状态",
	"insufficient balance",
	"可用额度不足",
}

// ClassifyFault decides the scope of one relay failure. It sits on top of
// ClassifyUpstreamError and ShouldDisableChannel without changing their rules:
// it only splits what they call a channel fault into model, key and channel
// scopes. The first matching step wins:
//
//  1. no error: none
//  2. raised by this gateway: local
//  3. caused by the request: client
//  4. a shared state or a refilling quota window: capacity
//  5. the model is unavailable: model, immediate
//  6. a dead credential: key on a multi-key channel, else channel, immediate
//  7. a spent balance or banned account: key or channel, immediate
//  8. a canned reply or another lane-fatal rule: channel, immediate
//  9. a fault every lane of the host shares: provider
//  10. rate limit, timeout, empty answer, cooling capacity: capacity
//  11. a 5xx or a counted failure: model (counted first, escalated later)
//  12. the status-code and keyword fallback: channel, counted
//
// It applies no policy switch such as AutomaticDisableChannelEnabled or a
// channel's auto_ban: whether to act on the scope is the caller's decision.
func ClassifyFault(err *types.NewAPIError, rc FaultContext) FaultDecision {
	if err == nil {
		return FaultDecision{Scope: ScopeNone}
	}
	status := err.StatusCode
	code := strings.ToLower(string(err.GetErrorCode()))
	msg := strings.ToLower(err.Error())
	decide := func(scope FaultScope, immediate bool, rule string, reason string) FaultDecision {
		return FaultDecision{
			Scope:     scope,
			Immediate: immediate,
			Signature: fmt.Sprintf("%d|%s|%s", status, code, rule),
			Reason:    reason,
		}
	}

	// 2. Our own refusals never reached the upstream. A channel:* code, a
	// transport failure and an unreadable upstream answer carry our error
	// type too, but RelayErrorSource attributes them to the upstream side.
	source := RelayErrorSource(err)
	if source == "local" {
		return decide(ScopeLocal, false, "local", "The gateway refused the request before it reached the upstream.")
	}

	class := ClassifyUpstreamError(err)

	// 3. The request caused it. Explicit flags, moderation, rejected sampler
	// values and refused images hold whatever the rule table says.
	if types.IsSkipDisableError(err) {
		return decide(ScopeClient, false, "client:skip_disable", "The failure is marked as not the upstream's fault.")
	}
	if types.IsUpstreamModerationError(err) || types.IsSharedFilterModerationError(err) {
		return decide(ScopeClient, false, "client:moderation", "The upstream's content filter refused the prompt.")
	}
	if types.IsInvalidParamError(err) {
		return decide(ScopeClient, false, "client:invalid_param", "The upstream refused a sampler value the request sent.")
	}
	if types.IsImageInputClientError(err) {
		return decide(ScopeClient, false, "client:image_input", "The upstream refused an image attached to the request.")
	}
	if class.ContextCap {
		decision := decide(ScopeClient, false, "client:context_cap", "The prompt is longer than the lane accepts.")
		decision.ContextCap = true
		return decision
	}
	// The status-based client rules below would also catch a lane fault the
	// upstream reports with a 400 (a channel:* code, a dead key, a model error
	// code, a rule that disables or counts), which ShouldDisableChannel and the
	// rule table already treat as the lane's fault.
	laneFault := types.IsChannelError(err) || IsCredentialFault(err) || slices.Contains(modelFaultErrorCodes, code) ||
		(class.Known && (class.DisableNow || class.OutOfCredit || class.Model || class.Count == CountFailure))
	if !laneFault {
		if operation_setting.IsAlwaysSkipRetryCode(err.GetErrorCode()) {
			return decide(ScopeClient, false, "client:skip_retry_code", "The upstream refused the request on content or size grounds.")
		}
		if types.IsDeterministicUpstreamError(err) {
			return decide(ScopeClient, false, "client:deterministic", "The upstream refused the request as invalid.")
		}
		switch status {
		case http.StatusBadRequest, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity, http.StatusUnavailableForLegalReasons:
			if !types.IsTransientUpstream400(err) {
				return decide(ScopeClient, false, "client:status", "The upstream refused the request as invalid.")
			}
		}
		// A rule that neither counts, cools, disables nor windows the lane
		// says the lane is healthy and only this request does not fit it.
		if class.Known && class.Count == CountNone && !class.Cooldown && !class.Provider && !class.Shared && class.Window == 0 {
			return decide(ScopeClient, false, "client:rule", "The upstream refused this request; the lane itself is healthy.")
		}
	}

	// 4. Every lane is in the same state, or a quota refills on the clock.
	if class.Shared || class.Window > 0 {
		return decide(ScopeCapacity, false, "capacity:window", "The upstream's quota for this lane is spent until it refills.")
	}

	// 5. The upstream says the model is not there.
	if class.Model || isModelFault(err, code, msg, rc.Model) {
		return decide(ScopeModel, true, "model:unavailable", "The upstream does not serve the requested model.")
	}

	// 6 and 7. A dead key or an empty wallet: one key of a multi-key channel,
	// otherwise the whole channel.
	keyScope := ScopeChannel
	if rc.IsMultiKey {
		keyScope = ScopeKey
	}
	if status == http.StatusUnauthorized || IsCredentialFault(err) ||
		code == string(types.ErrorCodeChannelInvalidKey) || containsAny(msg, credentialFaultMarkers) {
		return decide(keyScope, true, "credential", "The upstream no longer accepts the channel's credential.")
	}
	if status == http.StatusPaymentRequired || class.OutOfCredit || containsAny(msg, balanceFaultMarkers) {
		return decide(keyScope, true, "balance", "The channel's balance at the upstream is spent or its account is banned.")
	}

	// 8. A provider notice served as the answer, or another lane-fatal rule.
	if code == string(types.ErrorCodeChannelCannedReply) || class.DisableNow {
		return decide(ScopeChannel, true, "channel:fatal", "The upstream reports a state fatal to this channel.")
	}

	// 9. A fault every lane of the host answers together.
	if class.Provider {
		return decide(ScopeProvider, false, "provider", "Every lane of this upstream host is failing together.")
	}

	// 10. Capacity: rate limits, timeouts, empty answers, a lane that cools
	// without counting, and a transport failure, which never disabled a channel.
	if status == http.StatusTooManyRequests || IsTransientCapacityCode(err) ||
		code == string(types.ErrorCodeEmptyResponse) || types.IsUpstreamTimeoutError(err.Err) ||
		source == "transport" || (class.Cooldown && class.Count == CountNone) {
		return decide(ScopeCapacity, false, "capacity", "The upstream is out of capacity for the moment.")
	}

	// 11. Counted per model first; the model breaker escalates to the channel
	// when several models of it fail together.
	if (status >= 500 && status <= 599) || (class.Known && class.Count == CountFailure) {
		return decide(ScopeModel, false, "model:counted", "The upstream failed while serving this model.")
	}

	// 12. The existing status-code and keyword fallback of ShouldDisableChannel.
	if types.IsChannelError(err) || operation_setting.ShouldDisableByStatusCode(status) {
		return decide(ScopeChannel, false, "channel:status", "The upstream failed in a way that counts against the channel.")
	}
	if found, _ := AcSearch(msg, operation_setting.AutomaticDisableKeywords, true); found {
		return decide(ScopeChannel, false, "channel:keyword", "The upstream failed in a way that counts against the channel.")
	}
	return decide(ScopeNone, false, "unclassified", "The failure says nothing about the upstream.")
}

// isModelFault reports an upstream answer saying the requested model is not
// served: a model error code, a 404 or 410 naming a model, or wording that
// says the model does not exist.
func isModelFault(err *types.NewAPIError, code string, msg string, model string) bool {
	if slices.Contains(modelFaultErrorCodes, code) {
		return true
	}
	namesModel := strings.Contains(msg, "model") ||
		(model != "" && strings.Contains(msg, strings.ToLower(model)))
	switch err.StatusCode {
	case http.StatusNotFound:
		if strings.Contains(msg, "model") {
			return true
		}
	case http.StatusGone:
		if namesModel {
			return true
		}
	}
	if containsAny(msg, modelFaultMarkers) {
		return true
	}
	return strings.Contains(msg, "model") && containsAny(msg, modelFaultPairedMarkers)
}

func containsAny(s string, markers []string) bool {
	return slices.ContainsFunc(markers, func(marker string) bool { return strings.Contains(s, marker) })
}
