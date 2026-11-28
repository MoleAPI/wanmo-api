package router

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/aimark"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/setting/request_plugin_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type vertexTokenTransport struct{ http.RoundTripper }

func (v vertexTokenTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host == "www.googleapis.com" && r.URL.Path == "/oauth2/v4/token" {
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"access_token":"vertex-test","expires_in":60}`))}, nil
	}
	return v.RoundTripper.RoundTrip(r)
}

func TestVertexTextRelay(t *testing.T) {
	h := newRelayHarness(t)
	client := service.GetHttpClient()
	transport := client.Transport
	client.Transport = vertexTokenTransport{transport}
	t.Cleanup(func() { client.Transport = transport })
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	privateKey, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	credentials, err := common.Marshal(map[string]string{"project_id": "fixture", "client_email": "test@example.invalid", "private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateKey}))})
	require.NoError(t, err)

	registerRelayPlugin(t, `export const meta = {apiVersion:1,key:"rp-vertex-test",name:"Vertex test",version:"1.0.0",author:{name:"Test"}};
export function outbound(ctx, req) {return {action:"continue",effects:[{type:"json.patch",ops:[{op:"add",path:"/plugin_model",value:[ctx.upstreamModel,ctx.format]}]}]};}`)
	const option = request_plugin_setting.InstancesOption
	saved := config.GlobalConfig.ExportAllConfigs()
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{option: `[{"id":"vt","name":"Vertex","plugin":"rp-vertex-test","enabled":true,"global":true}]`}))
	t.Cleanup(func() { require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{option: saved[option]})) })

	const gemini = `{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1000,"candidatesTokenCount":1500,"thoughtsTokenCount":500,"totalTokenCount":3000}}`
	const responsesBody = `{"model":"` + relayTestModel + `","input":"hello","instructions":"Be brief","max_output_tokens":128,"tools":[{"type":"function","name":"weather","parameters":{"type":"object"}}]}`
	const messagesBody = `{"model":"` + relayTestModel + `","messages":[{"role":"user","content":"hello"}],"max_tokens":128}`
	for _, provider := range []struct {
		model, url, streamURL, json, sse string
		format                           types.RelayFormat
	}{
		{"gemini-3.8-flash", "/publishers/google/models/gemini-3.8-flash:generateContent", "/publishers/google/models/gemini-3.8-flash:streamGenerateContent", gemini, "data: " + gemini + "\n\n", types.RelayFormatGemini},
		{"claude-sonnet-4-5-20250929", "/publishers/anthropic/models/claude-sonnet-4-5@20250929:rawPredict", "/publishers/anthropic/models/claude-sonnet-4-5@20250929:streamRawPredict", claudeReply, claudeStream, types.RelayFormatClaude},
		{"meta/llama-4-maas", "/endpoints/openapi/chat/completions", "/endpoints/openapi/chat/completions", chatReply, chatStream, types.RelayFormatOpenAI},
	} {
		ch := h.newChannel(constant.ChannelTypeVertexAi, string(credentials))
		mapping := fmt.Sprintf(`{"%s":"%s"}`, relayTestModel, provider.model)
		ch.ModelMapping = &mapping
		h.install(t, ch)
		for _, tc := range []struct {
			path, body, textPath string
			stream               bool
		}{
			{"/v1/responses", responsesBody, "output.0.content.0.text", false},
			{"/v1/responses", responsesBody, "event: response.completed", true},
			{"/v1/chat/completions", messagesBody, "choices.0.message.content", false},
			{"/v1/messages", messagesBody, "content.0.text", false},
			{"/v1/messages", messagesBody, "event: message_stop", true},
			{"/v1/chat/completions", messagesBody, "[DONE]", true},
			{"/v1beta/models/" + relayTestModel + ":generateContent", `{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`, "candidates.0.content.parts.0.text", false},
		} {
			t.Run(fmt.Sprintf("%s%s/stream=%t", provider.model, tc.path, tc.stream), func(t *testing.T) {
				h.upstream.reset()
				body, url := tc.body, provider.url
				h.upstream.respond = respondWith(200, "application/json", provider.json)
				if tc.stream {
					body = strings.Replace(body, "{", `{"stream":true,`, 1)
					url = provider.streamURL
					h.upstream.respond = respondWith(200, "text/event-stream", provider.sse)
				}
				out := h.post(t, tc.path, body)
				require.Equal(t, 200, out.status, out.body)
				wire := h.upstream.captured()
				require.Len(t, wire, 1)
				assert.Contains(t, wire[0].URL, url)
				assert.Equal(t, provider.model, gjson.Get(wire[0].Body, "plugin_model.0").String())
				assert.Equal(t, string(provider.format), gjson.Get(wire[0].Body, "plugin_model.1").String())
				assert.Contains(t, wire[0].Body, "hello")
				if tc.path == "/v1/responses" {
					assert.Contains(t, wire[0].Body, "weather")
					assert.Contains(t, wire[0].Body, "Be brief")
					assert.Contains(t, wire[0].Body, "128")
					assert.Contains(t, out.body, `"output_tokens":2000`)
				}
				if tc.stream {
					assert.Contains(t, out.header.Get("Content-Type"), "text/event-stream")
					assert.Contains(t, out.body, tc.textPath)
					assert.Contains(t, out.body, `"hi"`)
					if tc.path == "/v1/responses" {
						assert.Contains(t, out.body, "event: response.output_text.delta")
						assert.Contains(t, out.body, `"delta":"hi"`)
					}
				} else {
					assert.Equal(t, "hi", gjson.Get(out.body, tc.textPath).String(), out.body)
				}
			})
		}
	}

	ch := h.newChannel(constant.ChannelTypeVertexAi, "test-key")
	ch.Models += "," + relayTestModel + "-openai-compact"
	ch.SetOtherSettings(dto.ChannelOtherSettings{VertexKeyType: dto.VertexKeyTypeAPIKey})
	mapping := fmt.Sprintf(`{"%s":"gemini-3.8-flash"}`, relayTestModel)
	ch.ModelMapping = &mapping
	h.install(t, ch)
	settings := model_setting.GetGeminiSettings()
	before := settings.RemoveFunctionResponseIdEnabled
	t.Cleanup(func() { settings.RemoveFunctionResponseIdEnabled = before })
	for _, strip := range []bool{true, false} {
		settings.RemoveFunctionResponseIdEnabled = strip
		h.upstream.reset()
		h.upstream.respond = respondWith(200, "application/json", gemini)
		out := h.post(t, "/v1/responses", `{"model":"`+relayTestModel+`","input":[{"type":"function_call","call_id":"call_weather","name":"weather","arguments":"{}"},{"type":"function_call_output","call_id":"call_weather","output":"sunny"}]}`)
		require.Equal(t, 200, out.status, out.body)
		wire := h.upstream.captured()
		require.Len(t, wire, 1)
		for _, path := range []string{"contents.0.parts.0.functionCall", "contents.1.parts.0.functionResponse"} {
			assert.Equal(t, "weather", gjson.Get(wire[0].Body, path+".name").String())
			assert.Equal(t, !strip, gjson.Get(wire[0].Body, path+".id").Exists())
			if !strip {
				assert.Equal(t, "call_weather", gjson.Get(wire[0].Body, path+".id").String())
			}
		}
	}

	for _, tc := range []struct{ path, body string }{
		{"/v1/embeddings", `"input":"hello"`}, {"/v1/rerank", `"query":"hello","documents":["hi"]`},
		{"/v1/audio/speech", `"input":"hello","voice":"alloy"`}, {"/v1/images/generations", `"prompt":"hello"`},
		{"/v1/responses/compact", `"input":"hello"`},
		{"/v1beta/models/" + relayTestModel + ":embedContent?key=" + relayTestToken, `"content":{"parts":[{"text":"hi"}]}`},
		{"/v1beta/models/" + relayTestModel + ":batchEmbedContents", `"requests":[{"content":{"parts":[{"text":"hi"}]}}]`},
	} {
		h.upstream.reset()
		out := h.post(t, tc.path, `{"model":"`+relayTestModel+`",`+tc.body+`}`)
		assert.Equal(t, 400, out.status, tc.path+" "+out.body)
		assert.Empty(t, h.upstream.captured(), tc.path)
	}
	h.upstream.reset()
	mapping = fmt.Sprintf(`{"%s":"imagen-4.0-generate-001"}`, relayTestModel)
	ch.ModelMapping = &mapping
	h.install(t, ch)
	out := h.post(t, "/v1/responses", responsesBody)
	assert.Equal(t, 400, out.status, out.body)
	assert.Contains(t, out.body, "Imagen")
	assert.Empty(t, h.upstream.captured())
}

func TestVertexImagenReplyFormats(t *testing.T) {
	h := newRelayHarness(t)
	const imagen = "imagen-4.0-generate-001"
	ch := h.newChannel(constant.ChannelTypeVertexAi, "local-fixture")
	ch.SetOtherSettings(dto.ChannelOtherSettings{VertexKeyType: dto.VertexKeyTypeAPIKey})
	ch.ModelMapping = common.GetPointer(`{"` + relayTestModel + `":"` + imagen + `"}`)
	h.install(t, ch)
	settings := operation_setting.GetQuotaSetting()
	oldCharge := settings.ChargeOnError
	settings.ChargeOnError = true
	t.Cleanup(func() { settings.ChargeOnError = oldCharge })
	saved := config.GlobalConfig.ExportAllConfigs()
	const mode, expr = "billing_setting.billing_mode", "billing_setting.billing_expr"
	t.Cleanup(func() {
		require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{mode: saved[mode], expr: saved[expr]}))
	})
	oldPrice := ratio_setting.ModelPrice2JSONString()
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(oldPrice)) })
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"`+relayTestModel+`":0.01}`))
	unit := common.QuotaRound(0.01 * common.QuotaPerUnit)
	// A PNG above the media marker's minimum body-field size.
	var buf bytes.Buffer
	pic := image.NewRGBA(image.Rect(0, 0, 32, 32))
	for x := range 32 {
		for y := range 32 {
			pic.SetRGBA(x, y, color.RGBA{uint8(x * y), uint8(x*x + y), uint8(y*y + x), 255})
		}
	}
	require.NoError(t, png.Encode(&buf, pic))
	image64 := base64.StdEncoding.EncodeToString(buf.Bytes())
	marked, ok := aimark.MarkBase64(image64)
	require.True(t, ok)
	balances := func() (int, int) {
		var user model.User
		var token model.Token
		assert.NoError(t, model.DB.First(&user, h.userID).Error)
		assert.NoError(t, model.DB.First(&token, h.tokenID).Error)
		return user.Quota, token.RemainQuota
	}
	for _, pricing := range []string{"ratio", "tiered_expr"} {
		require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{mode: `{"` + relayTestModel + `":"` + pricing + `"}`, expr: `{"` + relayTestModel + `":"tier(\"image\", fixed(0.01)) * image_count"}`}))
		for _, tc := range []struct{ path, input, field, event, streamField string }{
			{"/v1/images/generations", `"prompt":"draw"`, "data.0.b64_json", "image_generation.completed", "b64_json"},
			{"/v1/chat/completions", `"messages":[{"role":"user","content":"draw"}]`, "choices.0.message.content", "chat.completion.chunk", "choices.0.delta.content"},
			{"/v1/responses", `"input":"draw","tools":[{"type":"image_generation"}]`, "output.0.result", "response.completed", "response.output.0.result"},
		} {
			for _, stream := range []bool{false, true} {
				for _, result := range []struct {
					name, predictions string
					status, charged   int
				}{
					{"one", `[{"bytesBase64Encoded":"` + image64 + `"},{},{"raiFilteredReason":"private reason","bytesBase64Encoded":"ignored"}]`, 200, unit},
					{"empty", `[{},{"bytesBase64Encoded":" "}]`, 503, 0},
					{"filtered", `[{"raiFilteredReason":"private reason","bytesBase64Encoded":"ignored"}]`, 422, 0},
				} {
					t.Run(fmt.Sprintf("%s%s/stream=%t/%s", pricing, tc.path, stream, result.name), func(t *testing.T) {
						h.upstream.reset()
						userBefore, tokenBefore := balances()
						h.upstream.respond = func(w http.ResponseWriter, _ int, r capturedRequest) {
							userDuring, tokenDuring := balances()
							assert.Equal(t, 3*unit, userBefore-userDuring)
							assert.Equal(t, 3*unit, tokenBefore-tokenDuring)
							assert.Contains(t, r.URL, imagen+":predict")
							assert.EqualValues(t, 3, gjson.Get(r.Body, "parameters.sampleCount").Int())
							assert.Equal(t, "draw", gjson.Get(r.Body, "instances.0.prompt").String())
							w.Header().Set("Content-Type", "application/json")
							fmt.Fprintf(w, `{"predictions":%s}`, result.predictions)
						}
						out := h.post(t, tc.path, fmt.Sprintf(`{"model":"%s",%s,"n":3,"stream":%t}`, relayTestModel, tc.input, stream))
						require.Len(t, h.upstream.captured(), 1)
						require.Equal(t, result.status, out.status, out.body)
						userAfter, tokenAfter := balances()
						assert.Equal(t, result.charged, userBefore-userAfter)
						assert.Equal(t, result.charged, tokenBefore-tokenAfter)
						assert.Equal(t, result.charged, out.log.Quota)
						assert.NotContains(t, out.body, "ignored")
						assert.NotContains(t, out.body, "private reason")
						if result.charged == 0 {
							assert.Zero(t, out.log.Id)
							messageKey := i18n.MsgRelayImagenEmpty
							if result.name == "filtered" {
								messageKey = i18n.MsgRelayImagenFiltered
							}
							assert.Contains(t, gjson.Get(out.body, "error.message").String(), i18n.Translate("", messageKey))
							assert.Contains(t, out.header.Get("Content-Type"), "application/json")
							return
						}
						assert.Equal(t, 258, out.log.PromptTokens)
						if pricing == "tiered_expr" {
							assert.EqualValues(t, 1, gjson.Get(out.log.Other, "image_count").Int())
						}
						want := marked
						if tc.event == "chat.completion.chunk" {
							want = "![image](data:image/png;base64," + marked + ")"
						}
						if !stream {
							assert.Equal(t, want, gjson.Get(out.body, tc.field).String())
							assert.Equal(t, 1, strings.Count(out.body, marked))
							return
						}
						assert.Contains(t, out.header.Get("Content-Type"), "text/event-stream")
						if tc.event == "response.completed" {
							assert.Equal(t, 1, strings.Count(out.body, "event: response.output_item.done"))
						} else {
							assert.True(t, strings.HasSuffix(strings.TrimSpace(out.body), "data: [DONE]"))
						}
						var found int
						for line := range strings.SplitSeq(out.body, "\n") {
							data, ok := strings.CutPrefix(line, "data: ")
							if !ok {
								continue
							}
							kind := gjson.Get(data, "type").String()
							if kind == "" {
								kind = gjson.Get(data, "object").String()
							}
							if kind == tc.event && gjson.Get(data, tc.streamField).String() == want {
								found++
							}
						}
						assert.Equal(t, 1, found, out.body)
					})
				}
			}
		}
	}
	for _, body := range []string{`"n":129`, `"n":-1`, `"extra_body":{"n":1.5}`, `"extra_body":{"n":129}`} {
		h.upstream.reset()
		out := h.post(t, "/v1/chat/completions", `{"model":"`+relayTestModel+`","messages":[{"role":"user","content":"draw"}],`+body+`}`)
		assert.Equal(t, 400, out.status)
		assert.Empty(t, h.upstream.captured())
		assert.Zero(t, out.quota)
	}
	h.upstream.reset()
	h.upstream.respond = respondWith(200, "application/json", `{"predictions":[{"bytesBase64Encoded":"`+image64+`"}]}`)
	legacy := h.post(t, "/v1/completions", `{"model":"`+relayTestModel+`","prompt":"draw","n":3}`)
	require.Equal(t, 200, legacy.status, legacy.body)
	assert.Equal(t, marked, gjson.Get(legacy.body, "data.0.b64_json").String())
	assert.Equal(t, unit, legacy.quota)
	t.Run("retry reserves the second channel's outbound quantity", func(t *testing.T) {
		oldRetry := common.RetryTimes
		common.RetryTimes = 1
		t.Cleanup(func() { common.RetryTimes = oldRetry })
		ch.Priority = common.GetPointer(int64(10))
		h.install(t, ch)
		fallback := h.newChannel(constant.ChannelTypeVertexAi, "local-fallback")
		fallback.ModelMapping = ch.ModelMapping
		fallback.SetOtherSettings(dto.ChannelOtherSettings{VertexKeyType: dto.VertexKeyTypeAPIKey})
		fallback.ParamOverride = common.GetPointer(`{"operations":[{"path":"parameters.sampleCount","mode":"set","value":4}]}`)
		require.NoError(t, fallback.Insert())
		model.InitChannelCache()
		h.upstream.reset()
		userBefore, tokenBefore := balances()
		h.upstream.respond = func(w http.ResponseWriter, attempt int, r capturedRequest) {
			want := 2 + attempt
			userDuring, tokenDuring := balances()
			assert.Equal(t, want*unit, userBefore-userDuring)
			assert.Equal(t, want*unit, tokenBefore-tokenDuring)
			assert.EqualValues(t, want, gjson.Get(r.Body, "parameters.sampleCount").Int())
			w.Header().Set("Content-Type", "application/json")
			if attempt == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				fmt.Fprint(w, `{"error":{"message":"unavailable"}}`)
				return
			}
			fmt.Fprintf(w, `{"predictions":[{"bytesBase64Encoded":"%s"}]}`, image64)
		}
		out := h.post(t, "/v1/responses", `{"model":"`+relayTestModel+`","input":"draw","n":3}`)
		require.Equal(t, 200, out.status, out.body)
		assert.Len(t, h.upstream.captured(), 2)
		assert.Equal(t, unit, out.quota)
		assert.Equal(t, unit, out.log.Quota)
	})
	h.upstream.reset()
	ch.SetSetting(dto.ChannelSettings{PassThroughBodyEnabled: true})
	h.install(t, ch)
	out := h.post(t, "/v1/responses", `{"model":"`+relayTestModel+`","input":"draw","instances":[{"prompt":"other"}],"parameters":{"sampleCount":20}}`)
	assert.Equal(t, 400, out.status)
	assert.Empty(t, h.upstream.captured())
	assert.Zero(t, out.quota)
	ch.SetSetting(dto.ChannelSettings{})
	h.install(t, ch)
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", h.userID).Update("quota", unit).Error)
	body := `{"model":"` + relayTestModel + `","input":"draw","n":3}`
	out = h.post(t, "/v1/responses", body)
	assert.Equal(t, http.StatusForbidden, out.status, out.body)
	assert.Empty(t, h.upstream.captured())
	assert.Zero(t, out.quota)
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", h.tokenID).Updates(map[string]any{"model_limits_enabled": true, "model_limits": "another-model"}).Error)
	out = h.post(t, "/v1/responses", strings.Replace(body, `"n":3`, `"n":1`, 1))
	assert.Equal(t, http.StatusForbidden, out.status, out.body)
	assert.Empty(t, h.upstream.captured())
	assert.Zero(t, out.quota)

}
