package openai

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/tokenkit"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The next upstream read stays blocked until the scanner closes its body.
// The channels let the downstream writer force cancellation during the final
// callback without depending on sleeps or goroutine scheduling.
type responsesLifecycleBody struct {
	data      *strings.Reader
	waiting   chan struct{}
	closed    chan struct{}
	readOnce  sync.Once
	closeOnce sync.Once
	readErr   error
	closeErr  error
}

func (b *responsesLifecycleBody) Read(p []byte) (int, error) {
	if b.data.Len() > 0 {
		return b.data.Read(p)
	}
	b.readOnce.Do(func() { close(b.waiting) })
	if b.readErr != nil {
		return 0, b.readErr
	}
	<-b.closed
	return 0, b.closeErr
}

func (b *responsesLifecycleBody) Close() error {
	b.closeOnce.Do(func() { close(b.closed) })
	return nil
}

type responsesLifecycleWriter struct {
	*httptest.ResponseRecorder
	body              *responsesLifecycleBody
	cancel            context.CancelFunc
	cancelBeforeFlush bool
	waitForCleanup    bool
	failWrite         int
	writeErr          error
	flushErr          error
	writes            int
	needle            string
}

func (w *responsesLifecycleWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes == w.failWrite {
		return 0, w.writeErr
	}
	n, err := w.ResponseRecorder.Write(p)
	if w.cancelBeforeFlush && strings.Contains(w.Body.String(), w.needle) {
		<-w.body.waiting
		w.cancel()
		<-w.body.closed
	}
	return n, err
}

func (w *responsesLifecycleWriter) WriteString(s string) (int, error) {
	// String writes must exercise the same failure and cancellation hooks.
	return w.Write([]byte(s))
}

func (w *responsesLifecycleWriter) Flush() {
	w.ResponseRecorder.Flush()
	if !strings.Contains(w.Body.String(), w.needle) || w.body == nil {
		return
	}
	<-w.body.waiting
	if w.cancel != nil {
		w.cancel()
	}
	if w.waitForCleanup {
		<-w.body.closed
	}
}

func (w *responsesLifecycleWriter) FlushError() error {
	return w.flushErr
}

func TestOaiResponsesStreamHandlerCompletionLifecycle(t *testing.T) {
	oldMode, oldTimeout := gin.Mode(), constant.StreamingTimeout
	gin.SetMode(gin.TestMode)
	constant.StreamingTimeout = 1
	t.Cleanup(func() {
		gin.SetMode(oldMode)
		constant.StreamingTimeout = oldTimeout
	})

	for _, tc := range []struct {
		name              string
		event             string
		responseStatus    string
		cancel            bool
		cancelBeforeFlush bool
		closeEOF          bool
		eof               bool
		scannerError      bool
		priorError        bool
		failWrite         int
		failFlush         bool
		wantEnd           relaycommon.StreamEndReason
		wantError         bool
	}{
		{name: "completed without upstream EOF", event: "response.completed", responseStatus: "completed", wantEnd: relaycommon.StreamEndReasonDone},
		{name: "done alias without upstream EOF", event: "response.done", responseStatus: "completed", wantEnd: relaycommon.StreamEndReasonDone},
		{name: "disconnect during terminal flush", event: "response.completed", responseStatus: "completed", cancel: true, wantEnd: relaycommon.StreamEndReasonDone},
		{name: "completion then cancellation and cleanup EOF", event: "response.completed", responseStatus: "completed", cancel: true, closeEOF: true, wantEnd: relaycommon.StreamEndReasonDone},
		{name: "midstream disconnect", event: "response.output_text.delta", cancel: true, wantEnd: relaycommon.StreamEndReasonClientGone, wantError: true},
		{name: "midstream disconnect followed by cleanup EOF", event: "response.output_text.delta", cancel: true, closeEOF: true, wantEnd: relaycommon.StreamEndReasonClientGone, wantError: true},
		{name: "cancellation before flush", event: "response.completed", responseStatus: "completed", cancel: true, cancelBeforeFlush: true, wantEnd: relaycommon.StreamEndReasonClientGone, wantError: true},
		{name: "event write failure", event: "response.completed", responseStatus: "completed", failWrite: 1, wantEnd: relaycommon.StreamEndReasonHandlerStop, wantError: true},
		{name: "data write failure", event: "response.completed", responseStatus: "completed", failWrite: 2, wantEnd: relaycommon.StreamEndReasonHandlerStop, wantError: true},
		{name: "delimiter write failure", event: "response.completed", responseStatus: "completed", failWrite: 3, wantEnd: relaycommon.StreamEndReasonHandlerStop, wantError: true},
		{name: "flush failure", event: "response.completed", responseStatus: "completed", failFlush: true, wantEnd: relaycommon.StreamEndReasonHandlerStop, wantError: true},
		{name: "protocol error before completion", event: "response.completed", responseStatus: "completed", priorError: true, cancel: true, wantEnd: relaycommon.StreamEndReasonClientGone, wantError: true},
		{name: "upstream read failure before handler returns", event: "response.completed", responseStatus: "completed", scannerError: true, wantEnd: relaycommon.StreamEndReasonScannerErr, wantError: true},
		{name: "done with failed response", event: "response.done", responseStatus: "failed", eof: true, wantEnd: relaycommon.StreamEndReasonEOF, wantError: true},
		{name: "done with incomplete response", event: "response.done", responseStatus: "incomplete", eof: true, wantEnd: relaycommon.StreamEndReasonEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := fmt.Sprintf(`{"type":%q,"response":{"status":%q,"usage":{"input_tokens":7,"output_tokens":5,"total_tokens":12},"output":[{"id":"img_1","type":"image_generation_call","status":"completed","result":"image-data"}]}}`, tc.event, tc.responseStatus)
			if tc.responseStatus == "" {
				payload = `{"type":"response.output_text.delta","delta":"hello"}`
			}
			sse := "data: " + payload + "\n\n"
			if tc.priorError {
				sse = "data: invalid JSON\n\n" + sse
			}
			body := &responsesLifecycleBody{data: strings.NewReader(sse), waiting: make(chan struct{}), closed: make(chan struct{}), closeErr: io.ErrClosedPipe}
			if tc.closeEOF {
				body.closeErr = io.EOF
			}
			if tc.scannerError {
				body.readErr = io.ErrUnexpectedEOF
			}
			t.Cleanup(func() { require.NoError(t, body.Close()) })
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			writer := &responsesLifecycleWriter{
				ResponseRecorder: httptest.NewRecorder(), body: body, needle: payload + "\n\n",
				cancelBeforeFlush: tc.cancelBeforeFlush, waitForCleanup: tc.cancel || tc.scannerError,
				failWrite: tc.failWrite, writeErr: errors.New("downstream write failed"),
			}
			if tc.cancel {
				writer.cancel = cancel
			}
			if tc.failFlush {
				writer.flushErr = writer.writeErr
			}
			var upstream io.ReadCloser = body
			if tc.eof {
				upstream = io.NopCloser(strings.NewReader(sse))
				writer.body = nil
			}
			c, _ := gin.CreateTestContext(writer)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil).WithContext(ctx)
			info := &relaycommon.RelayInfo{
				OriginModelName: "gpt-4o", IsStream: true, DisablePing: true, StartTime: time.Now(),
				RelayFormat: types.RelayFormatOpenAIResponses,
				ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o"},
			}
			info.SetEstimatePromptTokens(7)
			resp := &http.Response{StatusCode: http.StatusOK, Body: upstream, Header: http.Header{"Content-Type": {"text/event-stream"}}}
			usage, apiErr := OaiResponsesStreamHandler(c, info, resp)
			require.Nil(t, apiErr)
			require.NotNil(t, usage)
			require.NotNil(t, info.StreamStatus)
			assert.Equal(t, tc.wantEnd, info.StreamStatus.EndReason)
			assert.Equal(t, tc.responseStatus, info.StreamStatus.ResponseOutcome())
			log := service.GenerateTextOtherInfo(c, info, 1, 1, 1, 0, 1, 0, 1).Snapshot()["stream_status"].(map[string]any)
			assert.Equal(t, tc.wantError, log["status"] == "error")
			if tc.responseStatus != "" {
				assert.Equal(t, 7, usage.PromptTokens)
				assert.Equal(t, 5, usage.CompletionTokens)
				assert.Equal(t, 12, usage.TotalTokens)
				require.NotNil(t, info.ResponsesUsageInfo)
				require.Contains(t, info.ResponsesUsageInfo.BuiltInTools, dto.BuildInToolImageGeneration)
				assert.Equal(t, 1, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolImageGeneration].CallCount)
			}
			if tc.failWrite == 0 {
				assert.Contains(t, writer.Body.String(), payload+"\n\n")
			} else {
				assert.ErrorIs(t, info.StreamStatus.EndError, writer.writeErr)
			}
			if tc.failFlush {
				assert.ErrorIs(t, info.StreamStatus.EndError, writer.flushErr)
			}
			if !tc.eof {
				select {
				case <-body.closed:
				default:
					t.Fatal("upstream body was not closed")
				}
			}
		})
	}
}

