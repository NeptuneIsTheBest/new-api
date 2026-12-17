package relay

import (
	"cmp"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	openaichannel "github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relay/requestplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/setting/request_plugin_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type readerOnlyResponsesStorage struct{ common.BodyStorage }

func (readerOnlyResponsesStorage) Bytes() ([]byte, error) {
	return nil, errors.New("disk passthrough body must be streamed")
}

func TestResponsesHTTPPrewarmPassthrough(t *testing.T) {
	previous := common.GetDiskCacheConfig()
	t.Cleanup(func() { common.SetDiskCacheConfig(previous) })
	const base = `{"model":"test","input":"hello",`
	const options = `"prompt_cache_options":{"prewarm":true}`
	image := `"input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,` + strings.Repeat("A", 256<<10) + `"}]}]`
	for _, backend := range []string{"memory", "disk"} {
		t.Run(backend, func(t *testing.T) {
			disk := backend == "disk"
			common.SetDiskCacheConfig(common.DiskCacheConfig{Enabled: disk, ThresholdMB: 0, MaxSizeMB: 8, Path: t.TempDir()})
			for _, tc := range []struct {
				name, body, contentType string
				want                    bool
			}{
				{name: "large image after options", body: `{"model":"test",` + options + "," + image + "}", want: true},
				{name: "override after large image", body: `{"model":"test",` + options + "," + image + `,"prompt_cache_options":{"prewarm":false}}`},
				{name: "field after options", body: base + options + `,"stream":false}`, want: true},
				{name: "trailing newline", body: base + options + "}\r\n", want: true},
				{name: "escaped duplicate keys", body: base + `"prompt_cache_options":null,"prompt_cache_\u006fptions":{"prewarm":false,"pre\u0077arm":true}}`, want: true},
				{name: "case variants ignored", body: base + `"prompt_cache_options":{"prewarm":true,"Prewarm":false},"Prompt_Cache_Options":null}`, want: true},
				{name: "last options empty", body: base + options + `,"prompt_cache_options":{}}`},
				{name: "last options array", body: base + options + `,"prompt_cache_options":[{"prewarm":true}]}`},
				{name: "last prewarm is a string", body: base + `"prompt_cache_options":{"prewarm":true,"prewarm":"true"}}`},
				{name: "nested lookalikes", body: base + `"prompt_cache_options":{"other":{"prewarm":true}},"other":{"prompt_cache_options":{"prewarm":true}}}`},
				{name: "form field", body: "model=test&input=hello&prompt_cache_options=%7B%22prewarm%22%3Atrue%7D", contentType: gin.MIMEPOSTForm},
			} {
				t.Run(tc.name, func(t *testing.T) {
					c, _ := gin.CreateTestContext(httptest.NewRecorder())
					c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(tc.body))
					c.Request.Header.Set("Content-Type", cmp.Or(tc.contentType, gin.MIMEJSON))
					t.Cleanup(func() { common.CleanupBodyStorage(c) })
					req, err := helper.GetAndValidateResponsesRequest(c)
					require.NoError(t, err)

					storage, err := common.GetBodyStorage(c)
					require.NoError(t, err)
					require.Equal(t, disk, storage.IsDisk())
					if disk {
						storage = readerOnlyResponsesStorage{storage}
					}
					warmup, err := responsesHTTPPrewarm(nil, storage, req.PromptCacheOptions)
					require.NoError(t, err)
					assert.Equal(t, tc.want, warmup)
					replayed, err := io.ReadAll(c.Request.Body)
					require.NoError(t, err)
					assert.Equal(t, tc.body, string(replayed))
				})
			}
		})
	}
}

