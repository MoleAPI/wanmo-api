package openai

import (
	"fmt"
	"sync"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relay/requestplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

func OpenaiRealtimeHandler(c *gin.Context, info *relaycommon.RelayInfo) (*types.NewAPIError, *dto.RealtimeUsage) {
	if info == nil || info.ClientWs == nil || info.TargetWs == nil {
		return types.NewError(fmt.Errorf("invalid websocket connection"), types.ErrorCodeBadResponse), nil
	}

	info.IsStream = true
	clientConn := info.ClientWs
	targetConn := info.TargetWs

	done := make(chan error, 1)
	stop := func(err error) {
		select {
		case done <- err:
		default:
		}
	}
	var readers sync.WaitGroup
	var stateMu sync.Mutex
	localUsage := &dto.RealtimeUsage{}
	sumUsage := &dto.RealtimeUsage{}

	// The request plugins answer the client and cancel upstream responses
	// from either reader, so each socket takes one writer at a time.
	var clientWriteMu, targetWriteMu sync.Mutex
	writeClient := func(message []byte) error {
		clientWriteMu.Lock()
		defer clientWriteMu.Unlock()
		return helper.WssString(c, clientConn, string(message))
	}
	writeTarget := func(message []byte) error {
		targetWriteMu.Lock()
		defer targetWriteMu.Unlock()
		return helper.WssString(c, targetConn, string(message))
	}
	plugins := requestplugin.NewRealtime(c, info, func(message []byte) {
		if err := writeClient(message); err != nil {
			stop(fmt.Errorf("error writing to client: %w", err))
		}
	}, func(message []byte) {
		if err := writeTarget(message); err != nil {
			stop(fmt.Errorf("error writing to target: %w", err))
		}
	})
	if plugins != nil {
		// The consume log reads what the plugins did once the session ends.
		defer plugins.Close(info)
	}

	readers.Go(func() {
		defer func() {
			if r := recover(); r != nil {
				stop(fmt.Errorf("panic in client reader: %v", r))
			}
		}()
		for c.Request.Context().Err() == nil {
			_, message, err := clientConn.ReadMessage()
			if err != nil {
				if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
					stop(nil)
				} else {
					stop(fmt.Errorf("error reading from client: %w", err))
				}
				return
			}
			event := &dto.RealtimeEvent{}
			if err := common.Unmarshal(message, event); err != nil {
				stop(err)
				return
			}
			if plugins != nil {
				patched, dropped := plugins.ClientEvent(event.Type, message)
				if dropped {
					continue
				}
				if patched != nil {
					message, event = patched, &dto.RealtimeEvent{}
					if err := common.Unmarshal(message, event); err != nil {
						stop(err)
						return
					}
				}
			}

			err = func() error {
				stateMu.Lock()
				defer stateMu.Unlock()
				if event.Type == dto.RealtimeEventTypeSessionUpdate && event.Session != nil && event.Session.Tools != nil {
					info.RealtimeTools = event.Session.Tools
				}
				text, audio, err := service.CountTokenRealtime(info, *event, info.UpstreamModelName)
				if err == nil {
					addRealtimeUsage(info, localUsage, &dto.RealtimeUsage{
						InputTokens:       common.QuotaRound(float64(text) + float64(audio)),
						InputTokenDetails: dto.InputTokenDetails{TextTokens: text, AudioTokens: audio},
					})
				}
				return err
			}()
			if err != nil {
				stop(err)
				return
			}
			if err := writeTarget(message); err != nil {
				stop(fmt.Errorf("error writing to target: %w", err))
				return
			}
		}
	})

	readers.Go(func() {
		defer func() {
			if r := recover(); r != nil {
				stop(fmt.Errorf("panic in target reader: %v", r))
			}
		}()
		billedQuota := 0
		for c.Request.Context().Err() == nil {
			_, message, err := targetConn.ReadMessage()
			if err != nil {
				if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
					stop(nil)
				} else {
					stop(fmt.Errorf("error reading from target: %w", err))
				}
				return
			}
			info.SetFirstResponseTime()
			event := &dto.RealtimeEvent{}
			if err := common.Unmarshal(message, event); err != nil {
				stop(err)
				return
			}
			var reported *dto.RealtimeUsage
			if event.Response != nil {
				reported = event.Response.Usage
			}
			quota := 0
			err = func() error {
				stateMu.Lock()
				defer stateMu.Unlock()
				switch event.Type {
				case dto.RealtimeEventTypeSessionUpdated, dto.RealtimeEventTypeSessionCreated:
					if session := event.Session; session != nil {
						info.InputAudioFormat = common.GetStringIfEmpty(session.InputAudioFormat, info.InputAudioFormat)
						info.OutputAudioFormat = common.GetStringIfEmpty(session.OutputAudioFormat, info.OutputAudioFormat)
					}
				case dto.RealtimeEventTypeResponseDone:
					if reported == nil {
						text, audio, err := service.CountTokenRealtime(info, *event, info.UpstreamModelName)
						if err != nil {
							return err
						}
						addRealtimeUsage(info, localUsage, &dto.RealtimeUsage{
							InputTokens:       common.QuotaRound(float64(text) + float64(audio)),
							InputTokenDetails: dto.InputTokenDetails{TextTokens: text, AudioTokens: audio},
						})
						addRealtimeUsage(info, sumUsage, localUsage)
					} else {
						addRealtimeUsage(info, sumUsage, reported)
					}
					info.IsFirstRequest = false
					*localUsage = dto.RealtimeUsage{}
					runningQuota, err := service.PreWssConsumeQuota(c, info, sumUsage)
					if err != nil {
						return fmt.Errorf("error reserving realtime usage: %w", err)
					}
					quota = max(runningQuota-billedQuota, 0)
					billedQuota += quota
				default:
					text, audio, err := service.CountTokenRealtime(info, *event, info.UpstreamModelName)
					if err != nil {
						return err
					}
					addRealtimeUsage(info, localUsage, &dto.RealtimeUsage{
						OutputTokens:       common.QuotaRound(float64(text) + float64(audio)),
						OutputTokenDetails: dto.OutputTokenDetails{TextTokens: text, AudioTokens: audio},
					})
				}
				return nil
			}()
			if err != nil {
				stop(err)
				return
			}

			if plugins != nil {
				plugins.ServerEvent(event.Type, message, reported, quota)
			} else if err := writeClient(message); err != nil {
				stop(fmt.Errorf("error writing to client: %w", err))
				return
			}
		}
	})

	select {
	case err := <-done:
		if err != nil {
			logger.LogError(c, common.LogText("realtime error: %s", err.Error()))
		}
	case <-c.Request.Context().Done():
	}
	_ = clientConn.Close()
	_ = targetConn.Close()
	readers.Wait()

	addRealtimeUsage(info, sumUsage, localUsage)
	return nil, sumUsage
}

