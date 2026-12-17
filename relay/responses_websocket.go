package relay

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/QuantumNous/new-api/common"
	appconstant "github.com/QuantumNous/new-api/constant"
	appdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	appmodel "github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	perfmetrics "github.com/QuantumNous/new-api/pkg/perf_metrics"
	"github.com/QuantumNous/new-api/pkg/wsmanager"
	relaychannel "github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relay/requestplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"
)

const responsesWSEventTypeResponseCreate = "response.create"
const responsesWSWriteTimeout = 30 * time.Second

const (
	responsesWSMaxActive  = 16
	responsesWSMaxStreams = 32
	responsesWSMaxQueued  = 128
)

var errResponsesWSInvalidStreamID = errors.New("stream_id must contain 1-256 ASCII letters, digits, underscores, hyphens, or periods")

// ResponsesWSRequestRunner executes the existing authentication and rate-limit
// middleware around one complete request, without a second HTTP connection.
type ResponsesWSRequestRunner func(*http.Request, string, func(*gin.Context) *types.NewAPIError) *types.NewAPIError

type responsesWSCreateEvent struct {
	Type       string            `json:"type"`
	EventID    string            `json:"event_id,omitempty"`
	ResponseID string            `json:"response_id,omitempty"`
	StreamID   common.RawMessage `json:"stream_id,omitempty"`
	Generate   common.RawMessage `json:"generate,omitempty"`
	Request    common.RawMessage `json:"response,omitempty"`
}

type responsesWSCreateRequest struct {
	Request          dto.OpenAIResponsesRequest
	Body             []byte
	rawStreamOptions common.RawMessage
	Generate         common.RawMessage
	StreamID         string
	EventID          string
}

type responsesWSErrorEvent struct {
	Type       string             `json:"type"`
	Status     int                `json:"status"`
	EventID    string             `json:"event_id,omitempty"`
	StreamID   string             `json:"stream_id,omitempty"`
	ResponseID string             `json:"response_id,omitempty"`
	Error      *types.OpenAIError `json:"error"`
}

type responsesWSMessage struct {
	kind        int
	body        []byte
	err         error
	event       *responsesWSUpstreamEvent // Flat deltas are decoded by the router.
	hasResponse bool                      // Set by the upstream router when response is an object.
	// Control replies preserve lane ordering without becoming usage events.
	control bool
}

// Embed the fields without promoting UnmarshalJSON over the WebSocket
// envelope. The worker resolves delta for both flat and nested events.
type responsesWSStreamFields dto.ResponsesStreamResponse

type responsesWSUpstreamEvent struct {
	responsesWSStreamFields
	StreamID string            `json:"stream_id"`
	RawDelta common.RawMessage `json:"delta"`
}

type responsesWSRouteEvent struct {
	responsesWSErrorEvent
	Response *struct {
		ID string `json:"id"`
	} `json:"response"`
}

// Even if a later duplicate is null, the router and worker must still validate
// the earlier response. Detect it without decoding its tool schemas here.
type responsesWSNestedResponse bool

func (seen *responsesWSNestedResponse) UnmarshalJSON(data []byte) error {
	if !bytes.Equal(data, []byte("null")) {
		*seen = true
	}
	return nil
}

func (frame *responsesWSMessage) decodeRoute(eventType string) (responsesWSRouteEvent, error) {
	if strings.HasPrefix(eventType, "response.") && strings.HasSuffix(eventType, ".delta") {
		var delta struct {
			responsesWSUpstreamEvent
			ResponseID string `json:"response_id"`
			// Validate the same envelope fields as the ordinary router.
			Status      int                       `json:"status"`
			EventID     string                    `json:"event_id"`
			Error       *types.OpenAIError        `json:"error"`
			HasResponse responsesWSNestedResponse `json:"response"`
		}
		if err := common.Unmarshal(frame.body, &delta); err == nil && delta.Type == eventType && !delta.HasResponse {
			frame.event = &delta.responsesWSUpstreamEvent
			var route responsesWSRouteEvent
			route.Type = delta.Type
			route.StreamID = delta.StreamID
			route.ResponseID = delta.ResponseID
			return route, nil
		}
	}
	// A malformed payload can still have a valid route. Leave its error to the worker.
	var route responsesWSRouteEvent
	err := common.Unmarshal(frame.body, &route)
	return route, err
}

// A full response can echo large tool schemas. Decode the fields used for
// routing and accounting and retain the full DTO's timestamp validation.
// Plugins and the client receive the frame itself.
type responsesWSResponseEvent struct {
	Type        string               `json:"type"`
	StreamID    string               `json:"stream_id"`
	Code        string               `json:"code"`
	Message     string               `json:"message"`
	Delta       common.RawMessage    `json:"delta"`
	Item        *dto.ResponsesOutput `json:"item"`
	OutputIndex *int                 `json:"output_index"`
	Response    *struct {
		ID                string                 `json:"id"`
		CreatedAt         dto.IntValue           `json:"created_at"`
		Model             string                 `json:"model"`
		Status            common.RawMessage      `json:"status"`
		Error             any                    `json:"error"`
		IncompleteDetails *dto.IncompleteDetails `json:"incomplete_details"`
		Output            []dto.ResponsesOutput  `json:"output"`
		Usage             *dto.Usage             `json:"usage"`
		// The accumulator's DTO shares the allocation of these wire fields.
		decoded dto.OpenAIResponsesResponse
	} `json:"response"`
}

func (wire *responsesWSResponseEvent) upstreamEvent() *responsesWSUpstreamEvent {
	var response *dto.OpenAIResponsesResponse
	if fields := wire.Response; fields != nil {
		response = &fields.decoded
		*response = dto.OpenAIResponsesResponse{
			ID:                fields.ID,
			CreatedAt:         fields.CreatedAt,
			Model:             fields.Model,
			Status:            fields.Status,
			Error:             fields.Error,
			IncompleteDetails: fields.IncompleteDetails,
			Output:            fields.Output,
			Usage:             fields.Usage,
		}
	}
	return &responsesWSUpstreamEvent{
		StreamID: wire.StreamID,
		RawDelta: wire.Delta,
		responsesWSStreamFields: responsesWSStreamFields{
			Type:        wire.Type,
			Response:    response,
			Code:        wire.Code,
			Message:     wire.Message,
			Item:        wire.Item,
			OutputIndex: wire.OutputIndex,
		},
	}
}

// responsesWSControl is a client control event (response.cancel) whose
// envelope the read loop already parsed.
type responsesWSControl struct {
	body              []byte
	eventID, streamID string
}

// This routing record is shared with the bounded history after the worker exits.
// It must not retain the request or its billing state.
type responsesWSResponse struct {
	responseID string
	streamID   string
	completed  bool
	// The next client-visible sequence is guarded by clientWriteMu.
	nextSequence uint64
}

type responsesWSControlReply struct {
	kind int
	body []byte
	// For a local rejection, body holds the original steer input until the
	// worker publishes the terminal the client actually receives.
	localSteer bool
}

// Only the request worker reads or changes billing state. Socket readers pass
// bounded messages to it; cancellation never performs an independent refund.
type responsesWSCallState struct {
	*responsesWSResponse
	inbox    chan responsesWSMessage
	controls chan responsesWSControl
	done     chan struct{}
	terminal *responsesWSMessage
	// A nonzero closeCode ends the connection after this request.
	closeCode             int
	closeReason           string
	upstreamRejected      bool
	rejectionHeaders      common.RawMessage
	rejectionErrorHeaders common.RawMessage
	previousResponseID    string
	// Routing metadata is protected by the session's stateMu. Billing remains
	// exclusively owned by this request's worker.
	sentControl   []byte
	cancelPending bool
	submitted     bool
	upstreamDone  bool
	// Late control replies follow settlement and the terminal, before done.
	controlReplies []responsesWSControlReply
	create         responsesWSCreateRequest
	channelMeta    relaycommon.ChannelMeta
	inputPlugins   *requestplugin.SocketInput
	inputSteps     []relaycommon.RequestPluginStep
	inputRecord    []relaycommon.RequestPluginRecord
	// Automatic continuations prepare a separate request before the steer is
	// sent, but own no generation until their response.created arrives.
	automatic           bool
	parentID            string
	parentDone          <-chan struct{}
	ready               chan *types.NewAPIError
	preparationReported bool
	updates             chan responsesWSSteerUpdate
	abort               chan struct{}
	abortOnce           sync.Once
	started             bool
	reserveMultiplier   float64
}

// The queue retains only the frame charged to queuedBytes. Decoding escaped
// envelope strings can allocate storage outside that frame.
type responsesWSPendingRequest struct {
	body  []byte
	index int
}

type responsesWSStream struct {
	current      *responsesWSCallState
	queue        []responsesWSPendingRequest
	lastResponse *responsesWSResponse
	steering     *responsesWSSteering
}

type responsesWSSession struct {
	ctx            context.Context
	cancel         context.CancelFunc
	client         *websocket.Conn
	runner         ResponsesWSRequestRunner
	request        *http.Request
	requestID      string
	nextEventIndex int
	workers        sync.WaitGroup
	closeOnce      sync.Once

	pingInterval       time.Duration
	clientPing         *wsmanager.KeepAlive
	targetPing         *wsmanager.KeepAlive
	clientWriteMu      sync.Mutex
	targetWriteMu      sync.Mutex
	connectionMu       sync.Mutex
	target             *websocket.Conn
	unregister         func()
	stateMu            sync.Mutex
	steerMu            sync.Mutex
	streams            map[string]*responsesWSStream
	namedStreams       int
	active             int
	queued             int
	queuedBytes        int64
	maxQueuedBytes     int64
	changed            chan struct{}
	connected          bool
	closing            bool
	upstreamErr        error
	lang               string
	steerCount         int
	steerBytes         int64
	completedResponses map[string]*responsesWSResponse
	completedOrder     []string
	interrupts         map[string]*responsesWSInterrupt
	interruptBytes     int64
	// Deferred replies across all lanes, including in-flight writes, use stateMu.
	controlReplyCount int
	controlReplyBytes int64

	// clientWriteBudget is guarded by clientWriteMu.
	clientWriteBudget helper.StreamWriteBudget

	// The first worker publishes these immutable connection bindings before
	// connected becomes true and other request workers can start.
	lockedChannelID int
	lockedGroup     string
	lockedKey       string
	lockedKeyIndex  int
	lockedContext   map[appconstant.ContextKey]any
	lockedRoute     dto.AdvancedCustomRoute
	lockedURL       string
}

