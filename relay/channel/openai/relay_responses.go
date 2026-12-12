package openai

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
)

// Usage and errors outlive the response. Own their strings and map keys,
// including those nested in provider metadata.
type responsesRelayUsage dto.Usage

func (u *responsesRelayUsage) UnmarshalJSON(data []byte) error {
	return decodeResponseField(data, "usage", (*dto.Usage)(u))
}

type responsesRelayError struct {
	value any
}

func (e *responsesRelayError) UnmarshalJSON(data []byte) error {
	return decodeResponseField(data, "error", &e.value)
}

func decodeResponseField(data []byte, name string, dst any) error {
	err := common.Unmarshal(data, dst)
	// A nested decoder sees only the field value. Restore its enclosing path.
	if mismatch, ok := err.(*json.UnmarshalTypeError); ok {
		mismatch.Struct = "responsesRelayResponse"
		if mismatch.Field != "" {
			name += "." + mismatch.Field
		}
		mismatch.Field = name
	}
	return err
}

// Output and status borrow the immutable response bytes during forwarding
// and accounting. Tool declarations are forwarded without decoding them.
type responsesRelayResponse struct {
	CreatedAt         dto.IntValue           `json:"created_at"`
	Status            common.RawMessage      `json:"status"`
	Error             responsesRelayError    `json:"error"`
	IncompleteDetails *dto.IncompleteDetails `json:"incomplete_details"`
	Model             string                 `json:"model"`
	Output            []dto.ResponsesOutput  `json:"output"`
	Usage             *responsesRelayUsage   `json:"usage"`
}

type responsesRelayStreamEvent struct {
	Type        string                  `json:"type"`
	Response    *responsesRelayResponse `json:"response"`
	Code        string                  `json:"code"`
	Delta       common.RawMessage       `json:"delta"`
	Item        *dto.ResponsesOutput    `json:"item"`
	OutputIndex *int                    `json:"output_index"`
}

func (r *responsesRelayResponse) toDTO() *dto.OpenAIResponsesResponse {
	if r == nil {
		return nil
	}
	// RelayInfo and StreamStatus retain these strings after the handler returns.
	if details := r.IncompleteDetails; details != nil {
		details.Reason = strings.Clone(details.Reason)
	}
	return &dto.OpenAIResponsesResponse{
		CreatedAt:         r.CreatedAt,
		Status:            r.Status,
		Error:             r.Error.value,
		IncompleteDetails: r.IncompleteDetails,
		Model:             strings.Clone(r.Model),
		Output:            r.Output,
		Usage:             (*dto.Usage)(r.Usage),
	}
}

func OaiResponsesHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}
	var decoded responsesRelayResponse
	if err := common.UnmarshalNoCopy(responseBody, &decoded); err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	response := decoded.toDTO()
	if oaiError := response.GetOpenAIError(); oaiError != nil && oaiError.Type != "" {
		return nil, types.WithOpenAIError(*oaiError, resp.StatusCode)
	}

	info.ObserveResponseModel(response.Model)
	if info.GetChannelType() == constant.ChannelTypeSGLang &&
		needsSGLangCreatedAtRewrite(ojson.GetBytesNoCopy(responseBody, "created_at"), response.CreatedAt) {
		if patched, err := ojson.SetBytes(responseBody, "created_at", int(response.CreatedAt)); err == nil {
			responseBody = patched
		}
	}

	service.IOCopyBytesGracefully(c, resp, responseBody)

	accumulator := service.NewResponsesUsageAccumulator(info)
	return accumulator.BufferedResponse(response, responseBody), nil
}

func OaiResponsesStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		logger.LogError(c, common.LogText("invalid response or response body"))
		return nil, types.NewError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse)
	}

	defer service.CloseResponseBodyGracefully(resp)

	accumulator := service.NewResponsesUsageAccumulator(info)
	isSGLang := info.GetChannelType() == constant.ChannelTypeSGLang

	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
		raw := common.StringToByteSlice(data)
		var event responsesRelayStreamEvent
		err := common.UnmarshalNoCopy(raw, &event)
		streamResponse := dto.ResponsesStreamResponse{
			Type:        event.Type,
			Code:        strings.Clone(event.Code),
			Item:        event.Item,
			OutputIndex: event.OutputIndex,
		}
		if err == nil {
			err = streamResponse.DecodeEventDelta(raw, event.Delta)
		}
		if err != nil {
			if mismatch, ok := err.(*json.UnmarshalTypeError); ok && mismatch.Struct == "responsesRelayResponse" {
				mismatch.Struct = "responsesRelayStreamEvent"
				mismatch.Field = "response." + mismatch.Field
			}
			logger.LogError(c, common.LogText("failed to unmarshal stream response: %s", err.Error()))
			sr.Error(err)
			return
		}
		response := event.Response.toDTO()
		if isSGLang && response != nil && needsSGLangCreatedAtRewrite(ojson.Get(data, "response.created_at"), response.CreatedAt) {
			if patched, err := ojson.Set(data, "response.created_at", int(response.CreatedAt)); err == nil {
				data = patched
				raw = common.StringToByteSlice(data)
			}
		}

		streamResponse.Response = response
		accumulator.Observe(&streamResponse, raw)
		if err := helper.ResponseChunkData(c, streamResponse, data); err != nil {
			sr.Stop(err)
			return
		}
		if (event.Type == "response.completed" || event.Type == "response.done") &&
			response != nil && info.StreamStatus.ResponseOutcome() == string(relaycommon.ResponseOutcomeCompleted) {
			sr.Done()
		}
	})

	common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
	info.StreamStatus.RequireTerminal()
	return accumulator.Finish(), nil
}

func needsSGLangCreatedAtRewrite(field ojson.Result, createdAt dto.IntValue) bool {
	return field.Exists() && field.Raw != strconv.Itoa(int(createdAt))
}
