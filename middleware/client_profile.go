package middleware

import (
	"strings"

	"github.com/QuantumNous/new-api/common"
	taskdto "github.com/QuantumNous/new-api/dto"
	relaydto "github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
)

// ExtractClientProfile inspects the request path, headers, and stream flag to
// build the ClientProfile evaluated by FilterClientProfile.
func ExtractClientProfile(c *gin.Context, req *ModelRequest) *taskdto.ClientProfile {
	profile := &taskdto.ClientProfile{}
	if c == nil || c.Request == nil {
		return profile
	}

	rawPath := ""
	if c.Request.URL != nil {
		rawPath = c.Request.URL.Path
	}
	path := common.NormalizeRelayPath(rawPath)
	if len(path) > 1 {
		path = strings.TrimRight(path, "/")
	}
	lowerPath := strings.ToLower(path)

	isWS := strings.EqualFold(strings.TrimSpace(c.GetHeader("Upgrade")), "websocket")
	profile.IsStream = isWS ||
		(req != nil && req.Stream != nil && *req.Stream) ||
		strings.Contains(lowerPath, ":streamgeneratecontent")
	profile.StreamExempt = lowerPath == "/v1/messages/count_tokens" || lowerPath == "/v1/responses/compact"

	uaLower := strings.ToLower(strings.TrimSpace(c.GetHeader("User-Agent")))

	// claude_code: /v1/messages or /v1/messages/count_tokens
	if (lowerPath == "/v1/messages" || lowerPath == "/v1/messages/count_tokens") &&
		strings.HasPrefix(uaLower, "claude-cli/") &&
		strings.EqualFold(strings.TrimSpace(c.GetHeader("x-app")), "cli") &&
		(strings.TrimSpace(c.GetHeader("anthropic-beta")) != "" || strings.TrimSpace(c.GetHeader("anthropic-version")) != "") {
		profile.MatchedClients = append(profile.MatchedClients, relaydto.ClientPresetClaudeCode)
	}

	// codex_cli / codex_ide / codex: /v1/responses, /v1/responses/compact, Responses WS
	if lowerPath == "/v1/responses" || lowerPath == "/v1/responses/compact" {
		hasCodexHeader := strings.TrimSpace(c.GetHeader("originator")) != "" || strings.TrimSpace(c.GetHeader("session_id")) != ""
		if hasCodexHeader {
			isCLI := strings.HasPrefix(uaLower, "codex_cli_rs/")
			isIDE := strings.HasPrefix(uaLower, "codex_vscode/") || strings.HasPrefix(uaLower, "codex_exec/")
			if isCLI {
				profile.MatchedClients = append(profile.MatchedClients, relaydto.ClientPresetCodexCLI)
			}
			if isIDE {
				profile.MatchedClients = append(profile.MatchedClients, relaydto.ClientPresetCodexIDE)
			}
			if isCLI || isIDE {
				profile.MatchedClients = append(profile.MatchedClients, relaydto.ClientPresetCodex)
			}
		}
	}

	// gemini_cli: /v1beta/models/* or /v1/chat/completions
	if (strings.HasPrefix(lowerPath, "/v1beta/models/") || lowerPath == "/v1/chat/completions") &&
		strings.HasPrefix(uaLower, "geminicli/") {
		profile.MatchedClients = append(profile.MatchedClients, relaydto.ClientPresetGeminiCLI)
	}

	return profile
}