func ResponsesWebSocketHelper(c *gin.Context, client *websocket.Conn, runner ResponsesWSRequestRunner) *types.NewAPIError {
	ctx, cancel := context.WithCancel(c.Request.Context())
	s := &responsesWSSession{ctx: ctx, cancel: cancel, client: client, runner: runner,
		request: c.Request.Clone(ctx), requestID: c.GetString(common.RequestIdKey),
		streams: make(map[string]*responsesWSStream), changed: make(chan struct{}), lang: i18n.StatedLang(c)}
	if s.requestID == "" {
		s.requestID = common.NewRequestId()
	}
	maxMB := appconstant.MaxRequestBodyMB
	if maxMB <= 0 {
		maxMB = 128
	}
	client.SetReadLimit(int64(maxMB) << 20)
	s.pingInterval = helper.PingInterval(c)
	s.clientPing = wsmanager.StartKeepAlive(ctx, client, s.pingInterval)
	s.maxQueuedBytes = int64(maxMB) << 20
	stopOnCancel := context.AfterFunc(c.Request.Context(), func() {
		s.shutdown(websocket.CloseGoingAway, "")
	})
	defer func() {
		stopOnCancel()
		// Unless an earlier shutdown ended the read, the client closed or left.
		// Gorilla already answered a client close frame, so this tells the upstream.
		s.shutdown(websocket.CloseNormalClosure, "")
		s.workers.Wait()
		s.clientPing.Stop()
		s.targetPing.Stop()
	}()

	for {
		_, message, err := client.ReadMessage()
		if err != nil {
			return nil
		}
		s.clientPing.Activity()
		envelope, streamID, err := parseResponsesWSEnvelope(message)
		eventType := envelope.Type
		if err != nil {
			apiErr := newResponsesWSInvalidRequestError(err)
			if errors.Is(err, errResponsesWSInvalidStreamID) {
				apiErr = types.WithOpenAIError(types.OpenAIError{Type: "invalid_request_error", Code: "invalid_stream_id", Param: "stream_id", Message: i18n.Translate(s.lang, i18n.MsgResponsesWSInvalidStreamID)}, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
			}
			s.sendControlError(envelope.EventID, streamID, envelope.ResponseID, apiErr)
			continue
		}
		if eventType != responsesWSEventTypeResponseCreate {
			if eventType == "response.interrupt" {
				lane, apiErr := s.submitInterrupt(message, envelope, streamID)
				if apiErr != nil {
					s.sendControlError(envelope.EventID, lane, envelope.ResponseID, apiErr)
				}
				continue
			}
			if eventType == "response.steer" {
				if apiErr := s.submitSteer(message); apiErr != nil {
					s.sendSteerError(message, apiErr)
				}
				continue
			}
			// Controls are owned by the active request too. In particular a cancel
			// arriving during authentication must not precede its upstream create.
			state := s.controlOwner(streamID, envelope.ResponseID)
			if eventType != "response.cancel" || state == nil {
				s.sendError(envelope.EventID, streamID, newResponsesWSInvalidRequestError(fmt.Errorf("unsupported websocket event %q", eventType)))
				continue
			}
			s.stateMu.Lock()
			pending := state.cancelPending || s.interrupts[state.responseID] != nil
			if !pending {
				state.cancelPending = true
			}
			s.stateMu.Unlock()
			if pending {
				s.sendError(envelope.EventID, streamID, newResponsesWSInvalidRequestError(errors.New(i18n.Translate(s.lang, i18n.MsgResponsesWSControlPending))))
				continue
			}
			select {
			case state.controls <- responsesWSControl{body: message, eventID: envelope.EventID, streamID: state.streamID}:
				continue
			case <-state.done:
			case <-s.ctx.Done():
				return nil
			default:
				s.sendError(envelope.EventID, streamID, newResponsesWSInvalidRequestError(errors.New(i18n.Translate(s.lang, i18n.MsgResponsesWSControlPending))))
			}
			s.stateMu.Lock()
			state.cancelPending = false
			s.stateMu.Unlock()
			continue
		}
		s.resumeSteeringCreate(streamID, message)
		if apiErr := s.enqueue(streamID, message, envelope); apiErr != nil {
			s.sendError(envelope.EventID, streamID, apiErr)
		}
		if s.ctx.Err() != nil {
			return nil
		}
	}
}

func (s *responsesWSSession) runRequest(state *responsesWSCallState, pending responsesWSPendingRequest, envelope *responsesWSCreateEvent) {
	var eventID string
	streamID := state.streamID
	var apiErr *types.NewAPIError
	var upstreamURLs []string
	defer func() {
		if recovered := recover(); recovered != nil {
			apiErr = types.NewError(fmt.Errorf("responses websocket request panic: %v", recovered), types.ErrorCodeBadResponse, types.ErrOptionWithSkipRetry())
			state.closeCode = websocket.CloseInternalServerErr
		}
		// Finish settlement and middleware before publishing the terminal. Keep
		// this lane occupied until terminal and control writes finish, without
		// holding stateMu across network I/O or blocking admission on other lanes.
		if state.automatic && !state.preparationReported {
			state.ready <- apiErr
		}
		outgoing := state.terminal
		if apiErr != nil && (!state.automatic || state.started) {
			if body, err := buildResponsesWSErrorPayload(eventID, streamID, apiErr, upstreamURLs...); err == nil {
				// Restore only retry metadata after the normal error sanitization.
				if len(state.rejectionHeaders) > 0 || len(state.rejectionErrorHeaders) > 0 {
					var payload struct {
						responsesWSErrorEvent
						Headers common.RawMessage `json:"headers,omitempty"`
						Error   struct {
							types.OpenAIError
							Headers common.RawMessage `json:"headers,omitempty"`
						} `json:"error"`
					}
					if common.Unmarshal(body, &payload) == nil {
						payload.Headers = state.rejectionHeaders
						payload.Error.Headers = state.rejectionErrorHeaders
						if encoded, err := common.Marshal(payload); err == nil {
							body = encoded
						}
					}
				}
				outgoing = &responsesWSMessage{kind: websocket.TextMessage, body: body}
			}
		}
		var terminalType string
		if outgoing != nil {
			terminalType = gjson.GetBytes(outgoing.body, "type").Str
			if err := s.writeClient(state.responsesWSResponse, *outgoing); err != nil {
				state.closeCode = websocket.CloseInternalServerErr
			}
		}
		if state.closeCode != 0 {
			s.shutdown(state.closeCode, state.closeReason)
		}
		s.stateMu.Lock()
		// A reply plugin or the request middleware can replace an upstream
		// completion with an error before the terminal reaches the client.
		state.completed = state.completed && (terminalType == "response.completed" || terminalType == "response.done")
		for len(state.controlReplies) > 0 {
			reply := state.controlReplies[0]
			state.controlReplies[0] = responsesWSControlReply{}
			state.controlReplies = state.controlReplies[1:]
			if s.ctx.Err() == nil {
				s.stateMu.Unlock()
				if err := s.writeControlReply(state.responsesWSResponse, reply); err != nil {
					s.shutdown(websocket.CloseInternalServerErr, "")
				}
				s.stateMu.Lock()
			}
			// Keep the in-flight reply in the budget until its write finishes.
			s.controlReplyCount--
			s.controlReplyBytes -= int64(len(reply.body))
		}
		state.controlReplies = nil
		// Queue draining and lane release are atomic to the upstream reader.
		stream := s.streams[state.streamID]
		if state.responseID != "" && state.started {
			stream.lastResponse = state.responsesWSResponse
			if s.completedResponses == nil {
				s.completedResponses = make(map[string]*responsesWSResponse)
			}
			if _, completed := s.completedResponses[state.responseID]; !completed {
				s.completedResponses[state.responseID] = state.responsesWSResponse
				s.completedOrder = append(s.completedOrder, state.responseID)
				if len(s.completedOrder) > responsesWSMaxQueued {
					delete(s.completedResponses, s.completedOrder[0])
					s.completedOrder = s.completedOrder[1:]
				}
			}
		}
		if stream.current == state {
			stream.current = nil
			s.active--
			if pending := stream.steering; pending != nil && pending.reservation != nil && pending.reservation != state {
				stream.current = pending.reservation
				s.active++
			}
		}
		if pending := stream.steering; pending != nil && pending.reservation == state {
			pending.reservation = nil
		}
		close(state.done)
		s.scheduleLocked(-1, nil)
		s.stateMu.Unlock()
	}()
	if s.ctx.Err() != nil {
		return
	}
	if envelope == nil {
		parsed, _, err := parseResponsesWSEnvelope(pending.body)
		if err != nil {
			eventID = parsed.EventID
			apiErr = newResponsesWSInvalidRequestError(err)
			return
		}
		envelope = &parsed
	}
	eventID = envelope.EventID
	create, parseErr := normalizeResponsesWSCreateEvent(pending.body, *envelope, streamID)
	// The deferred error reply only needs the owned ID from here on.
	eventID = create.EventID
	request := s.request.Clone(s.ctx)
	request.Body = io.NopCloser(bytes.NewReader(pending.body))
	request.ContentLength = int64(len(pending.body))
	request.Header.Set("Content-Type", "application/json")
	requestID := fmt.Sprintf("%s-ws-%d", s.requestID, pending.index)
	apiErr = s.runner(request, requestID, func(c *gin.Context) *types.NewAPIError {
		if parseErr != nil {
			return newResponsesWSInvalidRequestError(parseErr)
		}
		c.Request.Body = io.NopCloser(bytes.NewReader(create.Body))
		c.Request.ContentLength = int64(len(create.Body))
		callErr := s.runCall(c, state, create)
		if state.automatic && !state.started {
			// A speculative reservation is not a successful model request.
			c.Status(http.StatusBadRequest)
		}
		upstreamURLs = common.UpstreamAddresses(c)
		return callErr
	})
	if apiErr != nil && !state.automatic && !state.upstreamRejected && (apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden) {
		state.closeCode = websocket.ClosePolicyViolation
	}
}

func (s *responsesWSSession) runCall(c *gin.Context, state *responsesWSCallState, create responsesWSCreateRequest) (apiErr *types.NewAPIError) {
	policy := service.RequestPolicy(c)
	modelName := create.Request.Model
	started := time.Now()
	var info *relaycommon.RelayInfo
	var accumulator *service.ResponsesUsageAccumulator
	billingPrepared := false
	var ingressSteps []relaycommon.RequestPluginStep
	var ingressRecord []relaycommon.RequestPluginRecord
	// stopErr is the error the client gets for a response a request plugin
	// stopped while checking its text.
	var stopErr *types.NewAPIError
	defer func() {
		if recovered := recover(); recovered != nil {
			apiErr = types.NewError(fmt.Errorf("responses websocket call panic: %v", recovered), types.ErrorCodeBadResponse, types.ErrOptionWithSkipRetry())
			state.closeCode = websocket.CloseInternalServerErr
		}
		if info == nil && modelName != "" {
			info = &relaycommon.RelayInfo{OriginModelName: modelName, UsingGroup: common.GetContextKeyString(c, appconstant.ContextKeyUsingGroup), StartTime: started}
			info.SetRequestPluginIngress(ingressSteps, ingressRecord)
		}
		if state.automatic && !state.started && accumulator != nil {
			s.stateMu.Lock()
			committed := state.responseID != ""
			s.stateMu.Unlock()
			if committed {
				// A disconnect can win the inbox select after the reader commits
				// response.created. The reservation already owns that generation.
				state.started = true
				accumulator.Observe(&dto.ResponsesStreamResponse{Type: "response.created"}, nil)
				info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, s.ctx.Err())
				ConsumeResponsesQuota(c, info, accumulator.Finish())
			}
		}
		if state.automatic && !state.started {
			if info != nil && info.Billing != nil {
				if billing, ok := info.Billing.(*service.BillingSession); ok {
					if err := billing.RefundAndWait(c); err != nil {
						apiErr = types.NewError(err, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
						state.closeCode = websocket.CloseInternalServerErr
					}
				}
			}
			return
		}
		perfmetrics.RecordRelayResult(c.Request.Context(), info, apiErr)
		// Settlement already marks the request policy successful, and nothing
		// reads a termination decision after this point on the WebSocket path,
		// so neither policy record belongs here.
		if info != nil && billingPrepared {
			apiErr = RefundFailedRequestBilling(c, info, apiErr)
			if apiErr != nil {
				// A queued request must see the released reservation when its
				// authentication and quota checks run after this lane finishes.
				if billing, ok := info.Billing.(*service.BillingSession); ok {
					if err := billing.RefundAndWait(c); err != nil {
						state.closeCode = websocket.CloseInternalServerErr
					}
				}
			}
		}
		// The request plugins' report hooks get the response once it settled.
		requestplugin.Report(c, types.RelayFormatOpenAIResponses, info, ingressRecord, cmp.Or(apiErr, stopErr))
	}()
	if s.ctx.Err() != nil {
		return types.NewError(s.ctx.Err(), types.ErrorCodeBadResponse, types.ErrOptionWithSkipRetry())
	}
	if modelName == "" {
		return newResponsesWSInvalidRequestError(errors.New("model is required"))
	}
	common.SetContextKey(c, appconstant.ContextKeyOriginalModel, modelName)
	common.SetContextKey(c, appconstant.ContextKeyRequestStartTime, time.Now())
	// As on HTTP, the request plugins' ingress reads the create before the
	// model access and channel checks; a changed body is decoded again.
	if state.automatic {
		requestplugin.ResumeSocket(c, state.inputPlugins)
		ingressSteps, ingressRecord = state.inputSteps, state.inputRecord
	} else {
		changed, steps, record, ingressErr := requestplugin.SocketIngress(c, types.RelayFormatOpenAIResponses)
		ingressSteps, ingressRecord = steps, record
		if ingressErr != nil {
			ingress := &relaycommon.RelayInfo{}
			ingress.SetRequestPluginIngress(ingressSteps, ingressRecord)
			service.RecordRelayErrorLog(c, 0, ingressErr, ingress)
			return ingressErr
		}
		if changed {
			if apiErr = reloadResponsesWSCreate(c, &create); apiErr != nil {
				return apiErr
			}
		}
	}
	if apiErr = checkResponsesWSModelAccess(c, modelName); apiErr != nil {
		return apiErr
	}
	service.GetChannelConstraints(c).AddFilter(appdto.ChannelFilter{Kind: appdto.FilterRequestPath, RequestPath: c.Request.URL.Path})
	billingCreate := create
	if !state.automatic {
		s.stateMu.Lock()
		pending := s.streams[state.streamID].steering
		if pending != nil && pending.waitingForInput && pending.parentID != create.Request.PreviousResponseID {
			s.stateMu.Unlock()
			return newResponsesWSInvalidRequestError(errors.New(i18n.Translate(s.lang, i18n.MsgResponsesWSSteerContinuationRequired)))
		}
		if pending != nil && pending.parentID == create.Request.PreviousResponseID && pending.waitingForInput {
			billingCreate, apiErr = responsesWSContinuationRequest(create, pending.input(), true)
		}
		s.stateMu.Unlock()
		if apiErr != nil {
			return apiErr
		}
	}

	if s.lockedChannelID != 0 {
		if apiErr = s.restoreConnectionContext(c, modelName); apiErr != nil {
			return apiErr
		}
		info = relaycommon.GenRelayInfoResponses(c, &billingCreate.Request)
		info.BillingRequestInput = &billingexpr.RequestInput{Body: billingCreate.Body}
		info.IsStream = true
		info.SetRequestPluginIngress(ingressSteps, ingressRecord)
		common.SetContextKey(c, appconstant.ContextKeyIsStream, true)
		if state.automatic {
			// A steer creates a new generation, independent of its parent's warmup.
			if apiErr = PrepareRequestBilling(c, info); apiErr != nil {
				return apiErr
			}
			billingPrepared = true
			meta := state.channelMeta
			info.ChannelMeta = &meta
			adaptor := GetAdaptor(info.ApiType)
			adaptor.Init(info)
		} else {
			info.ResponsesBilling = &relaycommon.ResponsesBilling{}
			var payload []byte
			payload, apiErr = buildResponsesWSCreatePayload(c, info, &create)
			if apiErr != nil {
				recordResponsesWSPluginError(c, info, apiErr)
				return apiErr
			}
			billingPrepared = true
			// The same route template can resolve to a different endpoint after
			// model mapping and suffix normalization. Check before any frame is
			// sent on the connection established by the first request.
			adaptor := GetAdaptor(info.ApiType)
			adaptor.Init(info)
			requestURL, err := relaychannel.GetWebSocketRequestURL(adaptor, info)
			if err != nil {
				return types.NewError(err, types.ErrorCodeDoRequestFailed, types.ErrOptionWithSkipRetry())
			}
			if requestURL != s.lockedURL {
				return types.NewErrorWithStatusCode(errors.New("upstream route changed; reconnect required"), types.ErrorCodeAccessDenied, http.StatusForbidden, types.ErrOptionWithSkipRetry())
			}
			s.rememberResponsesRequest(c, state, create, info)
			if err := s.writeCreate(state, payload); err != nil {
				state.closeCode = websocket.CloseInternalServerErr
				return types.NewError(err, types.ErrorCodeBadResponse, types.ErrOptionWithSkipRetry())
			}
		}
	} else {
		retry := &service.RetryParam{Ctx: c, TokenGroup: common.GetContextKeyString(c, appconstant.ContextKeyUsingGroup), ModelName: modelName, RequestPath: c.Request.URL.Path, Retry: common.GetPointer(0)}
		for ; retry.GetRetry() <= common.RetryTimes; retry.IncreaseRetry() {
			var channel *appmodel.Channel
			channel, apiErr = selectResponsesWSChannel(c, modelName, retry)
			if apiErr != nil {
				return apiErr
			}
			service.AppendUsedChannel(c, channel.Id)
			if info == nil {
				info = relaycommon.GenRelayInfoResponses(c, &billingCreate.Request)
				info.BillingRequestInput = &billingexpr.RequestInput{Body: billingCreate.Body}
				info.IsStream = true
				info.SetRequestPluginIngress(ingressSteps, ingressRecord)
				common.SetContextKey(c, appconstant.ContextKeyIsStream, true)
				info.ResponsesBilling = &relaycommon.ResponsesBilling{}
			} else {
				info.PriceData.GroupRatioInfo = helper.HandleGroupRatio(c, info)
			}
			info.RetryIndex = retry.GetRetry()
			policy.BeginAttempt(channel, info.UsingGroup)
			var payload []byte
			payload, apiErr = buildResponsesWSCreatePayload(c, info, &create)
			if apiErr != nil {
				recordResponsesWSPluginError(c, info, apiErr)
				return apiErr
			}
			billingPrepared = true
			adaptor := GetAdaptor(info.ApiType)
			adaptor.Init(info)
			target, dialErr := relaychannel.DoWssRequest(adaptor, c, info, nil)
			if dialErr != nil {
				apiErr = service.NormalizeViolationFeeError(types.NewError(dialErr, types.ErrorCodeDoRequestFailed))
				service.ResetStatusCode(apiErr, c.GetString("status_code_mapping"))
				info.LastError = apiErr
				decision := service.DecideRelayRetry(c, apiErr, common.RetryTimes-retry.GetRetry())
				service.RecordPolicyFailure(c, channel.Id, apiErr, decision)
				service.ProcessChannelError(c, *types.NewChannelError(channel.Id, channel.Type, channel.Name, channel.ChannelInfo.IsMultiKey, info.ApiKey, channel.GetAutoBan()), apiErr, info)
				if decision.Action == "retry" {
					continue
				}
				return apiErr
			}
			if !s.setTarget(target) {
				return types.NewError(context.Canceled, types.ErrorCodeBadResponse, types.ErrOptionWithSkipRetry())
			}
			// Use the handshake's adaptor after it has prepared the channel key.
			// Resolving its target again does not repeat preparation or signing.
			requestURL, err := relaychannel.GetWebSocketRequestURL(adaptor, info)
			if err != nil {
				state.closeCode = websocket.CloseInternalServerErr
				return types.NewError(err, types.ErrorCodeDoRequestFailed, types.ErrOptionWithSkipRetry())
			}
			s.rememberResponsesRequest(c, state, create, info)
			if err := s.writeCreate(state, payload); err != nil {
				state.closeCode = websocket.CloseInternalServerErr
				return types.NewError(err, types.ErrorCodeBadResponse, types.ErrOptionWithSkipRetry())
			}
			s.lockedChannelID, s.lockedGroup = channel.Id, info.UsingGroup
			s.lockedKey, s.lockedKeyIndex = info.ApiKey, info.ChannelMultiKeyIndex
			s.lockedURL = requestURL
			s.lockedRoute, _ = connectionOtherSettings(c, channel).AdvancedCustom.MatchPathForModel(c.Request.URL.Path, modelName)
			s.lockedContext = make(map[appconstant.ContextKey]any)
			for _, key := range []appconstant.ContextKey{
				appconstant.ContextKeyChannelId, appconstant.ContextKeyChannelName, appconstant.ContextKeyChannelType,
				appconstant.ContextKeyChannelCreateTime, appconstant.ContextKeyChannelSetting, appconstant.ContextKeyChannelOtherSetting,
				appconstant.ContextKeyChannelParamOverride, appconstant.ContextKeyChannelHeaderOverride, appconstant.ContextKeyChannelOrganization,
				appconstant.ContextKeyChannelAutoBan, appconstant.ContextKeyChannelModelMapping, appconstant.ContextKeyChannelStatusCodeMapping,
				appconstant.ContextKeyChannelIsMultiKey, appconstant.ContextKeyChannelMultiKeyIndex, appconstant.ContextKeyChannelKey, appconstant.ContextKeyChannelBaseUrl,
				appconstant.ContextKeyUpstreamRequestOrigin, appconstant.ContextKeyProviderPlugin,
			} {
				if value, ok := c.Get(string(key)); ok {
					s.lockedContext[key] = value
				}
			}
			s.registerChannelClose(channel.Id)
			s.stateMu.Lock()
			s.connected = true
			s.startTargetReader(target)
			s.scheduleLocked(-1, nil)
			s.stateMu.Unlock()
			apiErr = nil
			break
		}
		if apiErr != nil {
			return apiErr
		}
	}

	// The request plugins' reply check reads the text of the response before
	// the client gets it; without a reply or report instance the events go
	// out untouched.
	socket := requestplugin.ResponsesSocket(c, info, func(message []byte) {
		if err := s.writeClient(state.responsesWSResponse, responsesWSMessage{kind: websocket.TextMessage, body: message}); err != nil {
			s.shutdown(websocket.CloseInternalServerErr, "")
		}
	})
	// terminalOf is the event that ends the response for the client: the
	// reply check reads the rest of the text first, and a response it
	// stopped ends with the error instead.
	var responseID string
	terminalOf := func(incoming responsesWSMessage) *responsesWSMessage {
		if socket != nil && stopErr == nil && incoming.kind == websocket.TextMessage {
			if body := socket.Terminal(incoming.body); body != nil {
				incoming.body = body
			}
			stopErr = socket.Stopped()
		}
		if stopErr == nil {
			return &incoming
		}
		openAIErr := stopErr.ToOpenAIError(common.UpstreamAddresses(c)...)
		body, _ := common.Marshal(&responsesWSErrorEvent{Type: "error", Status: stopErr.StatusCode, EventID: create.EventID, StreamID: create.StreamID, ResponseID: responseID, Error: &openAIErr})
		return &responsesWSMessage{kind: websocket.TextMessage, body: body}
	}
	// finishSocket ends the reply check of a response that ended without
	// its terminal event.
	finishSocket := func() {
		if socket != nil && stopErr == nil {
			socket.Finish()
			stopErr = socket.Stopped()
		}
	}

	accumulator = service.NewResponsesUsageAccumulator(info)
	info.StreamStatus = relaycommon.NewStreamStatus()
	info.StreamStatus.RequireTerminal()
	common.SetContextKey(c, appconstant.ContextKeyResponseStreamStatus, info.StreamStatus)
	if state.automatic {
		state.preparationReported = true
		state.ready <- nil
	}
	timeout := time.Duration(appconstant.StreamingTimeout) * time.Second
	if timeout <= 0 {
		timeout = 300 * time.Second
	}
	idle := time.NewTimer(timeout)
	defer idle.Stop()
	accepted := false
	var pendingControl []byte
	var sentControl []byte
	// cancelled is set once the response.cancel of a stop went upstream.
	cancelled := false
	for {
		var incoming responsesWSMessage
		select {
		case incoming = <-state.inbox:
		case <-state.abort:
			return nil
		case update := <-state.updates:
			updateErr := s.updateResponsesWSSteerReservation(c, info, state, update.create)
			if updateErr == nil {
				info.RequestPluginSteps = append(info.RequestPluginSteps, update.steps...)
				info.RequestPluginRecord = append(info.RequestPluginRecord, update.record...)
			}
			update.reply <- updateErr
			continue
		case control := <-state.controls:
			if stopErr != nil {
				// The response is already ending.
				continue
			}
			if pendingControl != nil || sentControl != nil {
				s.sendError(control.eventID, control.streamID, newResponsesWSInvalidRequestError(errors.New(i18n.Translate(s.lang, i18n.MsgResponsesWSControlPending))))
				continue
			}
			if !accepted {
				pendingControl = control.body
				continue
			}
			if err := s.writeControl(state, control.body); err != nil {
				s.shutdown(websocket.CloseInternalServerErr, "")
			}
			sentControl = control.body
			continue
		case <-idle.C:
			if state.automatic && !state.started {
				state.closeCode, state.closeReason = websocket.CloseInternalServerErr, "upstream continuation timed out"
				return nil
			}
			finishSocket()
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonTimeout, context.DeadlineExceeded)
			state.closeCode, state.closeReason = websocket.CloseInternalServerErr, "upstream response timed out"
			ConsumeResponsesQuota(c, info, accumulator.Finish())
			return nil
		case <-s.ctx.Done():
			select {
			case incoming = <-state.inbox:
			default:
				if state.automatic && !state.started {
					return nil
				}
				s.stateMu.Lock()
				upstreamErr := s.upstreamErr
				s.stateMu.Unlock()
				if upstreamErr != nil {
					info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonScannerErr, upstreamErr)
				} else {
					info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, s.ctx.Err())
				}
				ConsumeResponsesQuota(c, info, accumulator.Finish())
				return nil
			}
		}
		idle.Reset(timeout)
		if incoming.err != nil {
			if state.automatic && !state.started {
				return nil
			}
			finishSocket()
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonScannerErr, incoming.err)
			// The reader closes the connection after every lane has consumed
			// its preceding frames and finished settlement.
			ConsumeResponsesQuota(c, info, accumulator.Finish())
			return nil
		}
		if incoming.control {
			if err := s.writeClient(state.responsesWSResponse, incoming); err != nil {
				s.shutdown(websocket.CloseInternalServerErr, "")
			}
			continue
		}
		info.SetFirstResponseTime()
		event := incoming.event
		var decodeErr error
		if incoming.hasResponse {
			var wire responsesWSResponseEvent
			decodeErr = common.Unmarshal(incoming.body, &wire)
			// Keep the terminal type even when a payload field fails to decode.
			event = wire.upstreamEvent()
		} else if event == nil {
			event = &responsesWSUpstreamEvent{}
			decodeErr = common.Unmarshal(incoming.body, event)
		}
		streamResponse := (*dto.ResponsesStreamResponse)(&event.responsesWSStreamFields)
		if decodeErr == nil {
			decodeErr = streamResponse.DecodeEventDelta(incoming.body, event.RawDelta)
		}
		if decodeErr != nil {
			info.StreamStatus.RecordError("invalid upstream websocket event")
		} else {
			if event.Type != "error" && event.StreamID != "" && event.StreamID != create.StreamID {
				if err := s.writeClient(nil, incoming); err != nil {
					s.shutdown(websocket.CloseInternalServerErr, "")
				}
				continue
			}
			// A repeated terminal from the previous response must never finish
			// a subsequent request on this persistent connection.
			if event.Response != nil && event.Response.ID != "" && event.Response.ID == state.previousResponseID {
				continue
			}
			if event.Type == "error" {
				var rejection responsesWSErrorEvent
				_ = common.Unmarshal(incoming.body, &rejection)
				var metadata struct {
					StatusCode int               `json:"status_code"`
					Headers    common.RawMessage `json:"headers"`
					Error      struct {
						Headers common.RawMessage `json:"headers"`
					} `json:"error"`
				}
				_ = common.Unmarshal(incoming.body, &metadata)
				if rejection.Status == 0 {
					rejection.Status = metadata.StatusCode
				}
				if rejection.ResponseID != "" && rejection.ResponseID == state.previousResponseID {
					continue
				}
				terminal, ambiguous, controlError := responsesWSErrorEndsRequest(rejection, create.StreamID, responseID, sentControl)
				if !terminal {
					// Only a control error in this stream resolves its pending control.
					var response *responsesWSResponse
					if controlError {
						targetID := cmp.Or(rejection.ResponseID, gjson.GetBytes(sentControl, "response_id").Str, responseID)
						sentControl = nil
						s.stateMu.Lock()
						response = s.controlReplyResponseLocked(targetID, rejection.StreamID)
						state.sentControl = nil
						state.cancelPending = false
						s.stateMu.Unlock()
						incoming.control = true
					}
					if stopErr != nil {
						continue
					}
					if err := s.writeClient(response, incoming); err != nil {
						s.shutdown(websocket.CloseInternalServerErr, "")
					}
					continue
				}
				if accepted {
					if rejection.Error != nil {
						code := ""
						if rejection.Error.Code != nil {
							code = fmt.Sprint(rejection.Error.Code)
						}
						info.StreamStatus.MarkFailed(code, rejection.Error.Type, rejection.Status)
					}
					accumulator.Observe(streamResponse, incoming.body)
					info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonDone, nil)
					state.terminal = terminalOf(incoming)
					if ambiguous {
						state.closeCode = websocket.CloseInternalServerErr
					}
					ConsumeResponsesQuota(c, info, accumulator.Finish())
					return nil
				}
				if rejection.Error == nil {
					// An error frame without an error object still describes the
					// rejected request; keep the client-facing type stable.
					rejection.Error = &types.OpenAIError{Type: "invalid_request_error", Message: event.Message, Code: event.Code}
				}
				rejected := types.WithOpenAIError(*rejection.Error, rejection.Status, types.ErrOptionWithSkipRetry())
				if rejected.StatusCode < 400 || rejected.StatusCode > 599 {
					rejected.StatusCode = http.StatusBadRequest
				}
				state.upstreamRejected = true
				state.rejectionHeaders = metadata.Headers
				state.rejectionErrorHeaders = metadata.Error.Headers
				return rejected
			}
			if strings.HasPrefix(event.Type, "response.") {
				state.started = true
				if !accepted {
					// Like HTTP, bind the session only once upstream accepted the request.
					service.RecordChannelAffinity(c, s.lockedChannelID)
				}
				accepted = true
				if event.Response != nil && event.Response.ID != "" {
					responseID = event.Response.ID
				}
			}
			accumulator.Observe(streamResponse, incoming.body)
		}
		switch event.Type {
		case "response.completed", "response.done", "response.incomplete", "response.failed", "response.cancelled", "response.canceled":
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonDone, nil)
			state.terminal = terminalOf(incoming)
			ConsumeResponsesQuota(c, info, accumulator.Finish())
			return nil
		}
		if stopErr == nil {
			if socket != nil && incoming.kind == websocket.TextMessage {
				socket.Event(incoming.body)
				stopErr = socket.Stopped()
			} else if err := s.writeClient(state.responsesWSResponse, incoming); err != nil {
				s.shutdown(websocket.CloseInternalServerErr, "")
			}
		}
		if accepted && pendingControl != nil {
			if err := s.writeControl(state, pendingControl); err != nil {
				s.shutdown(websocket.CloseInternalServerErr, "")
			}
			sentControl = pendingControl
			pendingControl = nil
		}
		if stopErr != nil && !cancelled && sentControl == nil {
			// Settle from the upstream terminal after the reply check stops it,
			// using the same lane-owned control path as a client cancellation.
			cancelled = true
			cancel := map[string]string{"type": "response.cancel", "event_id": "evt_" + common.GetUUID()}
			if responseID != "" {
				cancel["response_id"] = responseID
			}
			if create.StreamID != "" {
				cancel["stream_id"] = create.StreamID
			}
			body, _ := common.Marshal(cancel)
			if err := s.writeControl(state, body); err != nil {
				s.shutdown(websocket.CloseInternalServerErr, "")
			}
			sentControl = body
		}
	}
}