func TestOaiResponsesHandlerCountsOutputCallsNotDeclarations(t *testing.T) {
	gin.SetMode(gin.TestMode)
	operation_setting.SetToolPriceForTest("priced_fn", 5.0)
	t.Cleanup(func() {
		operation_setting.DeleteToolPriceForTest("priced_fn")
	})

	body, err := common.Marshal(dto.OpenAIResponsesResponse{
		Tools: []map[string]any{
			{"type": "web_search_preview"},
			{"type": "file_search"},
		},
		Output: []dto.ResponsesOutput{
			{Type: dto.BuildInCallWebSearchCall},
			{Type: dto.BuildInCallWebSearchCall},
			{Type: dto.BuildInCallFunctionCall, Name: "priced_fn"},
			{Type: dto.BuildInCallFunctionCall, Name: "unpriced_fn"},
		},
		Usage: &dto.Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2},
	})
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

	info := &relaycommon.RelayInfo{
		OriginModelName: "gpt-5.1",
		ResponsesUsageInfo: &relaycommon.ResponsesUsageInfo{
			BuiltInTools: map[string]*relaycommon.BuildInToolInfo{
				dto.BuildInToolWebSearchPreview: {ToolName: dto.BuildInToolWebSearchPreview, CallCount: 0},
				dto.BuildInToolFileSearch:       {ToolName: dto.BuildInToolFileSearch, CallCount: 0},
			},
		},
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewReader(body)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}

	usage, apiErr := OaiResponsesHandler(c, info, resp)
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assert.Equal(t, 2, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolWebSearchPreview].CallCount)
	assert.Equal(t, 0, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolFileSearch].CallCount)
	require.Contains(t, info.ResponsesUsageInfo.BuiltInTools, "priced_fn")
	assert.Equal(t, 1, info.ResponsesUsageInfo.BuiltInTools["priced_fn"].CallCount)
	assert.NotContains(t, info.ResponsesUsageInfo.BuiltInTools, "unpriced_fn")
}