func addRealtimeUsage(info *relaycommon.RelayInfo, total, usage *dto.RealtimeUsage) {
	add := func(current int, incoming int) int {
		count, clamp := common.QuotaRoundChecked(float64(max(current, 0)) + float64(max(incoming, 0)))
		if clamp != nil && info.QuotaClamp == nil {
			info.QuotaClamp = clamp
		}
		return count
	}
	previousCached := total.InputTokenDetails.CachedTokens
	total.InputTokens = add(total.InputTokens, usage.InputTokens)
	total.OutputTokens = add(total.OutputTokens, usage.OutputTokens)
	total.TotalTokens = add(total.TotalTokens, max(usage.TotalTokens, add(usage.InputTokens, usage.OutputTokens)))
	for _, field := range [][2]*int{
		{&total.InputTokenDetails.CachedTokens, &usage.InputTokenDetails.CachedTokens},
		{&total.InputTokenDetails.TextTokens, &usage.InputTokenDetails.TextTokens},
		{&total.InputTokenDetails.AudioTokens, &usage.InputTokenDetails.AudioTokens},
		{&total.InputTokenDetails.ImageTokens, &usage.InputTokenDetails.ImageTokens},
		{&total.OutputTokenDetails.TextTokens, &usage.OutputTokenDetails.TextTokens},
		{&total.OutputTokenDetails.AudioTokens, &usage.OutputTokenDetails.AudioTokens},
		{&total.OutputTokenDetails.ImageTokens, &usage.OutputTokenDetails.ImageTokens},
		{&total.OutputTokenDetails.ReasoningTokens, &usage.OutputTokenDetails.ReasoningTokens},
	} {
		*field[0] = add(*field[0], *field[1])
	}
	total.InputTokenDetails.CacheWriteTokens = add(total.InputTokenDetails.CacheWriteTokens, usage.InputTokenDetails.CacheCreationTokensTotal())
	if usage.InputTokenDetails.CacheWriteTokensDetails != nil {
		if total.InputTokenDetails.CacheWriteTokensDetails == nil {
			total.InputTokenDetails.CacheWriteTokensDetails = &dto.CacheWriteTokenDetails{}
		}
		detail := total.InputTokenDetails.CacheWriteTokensDetails
		detail.TTL12hTokens = add(detail.TTL12hTokens, usage.InputTokenDetails.CacheWrite12hTokens())
	}
	// A partial breakdown cannot explain the connection's aggregate cache.
	if usage.InputTokenDetails.CachedTokens <= 0 {
		return
	}
	incoming := usage.InputTokenDetails.CachedTokensDetails
	if previousCached == 0 {
		total.InputTokenDetails.CachedTokensDetails = usage.InputTokenDetails.Clone().CachedTokensDetails
	} else if detail := total.InputTokenDetails.CachedTokensDetails; detail != nil {
		if incoming == nil {
			total.InputTokenDetails.CachedTokensDetails = nil
			return
		}
		for _, field := range []struct {
			target **int
			value  *int
		}{{&detail.TextTokens, incoming.TextTokens}, {&detail.AudioTokens, incoming.AudioTokens}, {&detail.ImageTokens, incoming.ImageTokens}} {
			if *field.target == nil || field.value == nil || **field.target < 0 || *field.value < 0 {
				*field.target = nil
			} else {
				**field.target = add(**field.target, *field.value)
			}
		}
	}
}