// Both cancel and interrupt can reject the target response without ending it.
func isResponsesWSControlTargetError(upstreamErr *types.OpenAIError) bool {
	if upstreamErr == nil || upstreamErr.Type != "invalid_request_error" {
		return false
	}
	switch upstreamErr.Code {
	case "response_not_found", "response_not_active", "response_already_completed":
		return true
	}
	return false
}

// Each lane has one active generation, but a cancel can fail independently. Correlate
// available IDs first; uncorrelated control/server errors require a bounded
// connection close because continuing could leave the generation stuck forever.
func responsesWSErrorEndsRequest(event responsesWSErrorEvent, streamID, responseID string, control []byte) (terminal, ambiguous, controlError bool) {
	if len(control) > 0 {
		var pending struct {
			EventID    string `json:"event_id"`
			StreamID   string `json:"stream_id"`
			ResponseID string `json:"response_id"`
		}
		_ = common.Unmarshal(control, &pending)
		if pending.StreamID == "" {
			pending.StreamID = streamID
		}
		if event.EventID != "" && event.EventID == pending.EventID {
			return false, false, true
		}
		if event.ResponseID != "" && event.ResponseID == pending.ResponseID && event.ResponseID != responseID {
			return false, false, true
		}
		if (event.StreamID == "" || event.StreamID == pending.StreamID) && isResponsesWSControlTargetError(event.Error) {
			return false, false, true
		}
	}
	if event.StreamID != "" && event.StreamID != streamID || responseID != "" && event.ResponseID != "" && event.ResponseID != responseID {
		return false, false, false
	}
	return true, len(control) > 0 && event.ResponseID == "", false
}