func TestOaiResponsesStreamHandlerCustomToolInputUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	operation_setting.SetToolPriceForTest("responses_usage_custom", 5)
	t.Cleanup(func() { operation_setting.DeleteToolPriceForTest("responses_usage_custom") })
	const item = `{"type":"custom_tool_call","id":"ctc_usage","call_id":"call_usage","name":"responses_usage_custom","namespace":"functions","input":"echo hello"}`
	deltas := []string{
		`{"type":"response.output_item.added","item":{"type":"custom_tool_call","id":"ctc_usage","name":"responses_usage_custom","input":""}}`,
		`{"type":"response.custom_tool_call_input.delta","item_id":"ctc_usage","delta":"echo "}`,
		`{"type":"response.custom_tool_call_input.delta","item_id":"ctc_usage","delta":"hello"}`,
	}
	finished := append(slices.Clone(deltas),
		`{"type":"response.custom_tool_call_input.done","item_id":"ctc_usage","input":"echo hello"}`,
		`{"type":"response.output_item.done","item":`+item+`}`,
	)
	for _, tc := range []struct {
		name           string
		events         []string
		wantPrompt     int
		wantCompletion int
		wantCalls      int
	}{
		{
			name:   "disconnect before call completion",
			events: deltas, wantPrompt: 9, wantCompletion: tokenkit.Count("gpt-4o", "echo hello"),
		},
		{
			name:       "completed without usage does not double count snapshots",
			events:     append(slices.Clone(finished), `{"type":"response.completed","response":{"status":"completed","output":[`+item+`]}}`),
			wantPrompt: 9, wantCompletion: tokenkit.Count("gpt-4o", "echo hello"), wantCalls: 1,
		},
		{
			name: "mixed output and reasoning before disconnect",
			events: append([]string{
				`{"type":"response.output_text.delta","delta":"Running the command."}`,
				`{"type":"response.reasoning_text.delta","delta":"Check the output first."}`,
			}, deltas...),
			wantPrompt: 9, wantCompletion: tokenkit.Count("gpt-4o", "Running the command.Check the output first.echo hello"),
		},
		{
			name:       "upstream usage takes precedence",
			events:     append(slices.Clone(finished), `{"type":"response.completed","response":{"usage":{"input_tokens":20,"output_tokens":77,"total_tokens":97}}}`),
			wantPrompt: 20, wantCompletion: 77, wantCalls: 1,
		},
		{
			name:       "missing upstream output usage keeps reported input usage",
			events:     append(slices.Clone(finished), `{"type":"response.incomplete","response":{"usage":{"input_tokens":20}}}`),
			wantPrompt: 20, wantCompletion: tokenkit.Count("gpt-4o", "echo hello"), wantCalls: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var wantWire strings.Builder
			for _, raw := range tc.events {
				var event dto.ResponsesStreamResponse
				require.NoError(t, common.UnmarshalJsonStr(raw, &event))
				wantWire.WriteString("event: " + event.Type + "\ndata: " + raw + "\n\n")
			}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			info := &relaycommon.RelayInfo{
				OriginModelName: "gpt-4o", DisablePing: true,
				ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o"},
			}
			info.SetEstimatePromptTokens(9)
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader("data: " + strings.Join(tc.events, "\n\ndata: ") + "\n\n")),
			}
			usage, apiErr := OaiResponsesStreamHandler(c, info, resp)
			require.Nil(t, apiErr)
			require.NotNil(t, usage)
			assert.Equal(t, wantWire.String(), w.Body.String())
			assert.Equal(t, tc.wantPrompt, usage.PromptTokens)
			assert.Equal(t, tc.wantCompletion, usage.CompletionTokens)
			assert.Equal(t, tc.wantPrompt+tc.wantCompletion, usage.TotalTokens)
			if tc.wantCalls == 0 {
				assert.NotContains(t, info.ResponsesUsageInfo.BuiltInTools, "responses_usage_custom")
			} else {
				require.Contains(t, info.ResponsesUsageInfo.BuiltInTools, "responses_usage_custom")
				assert.Equal(t, tc.wantCalls, info.ResponsesUsageInfo.BuiltInTools["responses_usage_custom"].CallCount)
			}
		})
	}
}

func TestOaiResponsesHandlersCustomToolBilling(t *testing.T) {
	for name, price := range map[string]float64{
		"responses_priced_custom":             5,
		"responses_model_custom:gpt-4o*":      7,
		"responses_zero_custom":               0,
		"responses_model_zero_custom":         5,
		"responses_model_zero_custom:gpt-4o*": 0,
		"web_fetch":                           7,
	} {
		operation_setting.SetToolPriceForTest(name, price)
		t.Cleanup(func() { operation_setting.DeleteToolPriceForTest(name) })
	}
	for _, tc := range []struct {
		name  string
		names []string
		want  map[string]int
	}{
		{
			name: "actual calls respect tool pricing and reserved names",
			names: []string{
				"responses_priced_custom", "responses_priced_custom", "responses_model_custom",
				"responses_unpriced_custom", "responses_zero_custom", "responses_model_zero_custom",
				"web_search", "web_fetch", "",
			},
			want: map[string]int{"responses_priced_custom": 2, "responses_model_custom": 1},
		},
		{name: "declarations without calls", want: map[string]int{}},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				items := make([]map[string]any, 0, len(tc.names))
				var events []string
				var wantWire strings.Builder
				for i, name := range tc.names {
					item := map[string]any{
						"type": "custom_tool_call", "id": fmt.Sprintf("ctc_%d", i), "call_id": fmt.Sprintf("call_%d", i),
						"name": name, "status": "completed", "namespace": "functions", "input": "echo hello",
						"vendor_data": map[string]any{"preserve": true},
					}
					items = append(items, item)
					if stream {
						event, err := common.Marshal(map[string]any{"type": "response.output_item.done", "item": item, "output_index": i})
						require.NoError(t, err)
						events = append(events, string(event))
						wantWire.WriteString("event: response.output_item.done\ndata: " + string(event) + "\n\n")
					}
				}
				body, err := common.Marshal(map[string]any{
					"status": "completed", "model": "gpt-4o", "output": items,
					"tools": []map[string]any{{"type": "custom", "name": "responses_priced_custom", "format": map[string]any{"type": "text"}}},
					"usage": map[string]any{"input_tokens": 20, "output_tokens": 5, "total_tokens": 25},
				})
				require.NoError(t, err)
				payload := string(body)
				if stream {
					terminal := `{"type":"response.completed","response":` + payload + `}`
					events = append(events, terminal)
					wantWire.WriteString("event: response.completed\ndata: " + terminal + "\n\n")
					payload = strings.Join(events, "\n\ndata: ")
				} else {
					wantWire.Write(body)
				}
				w, info, usage, apiErr := runResponsesRelay(t, stream, payload)
				require.Nil(t, apiErr)
				require.NotNil(t, usage)
				assert.Equal(t, wantWire.String(), w.Body.String())
				assert.Equal(t, 20, usage.PromptTokens)
				assert.Equal(t, 5, usage.CompletionTokens)
				assert.Equal(t, 25, usage.TotalTokens)
				billed := map[string]int{}
				for name, tool := range info.ResponsesUsageInfo.BuiltInTools {
					if tool.CallCount > 0 {
						billed[name] = tool.CallCount
					}
				}
				assert.Equal(t, tc.want, billed)
			})
		}
	}
}

