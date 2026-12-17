package openai

import (
	"fmt"
	"sync"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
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

	var readers sync.WaitGroup
	done := c.Request.Context().Done()
	ended := make(chan error, 1)
	// A failed Ping can interrupt both readers and a plugin write together.
	// Only the first result matters; subsequent reports must not block cleanup.
	finish := func(err error) {
		select {
		case ended <- err:
		default:
		}
	}

	var usage realtimeSessionUsage

	// The request plugins answer the client and cancel upstream responses
	// from either reader, so each socket takes one writer at a time.
	var clientWriteMu, targetWriteMu sync.Mutex
	writeClient := func(message []byte) error {
		clientWriteMu.Lock()
		defer clientWriteMu.Unlock()
		return info.ClientPing.WriteMessage(clientConn, websocket.TextMessage, message)
	}
	writeTarget := func(message []byte) error {
		targetWriteMu.Lock()
		defer targetWriteMu.Unlock()
		return info.TargetPing.WriteMessage(targetConn, websocket.TextMessage, message)
	}
	plugins := requestplugin.NewRealtime(c, info, func(message []byte) {
		if err := writeClient(message); err != nil {
			finish(fmt.Errorf("error writing to client: %v", err))
		}
	}, func(message []byte) {
		if err := writeTarget(message); err != nil {
			finish(fmt.Errorf("error writing to target: %v", err))
		}
	})
	if plugins != nil {
		// The consume log reads what the plugins did once the session ends.
		defer plugins.Close(info)
	}

	readers.Go(func() {
		defer func() {
			if r := recover(); r != nil {
				finish(fmt.Errorf("panic in client reader: %v", r))
			}
		}()
		for c.Request.Context().Err() == nil {
			_, message, err := clientConn.ReadMessage()
			if err != nil {
				if !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
					finish(fmt.Errorf("error reading from client: %v", err))
				} else {
					finish(nil)
				}
				return
			}

			info.ClientPing.Activity()
			realtimeEvent := &dto.RealtimeEvent{}
			err = common.Unmarshal(message, realtimeEvent)
			if err != nil {
				finish(fmt.Errorf("error unmarshalling message: %v", err))
				return
			}
			if plugins != nil {
				patched, dropped := plugins.ClientEvent(realtimeEvent.Type, message)
				if dropped {
					continue
				}
				if patched != nil {
					message, realtimeEvent = patched, &dto.RealtimeEvent{}
					if err = common.Unmarshal(message, realtimeEvent); err != nil {
						finish(fmt.Errorf("error unmarshalling message: %v", err))
						return
					}
				}
			}

			if err := usage.recordInput(c, info, realtimeEvent); err != nil {
				finish(err)
				return
			}

			err = writeTarget(message)
			if err != nil {
				finish(fmt.Errorf("error writing to target: %v", err))
				return
			}
		}
	})

	readers.Go(func() {
		defer func() {
			if r := recover(); r != nil {
				finish(fmt.Errorf("panic in target reader: %v", r))
			}
		}()
		for c.Request.Context().Err() == nil {
			_, message, err := targetConn.ReadMessage()
			if err != nil {
				if !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
					finish(fmt.Errorf("error reading from target: %v", err))
				} else {
					finish(nil)
				}
				return
			}
			info.TargetPing.Activity()
			info.SetFirstResponseTime()
			realtimeEvent := &dto.RealtimeEvent{}
			err = common.Unmarshal(message, realtimeEvent)
			if err != nil {
				finish(fmt.Errorf("error unmarshalling message: %v", err))
				return
			}

			quota, err := usage.recordOutput(c, info, realtimeEvent)
			if err != nil {
				finish(err)
				return
			}

			if plugins != nil {
				var responseUsage *dto.RealtimeUsage
				if realtimeEvent.Response != nil {
					responseUsage = realtimeEvent.Response.Usage
				}
				plugins.ServerEvent(realtimeEvent.Type, message, responseUsage, quota)
			} else if err = writeClient(message); err != nil {
				finish(fmt.Errorf("error writing to client: %v", err))
				return
			}
		}
	})

	select {
	case err := <-ended:
		if err != nil {
			logger.LogError(c, common.LogText("realtime error: %s", err.Error()))
		}
	case <-done:
	}

	// ReadMessage does not observe the request context. Close both sockets
	// before waiting, and finish accounting only after both readers return.
	_ = clientConn.Close()
	_ = targetConn.Close()
	readers.Wait()

	if usage.reported.TotalTokens != 0 {
		_, _ = preConsumeUsage(c, info, &usage.reported, &usage.total)
	}
	if usage.local.TotalTokens != 0 {
		_, _ = preConsumeUsage(c, info, &usage.local, &usage.total)
	}
	return nil, &usage.total
}