func (s *responsesWSSession) restoreConnectionContext(c *gin.Context, model string) *types.NewAPIError {
	// The channel type is not rechecked: a locked channel keeps its type, and
	// the FilterResponsesWebSocket rules were applied when it was selected.
	channel, err := appmodel.CacheGetChannel(s.lockedChannelID)
	if err != nil || channel == nil || channel.Status != common.ChannelStatusEnabled || !channel.GetSetting().ResponsesWebSocketEnabled {
		return types.NewErrorWithStatusCode(errors.New("Responses WebSocket is disabled for this channel"), types.ErrorCode(appdto.FilterResponsesWebSocket), http.StatusForbidden, types.ErrOptionWithSkipRetry())
	}
	keyEnabled := channel.Key == s.lockedKey
	if channel.ChannelInfo.IsMultiKey {
		keys := channel.GetKeys()
		status := channel.ChannelInfo.MultiKeyStatusList[s.lockedKeyIndex]
		keyEnabled = s.lockedKeyIndex >= 0 && s.lockedKeyIndex < len(keys) && keys[s.lockedKeyIndex] == s.lockedKey && (status == 0 || status == common.ChannelStatusEnabled)
	}
	if !keyEnabled {
		return types.NewErrorWithStatusCode(errors.New("the upstream connection credential is no longer enabled"), types.ErrorCodeAccessDenied, http.StatusForbidden, types.ErrOptionWithSkipRetry())
	}
	// Changes that alter the physical upstream connection require a new
	// handshake. Request-level settings can be refreshed without rotating keys.
	if channel.GetBaseURL() != s.lockedContext[appconstant.ContextKeyChannelBaseUrl] ||
		!reflect.DeepEqual(channel.GetHeaderOverride(), s.lockedContext[appconstant.ContextKeyChannelHeaderOverride]) {
		return types.NewErrorWithStatusCode(errors.New("upstream connection settings changed; reconnect required"), types.ErrorCodeAccessDenied, http.StatusForbidden, types.ErrOptionWithSkipRetry())
	}
	if previous, ok := s.lockedContext[appconstant.ContextKeyChannelSetting].(dto.ChannelSettings); ok && previous.Proxy != channel.GetSetting().Proxy {
		return types.NewErrorWithStatusCode(errors.New("upstream proxy changed; reconnect required"), types.ErrorCodeAccessDenied, http.StatusForbidden, types.ErrOptionWithSkipRetry())
	}
	// An advanced custom connection was dialed through the route matched for
	// this model. Only the fields that shape the upstream handshake force a
	// reconnect: target path, protocol conversion and credential placement.
	// Other channel types match the zero route on both sides.
	if pinned, ok := s.lockedContext[appconstant.ContextKeyProviderPlugin]; ok {
		c.Set(string(appconstant.ContextKeyProviderPlugin), pinned)
	}
	otherSettings := connectionOtherSettings(c, channel)
	route, _ := otherSettings.AdvancedCustom.MatchPathForModel(c.Request.URL.Path, model)
	if strings.TrimSpace(route.UpstreamPath) != strings.TrimSpace(s.lockedRoute.UpstreamPath) ||
		route.IsNative() != s.lockedRoute.IsNative() ||
		!reflect.DeepEqual(route.Auth, s.lockedRoute.Auth) {
		return types.NewErrorWithStatusCode(errors.New("upstream route changed; reconnect required"), types.ErrorCodeAccessDenied, http.StatusForbidden, types.ErrOptionWithSkipRetry())
	}
	if pin, found, _ := service.GetChannelConstraints(c).ResolvedPin(); found {
		if pin.ChannelId != s.lockedChannelID {
			return types.NewErrorWithStatusCode(errors.New("channel pin changed; reconnect required"), types.ErrorCodeAccessDenied, http.StatusForbidden, types.ErrOptionWithSkipRetry())
		}
	} else {
		group := common.GetContextKeyString(c, appconstant.ContextKeyUsingGroup)
		if group == "auto" {
			if !slices.Contains(service.GetRequestAutoGroups(c, common.GetContextKeyString(c, appconstant.ContextKeyUserGroup)), s.lockedGroup) {
				return types.NewErrorWithStatusCode(errors.New("the connection group is no longer allowed"), types.ErrorCodeAccessDenied, http.StatusForbidden, types.ErrOptionWithSkipRetry())
			}
			group = s.lockedGroup
			common.SetContextKey(c, appconstant.ContextKeyAutoGroup, group)
		}
		if !appmodel.IsChannelEnabledForGroupModel(group, model, s.lockedChannelID) {
			return types.NewErrorWithStatusCode(errors.New("the connection channel is no longer allowed for this group and model"), types.ErrorCodeAccessDenied, http.StatusForbidden, types.ErrOptionWithSkipRetry())
		}
	}
	for key, value := range s.lockedContext {
		c.Set(string(key), value)
	}
	common.SetContextKey(c, appconstant.ContextKeyChannelSetting, channel.GetSetting())
	common.SetContextKey(c, appconstant.ContextKeyChannelOtherSetting, otherSettings)
	common.SetContextKey(c, appconstant.ContextKeyChannelParamOverride, channel.GetParamOverride())
	common.SetContextKey(c, appconstant.ContextKeyChannelModelMapping, channel.GetModelMapping())
	common.SetContextKey(c, appconstant.ContextKeyChannelStatusCodeMapping, channel.GetStatusCodeMapping())
	policy := service.RequestPolicy(c)
	policy.BeginAttempt(channel, s.lockedGroup)
	policy.AddEvent(service.PolicyEvent{ChannelID: channel.Id, Decision: service.PolicyDecision{Action: "select", Reason: "pinned_channel", Source: "channel_constraint"}})
	return nil
}