// Return an upstream error after capturing the request so forwarding tests
// exercise ResponsesHelper without entering quota settlement.
func newResponsesCaptureUpstream(t *testing.T) (string, <-chan []byte) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	captured := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		select {
		case captured <- body:
		default:
			http.Error(w, "unexpected additional upstream request", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"type":"invalid_request_error","code":"request_captured","message":"Captured request"}}`)
	}))
	t.Cleanup(server.Close)
	return server.URL, captured
}

func captureResponsesRequest(t *testing.T, c *gin.Context, info *relaycommon.RelayInfo, captured <-chan []byte) []byte {
	t.Helper()
	apiErr := ResponsesHelper(c, info)
	require.NotNil(t, apiErr)
	require.Equal(t, "request_captured", string(apiErr.GetErrorCode()), "%v", apiErr)
	require.NotEmpty(t, captured, "upstream did not receive the request")
	return <-captured
}

func newResponsesHTTPTestRequest(t *testing.T, upstream, path, body string) (*gin.Context, *relaycommon.RelayInfo) {
	t.Helper()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	c.Request.Header.Set("Content-Type", gin.MIMEJSON)
	t.Cleanup(func() { common.CleanupBodyStorage(c) })
	common.SetContextKey(c, constant.ContextKeyOriginalModel, "gpt-test")
	common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeOpenAI)
	common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, upstream)
	var format types.RelayFormat = types.RelayFormatOpenAIResponses
	if path == "/v1/responses/compact" {
		format = types.RelayFormatOpenAIResponsesCompaction
	}
	req, err := helper.GetAndValidateRequest(c, format)
	require.NoError(t, err)
	info, err := relaycommon.GenRelayInfo(c, format, req, nil)
	require.NoError(t, err)
	return c, info
}

func TestResponsesOfficialRequestFields(t *testing.T) {
	// Exercise the complete field sets at the HTTP boundary. The capture server
	// deliberately doesn't enforce model-specific combinations of options.
	const tools = `[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{}},"strict":false}]`
	const shared = `"model":"gpt-test","input":"hello","instructions":"Be brief",
		"image":{"context_compression":"enabled"},"previous_response_id":"resp_1",
		"prompt_cache_key":"key","prompt_cache_options":{"mode":"explicit","ttl":"30m"},
		"prompt_cache_retention":"24h","safety_identifier":"client-1","service_tier":"default",
		"reasoning":{"mode":"standard","context":"auto","summary":"detailed","generate_summary":"auto",
			"experimental":{"persistent":{"deadline":"24h"}}},"tools":` + tools
	const create = `{` + shared + `,
		"access_programs":{"cyber":"standard"},"background":false,"background_options":{"completion_window":"soonest"},
		"context_management":[{"type":"compaction","compact_threshold":4096}],"conversation":"conv_1",
		"include":["reasoning.encrypted_content"],"max_output_tokens":128,"max_tool_calls":1,
		"metadata":{"source":"test"},"moderation":{"model":"omni-moderation-latest"},"parallel_tool_calls":false,
		"prompt":{"id":"pmpt_1"},"storage_routing":{"routing_key":"tenant-1"},"store":false,
		"stream":true,"stream_options":{"include_obfuscation":false},"temperature":0,
		"text":{"format":{"type":"text"}},"tool_choice":"auto","top_logprobs":0,"top_p":0,
		"truncation":"auto","user":"user-1"}`

	settings := model_setting.GetGlobalSettings()
	previous := settings.PassThroughRequestEnabled
	t.Cleanup(func() { settings.PassThroughRequestEnabled = previous })
	upstream, captured := newResponsesCaptureUpstream(t)
	for _, endpoint := range []struct {
		path, body string
		fields     int
	}{
		{"/v1/responses", create, 35},
		{"/v1/responses/compact", `{` + shared + `}`, 12},
	} {
		for _, mode := range []struct {
			name                    string
			other                   dto.ChannelOtherSettings
			channelPass, globalPass bool
			filtered                []string
		}{
			{name: "default", filtered: []string{"service_tier", "safety_identifier", "stream_options"}},
			{
				name:  "allow fields",
				other: dto.ChannelOtherSettings{AllowServiceTier: true, AllowSafetyIdentifier: true, AllowIncludeObfuscation: true},
			},
			{
				name:     "disable store preserves opt-out",
				other:    dto.ChannelOtherSettings{DisableStore: true, AllowSafetyIdentifier: true},
				filtered: []string{"service_tier", "stream_options"},
			},
			{name: "channel passthrough", channelPass: true},
			{name: "global passthrough", globalPass: true},
		} {
			t.Run(strings.TrimPrefix(endpoint.path, "/v1/")+"/"+mode.name, func(t *testing.T) {
				settings.PassThroughRequestEnabled = mode.globalPass
				c, info := newResponsesHTTPTestRequest(t, upstream, endpoint.path, endpoint.body)
				common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{PassThroughBodyEnabled: mode.channelPass})
				common.SetContextKey(c, constant.ContextKeyChannelOtherSetting, mode.other)
				wire := captureResponsesRequest(t, c, info, captured)
				if mode.channelPass || mode.globalPass {
					assert.Equal(t, endpoint.body, string(wire))
					return
				}
				var want, got map[string]any
				require.NoError(t, common.UnmarshalJsonStr(endpoint.body, &want))
				require.Len(t, want, endpoint.fields)
				delete(want, "background")
				delete(want, "background_options")
				for _, key := range mode.filtered {
					delete(want, key)
				}
				require.NoError(t, common.Unmarshal(wire, &got))
				assert.Equal(t, want, got)
				assert.Equal(t, 1, strings.Count(info.Request.GetTokenCountMeta().CombineText, tools))
			})
		}
	}
}

func TestResponsesOptionalFields(t *testing.T) {
	settings := model_setting.GetGlobalSettings()
	previous := settings.PassThroughRequestEnabled
	t.Cleanup(func() { settings.PassThroughRequestEnabled = previous })
	settings.PassThroughRequestEnabled = false
	upstream, captured := newResponsesCaptureUpstream(t)
	for _, tc := range []struct{ path, body string }{
		{"/v1/responses", `{"model":"gpt-test","input":"hello"}`},
		{"/v1/responses", `{"model":"gpt-test","input":"hello","storage_routing":null}`},
		{"/v1/responses/compact", `{"model":"gpt-test","input":"hello"}`},
		{"/v1/responses/compact", `{"model":"gpt-test","input":"hello","safety_identifier":"","reasoning":{"generate_summary":""}}`},
	} {
		c, info := newResponsesHTTPTestRequest(t, upstream, tc.path, tc.body)
		common.SetContextKey(c, constant.ContextKeyChannelOtherSetting, dto.ChannelOtherSettings{AllowSafetyIdentifier: true})
		wire := captureResponsesRequest(t, c, info, captured)
		assert.JSONEq(t, tc.body, string(wire), tc.path)
	}
}

func TestResponsesCompactReasoningRetry(t *testing.T) {
	settings := model_setting.GetGlobalSettings()
	previous := settings.PassThroughRequestEnabled
	t.Cleanup(func() { settings.PassThroughRequestEnabled = previous })
	settings.PassThroughRequestEnabled = false
	upstream, captured := newResponsesCaptureUpstream(t)
	const body = `{"model":"gpt-test","input":"hi","parallel_tool_calls":false,"tools":[],
		"reasoning":{"effort":"low","generate_summary":"concise"},"text":{"verbosity":"high"}}`
	c, info := newResponsesHTTPTestRequest(t, upstream, "/v1/responses/compact", body)
	for _, attempt := range []struct{ mapping, effort string }{
		{`{"gpt-test":"gpt-test@thinking:on@effort:high"}`, "high"},
		{"", "low"},
	} {
		c.Set("model_mapping", attempt.mapping)
		wire := captureResponsesRequest(t, c, info, captured)
		assert.JSONEq(t, `{"model":"gpt-test","input":"hi","parallel_tool_calls":false,"tools":[],
			"reasoning":{"effort":"`+attempt.effort+`","generate_summary":"concise"}}`, string(wire))
	}
}

func TestResponsesImageContextCompressionForwarding(t *testing.T) {
	settings := model_setting.GetGlobalSettings()
	previous := settings.PassThroughRequestEnabled
	t.Cleanup(func() { settings.PassThroughRequestEnabled = previous })
	upstream, captured := newResponsesCaptureUpstream(t)
	for _, transport := range []string{"http", "compact", "websocket flat", "websocket wrapped"} {
		for _, tc := range []struct {
			name, image, override, want           string
			passthrough, globalPassthrough, codex bool
		}{
			{name: "auto", image: `{"context_compression":"auto"}`},
			{name: "enabled", image: `{"context_compression":"enabled"}`},
			{name: "disabled", image: `{"context_compression":"disabled"}`},
			{name: "omitted"},
			{name: "null", image: `null`},
			{name: "empty", image: `{}`},
			{name: "extension", image: `{"context_compression":"enabled","future":{"flag":false}}`},
			{name: "upstream validation", image: `{"context_compression":"future_policy"}`},
			{name: "channel passthrough", image: `{"context_compression":"disabled"}`, passthrough: true},
			{name: "global passthrough", image: `{"context_compression":"enabled"}`, globalPassthrough: true},
			{name: "override", image: `{"context_compression":"disabled","future":true}`, override: "enabled", want: `{"context_compression":"enabled","future":true}`},
			{name: "codex", image: `{"context_compression":"enabled"}`, codex: true},
		} {
			t.Run(transport+"/"+tc.name, func(t *testing.T) {
				settings.PassThroughRequestEnabled = tc.globalPassthrough
				raw := `{"model":"gpt-test","input":"hello"`
				if tc.image != "" {
					raw += `,"image":` + tc.image
				}
				raw += `}`
				path := "/v1/responses"
				var format types.RelayFormat = types.RelayFormatOpenAIResponses
				if transport == "compact" {
					path += "/compact"
					format = types.RelayFormatOpenAIResponsesCompaction
				}
				var create responsesWSCreateRequest
				isWebSocket := strings.HasPrefix(transport, "websocket")
				if isWebSocket {
					event := `{"type":"response.create",` + raw[1:]
					if transport == "websocket wrapped" {
						event = `{"type":"response.create","response":` + raw + `}`
					}
					var err error
					create, _, err = normalizeResponsesWSTestMessage([]byte(event))
					require.NoError(t, err)
					raw = string(create.Body)
				}
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(raw))
				c.Request.Header.Set("Content-Type", "application/json")
				t.Cleanup(func() { common.CleanupBodyStorage(c) })
				common.SetContextKey(c, constant.ContextKeyOriginalModel, "gpt-test")
				channelType := constant.ChannelTypeOpenAI
				if tc.codex {
					channelType = constant.ChannelTypeCodex
					common.SetContextKey(c, constant.ContextKeyChannelKey, `{"access_token":"test-access-token","account_id":"test-account"}`)
				}
				common.SetContextKey(c, constant.ContextKeyChannelType, channelType)
				common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, upstream)
				common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{PassThroughBodyEnabled: tc.passthrough})
				if tc.override != "" {
					common.SetContextKey(c, constant.ContextKeyChannelParamOverride, map[string]any{
						"operations": []any{map[string]any{"path": "image.context_compression", "mode": "set", "value": tc.override}},
					})
				}
				var wire []byte
				if isWebSocket {
					info := relaycommon.GenRelayInfoResponses(c, &create.Request)
					var apiErr *types.NewAPIError
					create.StreamID = "image-test"
					wire, apiErr = buildResponsesWSCreatePayload(c, info, &create)
					require.Nil(t, apiErr)
					assert.Equal(t, "response.create", gjson.GetBytes(wire, "type").String())
					assert.Equal(t, "image-test", gjson.GetBytes(wire, "stream_id").String())
				} else {
					req, err := helper.GetAndValidateRequest(c, format)
					require.NoError(t, err)
					info, err := relaycommon.GenRelayInfo(c, format, req, nil)
					require.NoError(t, err)
					wire = captureResponsesRequest(t, c, info, captured)
				}
				want := tc.image
				if tc.override != "" {
					want = tc.want
				}
				if want == "" {
					assert.False(t, gjson.GetBytes(wire, "image").Exists())
				} else {
					assert.JSONEq(t, want, gjson.GetBytes(wire, "image").Raw)
				}
			})
		}
	}
}

func TestResponsesNativeOptionsRejectCrossProtocol(t *testing.T) {
	settings := model_setting.GetGlobalSettings()
	previous := settings.PassThroughRequestEnabled
	t.Cleanup(func() { settings.PassThroughRequestEnabled = previous })
	settings.PassThroughRequestEnabled = false
	upstream, captured := newResponsesCaptureUpstream(t)
	for _, target := range []struct {
		format      types.RelayFormat
		channelType int
	}{
		{types.RelayFormatOpenAI, constant.ChannelTypeAdvancedCustom},
		{types.RelayFormatClaude, constant.ChannelTypeAnthropic},
		{types.RelayFormatGemini, constant.ChannelTypeGemini},
	} {
		for _, tc := range []struct {
			fields   string
			rejected []string
		}{
			{"", nil},
			{`,"image":null,"storage_routing":null`, nil},
			{`,"image":{}`, []string{"image"}},
			{`,"image":{"context_compression":"auto"}`, []string{"image"}},
			{`,"image":{"context_compression":"enabled"}`, []string{"image"}},
			{`,"image":{"context_compression":"disabled"}`, []string{"image"}},
			{`,"storage_routing":{}`, []string{"storage_routing"}},
			{`,"storage_routing":{"routing_key":"tenant-1"}`, []string{"storage_routing"}},
			{`,"image":{},"storage_routing":{}`, []string{"image", "storage_routing"}},
		} {
			t.Run(string(target.format)+"/"+tc.fields, func(t *testing.T) {
				raw := `{"model":"gpt-test","input":"hello"` + tc.fields + `}`
				c, info := newResponsesHTTPTestRequest(t, upstream, "/v1/responses", raw)
				common.SetContextKey(c, constant.ContextKeyChannelType, target.channelType)
				common.SetContextKey(c, constant.ContextKeyChannelOtherSetting, dto.ChannelOtherSettings{
					ToolLossPolicy: string(types.ConversionLossPolicyAllow),
					AdvancedCustom: &dto.AdvancedCustomConfig{Routes: []dto.AdvancedCustomRoute{{
						IncomingPath: "/v1/responses", UpstreamPath: "/v1/chat/completions", Converter: relayconvert.ConverterOpenAIResponsesToOpenAIChat,
					}}},
				})
				if len(tc.rejected) == 0 {
					wire := captureResponsesRequest(t, c, info, captured)
					assert.False(t, gjson.GetBytes(wire, "image").Exists())
					assert.False(t, gjson.GetBytes(wire, "storage_routing").Exists())
					return
				}
				apiErr := ResponsesHelper(c, info)
				require.NotNil(t, apiErr)
				assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
				assert.Equal(t, types.ErrorCodeConvertRequestFailed, apiErr.GetErrorCode())
				assert.True(t, types.IsSkipRetryError(apiErr))
				var loss *types.ConversionLossError
				require.ErrorAs(t, apiErr, &loss)
				var paths []string
				for _, diagnostic := range loss.Diagnostics {
					paths = append(paths, diagnostic.Path)
					assert.Equal(t, types.RelayFormatOpenAIResponses, string(diagnostic.From))
					assert.Equal(t, target.format, diagnostic.To)
				}
				assert.ElementsMatch(t, tc.rejected, paths)
				assert.Empty(t, captured, "rejected options must not reach upstream")
			})
		}
	}
}

func TestResponsesImageContextCompressionResponseForwarding(t *testing.T) {
	previousTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = previousTimeout })
	for _, mode := range []string{"json", "stream", "compact"} {
		for _, policy := range []string{"enabled", "disabled"} {
			t.Run(mode+"/"+policy, func(t *testing.T) {
				object := "response"
				if mode == "compact" {
					object = "response.compaction"
				}
				body := `{"id":"resp_1","object":"` + object + `","model":"gpt-test","status":"completed","image":{"context_compression":"` + policy + `","future":true},"output":[],"usage":{"input_tokens":20,"output_tokens":5,"total_tokens":25}}`
				contentType, want := "application/json", body
				if mode == "stream" {
					event := `{"type":"response.completed","response":` + body + `}`
					body = "data: " + event + "\n\ndata: [DONE]\n\n"
					want = "event: response.completed\ndata: " + event + "\n\n"
					contentType = "text/event-stream"
				}
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				info := &relaycommon.RelayInfo{
					RelayFormat: types.RelayFormatOpenAIResponses,
					IsStream:    mode == "stream",
					DisablePing: true,
					ChannelMeta: &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeOpenAI, UpstreamModelName: "gpt-test"},
				}
				resp := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{contentType}}}
				var usage *dto.Usage
				var apiErr *types.NewAPIError
				switch mode {
				case "stream":
					usage, apiErr = openaichannel.OaiResponsesStreamHandler(c, info, resp)
				case "compact":
					usage, apiErr = openaichannel.OaiResponsesCompactionHandler(c, resp)
				default:
					usage, apiErr = openaichannel.OaiResponsesHandler(c, info, resp)
				}
				require.Nil(t, apiErr)
				assert.Equal(t, want, w.Body.String())
				require.NotNil(t, usage)
				assert.Equal(t, 20, usage.PromptTokens)
				assert.Equal(t, 5, usage.CompletionTokens)
				assert.Equal(t, 25, usage.TotalTokens)
			})
		}
	}
}

func TestPrepareResponsesRequestDeepSeekEffectiveReasoning(t *testing.T) {
	settings := model_setting.GetGlobalSettings()
	previous := settings.PassThroughRequestEnabled
	t.Cleanup(func() { settings.PassThroughRequestEnabled = previous })
	settings.PassThroughRequestEnabled = false
	const input = `[{"type":"function_call","call_id":"c1","name":"lookup","arguments":"{}"}]`
	for _, tc := range []struct {
		name, effort, override, endpoint         string
		passthrough, replaceInput, wantReasoning bool
		globalPassthrough                        bool
	}{
		{name: "override enables thinking", effort: "none", override: "high", wantReasoning: true},
		{name: "override disables thinking", effort: "high", override: "none"},
		{name: "override replaces history", effort: "high", override: "high", replaceInput: true, wantReasoning: true},
		{name: "no override", effort: "high", wantReasoning: true},
		{name: "thinking disabled", effort: "none"},
		{name: "third party endpoint", effort: "none", override: "high", endpoint: "https://other.example"},
		{name: "passthrough bypasses overrides and normalization", effort: "none", override: "high", passthrough: true},
		{name: "global passthrough bypasses normalization", effort: "high", globalPassthrough: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings.PassThroughRequestEnabled = tc.globalPassthrough
			endpoint := tc.endpoint
			if endpoint == "" {
				endpoint = "https://API.DEEPSEEK.COM:443/v1"
			}
			raw := `{"model":"deepseek-flash","reasoning":{"effort":"` + tc.effort + `"},"input":` + input + `}`
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(raw))
			c.Request.Header.Set("Content-Type", "application/json")
			t.Cleanup(func() { common.CleanupBodyStorage(c) })
			common.SetContextKey(c, constant.ContextKeyOriginalModel, "deepseek-flash")
			common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeDeepSeek)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, endpoint)
			common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{PassThroughBodyEnabled: tc.passthrough})
			if tc.override != "" {
				ops := []any{map[string]any{"path": "reasoning.effort", "mode": "set", "value": tc.override}, map[string]any{"path": "vendor_extension", "mode": "set", "value": "preserved"}}
				if tc.replaceInput {
					var replacement any
					require.NoError(t, common.Unmarshal([]byte(input), &replacement))
					ops = append(ops, map[string]any{"path": "input", "mode": "set", "value": replacement})
				}
				common.SetContextKey(c, constant.ContextKeyChannelParamOverride, map[string]any{"operations": ops})
			}
			var req dto.OpenAIResponsesRequest
			require.NoError(t, common.Unmarshal([]byte(raw), &req))
			info := relaycommon.GenRelayInfoResponses(c, &req)
			_, body, closer, apiErr := PrepareResponsesRequest(c, info, &req)
			require.Nil(t, apiErr)
			t.Cleanup(func() { require.NoError(t, closer.Close()) })
			wire, err := io.ReadAll(body)
			require.NoError(t, err)
			wsInfo := relaycommon.GenRelayInfoResponses(c, &req)
			event, wsErr := buildResponsesWSCreatePayload(c, wsInfo, &responsesWSCreateRequest{Request: req, StreamID: "deepseek-test"})
			require.Nil(t, wsErr)
			assert.Equal(t, "response.create", gjson.GetBytes(event, "type").String())
			assert.Equal(t, "deepseek-test", gjson.GetBytes(event, "stream_id").String())
			assert.JSONEq(t, gjson.GetBytes(wire, "input").Raw, gjson.GetBytes(event, "input").Raw)
			assert.JSONEq(t, gjson.GetBytes(wire, "reasoning").Raw, gjson.GetBytes(event, "reasoning").Raw)
			assert.JSONEq(t, input, string(req.Input))
			assert.Equal(t, tc.effort, req.Reasoning.Effort)
			if tc.passthrough || tc.globalPassthrough {
				assert.JSONEq(t, raw, string(wire))
				return
			}
			wantEffort := tc.effort
			if tc.override != "" {
				wantEffort = tc.override
				assert.Equal(t, "preserved", gjson.GetBytes(wire, "vendor_extension").String())
			}
			assert.Equal(t, wantEffort, gjson.GetBytes(wire, "reasoning.effort").String())
			if tc.wantReasoning {
				assert.Equal(t, "reasoning", gjson.GetBytes(wire, "input.0.type").String())
				assert.Equal(t, " ", gjson.GetBytes(wire, "input.0.content.0.text").String())
				assert.Equal(t, "function_call", gjson.GetBytes(wire, "input.1.type").String())
			} else {
				assert.JSONEq(t, input, gjson.GetBytes(wire, "input").Raw)
			}
		})
	}
}

// finalizedEgressPlugin rejects a body whose first input item is reasoning,
// which only the DeepSeek finalizer adds to the test request.
const finalizedEgressPlugin = `export const meta = {apiVersion: 1, key: "rp-finalized-egress", name: "Finalized egress", version: "1.0.0", author: {name: "Test"}};
export function egress(ctx, req) {
  const input = req.body && req.body.input;
  if (Array.isArray(input) && input.length && input[0].type === "reasoning") {
    return {action: "reject", code: "finalized.seen", message: "Egress saw the finalized body"};
  }
  return {action: "continue"};
}`

func TestPrepareResponsesRequestEgressReadsTheFinalizedBody(t *testing.T) {
	settings := model_setting.GetGlobalSettings()
	previous := settings.PassThroughRequestEnabled
	t.Cleanup(func() { settings.PassThroughRequestEnabled = previous })
	settings.PassThroughRequestEnabled = false
	require.NoError(t, i18n.Init())
	plugin, err := jsplugin.DefaultRegistry.Register(finalizedEgressPlugin, jsplugin.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = jsplugin.DefaultRegistry.Unregister(plugin.Meta.Key) })
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{request_plugin_setting.InstancesOption: `[{"id":"fe","name":"Finalized","plugin":"rp-finalized-egress","enabled":true,"global":true}]`}))
	t.Cleanup(func() {
		require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{request_plugin_setting.InstancesOption: "[]"}))
	})

	raw := `{"model":"deepseek-flash","reasoning":{"effort":"high"},"input":[{"type":"function_call","call_id":"c1","name":"lookup","arguments":"{}"}]}`
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(raw))
	c.Request.Header.Set("Content-Type", "application/json")
	t.Cleanup(func() { common.CleanupBodyStorage(c) })
	common.SetContextKey(c, constant.ContextKeyOriginalModel, "deepseek-flash")
	common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeDeepSeek)
	common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, "https://api.deepseek.com")
	common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{})
	_, _, apiErr := requestplugin.Ingress(c, types.RelayFormatOpenAIResponses)
	require.Nil(t, apiErr)
	var req dto.OpenAIResponsesRequest
	require.NoError(t, common.Unmarshal([]byte(raw), &req))
	info := relaycommon.GenRelayInfoResponses(c, &req)
	_, _, closer, apiErr := PrepareResponsesRequest(c, info, &req)
	if closer != nil {
		t.Cleanup(func() { _ = closer.Close() })
	}
	require.NotNil(t, apiErr, "egress must read the reasoning item the finalizer added")
	assert.Equal(t, types.ErrorCodeRequestRejected, apiErr.GetErrorCode())
}
