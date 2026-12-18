package controller

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay"
	"github.com/QuantumNous/new-api/relay/channel"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type delayedRelayTransport struct {
	headerDelay time.Duration
	body        string
	sse         bool
	failFirst   bool
	hosts       []string
}

func (tr *delayedRelayTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	tr.hosts = append(tr.hosts, req.URL.Host)
	fail := tr.failFirst && len(tr.hosts) == 1
	// The virtual clock crosses one idle interval before the failed attempt's
	// headers, and another while each response body is being read.
	const delay = 1500 * time.Millisecond
	if fail {
		time.Sleep(delay)
	} else {
		time.Sleep(tr.headerDelay)
	}
	reader, writer := io.Pipe()
	time.AfterFunc(delay, func() {
		if fail {
			_ = writer.CloseWithError(io.ErrUnexpectedEOF)
			return
		}
		defer writer.Close()
		_, _ = io.WriteString(writer, tr.body)
	})
	contentType := "application/json"
	if tr.sse {
		contentType = "text/event-stream"
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}}, Body: reader}, nil
}

func TestRelayImageKeepAlive(t *testing.T) {
	user, token := setupResponsesWSRequestTest(t)
	require.NoError(t, model.DB.AutoMigrate(&model.Channel{}, &model.Ability{}))
	const modelName = "image-keepalive"
	fallback := model.Channel{
		Type: constant.ChannelTypeXai, Key: "test", Name: modelName, Models: modelName,
		Status: common.ChannelStatusEnabled, Group: "default", BaseURL: common.GetPointer("https://retry.example"),
	}
	require.NoError(t, model.DB.Create(&fallback).Error)
	t.Cleanup(func() {
		require.NoError(t, model.DB.Where("channel_id = ?", fallback.Id).Delete(&model.Ability{}).Error)
		require.NoError(t, model.DB.Delete(&fallback).Error)
	})
	require.NoError(t, model.DB.Create(&model.Ability{ChannelId: fallback.Id, Group: "default", Model: modelName, Enabled: true}).Error)

	service.InitHttpClient()
	client := service.GetHttpClient()
	settings := operation_setting.GetGeneralSetting()
	enabled, interval := settings.PingIntervalEnabled, settings.PingIntervalSeconds
	transport, prices := client.Transport, ratio_setting.ModelPrice2JSONString()
	batch, logs, errorLogs := common.BatchUpdateEnabled, common.LogConsumeEnabled, constant.ErrorLogEnabled
	retries, unit, timeout := common.RetryTimes, common.QuotaPerUnit, constant.StreamingTimeout
	t.Cleanup(func() {
		settings.PingIntervalEnabled, settings.PingIntervalSeconds = enabled, interval
		client.Transport = transport
		common.BatchUpdateEnabled, common.LogConsumeEnabled, constant.ErrorLogEnabled = batch, logs, errorLogs
		common.RetryTimes, common.QuotaPerUnit, constant.StreamingTimeout = retries, unit, timeout
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(prices))
	})
	settings.PingIntervalSeconds = 1
	common.BatchUpdateEnabled, common.LogConsumeEnabled, constant.ErrorLogEnabled = false, false, false
	common.RetryTimes, common.QuotaPerUnit, constant.StreamingTimeout = 1, 1000, 30
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"image-keepalive":0.005}`))

	const image = `{"data":[{"b64_json":"image"}]}`
	const completed = "event: image_generation.completed\ndata: " + `{"type":"image_generation.completed","b64_json":"image"}` + "\n\ndata: [DONE]\n\n"
	const generations = "/v1/images/generations"
	const edits = "/v1/images/edits"
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			name, path                         string
			channelType                        int
			upstream                           delayedRelayTransport
			nonStreaming, disablePing, wantSSE bool
		}{
			{name: "xAI generation", path: generations, channelType: constant.ChannelTypeXai, upstream: delayedRelayTransport{body: image}},
			{name: "xAI edit", path: edits, channelType: constant.ChannelTypeXai, upstream: delayedRelayTransport{body: image}},
			{name: "MiniMax generation", path: generations, channelType: constant.ChannelTypeMiniMax, upstream: delayedRelayTransport{body: `{"data":{"image_base64":["image"]}}`}},
			{name: "retry on xAI", path: generations, channelType: constant.ChannelTypeOpenAI, upstream: delayedRelayTransport{body: image, failFirst: true}},
			{name: "OpenAI non-streaming", path: generations, channelType: constant.ChannelTypeOpenAI, upstream: delayedRelayTransport{body: image}, nonStreaming: true},
			{name: "OpenAI JSON as SSE", path: generations, channelType: constant.ChannelTypeOpenAI, upstream: delayedRelayTransport{body: image}, wantSSE: true},
			{name: "OpenAI SSE", path: generations, channelType: constant.ChannelTypeOpenAI, upstream: delayedRelayTransport{body: completed, sse: true}, wantSSE: true},
			{name: "OpenAI SSE without ping", path: generations, channelType: constant.ChannelTypeOpenAI, upstream: delayedRelayTransport{body: completed, sse: true}, wantSSE: true, disablePing: true},
		} {
			t.Log(tc.name)
			settings.PingIntervalEnabled = !tc.disablePing
			client.Transport = &tc.upstream
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			request := `{"model":"image-keepalive","prompt":"cat","stream":` + strconv.FormatBool(!tc.nonStreaming) + `}`
			c.Request = httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(request))
			c.Request.Header.Set("Content-Type", "application/json")
			common.SetContextKey(c, constant.ContextKeyUserId, user.Id)
			common.SetContextKey(c, constant.ContextKeyUserSetting, dto.UserSetting{BillingPreference: "wallet_only", QuotaWarningEnabled: common.GetPointer(false)})
			common.SetContextKey(c, constant.ContextKeyTokenId, token.Id)
			common.SetContextKey(c, constant.ContextKeyTokenKey, token.Key)
			common.SetContextKey(c, constant.ContextKeyTokenGroup, "default")
			common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
			common.SetContextKey(c, constant.ContextKeyOriginalModel, modelName)
			common.SetContextKey(c, constant.ContextKeyChannelType, tc.channelType)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, "https://first.example")

			Relay(c, types.RelayFormatOpenAIImage)
			common.CleanupBodyStorage(c)
			body := recorder.Body.String()
			require.Equal(t, http.StatusOK, recorder.Code, body)
			if tc.upstream.failFirst {
				require.Equal(t, []string{"first.example", "retry.example"}, tc.upstream.hosts)
			}
			header := recorder.Result().Header
			switch {
			case tc.upstream.sse:
				assert.Equal(t, "text/event-stream", header.Get("Content-Type"))
				want := completed
				if !tc.disablePing {
					want = ": PING\n\n" + want
				}
				assert.Equal(t, want, body)
			case tc.wantSSE:
				assert.Equal(t, "text/event-stream", header.Get("Content-Type"))
				assert.True(t, strings.HasPrefix(body, "event: image_generation.completed\n"), body)
				assert.Contains(t, body, `"b64_json":"image"`)
				assert.True(t, strings.HasSuffix(body, "data: [DONE]\n\n"))
			default:
				assert.Equal(t, "application/json", header.Get("Content-Type"))
				assert.Empty(t, header.Get("X-Accel-Buffering"))
				var response dto.ImageResponse
				require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response), body)
				assert.Equal(t, []dto.ImageData{{B64Json: "image"}}, response.Data)
			}
			log, ok := common.GetContextKeyType[*model.RecordConsumeLogParams](c, constant.ContextKeyConsumeLog)
			require.True(t, ok)
			assert.Equal(t, 5, log.Quota)
		}
	})
}

func TestGeminiStreamKeepAlive(t *testing.T) {
	user, _ := setupResponsesWSRequestTest(t)
	require.NoError(t, model.DB.AutoMigrate(&model.Channel{}))
	service.InitHttpClient()
	client := service.GetHttpClient()
	settings := operation_setting.GetGeneralSetting()
	global := model_setting.GetGlobalSettings()
	enabled, interval := settings.PingIntervalEnabled, settings.PingIntervalSeconds
	transport, passthrough := client.Transport, global.PassThroughRequestEnabled
	batch, logs, timeout := common.BatchUpdateEnabled, common.LogConsumeEnabled, constant.StreamingTimeout
	t.Cleanup(func() {
		settings.PingIntervalEnabled, settings.PingIntervalSeconds = enabled, interval
		client.Transport, global.PassThroughRequestEnabled = transport, passthrough
		common.BatchUpdateEnabled, common.LogConsumeEnabled, constant.StreamingTimeout = batch, logs, timeout
	})
	settings.PingIntervalSeconds = 1
	common.BatchUpdateEnabled, common.LogConsumeEnabled, constant.StreamingTimeout = false, false, 30

	const chat = "data: " + `{"choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}` + "\n\ndata: [DONE]\n\n"
	const claude = `data: {"type":"message_start","message":{"id":"msg","role":"assistant","usage":{"input_tokens":1}}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}

data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}

data: {"type":"message_stop"}

`
	const native = "data: " + `{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}` + "\n\n"
	const jsonResponse = `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			name, body              string
			channelType             int
			retry, nonStream        bool
			globalPass, channelPass bool
			disabled, disablePing   bool
			wantPings               int
		}{
			{name: "OpenAI", channelType: constant.ChannelTypeOpenAI, body: chat, wantPings: 3},
			{name: "Claude", channelType: constant.ChannelTypeAnthropic, body: claude, wantPings: 3},
			{name: "retry after native failure", channelType: constant.ChannelTypeOpenAI, body: chat, retry: true, wantPings: 3},
			{name: "native", channelType: constant.ChannelTypeGemini, body: native},
			{name: "channel passthrough", channelType: constant.ChannelTypeOpenAI, body: chat, channelPass: true},
			{name: "global passthrough", channelType: constant.ChannelTypeAnthropic, body: claude, globalPass: true},
			{name: "ping disabled", channelType: constant.ChannelTypeOpenAI, body: chat, disabled: true},
			{name: "request opt-out", channelType: constant.ChannelTypeOpenAI, body: chat, disablePing: true},
			{name: "non-streaming", channelType: constant.ChannelTypeOpenAI, body: jsonResponse, nonStream: true},
		} {
			t.Log(tc.name)
			settings.PingIntervalEnabled = !tc.disabled
			global.PassThroughRequestEnabled = tc.globalPass
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			path := "/v1beta/models/gemini-test:streamGenerateContent?alt=sse"
			if tc.nonStream {
				path = "/v1beta/models/gemini-test:generateContent"
			}
			c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
			c.Request.Header.Set("Content-Type", gin.MIMEJSON)
			common.SetContextKey(c, constant.ContextKeyOriginalModel, "gemini-test")
			common.SetContextKey(c, constant.ContextKeyUserId, user.Id)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, "https://upstream.example")
			common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{PassThroughBodyEnabled: tc.channelPass})
			request, err := helper.GetAndValidateGeminiRequest(c)
			require.NoError(t, err)
			info := relaycommon.GenRelayInfoGemini(c, request)
			info.DisablePing = tc.disablePing
			if tc.retry {
				common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeGemini)
				client.Transport = &delayedRelayTransport{sse: true, body: "data: invalid\n\n"}
				require.NotNil(t, relay.GeminiHelper(c, info))
				require.Empty(t, recorder.Body.String())
			}
			common.SetContextKey(c, constant.ContextKeyChannelType, tc.channelType)
			// Headers at 1.75s and data at 3.25s must share one idle timer.
			client.Transport = &delayedRelayTransport{headerDelay: 1750 * time.Millisecond, sse: !tc.nonStream, body: tc.body}
			require.Nil(t, relay.GeminiHelper(c, info))
			common.CleanupBodyStorage(c)
			body := recorder.Body.String()
			if tc.nonStream {
				require.True(t, strings.HasPrefix(body, "{"), body)
			} else {
				assert.Equal(t, "text/event-stream", recorder.Result().Header.Get("Content-Type"))
				prefix, rest, ok := strings.Cut(body, "data: ")
				require.True(t, ok, body)
				assert.Equal(t, strings.Repeat(": PING\n\n", tc.wantPings), prefix)
				assert.NotContains(t, rest, ": PING")
			}
			assert.Contains(t, body, `"text":"ok"`)
			assert.NotContains(t, body, "[DONE]")
		}
	})
}

func TestRelayKeepAliveDuringImagePreparation(t *testing.T) {
	settings := operation_setting.GetGeneralSetting()
	previousEnabled, previousInterval := settings.PingIntervalEnabled, settings.PingIntervalSeconds
	previousCount, previousMedia := constant.CountToken, constant.GetMediaToken
	fetchSettings := system_setting.GetFetchSetting()
	previousFetchSettings := *fetchSettings
	fetchSettings.AllowPrivateIp = true
	fetchSettings.AllowedPorts = []string{"1-65535"}
	settings.PingIntervalEnabled, settings.PingIntervalSeconds = true, 1
	constant.CountToken, constant.GetMediaToken = true, true
	t.Cleanup(func() {
		settings.PingIntervalEnabled, settings.PingIntervalSeconds = previousEnabled, previousInterval
		constant.CountToken, constant.GetMediaToken = previousCount, previousMedia
		*fetchSettings = previousFetchSettings
	})
	service.InitHttpClient()

	imageRequested := make(chan struct{})
	releaseImage := make(chan struct{})
	var releaseOnce sync.Once
	imageServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(imageRequested)
		<-releaseImage
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer imageServer.Close()
	engine := gin.New()
	engine.POST("/v1/messages", func(c *gin.Context) {
		common.SetContextKey(c, constant.ContextKeyOriginalModel, "claude-sonnet-4-20250514")
		Relay(c, types.RelayFormatClaude)
	})
	gateway := httptest.NewServer(engine)
	defer gateway.Close()
	defer releaseOnce.Do(func() { close(releaseImage) })

	body := `{"model":"claude-sonnet-4-20250514","max_tokens":16,"stream":true,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"url","url":"` + imageServer.URL + `"}}]}]}`
	client := &http.Client{Timeout: 4 * time.Second}
	response, err := client.Post(gateway.URL+"/v1/messages", "application/json", strings.NewReader(body))
	require.NoError(t, err, "the gateway must send keepalive while its image download is blocked")
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Equal(t, "text/event-stream", response.Header.Get("Content-Type"))
	reader := bufio.NewReader(response.Body)
	for range 2 {
		line, readErr := reader.ReadString('\n')
		require.NoError(t, readErr)
		require.Equal(t, ": PING\n", line)
		line, readErr = reader.ReadString('\n')
		require.NoError(t, readErr)
		require.Equal(t, "\n", line)
	}
	select {
	case <-imageRequested:
	default:
		t.Fatal("the request never reached image preparation")
	}
	releaseOnce.Do(func() { close(releaseImage) })
	remaining, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.Contains(t, string(remaining), "event: error\n")
	require.Contains(t, string(remaining), `"type":"error"`)
	require.Contains(t, string(remaining), "data: ")
}

func TestRelayKeepAliveAcrossUpstreamRetries(t *testing.T) {
	settings := operation_setting.GetGeneralSetting()
	previousEnabled, previousInterval := settings.PingIntervalEnabled, settings.PingIntervalSeconds
	settings.PingIntervalEnabled, settings.PingIntervalSeconds = true, 1
	t.Cleanup(func() {
		settings.PingIntervalEnabled, settings.PingIntervalSeconds = previousEnabled, previousInterval
	})
	service.InitHttpClient()
	var attempts atomic.Int32
	retryStarted, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		close(retryStarted)
		select {
		case <-release:
			_, _ = io.WriteString(w, "data: ok\n\n")
		case <-r.Context().Done():
		}
	}))
	defer upstream.Close()
	engine := gin.New()
	engine.POST("/v1/messages", func(c *gin.Context) {
		stop := helper.StartStreamKeepAlive(c, 10*time.Millisecond)
		defer stop()
		if !assert.NoError(t, http.NewResponseController(c.Writer).SetWriteDeadline(time.Now().Add(5*time.Second))) {
			return
		}
		info := &relaycommon.RelayInfo{IsStream: true, ChannelMeta: &relaycommon.ChannelMeta{}}
		for range 2 {
			request, err := http.NewRequestWithContext(c.Request.Context(), http.MethodPost, upstream.URL, strings.NewReader("{}"))
			if !assert.NoError(t, err) {
				return
			}
			response, err := channel.DoRequest(c, request, info)
			if !assert.NoError(t, err) {
				return
			}
			if response.StatusCode == http.StatusTooManyRequests {
				response.Body.Close()
				continue
			}
			_, _ = io.Copy(c.Writer, response.Body)
			response.Body.Close()
		}
	})
	gateway := httptest.NewServer(engine)
	defer gateway.Close()
	defer releaseOnce.Do(func() { close(release) })
	client := &http.Client{Timeout: 4 * time.Second}
	response, err := client.Post(gateway.URL+"/v1/messages", "application/json", strings.NewReader("{}"))
	require.NoError(t, err)
	defer response.Body.Close()
	select {
	case <-retryStarted:
	case <-time.After(time.Second):
		t.Fatal("the upstream retry did not start")
	}
	reader := bufio.NewReader(response.Body)
	for range 2 {
		line, readErr := reader.ReadString('\n')
		require.NoError(t, readErr)
		require.Equal(t, ": PING\n", line)
		line, readErr = reader.ReadString('\n')
		require.NoError(t, readErr)
		require.Equal(t, "\n", line)
	}
	releaseOnce.Do(func() { close(release) })
	body, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.Contains(t, string(body), "data: ok\n\n")
	require.Equal(t, int32(2), attempts.Load())
}

func TestRelayKeepAlivePreservesValidationErrors(t *testing.T) {
	settings := operation_setting.GetGeneralSetting()
	previousEnabled := settings.PingIntervalEnabled
	settings.PingIntervalEnabled = true
	t.Cleanup(func() { settings.PingIntervalEnabled = previousEnabled })
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-sonnet-4-20250514","stream":true}`))
	c.Request.Header.Set("Content-Type", "application/json")
	Relay(c, types.RelayFormatClaude)
	require.Equal(t, http.StatusBadRequest, recorder.Code)
	require.Contains(t, recorder.Header().Get("Content-Type"), "application/json")
	require.NotContains(t, recorder.Body.String(), ": PING")
}