// connectionOtherSettings is the channel's other settings as its requests use
// them: a task plugin channel runs on the relay routes of the plugin pinned
// for the connection, with the channel's plugin config.
func connectionOtherSettings(c *gin.Context, channel *appmodel.Channel) dto.ChannelOtherSettings {
	otherSettings := channel.GetOtherSettings()
	pinned, _ := common.GetContextKey(c, appconstant.ContextKeyProviderPlugin)
	if plugin, ok := pinned.(jsplugin.PinnedPlugin); ok && channel.Type == appconstant.ChannelTypeTaskPlugin {
		otherSettings.AdvancedCustom = plugin.Plugin.Meta.ChannelRelayConfig(plugin.Plugin.ChannelConfigFor(otherSettings.PluginConfig), otherSettings.PluginRoutes)
	}
	return otherSettings
}

// reloadResponsesWSCreate decodes a create body the request plugins' ingress
// changed, with the checks the first decode applied.
func reloadResponsesWSCreate(c *gin.Context, create *responsesWSCreateRequest) *types.NewAPIError {
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return newResponsesWSInvalidRequestError(err)
	}
	body, err := storage.Bytes()
	if err == nil {
		err = create.decodeBody(body)
	}
	if err != nil {
		return newResponsesWSInvalidRequestError(err)
	}
	return nil
}

