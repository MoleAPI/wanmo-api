package common

import (
	"strings"

	"github.com/QuantumNous/new-api/relaykit/dto"
)

// NormalizeChatReasoningHistory selects the channel's reasoning text field on
// the converted request. The client's original history stays available to retries.
func NormalizeChatReasoningHistory(request any, settings dto.ChannelSettings) {
	chat, ok := request.(*dto.GeneralOpenAIRequest)
	if !ok {
		return
	}
	field := strings.TrimSpace(settings.ReasoningContentField)
	for i := range chat.Messages {
		chat.Messages[i].NormalizeReasoningContentField(field)
	}
}