func TestOaiResponsesHandlerDeclaredToolsWithoutOutputCountZero(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body, err := common.Marshal(dto.OpenAIResponsesResponse{
		Tools: []map[string]any{
			{"type": "web_search_preview"},
			{"type": "file_search"},
		},
		Output: []dto.ResponsesOutput{
			{Type: "message", Role: "assistant"},
		},
		Usage: &dto.Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2},
	})
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

	info := &relaycommon.RelayInfo{
		OriginModelName: "gpt-5.1",
		ResponsesUsageInfo: &relaycommon.ResponsesUsageInfo{
			BuiltInTools: map[string]*relaycommon.BuildInToolInfo{
				dto.BuildInToolWebSearchPreview: {ToolName: dto.BuildInToolWebSearchPreview, CallCount: 0},
				dto.BuildInToolFileSearch:       {ToolName: dto.BuildInToolFileSearch, CallCount: 0},
			},
		},
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewReader(body)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}

	_, apiErr := OaiResponsesHandler(c, info, resp)
	require.Nil(t, apiErr)
	assert.Equal(t, 0, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolWebSearchPreview].CallCount)
	assert.Equal(t, 0, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolFileSearch].CallCount)
}

func TestOaiResponsesHandlerCountsCompletedImageGenerationOutputs(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body, err := common.Marshal(dto.OpenAIResponsesResponse{
		Status: []byte(`"completed"`),
		Output: []dto.ResponsesOutput{
			{
				Type:   dto.ResponsesOutputTypeImageGenerationCall,
				ID:     "img_1",
				Status: "completed",
				Result: "base64-a",
			},
			{
				Type:   dto.ResponsesOutputTypeImageGenerationCall,
				ID:     "img_2",
				Status: "completed",
				Result: "base64-b",
			},
			{
				Type:   dto.ResponsesOutputTypeImageGenerationCall,
				ID:     "img_empty",
				Status: "completed",
				Result: "",
			},
		},
		Usage: &dto.Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2},
	})
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	info := &relaycommon.RelayInfo{OriginModelName: "gpt-5.1"}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewReader(body)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}

	_, apiErr := OaiResponsesHandler(c, info, resp)
	require.Nil(t, apiErr)
	require.Contains(t, info.ResponsesUsageInfo.BuiltInTools, dto.BuildInToolImageGeneration)
	assert.Equal(t, 2, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolImageGeneration].CallCount)
	assert.False(t, c.GetBool("image_generation_call"))
}

func TestOaiResponsesHandlerCountsImageGenerationOnIncompleteStatus(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body, err := common.Marshal(dto.OpenAIResponsesResponse{
		Status: []byte(`"incomplete"`),
		Output: []dto.ResponsesOutput{
			{
				Type:   dto.ResponsesOutputTypeImageGenerationCall,
				ID:     "img_1",
				Status: "completed",
				Result: "base64-a",
			},
		},
		Usage: &dto.Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2},
	})
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	info := &relaycommon.RelayInfo{
		OriginModelName: "gpt-5.1",
		ResponsesUsageInfo: &relaycommon.ResponsesUsageInfo{
			BuiltInTools: map[string]*relaycommon.BuildInToolInfo{
				dto.BuildInToolImageGeneration: {ToolName: dto.BuildInToolImageGeneration, CallCount: 0},
			},
		},
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewReader(body)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}

	_, apiErr := OaiResponsesHandler(c, info, resp)
	require.Nil(t, apiErr)
	assert.Equal(t, 1, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolImageGeneration].CallCount)
}

func runResponsesImageBillingStream(t *testing.T, events ...string) *relaycommon.RelayInfo {
	t.Helper()
	gin.SetMode(gin.TestMode)
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() {
		constant.StreamingTimeout = oldTimeout
	})

	var body strings.Builder
	for _, event := range events {
		body.WriteString("data: ")
		body.WriteString(event)
		body.WriteString("\n\n")
	}
	body.WriteString("data: [DONE]\n\n")

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Set(common.RequestIdKey, "responses-image-billing-test")
	info := &relaycommon.RelayInfo{
		OriginModelName: "gpt-5.1",
		DisablePing:     true,
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "gpt-5.1",
		},
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body.String())),
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
	}

	_, apiErr := OaiResponsesStreamHandler(c, info, resp)
	require.Nil(t, apiErr)
	require.NotNil(t, info.ResponsesUsageInfo)
	require.Contains(t, info.ResponsesUsageInfo.BuiltInTools, dto.BuildInToolImageGeneration)
	return info
}

