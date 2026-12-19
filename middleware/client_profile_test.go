package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func boolPtr(v bool) *bool { return &v }

func TestExtractClientProfilePresetsAndStreamExemption(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name         string
		path         string
		headers      map[string]string
		stream       *bool
		wantClients  []string
		wantStream   bool
		wantExempt   bool
	}{
		{
			name: "claude_code on /v1/messages with anthropic-beta (case-insensitive)",
			path: "/v1/messages",
			headers: map[string]string{
				"User-Agent":     "Claude-CLI/2.1.0 (external, cli)",
				"x-app":          "CLI",
				"anthropic-beta": "prompt-caching-2024-07-31",
			},
			stream:      boolPtr(true),
			wantClients: []string{"claude_code"},
			wantStream:  true,
		},
		{
			name: "claude_code on /v1/messages/count_tokens is stream exempt",
			path: "/v1/messages/count_tokens",
			headers: map[string]string{
				"User-Agent":        "claude-cli/2.1.0",
				"x-app":             "cli",
				"anthropic-version": "2023-06-01",
			},
			stream:      boolPtr(false),
			wantClients: []string{"claude_code"},
			wantStream:  false,
			wantExempt:  true,
		},
		{
			name: "claude_code rejected without x-app cli",
			path: "/v1/messages",
			headers: map[string]string{
				"User-Agent":        "claude-cli/2.1.0",
				"anthropic-version": "2023-06-01",
			},
			stream:      boolPtr(true),
			wantClients: nil,
			wantStream:  true,
		},
		{
			name: "claude_code rejected on wrong endpoint",
			path: "/v1/chat/completions",
			headers: map[string]string{
				"User-Agent":        "claude-cli/2.1.0",
				"x-app":             "cli",
				"anthropic-version": "2023-06-01",
			},
			stream:      boolPtr(true),
			wantClients: nil,
			wantStream:  true,
		},
		{
			name: "codex_cli matches codex_cli and codex on /v1/responses",
			path: "/v1/responses",
			headers: map[string]string{
				"User-Agent": "codex_cli_rs/0.25.0",
				"originator": "codex_cli_rs",
			},
			stream:      boolPtr(true),
			wantClients: []string{"codex_cli", "codex"},
			wantStream:  true,
		},
		{
			name: "codex_ide matches codex_vscode and is stream exempt on /v1/responses/compact",
			path: "/v1/responses/compact",
			headers: map[string]string{
				"User-Agent": "CODEX_VSCODE/1.2.3",
				"session_id": "sess-123",
			},
			stream:      boolPtr(false),
			wantClients: []string{"codex_ide", "codex"},
			wantStream:  false,
			wantExempt:  true,
		},
		{
			name: "codex_ide matches codex_exec over Responses WebSocket as stream",
			path: "/v1/responses",
			headers: map[string]string{
				"User-Agent": "codex_exec/0.9.0",
				"session_id": "sess-ws",
				"Upgrade":    "websocket",
			},
			stream:      nil,
			wantClients: []string{"codex_ide", "codex"},
			wantStream:  true,
		},
		{
			name: "codex rejected without originator or session_id",
			path: "/v1/responses",
			headers: map[string]string{
				"User-Agent": "codex_cli_rs/0.25.0",
			},
			stream:      boolPtr(true),
			wantClients: nil,
			wantStream:  true,
		},
		{
			name: "gemini_cli on native streamGenerateContent treated as stream",
			path: "/v1beta/models/gemini-2.5-pro:streamGenerateContent",
			headers: map[string]string{
				"User-Agent": "GeminiCLI/0.5.0",
			},
			stream:      nil,
			wantClients: []string{"gemini_cli"},
			wantStream:  true,
		},
		{
			name: "gemini_cli on /v1/chat/completions",
			path: "/v1/chat/completions",
			headers: map[string]string{
				"User-Agent": "geminicli/0.5.0",
			},
			stream:      boolPtr(false),
			wantClients: []string{"gemini_cli"},
			wantStream:  false,
		},
		{
			name: "plain SDK request matches no official client",
			path: "/v1/messages",
			headers: map[string]string{
				"User-Agent": "python-httpx/0.27.0",
			},
			stream:      boolPtr(false),
			wantClients: nil,
			wantStream:  false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			req := httptest.NewRequest(http.MethodPost, tc.path, nil)
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			c.Request = req

			profile := ExtractClientProfile(c, &ModelRequest{Stream: tc.stream})
			require.NotNil(t, profile)
			assert.Equal(t, tc.wantClients, profile.MatchedClients)
			assert.Equal(t, tc.wantStream, profile.IsStream)
			assert.Equal(t, tc.wantExempt, profile.StreamExempt)
		})
	}
}
