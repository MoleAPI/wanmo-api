package controller

import (
	"errors"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
)

// Resolve the authorized channel's mapping without changing first-attempt lane selection.
func vertexImagenRequest(c *gin.Context, info *relaycommon.RelayInfo) (*dto.ImageRequest, error) {
	probe := &relaycommon.RelayInfo{OriginModelName: info.OriginModelName, Request: info.Request}
	probe.InitChannelMeta(c)
	if err := helper.ModelMappedHelper(c, probe, nil); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(probe.UpstreamModelName, "imagen") {
		return nil, nil
	}

	invalid := errors.New(i18n.T(c, i18n.MsgRelayImagenRequest))
	var prompt string
	switch req := info.Request.(type) {
	case *dto.GeneralOpenAIRequest:
		info.ShouldIncludeUsage = req.StreamOptions != nil && req.StreamOptions.IncludeUsage
		for _, m := range req.Messages {
			if m.Role == "user" {
				if prompt = m.StringContent(); prompt != "" {
					break
				}
			}
		}
		if prompt == "" {
			prompt, _ = req.Prompt.(string)
		}
	case *dto.OpenAIResponsesRequest:
		if req.PreviousResponseID != "" || len(req.Conversation) > 0 {
			return nil, invalid
		}
		var tools []struct{ Type string }
		if len(req.Tools) > 0 && common.Unmarshal(req.Tools, &tools) != nil {
			return nil, invalid
		}
		for _, tool := range tools {
			if tool.Type != "image_generation" {
				return nil, invalid
			}
		}
		var parts []string
		for _, part := range req.ParseInput() {
			if part.Type != "input_text" {
				return nil, invalid
			}
			parts = append(parts, part.Text)
		}
		prompt = strings.Join(parts, "\n")
	default:
		return nil, invalid
	}
	if strings.TrimSpace(prompt) == "" {
		return nil, invalid
	}
	var params struct {
		N             *uint
		Size, Quality string
		Extra         struct {
			N                 *uint
			Size, AspectRatio string
			Parameters        struct{ AspectRatio string }
		} `json:"extra_body"`
	}
	if err := common.UnmarshalBodyReusableNoCopy(c, &params); err != nil {
		return nil, invalid
	}
	if params.N != nil && *params.N > dto.MaxImageN {
		return nil, invalid
	}
	if params.Extra.N != nil && *params.Extra.N != 0 {
		params.N = params.Extra.N
	}
	for _, size := range []string{params.Extra.Size, params.Extra.AspectRatio, params.Extra.Parameters.AspectRatio} {
		if size != "" {
			params.Size = size
		}
	}
	image := &dto.ImageRequest{Model: info.OriginModelName, Prompt: prompt, Size: params.Size, Quality: params.Quality, N: params.N, Stream: common.GetPointer(info.ClientWantsStream)}
	count, err := image.ImageCount(false)
	if err != nil {
		return nil, invalid
	}
	image.N = common.GetPointer(uint(count))
	return image, nil
}