func TestOaiResponsesStreamHandlerDeduplicatesCompletedImageOutput(t *testing.T) {
	item := `{"type":"image_generation_call","id":"img_1","call_id":"call_1","status":"completed","result":"base64-a"}`
	info := runResponsesImageBillingStream(
		t,
		`{"type":"response.output_item.done","output_index":0,"item":`+item+`}`,
		`{"type":"response.completed","response":{"status":"completed","output":[`+item+`],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`,
	)

	assert.Equal(t, 1, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolImageGeneration].CallCount)

	// The same output slot can be repeated without an ID and with a different
	// payload; retaining output_index prevents a second charge in that case.
	info = runResponsesImageBillingStream(
		t,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"image_generation_call","status":"completed","result":"base64-a"}}`,
		`{"type":"response.completed","response":{"output":[{"type":"image_generation_call","status":"completed","result":"base64-b"}]}}`,
	)
	assert.Equal(t, 1, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolImageGeneration].CallCount)
}

func TestOaiResponsesStreamHandlerCountsImageOutputOnIncomplete(t *testing.T) {
	info := runResponsesImageBillingStream(
		t,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"image_generation_call","id":"img_1","status":"completed","result":"base64-a"}}`,
		`{"type":"response.incomplete","response":{"status":"incomplete"}}`,
	)

	assert.Equal(t, 1, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolImageGeneration].CallCount)
}

func TestOaiResponsesStreamHandlerDoesNotCountPartialImageEvent(t *testing.T) {
	info := runResponsesImageBillingStream(
		t,
		`{"type":"response.image_generation_call.partial_image","output_index":0,"partial_image_b64":"partial-bytes"}`,
		`{"type":"response.completed","response":{"status":"completed","output":[]}}`,
	)

	assert.Equal(t, 0, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolImageGeneration].CallCount)
}

// The 12h cache-write split reaches billing from JSON, stream and compaction
// responses. The usage is the OpenAI prompt caching guide example.
func TestOaiResponsesHandlersKeepCacheWriteTTLSplit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() {
		constant.StreamingTimeout = oldTimeout
	})

	const usage = `"usage":{"input_tokens":12000,"output_tokens":0,"total_tokens":12000,"input_tokens_details":{"cached_tokens":4000,"cache_write_tokens":7000,"cache_write_tokens_details":{"ttl_30m_tokens":3000,"ttl_12h_tokens":4000}}}`
	const response = `{"id":"resp_1","object":"response","model":"gpt-6-astra","status":"completed","output":[],` + usage + `}`
	for _, tt := range []struct {
		name, contentType, body string
	}{
		{"json", "application/json", response},
		{"stream", "text/event-stream", `data: {"type":"response.completed","response":` + response + "}\n\ndata: [DONE]\n\n"},
		{"compaction", "application/json", `{"id":"cmp_1","object":"response.compaction","output":[],` + usage + `}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			info := &relaycommon.RelayInfo{
				RelayFormat:     types.RelayFormatOpenAIResponses,
				OriginModelName: "gpt-6-astra",
				IsStream:        tt.name == "stream",
				DisablePing:     true,
				ChannelMeta:     &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeOpenAI, UpstreamModelName: "gpt-6-astra"},
			}
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(tt.body)),
				Header:     http.Header{"Content-Type": []string{tt.contentType}},
			}
			var usage *dto.Usage
			var apiErr *types.NewAPIError
			switch tt.name {
			case "json":
				usage, apiErr = OaiResponsesHandler(c, info, resp)
			case "stream":
				usage, apiErr = OaiResponsesStreamHandler(c, info, resp)
			default:
				usage, apiErr = OaiResponsesCompactionHandler(c, resp)
			}
			require.Nil(t, apiErr)
			require.NotNil(t, usage)
			assert.Equal(t, 12000, usage.PromptTokens)
			assert.Equal(t, 4000, usage.PromptTokensDetails.CachedTokens)
			assert.Equal(t, 7000, usage.PromptTokensDetails.CacheCreationTokensTotal())
			assert.Equal(t, 4000, usage.PromptTokensDetails.CacheWrite12hTokens())
		})
	}
}

func TestOaiResponsesCompactionHandlerForwardsBodyWithoutUsage(t *testing.T) {
	const body = `{ "created_at":1.7865886E9, "output":[{"type":"compaction","encrypted_content":"a\u002fb"}] }`
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	resp := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}

	usage, apiErr := OaiResponsesCompactionHandler(c, resp)
	require.Nil(t, apiErr)
	assert.Equal(t, &dto.Usage{}, usage)
	assert.Equal(t, body, w.Body.String())
}

func TestOaiResponsesCompactionHandlerValidatesBody(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"top-level null", ` null `},
		{"top-level array", `[]`},
		{"id", `{"id":7}`},
		{"object", `{"object":false}`},
		{"created_at", `{"created_at":"invalid"}`},
		{"usage", `{"usage":{"input_tokens":"invalid"}}`},
		{"malformed output", `{"output":[{"encrypted_content":}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			resp := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(tc.body))}
			usage, apiErr := OaiResponsesCompactionHandler(c, resp)
			require.NotNil(t, apiErr)
			if strings.TrimSpace(tc.body) != "null" {
				var full dto.OpenAIResponsesCompactionResponse
				decodeErr := common.Unmarshal([]byte(tc.body), &full)
				require.Error(t, decodeErr)
				assert.EqualError(t, apiErr, decodeErr.Error())
			}
			assert.Equal(t, types.ErrorCodeBadResponseBody, apiErr.GetErrorCode())
			assert.Equal(t, http.StatusInternalServerError, apiErr.StatusCode)
			assert.Nil(t, usage)
			assert.False(t, c.Writer.Written())
		})
	}
}

func TestOaiResponsesCompactionHandlerPreservesUpstreamError(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       types.OpenAIError
	}{
		{"object", `{"error":{"type":"invalid_request_error","code":"invalid_input","param":"input","message":"Invalid input"}}`,
			types.OpenAIError{Type: "invalid_request_error", Code: "invalid_input", Param: "input", Message: "Invalid input"}},
		{"string", `{"error":"Invalid input"}`, types.OpenAIError{Type: "error", Message: "Invalid input"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			resp := &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader(tc.body))}
			usage, apiErr := OaiResponsesCompactionHandler(c, resp)
			require.NotNil(t, apiErr)
			assert.Equal(t, tc.want, apiErr.ToOpenAIError())
			assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
			assert.Nil(t, usage)
			assert.False(t, c.Writer.Written())
		})
	}
}

