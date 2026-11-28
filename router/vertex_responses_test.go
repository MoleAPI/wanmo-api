package router

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/model_setting"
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