func TestStreamKeepAlivePreservesFastHTTPFailures(t *testing.T) {
	settings := operation_setting.GetGeneralSetting()
	previousEnabled, previousInterval := settings.PingIntervalEnabled, settings.PingIntervalSeconds
	settings.PingIntervalEnabled, settings.PingIntervalSeconds = true, 60
	t.Cleanup(func() {
		settings.PingIntervalEnabled, settings.PingIntervalSeconds = previousEnabled, previousInterval
	})
	service.InitHttpClient()
	for _, status := range []int{http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden, http.StatusTooManyRequests} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"error":"request rejected"}`)
			}))
			defer upstream.Close()
			engine := gin.New()
			engine.POST("/v1/messages", func(c *gin.Context) {
				stop := helper.StartStreamKeepAlive(c, time.Minute)
				defer stop()
				request, err := http.NewRequestWithContext(c.Request.Context(), http.MethodPost, upstream.URL, strings.NewReader("{}"))
				if !assert.NoError(t, err) {
					return
				}
				info := &relaycommon.RelayInfo{IsStream: true, ChannelMeta: &relaycommon.ChannelMeta{}}
				response, err := channel.DoRequest(c, request, info)
				if !assert.NoError(t, err) {
					return
				}
				defer response.Body.Close()
				body, err := io.ReadAll(response.Body)
				if assert.NoError(t, err) {
					c.Header("Content-Type", "application/json")
					c.Data(response.StatusCode, "application/json", body)
				}
			})
			gateway := httptest.NewServer(engine)
			defer gateway.Close()
			client := &http.Client{Timeout: 4 * time.Second}
			response, err := client.Post(gateway.URL+"/v1/messages", "application/json", strings.NewReader("{}"))
			require.NoError(t, err)
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.Equal(t, status, response.StatusCode)
			require.Equal(t, "application/json", response.Header.Get("Content-Type"))
			require.JSONEq(t, `{"error":"request rejected"}`, string(body))
		})
	}
}

func TestRelayKeepAliveHonorsStreamSettings(t *testing.T) {
	settings := operation_setting.GetGeneralSetting()
	previousEnabled := settings.PingIntervalEnabled
	previousCount, previousMedia, previousNonStreamMedia := constant.CountToken, constant.GetMediaToken, constant.GetMediaTokenNotStream
	constant.CountToken, constant.GetMediaToken, constant.GetMediaTokenNotStream = true, true, true
	t.Cleanup(func() {
		settings.PingIntervalEnabled = previousEnabled
		constant.CountToken, constant.GetMediaToken, constant.GetMediaTokenNotStream = previousCount, previousMedia, previousNonStreamMedia
	})
	for _, test := range []struct {
		name    string
		enabled bool
		stream  bool
	}{
		{name: "ping disabled", enabled: false, stream: true},
		{name: "non-streaming", enabled: true, stream: false},
		{name: "fast streaming failure", enabled: true, stream: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			settings.PingIntervalEnabled = test.enabled
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			body := `{"model":"claude-sonnet-4-20250514","max_tokens":16,"stream":` + strconv.FormatBool(test.stream) + `,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"!"}}]}]}`
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")
			common.SetContextKey(c, constant.ContextKeyOriginalModel, "claude-sonnet-4-20250514")
			Relay(c, types.RelayFormatClaude)
			require.Equal(t, http.StatusInternalServerError, recorder.Code)
			require.Contains(t, recorder.Header().Get("Content-Type"), "application/json")
			require.NotContains(t, recorder.Body.String(), ": PING")
			var response map[string]any
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
			require.Equal(t, "error", response["type"])
		})
	}
}

func TestRelayStreamErrorAfterKeepAlive(t *testing.T) {
	for _, format := range []types.RelayFormat{types.RelayFormatClaude, types.RelayFormatOpenAI, types.RelayFormatOpenAIImage} {
		t.Run(string(format), func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/stream", nil)
			helper.SetEventStreamHeaders(c)
			require.NoError(t, helper.PingData(c))
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, "https://provider.example")
			common.SetContextKey(c, constant.ContextKeyUpstreamRequestOrigin, "https://provider.example")
			apiError := types.NewErrorWithStatusCode(errors.New("upstream rejected input at https://provider.example/v1/messages"), types.ErrorCodeBadResponseStatusCode, http.StatusBadRequest)
			helper.StreamErrorData(c, format, apiError)
			require.Equal(t, http.StatusOK, recorder.Code)
			require.Equal(t, "text/event-stream", recorder.Header().Get("Content-Type"))
			require.Contains(t, recorder.Body.String(), "upstream rejected input")
			require.NotContains(t, recorder.Body.String(), "provider.example")
			status, ok := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
			require.True(t, ok)
			require.True(t, status.ResponseFailed(), "stream errors must not consume the successful-request rate limit")
			require.Equal(t, http.StatusBadRequest, status.OutcomeSnapshot().ErrorStatus)
			if format == types.RelayFormatClaude {
				require.Contains(t, recorder.Body.String(), "event: error\n")
			} else {
				require.Contains(t, recorder.Body.String(), "data: [DONE]")
			}
		})
	}
}

func TestRelayStreamErrorPreservesForwardedImageFailure(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	const body = "event: error\ndata: " + `{"type":"error","message":"edit failed"}` + "\n\ndata: [DONE]\n\n"
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", nil)
	response := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
	info := &relaycommon.RelayInfo{IsStream: true, ImageRequestCount: 2, ChannelMeta: &relaycommon.ChannelMeta{}}
	_, apiErr := openai.OpenaiImageStreamHandler(c, info, response)
	require.NotNil(t, apiErr)

	helper.StreamErrorData(c, types.RelayFormatOpenAIImage, apiErr)

	assert.Equal(t, body, recorder.Body.String())
}

func TestStreamKeepAliveCancellation(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	requestContext, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.Request = httptest.NewRequest(http.MethodPost, "/stream", nil).WithContext(requestContext)
	stop := helper.StartStreamKeepAlive(c, time.Hour)
	cancel()
	stopped := make(chan struct{})
	go func() {
		stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("keepalive did not stop after client cancellation")
	}
	_, err := c.Writer.WriteString("data: done\n\n")
	require.NoError(t, err)
	require.True(t, strings.HasSuffix(recorder.Body.String(), "data: done\n\n"))
}