func TestOaiResponsesHandlerRewritesSGLangCreatedAtToInt(t *testing.T) {
	gin.SetMode(gin.TestMode)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeSGLang},
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(`{"id":"resp_1","object":"response","created_at":1786588600.0,"status":"completed","output":[]}`)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}

	_, apiErr := OaiResponsesHandler(c, info, resp)
	require.Nil(t, apiErr)
	assert.Contains(t, w.Body.String(), `"created_at":1786588600`)
	assert.NotContains(t, w.Body.String(), `1786588600.0`)
}

func TestOaiResponsesStreamHandlerRewritesSGLangCreatedAtToInt(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() {
		constant.StreamingTimeout = oldTimeout
	})

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Set(common.RequestIdKey, "sglang-created-at-test")

	info := &relaycommon.RelayInfo{
		DisablePing: true,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType:       constant.ChannelTypeSGLang,
			UpstreamModelName: "served-model",
		},
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body: io.NopCloser(strings.NewReader(
			"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"created_at\":1.7865886E9,\"status\":\"completed\",\"output\":[]}}\n\n" +
				"data: [DONE]\n\n",
		)),
		Header: http.Header{"Content-Type": []string{"text/event-stream"}},
	}

	_, apiErr := OaiResponsesStreamHandler(c, info, resp)
	require.Nil(t, apiErr)
	assert.Contains(t, w.Body.String(), `"created_at":1786588600`)
	assert.NotContains(t, w.Body.String(), `1.7865886E9`)
	assert.NotContains(t, w.Body.String(), `1786588600.0`)
}

func TestOaiResponsesStreamHandlerKeepsNonSGLangCreatedAt(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() {
		constant.StreamingTimeout = oldTimeout
	})

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Set(common.RequestIdKey, "openai-created-at-test")

	info := &relaycommon.RelayInfo{
		DisablePing: true,
		ChannelMeta: &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeOpenAI, UpstreamModelName: "gpt-test"},
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body: io.NopCloser(strings.NewReader(
			"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"created_at\":1786588600.0,\"status\":\"completed\",\"output\":[]}}\n\n" +
				"data: [DONE]\n\n",
		)),
		Header: http.Header{"Content-Type": []string{"text/event-stream"}},
	}

	_, apiErr := OaiResponsesStreamHandler(c, info, resp)
	require.Nil(t, apiErr)
	assert.Contains(t, w.Body.String(), `1786588600.0`)
}

// A converted hosted web search reaches Azure and Xinference Chat Completions
// as web_search_options, like OpenAI; the upstream decides whether it applies.
// Azure Responses bills web search by tool_usage.web_search.num_requests (Bing
// transactions) under bing_web_search, and the explicit zeros silence the
// web_search_call items, which leaves one surcharge row.
func TestAzureHostedWebSearch(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() {
		constant.StreamingTimeout = oldTimeout
	})

	t.Run("Claude to Chat", func(t *testing.T) {
		const body = `{"model":"gpt-5.1","max_tokens":64,"messages":[{"role":"user","content":"Weather?"}],"tools":[{"type":"web_search_20250305","name":"web_search"}]}`
		for _, channelType := range []int{constant.ChannelTypeAzure, constant.ChannelTypeXinference, constant.ChannelTypeOpenAI} {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			info := &relaycommon.RelayInfo{
				RelayFormat: types.RelayFormatClaude,
				ChannelMeta: &relaycommon.ChannelMeta{ChannelType: channelType, UpstreamModelName: "gpt-5.1"},
			}
			adaptor := &Adaptor{}
			adaptor.Init(info)
			var request dto.ClaudeRequest
			require.NoError(t, common.UnmarshalJsonStr(body, &request))
			converted, err := adaptor.ConvertClaudeRequest(c, info, &request)
			require.NoError(t, err)
			wire, err := common.Marshal(converted)
			require.NoError(t, err)
			assert.True(t, strings.Contains(string(wire), `"web_search_options"`), channelType)
			var codes []string
			for _, diagnostic := range info.ConversionDiagnostics() {
				codes = append(codes, diagnostic.Code)
			}
			assert.False(t, slices.Contains(codes, "hosted_web_search_omitted"), channelType)
		}
	})

	const searchCall = `{"type":"web_search_call","status":"completed","action":{"type":"search","query":"go"}}`
	const usage = `"usage":{"input_tokens":10,"output_tokens":3,"total_tokens":13},"tool_usage":{"web_search":{"num_requests":5}}`
	output := strings.Repeat(searchCall+",", 3) + `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Go 1.25"}]}`
	tests := []struct {
		name        string
		contentType string
		body        string
	}{
		{
			name:        "json",
			contentType: "application/json",
			body:        `{"id":"resp_1","object":"response","model":"gpt-5.1","status":"completed","output":[` + output + `],` + usage + `}`,
		},
		{
			name:        "stream",
			contentType: "text/event-stream",
			body: strings.Repeat(`data: {"type":"response.output_item.done","output_index":0,"item":`+searchCall+"}\n\n", 3) +
				`data: {"type":"response.completed","response":{"id":"resp_1","object":"response","model":"gpt-5.1","status":"completed","output":[` + output + `],` + usage + "}}\n\ndata: [DONE]\n\n",
		},
	}
	for _, tt := range tests {
		t.Run("Responses "+tt.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			info := &relaycommon.RelayInfo{
				RelayMode:       relayconstant.RelayModeResponses,
				RelayFormat:     types.RelayFormatOpenAIResponses,
				OriginModelName: "gpt-5.1",
				IsStream:        tt.name == "stream",
				DisablePing:     true,
				ChannelMeta:     &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeAzure, UpstreamModelName: "gpt-5.1"},
			}
			adaptor := &Adaptor{}
			adaptor.Init(info)
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(tt.body)),
				Header:     http.Header{"Content-Type": []string{tt.contentType}},
			}
			var apiErr *types.NewAPIError
			if info.IsStream {
				_, apiErr = OaiResponsesStreamHandler(c, info, resp)
			} else {
				_, apiErr = OaiResponsesHandler(c, info, resp)
			}
			require.Nil(t, apiErr)
			billed := map[string]int{}
			for name, tool := range info.ResponsesUsageInfo.BuiltInTools {
				if tool.CallCount > 0 {
					billed[name] = tool.CallCount
				}
			}
			assert.Equal(t, map[string]int{"bing_web_search": 5}, billed)
		})
	}
}