// Both readers update the same running estimate and the session's tools and
// audio formats. Keep socket I/O and plugin callbacks outside this lock.
type realtimeSessionUsage struct {
	mu       sync.Mutex
	local    dto.RealtimeUsage
	reported dto.RealtimeUsage
	total    dto.RealtimeUsage
}

func (u *realtimeSessionUsage) recordInput(c *gin.Context, info *relaycommon.RelayInfo, event *dto.RealtimeEvent) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if event.Type == dto.RealtimeEventTypeSessionUpdate && event.Session != nil && event.Session.Tools != nil {
		info.RealtimeTools = event.Session.Tools
	}
	text, audio, err := service.CountTokenRealtime(info, *event, info.UpstreamModelName)
	if err != nil {
		return fmt.Errorf("error counting text token: %w", err)
	}
	logger.LogInfo(c, common.LogText("type: %s, textToken: %d, audioToken: %d", event.Type, text, audio))
	u.local.TotalTokens += text + audio
	u.local.InputTokens += text + audio
	u.local.InputTokenDetails.TextTokens += text
	u.local.InputTokenDetails.AudioTokens += audio
	return nil
}

func (u *realtimeSessionUsage) recordOutput(c *gin.Context, info *relaycommon.RelayInfo, event *dto.RealtimeEvent) (int, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	switch event.Type {
	case dto.RealtimeEventTypeSessionUpdated, dto.RealtimeEventTypeSessionCreated:
		if session := event.Session; session != nil {
			info.InputAudioFormat = common.GetStringIfEmpty(session.InputAudioFormat, info.InputAudioFormat)
			info.OutputAudioFormat = common.GetStringIfEmpty(session.OutputAudioFormat, info.OutputAudioFormat)
		}
		return 0, nil
	case dto.RealtimeEventTypeResponseDone:
		if event.Response == nil {
			return 0, fmt.Errorf("missing response in response.done")
		}
		pending := &u.local
		if event.Response.Usage != nil {
			u.reported = *event.Response.Usage
			pending = &u.reported
		} else {
			text, audio, err := service.CountTokenRealtime(info, *event, info.UpstreamModelName)
			if err != nil {
				return 0, fmt.Errorf("error counting text token: %w", err)
			}
			logger.LogInfo(c, common.LogText("type: %s, textToken: %d, audioToken: %d", event.Type, text, audio))
			info.IsFirstRequest = false
			u.local.TotalTokens += text + audio
			u.local.InputTokens += text + audio
			u.local.InputTokenDetails.TextTokens += text
			u.local.InputTokenDetails.AudioTokens += audio
		}
		quota, err := preConsumeUsage(c, info, pending, &u.total)
		if err != nil {
			return 0, fmt.Errorf("error consume usage: %w", err)
		}
		u.reported, u.local = dto.RealtimeUsage{}, dto.RealtimeUsage{}
		logger.LogInfo(c, common.LogText("realtime streaming sumUsage: %v", &u.total))
		return quota, nil
	default:
		text, audio, err := service.CountTokenRealtime(info, *event, info.UpstreamModelName)
		if err != nil {
			return 0, fmt.Errorf("error counting text token: %w", err)
		}
		logger.LogInfo(c, common.LogText("type: %s, textToken: %d, audioToken: %d", event.Type, text, audio))
		u.local.TotalTokens += text + audio
		u.local.OutputTokens += text + audio
		u.local.OutputTokenDetails.TextTokens += text
		u.local.OutputTokenDetails.AudioTokens += audio
		return 0, nil
	}
}

func preConsumeUsage(ctx *gin.Context, info *relaycommon.RelayInfo, usage *dto.RealtimeUsage, totalUsage *dto.RealtimeUsage) (int, error) {
	if usage == nil || totalUsage == nil {
		return 0, fmt.Errorf("invalid usage pointer")
	}

	totalUsage.TotalTokens += usage.TotalTokens
	totalUsage.InputTokens += usage.InputTokens
	totalUsage.OutputTokens += usage.OutputTokens
	totalUsage.InputTokenDetails.CachedTokens += usage.InputTokenDetails.CachedTokens
	totalUsage.InputTokenDetails.TextTokens += usage.InputTokenDetails.TextTokens
	totalUsage.InputTokenDetails.AudioTokens += usage.InputTokenDetails.AudioTokens
	totalUsage.OutputTokenDetails.TextTokens += usage.OutputTokenDetails.TextTokens
	totalUsage.OutputTokenDetails.AudioTokens += usage.OutputTokenDetails.AudioTokens
	// clear usage
	return service.PreWssConsumeQuota(ctx, info, usage)
}