// recordResponsesWSPluginError writes the error log of a create a request
// plugin stopped; it shows what the plugins did.
func recordResponsesWSPluginError(c *gin.Context, info *relaycommon.RelayInfo, apiErr *types.NewAPIError) {
	switch apiErr.GetErrorCode() {
	case types.ErrorCodeRequestRejected, types.ErrorCodeRequestPluginFailed:
		service.RecordRelayErrorLog(c, info.ChannelId, apiErr, info)
	}
}

func buildResponsesWSCreatePayload(c *gin.Context, info *relaycommon.RelayInfo, create *responsesWSCreateRequest) ([]byte, *types.NewAPIError) {
	_, jsonData, storage, apiErr := prepareResponsesRequest(c, info, &create.Request, create.rawStreamOptions)
	if apiErr != nil {
		return nil, apiErr
	}
	if storage != nil {
		var err error
		jsonData, err = storage.Bytes()
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeReadRequestBodyFailed, types.ErrOptionWithSkipRetry())
		}
	}
	event, err := buildResponsesWSCreateEvent(jsonData, create.Generate, create.StreamID, storage != nil)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}
	if info.ResponsesBilling != nil {
		warmup := ojson.GetBytesNoCopy(event, "generate").Type == ojson.False ||
			responsesCachePrewarm(ojson.GetBytesNoCopy(event, "prompt_cache_options"))
		if apiErr := prepareResponsesAttemptBilling(c, info, warmup); apiErr != nil {
			return nil, apiErr
		}
	}
	return event, nil
}