func TestGenRelayInfoResponsesToolTypes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name  string
		tools string
		want  []string
	}{
		{"nested and repeated declarations", `[{"type":"function","parameters":{"type":"object","properties":{"items":{"type":"array","items":{"type":"string"}}}}},{"type":"web_search"},{"type":"web_search"}]`, []string{"function", "web_search"}},
		{"missing and null types", `[{},null,{"type":null}]`, []string{""}},
		{"scalar types", `[{"type":42},{"type":false}]`, []string{"42", "false"}},
		{"absent tools", "", nil},
		{"null tools", "null", nil},
		{"empty tools", "[]", nil},
		{"invalid JSON", `[{"type":"web_search"},`, nil},
		{"non-array tools", `{"type":"web_search"}`, nil},
		{"invalid entry retains other declarations", `[{"type":"web_search"},42,{"type":"file_search"}]`, []string{"web_search", "", "file_search"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			info := relaycommon.GenRelayInfoResponses(c, &dto.OpenAIResponsesRequest{Tools: common.RawMessage(tc.tools)})
			tools := info.ResponsesUsageInfo.BuiltInTools
			assert.Len(t, tools, len(tc.want))
			for _, name := range tc.want {
				require.Contains(t, tools, name)
				assert.Equal(t, &relaycommon.BuildInToolInfo{ToolName: name, CallCount: 0}, tools[name])
			}
		})
	}
}

func TestOaiResponsesHandlersPreserveWireData(t *testing.T) {
	const body = `{ "id":"resp_1", "object":"response", "model":"gpt-4o", "created_at":1786588600.0, "status":"completed", "tools":[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{"items":{"type":"array","items":{"type":"object","properties":{"value":{"type":"string","enum":["a","b"]}}}}},"required":["items"]}},{"type":"web_search"}], "metadata":{"nested":{"keep":[1,true,null]}}, "output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]}], "usage":{"input_tokens":20,"output_tokens":5,"total_tokens":25,"input_tokens_details":{"cached_tokens":4},"output_tokens_details":{"reasoning_tokens":2}} }`
	for _, mode := range []string{"json", "stream"} {
		t.Run(mode, func(t *testing.T) {
			stream := mode == "stream"
			payload, wantWire := body, body
			if stream {
				payload = `{"type":"response.completed","sequence_number":7,"response":` + body + `}`
				wantWire = "event: response.completed\ndata: " + payload + "\n\n"
			}
			w, info, usage, apiErr := runResponsesRelay(t, stream, payload)
			require.Nil(t, apiErr)
			require.NotNil(t, usage)
			assert.Equal(t, wantWire, w.Body.String())
			assert.Equal(t, 20, usage.PromptTokens)
			assert.Equal(t, 5, usage.CompletionTokens)
			assert.Equal(t, 25, usage.TotalTokens)
			assert.Equal(t, 4, usage.PromptTokensDetails.CachedTokens)
			assert.Equal(t, 2, usage.CompletionTokenDetails.ReasoningTokens)
			require.NotNil(t, info.ResponseModel)
			assert.Equal(t, "gpt-4o", info.ResponseModel.ReturnedModel)
			assert.NotContains(t, info.ResponsesUsageInfo.BuiltInTools, "web_search")
		})
	}
}

func TestOaiResponsesHandlersOwnRetainedMetadata(t *testing.T) {
	oldMode, oldTimeout := gin.Mode(), constant.StreamingTimeout
	gin.SetMode(gin.TestMode)
	constant.StreamingTimeout = 30
	t.Cleanup(func() {
		gin.SetMode(oldMode)
		constant.StreamingTimeout = oldTimeout
	})
	const toolName = "responses_owned_tool"
	operation_setting.SetToolPriceForTest(toolName, 1)
	t.Cleanup(func() { operation_setting.DeleteToolPriceForTest(toolName) })

	const body = `{"model":"returned-model","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},` +
		`"output":[{"type":"function_call","name":"responses_owned_tool","arguments":"{}"}],` +
		`"usage":{"input_tokens":5,"usage_source":"upstream-source","billing_usage":{"source":"oai_responses","openai_usage":{"input_tokens":5}}}}`
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			// The vendor reader receives the same buffer the handler decoded.
			var wire []byte
			info := &relaycommon.RelayInfo{
				DisablePing: true,
				VendorToolUsage: func(raw []byte) map[string]int {
					wire = raw
					return nil
				},
			}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			payload, handle := body, OaiResponsesHandler
			if stream {
				payload = `data: {"type":"response.incomplete","response":` + body + "}\n\ndata: [DONE]\n\n"
				handle = OaiResponsesStreamHandler
			}
			usage, apiErr := handle(c, info, &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(payload)),
			})
			require.Nil(t, apiErr)
			require.NotNil(t, info.ResponseModel)
			require.NotNil(t, usage)
			require.NotNil(t, usage.BillingUsage)
			retained := []string{info.ResponseModel.ReturnedModel, usage.UsageSource, usage.BillingUsage.Source}
			if stream {
				retained = append(retained, info.StreamStatus.OutcomeSnapshot().IncompleteReason)
			} else {
				tools := info.ResponsesUsageInfo.BuiltInTools
				require.Contains(t, tools, toolName)
				retained = append(retained, tools[toolName].ToolName)
			}
			for _, value := range retained {
				require.NotEmpty(t, value)
				offset := bytes.Index(wire, []byte(value))
				require.NotEqual(t, -1, offset)
				assert.NotSame(t, &wire[offset], unsafe.StringData(value), "%q retains the response buffer", value)
			}
		})
	}
}

