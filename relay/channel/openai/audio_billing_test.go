package openai

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseTranscriptionUsage(t *testing.T) {
	for _, tc := range []struct {
		name, body                  string
		input, audio, output, total int
		missing                     bool
	}{
		{name: "singular", body: `{"usage":{"type":"tokens","input_tokens":70,"input_token_details":{"audio_tokens":60},"output_tokens":10,"total_tokens":80}}`, input: 70, audio: 60, output: 10, total: 80},
		{name: "plural without total", body: `{"usage":{"input_tokens":70,"input_tokens_details":{"audio_tokens":60},"output_tokens":10}}`, input: 70, audio: 60, output: 10, total: 80},
		{name: "chat-compatible", body: `{"usage":{"prompt_tokens":20,"prompt_tokens_details":{"audio_tokens":8},"completion_tokens":6,"total_tokens":26}}`, input: 20, audio: 8, output: 6, total: 26},
		{name: "only total", body: `{"usage":{"total_tokens":40}}`, input: 40, total: 40},
		{name: "duration keeps estimate", body: `{"usage":{"type":"duration","seconds":17}}`, missing: true},
		{name: "no usage", body: `{"text":"test"}`, missing: true},
		{name: "invalid JSON", body: `{"usage":`, missing: true},
		{name: "declared zero", body: `{"usage":{"type":"tokens","input_tokens":0,"output_tokens":0}}`},
		{name: "negative", body: `{"usage":{"input_tokens":8,"input_token_details":{"audio_tokens":-100},"output_tokens":-30}}`, input: 8, total: 8},
		{name: "negative-only is missing usage", body: `{"usage":{"type":"tokens","input_tokens":-2,"output_tokens":-3,"total_tokens":-5}}`, missing: true},
		{name: "oversized", body: `{"usage":{"input_tokens":9223372036854775807,"input_token_details":{"audio_tokens":9223372036854775807},"output_tokens":9223372036854775807}}`, input: common.MaxQuota, audio: common.MaxQuota, output: common.MaxQuota, total: common.MaxQuota},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usage := parseTranscriptionUsage([]byte(tc.body))
			if tc.missing {
				require.Nil(t, usage)
				return
			}
			require.NotNil(t, usage)
			assert.Equal(t, tc.input, usage.PromptTokens)
			assert.Equal(t, tc.audio, usage.PromptTokensDetails.AudioTokens)
			assert.Equal(t, tc.input-tc.audio, usage.PromptTokensDetails.TextTokens)
			assert.Equal(t, tc.output, usage.CompletionTokens)
			assert.Equal(t, tc.output, usage.CompletionTokenDetails.TextTokens)
			assert.Equal(t, tc.total, usage.TotalTokens)
		})
	}
}

func TestTranscriptionStreamForwardsAudioUsage(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	const delta = `{"type":"transcript.text.delta","delta":"hello"}`
	const done = `{"type":"transcript.text.done","usage":{"type":"tokens","input_tokens":22,"input_token_details":{"audio_tokens":20},"output_tokens":5}}`
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", nil)
	info := &relaycommon.RelayInfo{DisablePing: true}
	info.SetEstimatePromptTokens(99)
	response := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream; charset=utf-8"}},
		Body: io.NopCloser(strings.NewReader("data: " + delta + "\n\ndata: " + done + "\n\ndata: [DONE]\n\n"))}
	apiErr, usage := OpenaiSTTHandler(c, response, info, "json")
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assert.Equal(t, 27, usage.TotalTokens)
	assert.Equal(t, 20, usage.PromptTokensDetails.AudioTokens)
	assert.Contains(t, recorder.Body.String(), delta)
	assert.Contains(t, recorder.Body.String(), done)
}

func TestAudioSpeechStreamReportsAudioOutput(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/speech", nil)
	info := &relaycommon.RelayInfo{IsStream: true, DisablePing: true}
	const done = `{"type":"speech.audio.done","usage":{"input_tokens":14,"output_tokens":100,"total_tokens":114}}`
	response := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("data: " + done + "\n\n"))}
	usage := OpenaiTTSHandler(c, response, info)
	require.NotNil(t, usage)
	assert.Equal(t, 14, usage.PromptTokensDetails.TextTokens)
	assert.Equal(t, 100, usage.CompletionTokenDetails.AudioTokens)
	assert.Zero(t, usage.CompletionTokenDetails.TextTokens)
	assert.Equal(t, 114, usage.TotalTokens)
	assert.Contains(t, recorder.Body.String(), done)
}