// enqueue applies connection-wide backpressure without creating a goroutine or
// retaining an authenticated context for a waiting request.
func (s *responsesWSSession) enqueue(streamID string, body []byte, envelope responsesWSCreateEvent) *types.NewAPIError {
	for {
		s.stateMu.Lock()
		if s.closing || s.ctx.Err() != nil {
			s.stateMu.Unlock()
			return nil
		}
		stream := s.streams[streamID]
		if stream == nil && streamID != "" && s.namedStreams == responsesWSMaxStreams {
			s.stateMu.Unlock()
			return types.WithOpenAIError(types.OpenAIError{Type: "invalid_request_error", Code: "websocket_stream_limit_reached", Param: "stream_id", Message: i18n.Translate(s.lang, i18n.MsgResponsesWSStreamLimit)}, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
		}
		if s.queued < responsesWSMaxQueued && int64(len(body)) <= s.maxQueuedBytes-s.queuedBytes {
			if stream == nil {
				stream = &responsesWSStream{}
				s.streams[streamID] = stream
				if streamID != "" {
					s.namedStreams++
				}
			}
			pending := responsesWSPendingRequest{body: body, index: s.nextEventIndex}
			stream.queue = append(stream.queue, pending)
			s.nextEventIndex++
			s.queued++
			s.queuedBytes += int64(len(body))
			s.scheduleLocked(pending.index, &envelope)
			s.stateMu.Unlock()
			return nil
		}
		changed := s.changed
		s.stateMu.Unlock()
		select {
		case <-changed:
		case <-s.ctx.Done():
			return nil
		}
	}
}

// scheduleLocked starts the oldest runnable lane head. Only the first worker
// may establish a connection; once it publishes the binding, all lanes can run.
// Only a request started by its own enqueue can reuse the read loop's envelope.
func (s *responsesWSSession) scheduleLocked(incomingIndex int, incomingEnvelope *responsesWSCreateEvent) {
	for !s.closing && s.ctx.Err() == nil && s.active < responsesWSMaxActive && (s.connected || s.active == 0) {
		var next *responsesWSStream
		var streamID string
		for id, stream := range s.streams {
			if stream.current == nil && (stream.steering == nil || stream.steering.reservation == nil) && len(stream.queue) > 0 && (next == nil || stream.queue[0].index < next.queue[0].index) {
				next, streamID = stream, id
			}
		}
		if next == nil {
			return
		}
		pending := next.queue[0]
		next.queue[0] = responsesWSPendingRequest{}
		next.queue = next.queue[1:]
		s.queued--
		s.queuedBytes -= int64(len(pending.body))
		close(s.changed)
		s.changed = make(chan struct{})
		state := &responsesWSCallState{responsesWSResponse: &responsesWSResponse{streamID: streamID},
			inbox: make(chan responsesWSMessage, 1), controls: make(chan responsesWSControl, 1), done: make(chan struct{})}
		if next.lastResponse != nil {
			state.previousResponseID = next.lastResponse.responseID
		}
		next.current = state
		s.active++
		var envelope *responsesWSCreateEvent
		if pending.index == incomingIndex {
			envelope = incomingEnvelope
		}
		s.workers.Go(func() { s.runRequest(state, pending, envelope) })
	}
}

// The latest response on a quiet lane can outlive the shared history window.
func (s *responsesWSSession) responseByIDLocked(id string) (*responsesWSResponse, *responsesWSCallState) {
	if id == "" {
		return nil, nil
	}
	response := s.completedResponses[id]
	for _, stream := range s.streams {
		if state := stream.current; state != nil && state.responseID == id {
			return state.responsesWSResponse, state
		}
		if last := stream.lastResponse; last != nil && last.responseID == id {
			response = last
		}
	}
	return response, nil
}

func (s *responsesWSSession) controlReplyResponseLocked(responseID, streamID string) *responsesWSResponse {
	var response *responsesWSResponse
	if pending := s.interrupts[responseID]; pending != nil {
		response = pending.response
	} else {
		response, _ = s.responseByIDLocked(responseID)
	}
	if response != nil && streamID != "" && streamID != response.streamID {
		return nil
	}
	return response
}

func (s *responsesWSSession) controlOwner(streamID, responseID string) *responsesWSCallState {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.closing {
		return nil
	}
	if responseID != "" {
		for _, stream := range s.streams {
			if state := stream.current; state != nil && state.responseID == responseID {
				if streamID != "" && streamID != state.streamID {
					return nil
				}
				return state
			}
		}
	}
	if stream := s.streams[streamID]; stream != nil && stream.current != nil {
		return stream.current
	}
	if streamID == "" && s.active == 1 {
		for _, stream := range s.streams {
			if stream.current != nil {
				return stream.current
			}
		}
	}
	return nil
}

// Named lanes echo stream_id on request errors. A rejected default create has
// neither a stream nor a response ID. Callers check explicit IDs first.
func (s *responsesWSSession) defaultCreateErrorOwnerLocked(upstreamErr *types.OpenAIError) *responsesWSCallState {
	if upstreamErr == nil || isResponsesWSControlTargetError(upstreamErr) {
		return nil
	}
	if upstreamErr.Type != "invalid_request_error" && upstreamErr.Code != "previous_response_not_found" {
		return nil
	}
	// Protocol and control rejections can also be untagged invalid_request_error events.
	switch upstreamErr.Code {
	case "websocket_connection_limit_reached", "websocket_stream_limit_reached", "invalid_stream_id",
		"invalid_mode", "unsupported_event":
		return nil
	}
	switch upstreamErr.Param {
	case "stream_id", "response_id", "event_id", "mode":
		return nil
	}
	stream := s.streams[""]
	if stream == nil || stream.current == nil {
		return nil
	}
	state := stream.current
	if state.submitted && state.responseID == "" && !state.upstreamDone {
		return state
	}
	return nil
}

// routeTargetEvent assigns a frame before it can reach any usage accumulator.
// It also marks terminal frames before delivery, so repeated frames or an EOF
// cannot overtake the worker's settlement and client-facing terminal write.
func (s *responsesWSSession) routeTargetEvent(frame *responsesWSMessage, eventType string) (owner *responsesWSCallState, drop, fatal bool) {
	event, err := frame.decodeRoute(eventType)
	if err != nil {
		return nil, false, true
	}
	frame.hasResponse = event.Response != nil
	responseID := event.ResponseID
	if event.Response != nil && event.Response.ID != "" {
		responseID = event.Response.ID
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if event.Type == "error" && event.Error != nil && event.Error.Code == "websocket_connection_limit_reached" {
		return nil, false, true
	}
	var sole *responsesWSCallState
	active := 0
	_, completed := s.completedResponses[responseID]
	for _, stream := range s.streams {
		if last := stream.lastResponse; last != nil && responseID == last.responseID {
			completed = true
		}
		state := stream.current
		if state == nil || !state.submitted {
			continue
		}
		active++
		sole = state
		if event.StreamID != "" {
			if state.streamID == event.StreamID {
				owner = state
			}
			continue
		}
		matches := responseID != "" && responseID == state.responseID
		if event.Type == "error" && len(state.sentControl) > 0 {
			matches = matches || event.EventID != "" && event.EventID == gjson.GetBytes(state.sentControl, "event_id").String() ||
				responseID != "" && responseID == gjson.GetBytes(state.sentControl, "response_id").String()
			if event.EventID == "" && responseID == "" {
				_, _, controlError := responsesWSErrorEndsRequest(event.responsesWSErrorEvent, state.streamID, state.responseID, state.sentControl)
				matches = matches || controlError
			}
		}
		if matches {
			if owner != nil && owner != state {
				return nil, false, true
			}
			owner = state
		}
	}
	if completed {
		controlError := false
		if owner != nil && event.Type == "error" {
			_, _, controlError = responsesWSErrorEndsRequest(event.responsesWSErrorEvent, owner.streamID, owner.responseID, owner.sentControl)
		}
		if !controlError {
			return nil, true, false
		}
	}
	if owner == nil && event.StreamID == "" {
		if stream := s.streams[""]; event.Type != "error" && stream != nil && stream.current != nil && stream.current.submitted {
			owner = stream.current
		} else if active == 1 {
			owner = sole
		} else if event.Type == "error" && responseID == "" {
			owner = s.defaultCreateErrorOwnerLocked(event.Error)
		}
	}
	if owner == nil {
		return nil, false, event.Type == "error" && event.StreamID == "" && responseID == "" && active > 0
	}
	if owner.upstreamDone {
		return nil, true, false
	}
	terminal := false
	if event.Type == "error" {
		terminal, _, _ = responsesWSErrorEndsRequest(event.responsesWSErrorEvent, owner.streamID, owner.responseID, owner.sentControl)
	} else {
		if responseID != "" && owner.responseID != "" && responseID != owner.responseID {
			return nil, false, false
		}
		switch event.Type {
		case "response.completed", "response.done":
			status := gjson.GetBytes(frame.body, "response.status")
			owner.completed = status.Str == "completed" || event.Type == "response.completed" && !status.Exists()
			terminal = true
		case "response.incomplete", "response.failed", "response.cancelled", "response.canceled":
			terminal = true
		}
	}
	if responseID != "" && (terminal || strings.HasPrefix(event.Type, "response.")) {
		owner.responseID = responseID
	}
	owner.upstreamDone = terminal
	if terminal {
		owner.cancelPending = false
	}
	return owner, false, false
}

func (s *responsesWSSession) startTargetReader(target *websocket.Conn) {
	limit := int64(helper.DefaultMaxScannerBufferSize)
	if appconstant.StreamScannerMaxBufferMB > 0 {
		limit = int64(appconstant.StreamScannerMaxBufferMB) << 20
	}
	target.SetReadLimit(limit)
	s.workers.Go(func() {
		for {
			kind, body, err := target.ReadMessage()
			incoming := responsesWSMessage{kind: kind, body: body, err: err}
			if err != nil {
				s.stateMu.Lock()
				s.closing, s.upstreamErr = true, err
				var finishing []*responsesWSCallState
				var interruptedStates []*responsesWSCallState
				interrupted := false
				for _, stream := range s.streams {
					if state := stream.current; state != nil {
						finishing = append(finishing, state)
						interrupted = interrupted || !state.upstreamDone
						if !state.upstreamDone {
							interruptedStates = append(interruptedStates, state)
						}
					}
					if pending := stream.steering; pending != nil && pending.reservation != nil && pending.reservation != stream.current {
						finishing = append(finishing, pending.reservation)
						interruptedStates = append(interruptedStates, pending.reservation)
					}
				}
				s.stateMu.Unlock()
				for _, state := range interruptedStates {
					select {
					case state.inbox <- incoming:
					case <-state.done:
					case <-s.ctx.Done():
						return
					}
				}
				for _, state := range finishing {
					select {
					case <-state.done:
					case <-s.ctx.Done():
						return
					}
				}
				code := websocket.CloseInternalServerErr
				if websocket.IsCloseError(err, websocket.CloseMessageTooBig) {
					// Codex uses this code to retry over HTTP if it has received no text for the request.
					code = websocket.CloseMessageTooBig
				} else if !interrupted && websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
					code = err.(*websocket.CloseError).Code
				}
				s.shutdown(code, "upstream connection closed")
				return
			}
			s.targetPing.Activity()
			eventType := ojson.GetBytesNoCopy(body, "type").Str
			interruptAck := eventType == "response.interrupt.accepted" || eventType == "response.interrupt.failed"
			if (interruptAck || eventType == "error") && s.handleInterruptEvent(incoming, interruptAck) {
				continue
			}
			if strings.HasPrefix(eventType, "response.steer.") {
				s.handleSteeringEvent(incoming, eventType)
				continue
			}
			if eventType == "response.created" && !s.admitAutomaticResponse(body) {
				s.shutdown(websocket.CloseInternalServerErr, "unreserved upstream response")
				return
			}
			state, drop, fatal := s.routeTargetEvent(&incoming, eventType)
			if drop {
				continue
			}
			if state != nil {
				select {
				case state.inbox <- incoming:
				case <-state.done:
				case <-s.ctx.Done():
					return
				}
				continue
			}
			if writeErr := s.writeClient(nil, incoming); writeErr != nil || fatal {
				s.shutdown(websocket.CloseInternalServerErr, "")
				return
			}
		}
	})
}

func (s *responsesWSSession) writeCreate(state *responsesWSCallState, payload []byte) error {
	s.stateMu.Lock()
	if s.closing || s.ctx.Err() != nil {
		s.stateMu.Unlock()
		return context.Canceled
	}
	state.submitted = true
	s.stateMu.Unlock()
	return s.writeTarget(websocket.TextMessage, payload)
}

func (s *responsesWSSession) writeControl(state *responsesWSCallState, payload []byte) error {
	s.stateMu.Lock()
	state.sentControl = payload
	s.stateMu.Unlock()
	return s.writeTarget(websocket.TextMessage, payload)
}

func (s *responsesWSSession) getTarget() *websocket.Conn {
	s.connectionMu.Lock()
	defer s.connectionMu.Unlock()
	return s.target
}

func (s *responsesWSSession) setTarget(target *websocket.Conn) bool {
	s.connectionMu.Lock()
	defer s.connectionMu.Unlock()
	if s.ctx.Err() != nil {
		_ = target.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
		_ = target.Close()
		return false
	}
	s.target = target
	s.targetPing = wsmanager.StartKeepAlive(s.ctx, target, s.pingInterval)
	return true
}

func (s *responsesWSSession) writeTarget(kind int, message []byte) error {
	s.targetWriteMu.Lock()
	defer s.targetWriteMu.Unlock()
	target := s.getTarget()
	if target == nil {
		return errors.New("responses websocket upstream is not connected")
	}
	if err := target.SetWriteDeadline(time.Now().Add(responsesWSWriteTimeout)); err != nil {
		return err
	}
	return s.targetPing.WriteMessage(target, kind, message)
}

func (s *responsesWSSession) writeClient(response *responsesWSResponse, frame responsesWSMessage) error {
	var sequence uint64
	var numbered bool
	if response != nil {
		if field := ojson.GetBytesNoCopy(frame.body, "sequence_number"); field.Type == ojson.Number {
			var err error
			sequence, err = strconv.ParseUint(field.Raw, 10, 63)
			numbered = err == nil
		}
	}
	s.clientWriteMu.Lock()
	defer s.clientWriteMu.Unlock()
	if numbered && frame.control && sequence < response.nextSequence {
		sequence = response.nextSequence
		var err error
		frame.body, err = ojson.SetBytes(frame.body, "sequence_number", sequence)
		if err != nil {
			return err
		}
	}
	if err := s.client.SetWriteDeadline(s.clientWriteBudget.Deadline(time.Now(), len(frame.body))); err != nil {
		return err
	}
	if err := s.clientPing.WriteMessage(s.client, frame.kind, frame.body); err != nil {
		return err
	}
	if numbered {
		response.nextSequence = max(response.nextSequence, sequence+1)
	}
	return nil
}

func (s *responsesWSSession) queueControlReplyLocked(state *responsesWSCallState, reply responsesWSControlReply) bool {
	size := int64(len(reply.body))
	if s.controlReplyCount >= responsesWSMaxQueued || size > s.maxQueuedBytes-s.controlReplyBytes {
		return false
	}
	state.controlReplies = append(state.controlReplies, reply)
	s.controlReplyCount++
	s.controlReplyBytes += size
	return true
}

// A control reply follows earlier frames on its response's lane. During
// settlement the worker drains its bounded queue after writing the terminal.
func (s *responsesWSSession) deliverControlReply(response *responsesWSResponse, reply responsesWSControlReply) {
	s.stateMu.Lock()
	if s.ctx.Err() != nil {
		s.stateMu.Unlock()
		return
	}
	var owner *responsesWSCallState
	if response != nil {
		if current := s.streams[response.streamID].current; current != nil && current.responsesWSResponse == response {
			owner = current
		}
	}
	if owner != nil && owner.upstreamDone {
		queued := s.queueControlReplyLocked(owner, reply)
		s.stateMu.Unlock()
		if !queued {
			s.shutdown(websocket.CloseInternalServerErr, "")
		}
		return
	}
	s.stateMu.Unlock()
	if owner != nil {
		select {
		case owner.inbox <- responsesWSMessage{kind: reply.kind, body: reply.body, control: true}:
			return
		case <-owner.done:
		case <-s.ctx.Done():
			return
		}
	}
	if err := s.writeControlReply(response, reply); err != nil {
		s.shutdown(websocket.CloseInternalServerErr, "")
	}
}

func (s *responsesWSSession) sendError(eventID, streamID string, apiErr *types.NewAPIError) {
	if apiErr == nil {
		return
	}
	payload, err := buildResponsesWSErrorPayload(eventID, streamID, apiErr)
	if err == nil {
		_ = s.writeClient(nil, responsesWSMessage{kind: websocket.TextMessage, body: payload})
	}
}

func (s *responsesWSSession) sendControlError(eventID, streamID, responseID string, apiErr *types.NewAPIError) error {
	openaiErr := apiErr.ToOpenAIError()
	payload, err := common.Marshal(responsesWSErrorEvent{
		Type: "error", Status: apiErr.StatusCode, EventID: eventID,
		StreamID: streamID, ResponseID: responseID, Error: &openaiErr,
	})
	if err != nil {
		return err
	}
	return s.writeClient(nil, responsesWSMessage{kind: websocket.TextMessage, body: payload})
}

// shutdown ends the connection once. Each peer gets a close frame that says
// why, bounded to one second, and both sockets close even if a write failed.
// Close frames are control writes, which gorilla allows alongside a blocked
// data writer, so shutdown takes no write lock and never waits for workers.
func (s *responsesWSSession) shutdown(code int, reason string) {
	s.closeOnce.Do(func() {
		s.cancel()
		s.stateMu.Lock()
		s.closing = true
		for _, stream := range s.streams {
			stream.queue = nil
			if state := stream.current; state != nil {
				for _, reply := range state.controlReplies {
					s.controlReplyCount--
					s.controlReplyBytes -= int64(len(reply.body))
				}
				state.controlReplies = nil
			}
		}
		s.queued, s.queuedBytes = 0, 0
		s.interrupts, s.interruptBytes = nil, 0
		if s.changed != nil {
			close(s.changed)
			s.changed = nil
		}
		s.stateMu.Unlock()
		s.connectionMu.Lock()
		target, unregister := s.target, s.unregister
		s.target, s.unregister = nil, nil
		s.connectionMu.Unlock()
		if unregister != nil {
			unregister()
		}
		closeMessage := websocket.FormatCloseMessage(code, reason)
		_ = s.client.WriteControl(websocket.CloseMessage, closeMessage, time.Now().Add(time.Second))
		if target != nil {
			_ = target.WriteControl(websocket.CloseMessage, closeMessage, time.Now().Add(time.Second))
			_ = target.Close()
		}
		_ = s.client.Close()
	})
}

func (s *responsesWSSession) registerChannelClose(channelID int) {
	unregister := wsmanager.Register(channelID, wsmanager.KindResponses, s.closeForPolicy)
	s.connectionMu.Lock()
	if s.ctx.Err() != nil {
		s.connectionMu.Unlock()
		unregister()
		return
	}
	s.unregister = unregister
	s.connectionMu.Unlock()
}

// closeForPolicy tells both peers why the connection ends, like the realtime
// relay does.
func (s *responsesWSSession) closeForPolicy(reason string) {
	s.shutdown(websocket.ClosePolicyViolation, reason)
}

// Raw fields and unescaped strings can borrow the immutable socket frame. The
// session owns the decoded stream ID. On wrapped input the top-level stream_id wins.
func parseResponsesWSEnvelope(message []byte) (responsesWSCreateEvent, string, error) {
	var event responsesWSCreateEvent
	if err := common.UnmarshalNoCopy(message, &event); err != nil {
		return event, "", fmt.Errorf("invalid websocket event json: %w", err)
	}
	streamRaw := event.StreamID
	if len(streamRaw) == 0 && len(event.Request) > 0 {
		var wrapped struct {
			StreamID common.RawMessage `json:"stream_id"`
		}
		if err := common.UnmarshalNoCopy(event.Request, &wrapped); err == nil {
			streamRaw = wrapped.StreamID
		}
	}
	var streamID string
	if len(streamRaw) > 0 {
		if err := common.Unmarshal(streamRaw, &streamID); err != nil || len(streamID) < 1 || len(streamID) > 256 {
			return event, "", errResponsesWSInvalidStreamID
		}
		for _, char := range streamID {
			if !(char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || char == '_' || char == '-' || char == '.') {
				return event, "", errResponsesWSInvalidStreamID
			}
		}
	}
	if strings.TrimSpace(event.Type) == "" {
		return event, streamID, errors.New("websocket event type is required")
	}
	return event, streamID, nil
}

func newResponsesWSInvalidRequestError(err error) *types.NewAPIError {
	return types.NewErrorWithStatusCode(err, types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
}

// normalizeResponsesWSCreateEvent uses the parsed response.create envelope to
// strip WebSocket members and decode the HTTP-shaped body as a typed request.
func normalizeResponsesWSCreateEvent(message []byte, event responsesWSCreateEvent, streamID string) (responsesWSCreateRequest, error) {
	// The active request can outlive the frame once the runner switches to the HTTP body.
	create := responsesWSCreateRequest{
		StreamID: streamID,
		Generate: bytes.Clone(event.Generate),
		EventID:  strings.Clone(event.EventID),
	}
	// Edit the wrapped request on its own so outer fields cannot enter the HTTP body.
	source := message
	if len(event.Request) > 0 {
		source = event.Request
	}
	if !ojson.GetBytesNoCopy(source, "@this").IsObject() {
		return create, errors.New("response.create request must be a JSON object")
	}
	doc := ojson.NewDoc(source)
	if len(event.Request) > 0 {
		if generate := doc.Get("generate"); len(create.Generate) == 0 && generate.Exists() {
			create.Generate = common.RawMessage(generate.Raw)
		}
	} else {
		for _, key := range []string{"type", "event_id", "background", "stream"} {
			if err := relaycommon.DeleteJSONMember(doc, key); err != nil {
				return create, err
			}
		}
	}
	for _, key := range []string{"generate", "stream_id"} {
		if err := relaycommon.DeleteJSONMember(doc, key); err != nil {
			return create, err
		}
	}
	err := create.decodeBody(doc.Bytes())
	return create, err
}

func (create *responsesWSCreateRequest) decodeBody(body []byte) error {
	// Channel selection comes later. Keep stream_options raw so passthrough
	// can carry provider-specific values even for names the gateway recognizes.
	var request struct {
		dto.OpenAIResponsesRequest
		StreamOptions common.RawMessage `json:"stream_options"`
	}
	if err := common.Unmarshal(body, &request); err != nil {
		return err
	}
	if helper.ExceedsMaxTokensLimit(request.MaxOutputTokens) {
		return errors.New("max_output_tokens is invalid")
	}
	request.Stream = nil
	create.Request = request.OpenAIResponsesRequest
	create.Body = body
	create.rawStreamOptions = request.StreamOptions
	return nil
}

func buildResponsesWSCreateEvent(jsonData []byte, generate common.RawMessage, streamID string, preserveStreamOptions bool) ([]byte, error) {
	if !gjson.ValidBytes(jsonData) {
		return nil, errors.New("invalid responses request JSON")
	}
	// Borrow a read-only view for traversal; all offsets/keys stay in this call.
	// The event gets a separate buffer, including when jsonData belongs to the
	// incoming request's memory storage and must survive another attempt.
	data := gjson.Parse(unsafe.String(unsafe.SliceData(jsonData), len(jsonData)))
	if !data.IsObject() {
		return nil, errors.New("responses request must be a JSON object")
	}
	type memberSpan struct{ start, end int }
	var localMembers [16]memberSpan
	members := localMembers[:0]
	positions := make(map[string]int)
	var streamOptions gjson.Result
	data.ForEach(func(key, value gjson.Result) bool {
		switch key.Str {
		case "type", "stream_id", "event_id", "background", "stream":
			// Channel overrides must not shadow the WebSocket envelope.
			return true
		case "stream_options":
			if !preserveStreamOptions {
				streamOptions = value
				return true
			}
		case "generate":
			if len(generate) > 0 {
				return true
			}
		}
		span := memberSpan{start: key.Index, end: value.Index + len(value.Raw)}
		if index, exists := positions[key.Str]; exists {
			// Preserve the old map decoder's last-value-wins behavior, also
			// for keys with different JSON escaping but the same decoded name.
			members[index] = span
		} else {
			positions[key.Str] = len(members)
			members = append(members, span)
		}
		return true
	})

	// The prepared body includes channel overrides. Keep only Responses options
	// on a normal create. Passthrough already has the original member in spans.
	var supportedOptions map[string]common.RawMessage
	if streamOptions.IsObject() {
		supportedOptions = make(map[string]common.RawMessage, 2)
		streamOptions.ForEach(func(key, value gjson.Result) bool {
			switch key.Str {
			case "include_obfuscation", "reasoning_summary_delivery":
				supportedOptions[key.Str] = jsonData[value.Index : value.Index+len(value.Raw)]
			}
			return true
		})
	}
	envelope, err := common.Marshal(struct {
		Type          string                       `json:"type"`
		StreamID      string                       `json:"stream_id,omitempty"`
		Generate      common.RawMessage            `json:"generate,omitempty"`
		StreamOptions map[string]common.RawMessage `json:"stream_options,omitempty"`
	}{Type: responsesWSEventTypeResponseCreate, StreamID: streamID, Generate: generate, StreamOptions: supportedOptions})
	if err != nil {
		return nil, err
	}
	outputSize := len(envelope)
	for _, span := range members {
		outputSize += 1 + span.end - span.start
	}
	event := make([]byte, 0, outputSize)
	event = append(event, '{')
	for _, span := range members {
		event = append(event, jsonData[span.start:span.end]...)
		event = append(event, ',')
	}
	return append(event, envelope[1:]...), nil
}

func buildResponsesWSErrorPayload(eventID, streamID string, apiErr *types.NewAPIError, upstreamURLs ...string) ([]byte, error) {
	if apiErr == nil {
		return nil, errors.New("api error is nil")
	}
	status := apiErr.StatusCode
	if status == 0 {
		status = http.StatusInternalServerError
	}
	openaiErr := apiErr.ToOpenAIError(upstreamURLs...)
	return common.Marshal(&responsesWSErrorEvent{
		Type:     "error",
		Status:   status,
		EventID:  eventID,
		StreamID: streamID,
		Error:    &openaiErr,
	})
}

// checkResponsesWSModelAccess applies the token model limit with the same name
// matching as the HTTP distributor. Unlike HTTP, it also runs for requests
// pinned to a channel: the check is stricter there on purpose, because a
// persistent connection keeps serving the model after the pin was resolved.
func checkResponsesWSModelAccess(c *gin.Context, modelName string) *types.NewAPIError {
	if !common.GetContextKeyBool(c, appconstant.ContextKeyTokenModelLimitEnabled) {
		return nil
	}
	raw, ok := common.GetContextKey(c, appconstant.ContextKeyTokenModelLimit)
	if !ok {
		return types.NewErrorWithStatusCode(errors.New("token has no model access"), types.ErrorCodeAccessDenied, http.StatusForbidden, types.ErrOptionWithSkipRetry())
	}
	tokenModelLimit, ok := raw.(map[string]bool)
	if !ok {
		tokenModelLimit = map[string]bool{}
	}
	if !middleware.TokenModelLimitAllows(tokenModelLimit, modelName) {
		return types.NewErrorWithStatusCode(fmt.Errorf("token is not allowed to use model %s", modelName), types.ErrorCodeAccessDenied, http.StatusForbidden, types.ErrOptionWithSkipRetry())
	}
	return nil
}

// selectResponsesWSChannel narrows the shared HTTP selection to channels that
// speak the Responses WebSocket protocol and renders its outcome as a
// non-retryable NewAPIError.
func selectResponsesWSChannel(c *gin.Context, modelName string, retryParam *service.RetryParam) (*appmodel.Channel, *types.NewAPIError) {
	constraints := service.GetChannelConstraints(c)
	if !slices.ContainsFunc(constraints.Filters, func(filter appdto.ChannelFilter) bool {
		return filter.Kind == appdto.FilterResponsesWebSocket
	}) {
		constraints.AddFilter(appdto.ChannelFilter{Kind: appdto.FilterResponsesWebSocket})
	}
	channel, _, selectErr := service.SelectChannelForRequest(c, modelName, retryParam)
	if selectErr != nil {
		message := selectErr.Message
		if selectErr.MessageID != "" {
			message = i18n.T(c, selectErr.MessageID, selectErr.Params)
		}
		code := selectErr.Code
		if code == "" {
			code = types.ErrorCodeGetChannelFailed
		}
		return nil, types.NewErrorWithStatusCode(errors.New(message), code, selectErr.StatusCode, types.ErrOptionWithSkipRetry())
	}
	if err := middleware.SetupContextForSelectedChannel(c, channel, modelName); err != nil {
		return nil, err
	}
	return channel, nil
}