func TestOaiResponsesStreamHandlerAccountingFields(t *testing.T) {
	for _, tc := range []struct {
		name             string
		payload          string
		promptTokens     int
		completionTokens int
		outcome          relaycommon.ResponseOutcome
		errorCode        string
		errorType        string
		incompleteReason string
	}{
		{
			name: "delta without response", payload: `{"type":"response.output_text.delta","delta":"hello"}`,
			promptTokens: 9, completionTokens: 1,
		},
		{
			name: "delta with null response", payload: `{"type":"response.output_text.delta","response":null,"delta":"hello"}`,
			promptTokens: 9, completionTokens: 1,
		},
		{
			name: "terminal output fallback", payload: `{"type":"response.completed","response":{"tools":null,"usage":null,"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]}]}}`,
			promptTokens: 9, completionTokens: 1, outcome: relaycommon.ResponseOutcomeCompleted,
		},
		{
			name: "failed status and structured error", payload: `{"type":"response.done","response":{"status":"failed","error":{"code":"provider_error","type":"server_error","message":"failed"}}}`,
			outcome: relaycommon.ResponseOutcomeFailed, errorCode: "provider_error", errorType: "server_error",
		},
		{
			name: "flat error without response", payload: `{"type":"error","code":"context_length_exceeded","message":"too long"}`,
			outcome: relaycommon.ResponseOutcomeFailed, errorCode: "context_length_exceeded",
		},
		{
			name: "incomplete reason", payload: `{"type":"response.incomplete","response":{"incomplete_details":{"reason":"max_output_tokens"}}}`,
			promptTokens: 9, outcome: relaycommon.ResponseOutcomeIncomplete, incompleteReason: "max_output_tokens",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, info, usage, apiErr := runResponsesRelay(t, true, tc.payload)
			require.Nil(t, apiErr)
			require.NotNil(t, usage)
			assert.Contains(t, w.Body.String(), "data: "+tc.payload+"\n\n")
			assert.Equal(t, tc.promptTokens, usage.PromptTokens)
			assert.Equal(t, tc.completionTokens, usage.CompletionTokens)
			assert.Equal(t, tc.promptTokens+tc.completionTokens, usage.TotalTokens)
			outcome := info.StreamStatus.OutcomeSnapshot()
			assert.False(t, outcome.HasErrors)
			assert.Equal(t, tc.outcome, outcome.Response)
			assert.Equal(t, tc.errorCode, outcome.ErrorCode)
			assert.Equal(t, tc.errorType, outcome.ErrorType)
			assert.Equal(t, tc.incompleteReason, outcome.IncompleteReason)
		})
	}
}

func TestOaiResponsesHandlersRejectInvalidJSON(t *testing.T) {
	for _, tc := range []struct {
		name  string
		body  string
		field string
	}{
		{"syntax error in skipped tools", `{"tools":[{"parameters":{"type":}}]}`, ""},
		{"invalid usage type", `{"usage":{"input_tokens":"invalid"}}`, "usage.input_tokens"},
	} {
		for _, mode := range []string{"json", "stream"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				stream := mode == "stream"
				payload := tc.body
				if stream {
					payload = `{"type":"response.completed","response":` + payload + `}`
				}
				w, info, usage, apiErr := runResponsesRelay(t, stream, payload)
				assert.Empty(t, w.Body.String())
				if stream {
					require.Nil(t, apiErr)
					require.NotNil(t, usage)
					assert.Zero(t, usage.TotalTokens)
					assert.Equal(t, 1, info.StreamStatus.TotalErrorCount())
					if tc.field != "" {
						require.Len(t, info.StreamStatus.Errors, 1)
						assert.Contains(t, info.StreamStatus.Errors[0].Message, "response."+tc.field)
					}
					return
				}
				require.NotNil(t, apiErr)
				assert.Nil(t, usage)
				assert.Equal(t, types.ErrorCodeBadResponseBody, apiErr.GetErrorCode())
				assert.Equal(t, http.StatusInternalServerError, apiErr.StatusCode)
				if tc.field != "" {
					assert.Contains(t, apiErr.Error(), tc.field)
				}
			})
		}
	}
}

func TestOaiResponsesHandlerPreservesUpstreamError(t *testing.T) {
	_, _, usage, apiErr := runResponsesRelay(t, false, `{"error":{"type":"server_error","code":"provider_error","message":"upstream failed","param":"model"},"tools":[]}`)
	require.NotNil(t, apiErr)
	assert.Nil(t, usage)
	oaiError := apiErr.ToOpenAIError()
	assert.Equal(t, "server_error", oaiError.Type)
	assert.Equal(t, "provider_error", oaiError.Code)
	assert.Equal(t, "upstream failed", oaiError.Message)
	assert.Equal(t, "model", oaiError.Param)
}

func runResponsesRelay(t *testing.T, stream bool, payload string) (*httptest.ResponseRecorder, *relaycommon.RelayInfo, *dto.Usage, *types.NewAPIError) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	info := &relaycommon.RelayInfo{
		OriginModelName: "gpt-4o",
		DisablePing:     true,
		ChannelMeta:     &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeOpenAI, UpstreamModelName: "gpt-4o"},
	}
	info.SetEstimatePromptTokens(9)
	contentType := "application/json"
	if stream {
		payload = "data: " + payload + "\n\ndata: [DONE]\n\n"
		contentType = "text/event-stream"
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(payload)),
		Header:     http.Header{"Content-Type": []string{contentType}},
	}
	var usage *dto.Usage
	var apiErr *types.NewAPIError
	if stream {
		usage, apiErr = OaiResponsesStreamHandler(c, info, resp)
	} else {
		usage, apiErr = OaiResponsesHandler(c, info, resp)
	}
	return w, info, usage, apiErr
}