func TestTranscriptionDurationFallbackUsesAudioInput(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", nil)
	info := &relaycommon.RelayInfo{}
	info.SetEstimatePromptTokens(99)
	response := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"usage":{"type":"duration","seconds":9}}`))}
	apiErr, usage := OpenaiSTTHandler(c, response, info, "json")
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assert.Equal(t, 99, usage.PromptTokens)
	assert.Equal(t, 99, usage.PromptTokensDetails.AudioTokens)
}

func TestRealtimeUsageAccumulation(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		turns                        []dto.RealtimeUsage
		input, output, cached, audio int
		audioCached                  *int
		saturated                    bool
	}{
		{name: "cached modality and estimated tail", turns: []dto.RealtimeUsage{
			{InputTokens: 40, OutputTokens: 9, InputTokenDetails: dto.InputTokenDetails{CachedTokens: 20, AudioTokens: 12, CachedTokensDetails: &dto.CachedTokenDetails{AudioTokens: common.GetPointer(9)}}},
			{InputTokens: 30, InputTokenDetails: dto.InputTokenDetails{CachedTokens: 10, AudioTokens: 8, CachedTokensDetails: &dto.CachedTokenDetails{AudioTokens: common.GetPointer(3)}}},
			{OutputTokens: 4},
		}, input: 70, output: 13, cached: 30, audio: 20, audioCached: common.GetPointer(12)},
		{name: "missing cache detail cannot lower a charge", turns: []dto.RealtimeUsage{
			{InputTokens: 40, InputTokenDetails: dto.InputTokenDetails{CachedTokens: 20, CachedTokensDetails: &dto.CachedTokenDetails{AudioTokens: common.GetPointer(9)}}},
			{InputTokens: 30, InputTokenDetails: dto.InputTokenDetails{CachedTokens: 10}},
		}, input: 70, cached: 30},
		{name: "negative facts cannot cancel measured tokens", turns: []dto.RealtimeUsage{{InputTokens: 4}, {InputTokens: -100, OutputTokens: -1, TotalTokens: -9}}, input: 4},
		{name: "saturated aggregate", turns: []dto.RealtimeUsage{{InputTokens: common.MaxQuota}, {InputTokens: 3, OutputTokens: 1}}, input: common.MaxQuota, output: 1, saturated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := &relaycommon.RelayInfo{}
			total := &dto.RealtimeUsage{}
			for i := range tc.turns {
				addRealtimeUsage(info, total, &tc.turns[i])
			}
			assert.Equal(t, tc.input, total.InputTokens)
			assert.Equal(t, tc.output, total.OutputTokens)
			assert.Equal(t, min(tc.input+tc.output, common.MaxQuota), total.TotalTokens)
			assert.Equal(t, tc.cached, total.InputTokenDetails.CachedTokens)
			assert.Equal(t, tc.audio, total.InputTokenDetails.AudioTokens)
			if tc.audioCached == nil {
				assert.Nil(t, total.InputTokenDetails.CachedTokensDetails)
			} else {
				require.NotNil(t, total.InputTokenDetails.CachedTokensDetails)
				assert.Equal(t, tc.audioCached, total.InputTokenDetails.CachedTokensDetails.AudioTokens)
			}
			assert.Equal(t, tc.saturated, info.QuotaClamp != nil)
		})
	}
}

type realtimeBillingProbe struct {
	relaycommon.BillingSettler
	reservations []int
}

func (p *realtimeBillingProbe) Reserve(quota int) error {
	p.reservations = append(p.reservations, quota)
	return nil
}

func TestRealtimeRelayReservesCumulativeUsage(t *testing.T) {
	upgrader := websocket.Upgrader{}
	const first = `{"type":"response.done","response":{"usage":{"input_tokens":8,"output_tokens":2}}}`
	const omitted = `{"type":"response.done"}`
	const last = `{"type":"response.done","response":{"usage":{"input_tokens":12,"output_tokens":3}}}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		socket, err := upgrader.Upgrade(w, r, nil)
		if !assert.NoError(t, err) {
			return
		}
		defer socket.Close()
		for _, message := range []string{first, omitted, last} {
			if !assert.NoError(t, socket.WriteMessage(websocket.TextMessage, []byte(message))) {
				return
			}
		}
		_ = socket.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	}))
	defer upstream.Close()

	probe := &realtimeBillingProbe{}
	result := make(chan *dto.RealtimeUsage, 1)
	downstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(upstream.URL, "http"), nil)
		if !assert.NoError(t, err) {
			return
		}
		defer target.Close()
		client, err := upgrader.Upgrade(w, r, nil)
		if !assert.NoError(t, err) {
			return
		}
		defer client.Close()
		ctx, _ := gin.CreateTestContext(w)
		ctx.Request = r
		const expression = `tier("test", p + c)`
		info := &relaycommon.RelayInfo{ClientWs: client, TargetWs: target, Billing: probe,
			ChannelMeta: &relaycommon.ChannelMeta{},
			TieredBillingSnapshot: &billingexpr.BillingSnapshot{BillingMode: "tiered_expr", ExprString: expression,
				ExprHash: billingexpr.ExprHashString(expression), GroupRatio: 1, QuotaPerUnit: 1_000_000}}
		apiErr, usage := OpenaiRealtimeHandler(ctx, info)
		assert.Nil(t, apiErr)
		result <- usage
	}))
	defer downstream.Close()

	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(downstream.URL, "http"), nil)
	require.NoError(t, err)
	defer client.Close()
	require.NoError(t, client.SetReadDeadline(time.Now().Add(5*time.Second)))
	for _, want := range []string{first, omitted, last} {
		_, data, err := client.ReadMessage()
		require.NoError(t, err)
		assert.JSONEq(t, want, string(data))
	}
	select {
	case usage := <-result:
		require.NotNil(t, usage)
		assert.Equal(t, 20, usage.InputTokens)
		assert.Equal(t, 5, usage.OutputTokens)
		assert.Equal(t, 25, usage.TotalTokens)
		assert.Equal(t, []int{10, 10, 25}, probe.reservations)
	case <-time.After(5 * time.Second):
		t.Fatal("relay did not settle after upstream closed")
	}
}
