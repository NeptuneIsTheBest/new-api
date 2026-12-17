package relay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	appdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/wsmanager"
	relaychannel "github.com/QuantumNous/new-api/relay/channel"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// normalizeResponsesWSTestMessage runs the read-loop envelope parse followed by
// request normalization, exactly as the session does for one response.create.
func normalizeResponsesWSTestMessage(message []byte) (responsesWSCreateRequest, string, error) {
	envelope, streamID, err := parseResponsesWSEnvelope(message)
	if err != nil {
		return responsesWSCreateRequest{StreamID: streamID}, envelope.EventID, err
	}
	create, err := normalizeResponsesWSCreateEvent(message, envelope, streamID)
	return create, envelope.EventID, err
}

func TestNormalizeResponsesWSMaxOutputTokens(t *testing.T) {
	for _, tc := range []struct {
		value string
		valid bool
	}{
		{value: "0", valid: true},
		{value: "1073741823", valid: true},
		{value: "1073741824"},
		{value: "18446744073686646784"},
		{value: "-1"},
	} {
		for _, wrapped := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/wrapped=%t", tc.value, wrapped), func(t *testing.T) {
				fields := `"model":"gpt-5.1","input":"hi","max_output_tokens":` + tc.value
				payload := `{"type":"response.create",` + fields + `}`
				if wrapped {
					payload = `{"type":"response.create","response":{` + fields + `}}`
				}
				create, _, err := normalizeResponsesWSTestMessage([]byte(payload))
				if !tc.valid {
					require.Error(t, err)
					assert.Equal(t, http.StatusBadRequest, newResponsesWSInvalidRequestError(err).StatusCode)
					return
				}
				require.NoError(t, err)
				require.NotNil(t, create.Request.MaxOutputTokens)
				assert.Equal(t, tc.value, fmt.Sprint(*create.Request.MaxOutputTokens))
			})
		}
	}
}

func TestSelectResponsesWSChannelHonorsPinsAndFilters(t *testing.T) {
	require.NoError(t, i18n.Init())
	database := setupRelayChannelDB(t)
	enabled := &model.Channel{Name: "enabled", Key: "sk-test", Status: common.ChannelStatusEnabled, Type: constant.ChannelTypeOpenAI}
	enabled.SetSetting(dto.ChannelSettings{ResponsesWebSocketEnabled: true})
	wsDisabled := &model.Channel{Name: "ws-disabled", Key: "sk-test", Status: common.ChannelStatusEnabled, Type: constant.ChannelTypeOpenAI}
	disabled := &model.Channel{Name: "disabled", Key: "sk-test", Status: common.ChannelStatusManuallyDisabled, Type: constant.ChannelTypeOpenAI}
	filtered := &model.Channel{Name: "filtered", Key: "sk-test", Status: common.ChannelStatusEnabled, Type: constant.ChannelTypeAdvancedCustom}
	for _, channel := range []*model.Channel{enabled, disabled, filtered, wsDisabled} {
		require.NoError(t, database.Create(channel).Error)
	}
	for _, tc := range []struct {
		name      string
		channelID int
		status    int
	}{
		{name: "token pin overrides origin pin", channelID: enabled.Id},
		{name: "disabled pin rejects", channelID: disabled.Id, status: http.StatusForbidden},
		{name: "pin cannot bypass websocket switch", channelID: wsDisabled.Id, status: http.StatusBadRequest},
		{name: "pin cannot bypass path filter", channelID: filtered.Id, status: http.StatusBadRequest},
		{name: "missing pin rejects", channelID: 99999, status: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
			constraints := service.GetChannelConstraints(c)
			constraints.AddPin(appdto.ChannelPin{ChannelId: disabled.Id, Source: appdto.PinSourceOriginTask, Rank: appdto.PinRankOriginTask, RetryMode: appdto.PinRetrySameChannel})
			constraints.AddPin(appdto.ChannelPin{ChannelId: tc.channelID, Source: appdto.PinSourceToken, Rank: appdto.PinRankToken, RetryMode: appdto.PinRetrySingleAttempt})
			constraints.AddFilter(appdto.ChannelFilter{Kind: appdto.FilterRequestPath, RequestPath: c.Request.URL.Path})
			channel, apiErr := selectResponsesWSChannel(c, "gpt-5.1", &service.RetryParam{Ctx: c, ModelName: "gpt-5.1", TokenGroup: "default"})
			if tc.status != 0 {
				require.NotNil(t, apiErr)
				assert.Equal(t, tc.status, apiErr.StatusCode)
				assert.Nil(t, channel)
				assert.False(t, service.ShouldRetryRelayError(c, apiErr, 2))
				return
			}
			require.Nil(t, apiErr)
			require.NotNil(t, channel)
			assert.Equal(t, enabled.Id, channel.Id)
			assert.Equal(t, enabled.Id, common.GetContextKeyInt(c, constant.ContextKeyChannelId))
			assert.False(t, service.ShouldRetryRelayError(c, types.NewErrorWithStatusCode(errors.New("upstream failed"), types.ErrorCodeDoRequestFailed, 503), 2))
		})
	}
}

// The WebSocket relay must admit the same model names as the HTTP distributor
// when a token restricts models (reasoning suffixes and @modifiers included).
func TestCheckResponsesWSModelAccessMatchesHTTPTokenLimits(t *testing.T) {
	for _, tc := range []struct {
		model  string
		status int
	}{
		{model: "gpt-5.1"},
		{model: "gpt-5.1-high"},
		{model: "gpt-5.1@thinking:on"},
		{model: "gpt-4o", status: http.StatusForbidden},
	} {
		t.Run(tc.model, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
			common.SetContextKey(c, constant.ContextKeyTokenModelLimitEnabled, true)
			common.SetContextKey(c, constant.ContextKeyTokenModelLimit, map[string]bool{"gpt-5.1": true})
			apiErr := checkResponsesWSModelAccess(c, tc.model)
			if tc.status == 0 {
				assert.Nil(t, apiErr)
				return
			}
			require.NotNil(t, apiErr)
			assert.Equal(t, tc.status, apiErr.StatusCode)
			assert.False(t, service.ShouldRetryRelayError(c, apiErr, 2))
		})
	}
}

func TestSelectResponsesWSChannelAcceptsNativeResponsesChannelTypes(t *testing.T) {
	require.NoError(t, i18n.Init())
	database := setupRelayChannelDB(t)
	nativeRoute := &dto.AdvancedCustomConfig{Routes: []dto.AdvancedCustomRoute{{IncomingPath: "/v1/responses", UpstreamPath: "/v1/responses"}}}
	noneRoute := &dto.AdvancedCustomConfig{Routes: []dto.AdvancedCustomRoute{{IncomingPath: "/v1/responses", UpstreamPath: "/v1/responses", Converter: "none"}}}
	convertedRoute := &dto.AdvancedCustomConfig{Routes: []dto.AdvancedCustomRoute{{IncomingPath: "/v1/responses", UpstreamPath: "/v1/chat/completions", Converter: "openai_responses_to_openai_chat_completions"}}}
	chatRoute := &dto.AdvancedCustomConfig{Routes: []dto.AdvancedCustomRoute{{IncomingPath: "/v1/chat/completions", UpstreamPath: "/v1/chat/completions"}}}
	for _, tc := range []struct {
		name        string
		channelType int
		advanced    *dto.AdvancedCustomConfig
		rejectedBy  appdto.ChannelFilterKind
	}{
		{name: "azure", channelType: constant.ChannelTypeAzure},
		{name: "new api", channelType: constant.ChannelTypeNewAPI},
		{name: "sub2api", channelType: constant.ChannelTypeSub2API},
		{name: "advanced custom native responses route", channelType: constant.ChannelTypeAdvancedCustom, advanced: nativeRoute},
		{name: "advanced custom explicit none converter", channelType: constant.ChannelTypeAdvancedCustom, advanced: noneRoute},
		{name: "advanced custom converter route", channelType: constant.ChannelTypeAdvancedCustom, advanced: convertedRoute, rejectedBy: appdto.FilterResponsesWebSocket},
		{name: "advanced custom without responses route", channelType: constant.ChannelTypeAdvancedCustom, advanced: chatRoute, rejectedBy: appdto.FilterRequestPath},
		{name: "anthropic", channelType: constant.ChannelTypeAnthropic, rejectedBy: appdto.FilterResponsesWebSocket},
	} {
		t.Run(tc.name, func(t *testing.T) {
			channel := &model.Channel{Name: tc.name, Key: "sk-test", Status: common.ChannelStatusEnabled, Type: tc.channelType}
			channel.SetSetting(dto.ChannelSettings{ResponsesWebSocketEnabled: true})
			channel.SetOtherSettings(dto.ChannelOtherSettings{AdvancedCustom: tc.advanced})
			require.NoError(t, database.Create(channel).Error)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
			constraints := service.GetChannelConstraints(c)
			constraints.AddPin(appdto.ChannelPin{ChannelId: channel.Id, Source: appdto.PinSourceToken, Rank: appdto.PinRankToken, RetryMode: appdto.PinRetrySingleAttempt})
			constraints.AddFilter(appdto.ChannelFilter{Kind: appdto.FilterRequestPath, RequestPath: c.Request.URL.Path})
			selected, apiErr := selectResponsesWSChannel(c, "ws-model", &service.RetryParam{Ctx: c, ModelName: "ws-model", TokenGroup: "default"})
			if tc.rejectedBy != "" {
				require.NotNil(t, apiErr)
				assert.Nil(t, selected)
				assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
				assert.Equal(t, types.ErrorCode(tc.rejectedBy), apiErr.GetErrorCode())
				return
			}
			require.Nil(t, apiErr)
			require.NotNil(t, selected)
			assert.Equal(t, channel.Id, selected.Id)
		})
	}
}

func TestResponsesWSAzureDialUsesAzureResponsesURLAndAPIKey(t *testing.T) {
	for _, tc := range []struct {
		name           string
		host           string
		responsesVer   string
		wantPath       string
		wantAPIVersion string
		channelAPIVer  string
	}{
		{name: "openai v1 default preview", wantPath: "/openai/v1/responses", wantAPIVersion: "preview"},
		{name: "channel responses version", responsesVer: "2025-04-01-preview", wantPath: "/openai/v1/responses", wantAPIVersion: "2025-04-01-preview"},
		{name: "cognitiveservices uses channel api version", host: "cognitiveservices.azure.com", channelAPIVer: "2025-03-01-preview", wantPath: "/openai/responses", wantAPIVersion: "2025-03-01-preview"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handshake := make(chan *http.Request, 1)
			upgrader := websocket.Upgrader{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				handshake <- r
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				_ = conn.Close()
			}))
			defer server.Close()

			// The host check only inspects the base URL text, so a path segment
			// is enough to select the cognitiveservices URL form.
			baseURL := server.URL
			if tc.host != "" {
				baseURL += "/" + tc.host
			}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
			info := &relaycommon.RelayInfo{
				RelayMode:      relayconstant.RelayModeResponses,
				RequestURLPath: "/v1/responses",
				ChannelMeta: &relaycommon.ChannelMeta{
					ChannelType:          constant.ChannelTypeAzure,
					ChannelBaseUrl:       baseURL,
					ApiType:              constant.APITypeOpenAI,
					ApiVersion:           tc.channelAPIVer,
					ApiKey:               "azure-key",
					UpstreamModelName:    "gpt-test",
					ChannelOtherSettings: dto.ChannelOtherSettings{AzureResponsesVersion: tc.responsesVer},
				},
			}
			adaptor := GetAdaptor(info.ApiType)
			adaptor.Init(info)
			target, err := relaychannel.DoWssRequest(adaptor, c, info, nil)
			require.NoError(t, err)
			_ = target.Close()

			r := <-handshake
			assert.Equal(t, strings.TrimPrefix(baseURL, server.URL)+tc.wantPath, r.URL.Path)
			assert.Equal(t, tc.wantAPIVersion, r.URL.Query().Get("api-version"))
			assert.Equal(t, "azure-key", r.Header.Get("api-key"))
			assert.Empty(t, r.Header.Get("Authorization"))
		})
	}
}

func TestRestoreConnectionContextRejectsChangedAdvancedCustomRoute(t *testing.T) {
	database := setupRelayChannelDB(t)
	baseURL := "http://upstream.example"
	channel := &model.Channel{Name: "advanced", Key: "sk-test", Status: common.ChannelStatusEnabled, Type: constant.ChannelTypeAdvancedCustom, BaseURL: &baseURL}
	channel.SetSetting(dto.ChannelSettings{ResponsesWebSocketEnabled: true})
	channel.SetOtherSettings(dto.ChannelOtherSettings{AdvancedCustom: &dto.AdvancedCustomConfig{Routes: []dto.AdvancedCustomRoute{{IncomingPath: "/v1/responses", UpstreamPath: "/v1/responses"}}}})
	require.NoError(t, database.Create(channel).Error)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
	service.GetChannelConstraints(c).AddPin(appdto.ChannelPin{ChannelId: channel.Id, Source: appdto.PinSourceToken, Rank: appdto.PinRankToken, RetryMode: appdto.PinRetrySingleAttempt})
	route, ok := channel.GetOtherSettings().AdvancedCustom.MatchPathForModel("/v1/responses", "ws-model")
	require.True(t, ok)
	session := &responsesWSSession{lockedChannelID: channel.Id, lockedKey: "sk-test", lockedRoute: route,
		lockedContext: map[constant.ContextKey]any{constant.ContextKeyChannelBaseUrl: channel.GetBaseURL(), constant.ContextKeyChannelHeaderOverride: channel.GetHeaderOverride()}}
	require.Nil(t, session.restoreConnectionContext(c, "ws-model"))

	// Request-level edits (model list, explicit none converter) keep the connection.
	channel.SetOtherSettings(dto.ChannelOtherSettings{AdvancedCustom: &dto.AdvancedCustomConfig{Routes: []dto.AdvancedCustomRoute{{IncomingPath: "/v1/responses", UpstreamPath: "/v1/responses", Converter: "none", Models: []string{"ws-model", "other-model"}}}}})
	require.NoError(t, database.Model(channel).Update("settings", channel.OtherSettings).Error)
	require.Nil(t, session.restoreConnectionContext(c, "ws-model"))

	channel.SetOtherSettings(dto.ChannelOtherSettings{AdvancedCustom: &dto.AdvancedCustomConfig{Routes: []dto.AdvancedCustomRoute{{IncomingPath: "/v1/responses", UpstreamPath: "/v2/responses"}}}})
	require.NoError(t, database.Model(channel).Update("settings", channel.OtherSettings).Error)
	apiErr := session.restoreConnectionContext(c, "ws-model")
	require.NotNil(t, apiErr)
	assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
	assert.ErrorContains(t, apiErr, "upstream route changed")
}

func TestResponsesWSChannelRoutingRequiresExplicitOptIn(t *testing.T) {
	require.NoError(t, i18n.Init())
	database := setupRelayChannelDB(t)
	require.NoError(t, database.AutoMigrate(&model.Ability{}))
	legacy := &model.Channel{Name: "legacy-http", Key: "sk-test", Type: constant.ChannelTypeOpenAI, Status: common.ChannelStatusEnabled, Group: "default", Models: "ws-model", Priority: common.GetPointer(int64(10))}
	enabled := &model.Channel{Name: "websocket", Key: "sk-test", Type: constant.ChannelTypeCodex, Status: common.ChannelStatusEnabled, Group: "default", Models: "ws-model", Priority: common.GetPointer(int64(0))}
	unsupported := &model.Channel{Name: "unsupported", Key: "sk-test", Type: constant.ChannelTypeAnthropic, Status: common.ChannelStatusEnabled, Group: "default", Models: "ws-model", Priority: common.GetPointer(int64(5))}
	enabled.SetSetting(dto.ChannelSettings{ResponsesWebSocketEnabled: true})
	unsupported.SetSetting(dto.ChannelSettings{ResponsesWebSocketEnabled: true})
	for _, channel := range []*model.Channel{legacy, enabled, unsupported} {
		require.NoError(t, database.Create(channel).Error)
		require.NoError(t, database.Create(&model.Ability{ChannelId: channel.Id, Model: "ws-model", Group: "default", Enabled: true, Priority: channel.Priority}).Error)
	}
	previousCache := common.MemoryCacheEnabled
	t.Cleanup(func() {
		defer func() { common.MemoryCacheEnabled = previousCache }()
		ids := []int{legacy.Id, enabled.Id, unsupported.Id}
		require.NoError(t, database.Where("channel_id IN ?", ids).Delete(&model.Ability{}).Error)
		require.NoError(t, database.Where("id IN ?", ids).Delete(&model.Channel{}).Error)
		model.InitChannelCache()
	})
	common.MemoryCacheEnabled = true
	model.InitChannelCache()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
	params := &service.RetryParam{Ctx: c, ModelName: "ws-model", TokenGroup: "default"}
	channel, apiErr := selectResponsesWSChannel(c, "ws-model", params)
	require.Nil(t, apiErr)
	require.NotNil(t, channel)
	assert.Equal(t, enabled.Id, channel.Id)
	httpChannel, err := model.GetRandomSatisfiedChannel("default", "ws-model", 0, nil)
	require.NoError(t, err)
	require.NotNil(t, httpChannel)
	assert.Equal(t, legacy.Id, httpChannel.Id)

	// Disabling the saved setting takes effect for the next create on an existing session.
	enabled.SetSetting(dto.ChannelSettings{ResponsesWebSocketEnabled: false})
	require.NoError(t, database.Model(enabled).Update("setting", enabled.Setting).Error)
	model.InitChannelCache()
	session := &responsesWSSession{lockedChannelID: enabled.Id}
	apiErr = session.restoreConnectionContext(c, "ws-model")
	require.NotNil(t, apiErr)
	assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
	channel, apiErr = selectResponsesWSChannel(c, "ws-model", params)
	require.NotNil(t, apiErr)
	assert.Nil(t, channel)
}

// Session affinity follows the HTTP distributor: a strict binding to an
// unusable channel fails the request, a prefer binding falls back, and an
// unusable binding is dropped from the cache either way.
func TestSelectResponsesWSChannelHonorsStrictSessionBinding(t *testing.T) {
	require.NoError(t, i18n.Init())
	database := setupRelayChannelDB(t)
	require.NoError(t, database.AutoMigrate(&model.Ability{}))
	bound := &model.Channel{Name: "bound", Key: "sk-test", Type: constant.ChannelTypeOpenAI, Status: common.ChannelStatusAutoDisabled, Group: "default", Models: "ws-model", Priority: common.GetPointer(int64(10))}
	fallback := &model.Channel{Name: "fallback", Key: "sk-test", Type: constant.ChannelTypeOpenAI, Status: common.ChannelStatusEnabled, Group: "default", Models: "ws-model", Priority: common.GetPointer(int64(0))}
	for _, channel := range []*model.Channel{bound, fallback} {
		channel.SetSetting(dto.ChannelSettings{ResponsesWebSocketEnabled: true})
		require.NoError(t, database.Create(channel).Error)
		require.NoError(t, database.Create(&model.Ability{ChannelId: channel.Id, Model: "ws-model", Group: "default", Enabled: channel.Status == common.ChannelStatusEnabled, Priority: channel.Priority}).Error)
	}
	previousCache := common.MemoryCacheEnabled
	t.Cleanup(func() {
		defer func() { common.MemoryCacheEnabled = previousCache }()
		ids := []int{bound.Id, fallback.Id}
		require.NoError(t, database.Where("channel_id IN ?", ids).Delete(&model.Ability{}).Error)
		require.NoError(t, database.Where("id IN ?", ids).Delete(&model.Channel{}).Error)
		model.InitChannelCache()
	})
	common.MemoryCacheEnabled = true
	model.InitChannelCache()
	affinity := operation_setting.GetChannelAffinitySetting()
	previousAffinity := *affinity
	t.Cleanup(func() { *affinity = previousAffinity })
	snapshot, err := model.BuildRequestPolicy(map[string]string{
		"channel_affinity_setting.enabled":      "true",
		"channel_affinity_setting.session_mode": "strict",
		"channel_affinity_setting.rules":        `[{"name":"session","model_regex":[".*"],"key_sources":[{"type":"request_header","key":"X-Session"}],"session_mode":"inherit"}]`,
	})
	require.NoError(t, err)
	*affinity = snapshot.Affinity
	newSessionContext := func() *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
		c.Request.Header.Set("X-Session", t.Name())
		return c
	}
	seed := newSessionContext()
	_, found := service.GetPreferredChannelByAffinity(seed, "ws-model", "default")
	require.False(t, found)
	seed.Set("channel_id", bound.Id)
	service.RecordChannelAffinity(seed, bound.Id)
	t.Cleanup(func() { service.ClearCurrentChannelAffinityCache(seed) })

	strict := newSessionContext()
	channel, apiErr := selectResponsesWSChannel(strict, "ws-model", &service.RetryParam{Ctx: strict, ModelName: "ws-model", TokenGroup: "default", Retry: common.GetPointer(0)})
	require.NotNil(t, apiErr)
	assert.Nil(t, channel)
	assert.Equal(t, http.StatusServiceUnavailable, apiErr.StatusCode)
	assert.False(t, service.ShouldRetryRelayError(strict, apiErr, 2))
	_, found = service.GetPreferredChannelByAffinity(seed, "ws-model", "default")
	assert.False(t, found, "an unusable binding is cleared unless keep_on_channel_disabled is set")

	affinity.SessionMode = "prefer"
	service.RecordChannelAffinity(seed, bound.Id)
	prefer := newSessionContext()
	channel, apiErr = selectResponsesWSChannel(prefer, "ws-model", &service.RetryParam{Ctx: prefer, ModelName: "ws-model", TokenGroup: "default", Retry: common.GetPointer(0)})
	require.Nil(t, apiErr)
	require.NotNil(t, channel)
	assert.Equal(t, fallback.Id, channel.Id)
}

func TestResponsesWSCreateRequestFields(t *testing.T) {
	require.NoError(t, i18n.Init())
	const summary = `{"reasoning_summary_delivery":"sequential_cutoff"}`
	const supported = `{"include_obfuscation":false,"reasoning_summary_delivery":"sequential_cutoff"}`
	const mixed = `{"vendor": {"id":9007199254740993}, "reasoning_summary_delivery":"sequential_cutoff","include_usage":true,"include_obfuscation":false}`
	const vendorOptions = `{"reasoning_summary_delivery":{"strategy":"custom"},"include_usage":"verbose"}`
	const invalidObfuscation = `{"include_obfuscation":"false"}`
	const programs = `{"cyber":"standard"}`
	settings := model_setting.GetGlobalSettings()
	previous := settings.PassThroughRequestEnabled
	t.Cleanup(func() { settings.PassThroughRequestEnabled = previous })

	for _, tc := range []struct {
		name, options, want, accessPrograms, ingressOptions     string
		allowObfuscation, channelPassthrough, globalPassthrough bool
		language, wantError                                     string
	}{
		{name: "allowed", options: mixed, want: supported, allowObfuscation: true, accessPrograms: programs},
		{name: "explicit true", options: `{"include_obfuscation":true}`, want: `{"include_obfuscation":true}`, allowObfuscation: true},
		{name: "default", options: mixed, want: summary, accessPrograms: programs},
		{name: "only disabled option", options: `{"include_obfuscation":false}`},
		{name: "ignored Chat option", options: `{"include_usage":"verbose","reasoning_summary_delivery":"sequential_cutoff"}`, want: summary},
		{name: "invalid options/en", options: `[]`, language: "en", wantError: "stream_options must be a JSON object."},
		{name: "invalid options/zh-CN", options: `[]`, language: "zh-CN", wantError: "stream_options 必须是 JSON 对象。"},
		{name: "invalid options/zh-TW", options: `[]`, language: "zh-TW", wantError: "stream_options 必須是 JSON 物件。"},
		{name: "invalid obfuscation/en", options: invalidObfuscation, language: "en", wantError: "stream_options.include_obfuscation must be a boolean."},
		{name: "invalid obfuscation/zh-CN", options: invalidObfuscation, language: "zh-CN", wantError: "stream_options.include_obfuscation 必须是布尔值。"},
		{name: "invalid obfuscation/zh-TW", options: invalidObfuscation, language: "zh-TW", wantError: "stream_options.include_obfuscation 必須是布林值。"},
		{name: "invalid delivery/en", options: vendorOptions, language: "en", wantError: "stream_options.reasoning_summary_delivery must be a string."},
		{name: "invalid delivery/zh-CN", options: vendorOptions, language: "zh-CN", wantError: "stream_options.reasoning_summary_delivery 必须是字符串。"},
		{name: "invalid delivery/zh-TW", options: vendorOptions, language: "zh-TW", wantError: "stream_options.reasoning_summary_delivery 必須是字串。"},
		{name: "omitted options", accessPrograms: programs, allowObfuscation: true},
		{name: "ingress rewrite", options: `{"include_obfuscation":true}`, ingressOptions: mixed, want: supported, allowObfuscation: true},
		{name: "channel passthrough", options: mixed, want: mixed, channelPassthrough: true, accessPrograms: programs},
		{name: "global passthrough", options: mixed, want: mixed, globalPassthrough: true},
		{name: "passthrough vendor types", options: vendorOptions, want: vendorOptions, channelPassthrough: true},
		{name: "passthrough empty object", options: `{}`, want: `{}`, channelPassthrough: true},
	} {
		for _, wrapped := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/wrapped=%t", tc.name, wrapped), func(t *testing.T) {
				settings.PassThroughRequestEnabled = tc.globalPassthrough
				request := `"model":"gpt-test","input":"hi","store":false`
				if tc.accessPrograms != "" {
					request += `,"access_programs":` + tc.accessPrograms
				}
				want := `{"type":"response.create","generate":false,` + request
				request += `,"stream":true,"background":true`
				if tc.options != "" {
					request += `,"stream_options":` + tc.options
				}
				if wrapped {
					request = `"stream_options":{"include_usage":true},"access_programs":{},"response":{` + request + `}`
				}
				create, eventID, err := normalizeResponsesWSTestMessage([]byte(`{"type":"response.create","event_id":"evt_1","generate":false,` + request + `}`))
				require.NoError(t, err)
				assert.Equal(t, "evt_1", eventID)
				assert.Nil(t, create.Request.Stream)
				assert.Equal(t, tc.options, gjson.GetBytes(create.Body, "stream_options").Raw)

				body := create.Body
				if tc.ingressOptions != "" {
					body = bytes.Replace(body, []byte(tc.options), []byte(tc.ingressOptions), 1)
				}
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
				c.Request.Header.Set("Accept-Language", tc.language)
				t.Cleanup(func() { common.CleanupBodyStorage(c) })
				if tc.ingressOptions != "" {
					require.Nil(t, reloadResponsesWSCreate(c, &create))
				}
				common.SetContextKey(c, constant.ContextKeyOriginalModel, create.Request.Model)
				common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeOpenAI)
				common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{PassThroughBodyEnabled: tc.channelPassthrough})
				common.SetContextKey(c, constant.ContextKeyChannelOtherSetting, dto.ChannelOtherSettings{AllowIncludeObfuscation: tc.allowObfuscation})
				info := relaycommon.GenRelayInfoResponses(c, &create.Request)
				info.IsStream = true
				frame, apiErr := buildResponsesWSCreatePayload(c, info, &create)
				if tc.wantError != "" {
					require.NotNil(t, apiErr)
					assert.True(t, types.IsSkipRetryError(apiErr))
					payload, err := buildResponsesWSErrorPayload(eventID, create.StreamID, apiErr)
					require.NoError(t, err)
					event := gjson.ParseBytes(payload)
					assert.Equal(t, int64(http.StatusBadRequest), event.Get("status").Int())
					assert.Equal(t, string(types.ErrorCodeInvalidRequest), event.Get("error.code").String())
					assert.Equal(t, tc.wantError, event.Get("error.message").String())
					return
				}
				require.Nil(t, apiErr)
				if tc.want != "" {
					want += `,"stream_options":` + tc.want
				}
				assert.JSONEq(t, want+`}`, string(frame))
				if tc.channelPassthrough || tc.globalPassthrough {
					assert.Equal(t, tc.options, gjson.GetBytes(frame, "stream_options").Raw)
				}
			})
		}
	}
}

// The HTTP body and the upstream event keep the client's member order and
// number spelling; only the WebSocket members change.
func TestResponsesWSCreateEventKeepsClientBytes(t *testing.T) {
	message := []byte(`{"type":"response.create","model":"m","text":{"format":{"type":"json_schema","name":"r","schema":{"properties":{"b":{},"a":{}}}}},"temperature":1.0,"stream":true,"generate":false}`)

	create, _, err := normalizeResponsesWSTestMessage(message)
	require.NoError(t, err)
	assert.Equal(t, `{"model":"m","text":{"format":{"type":"json_schema","name":"r","schema":{"properties":{"b":{},"a":{}}}}},"temperature":1.0}`, string(create.Body))

	event, err := buildResponsesWSCreateEvent(create.Body, create.Generate, "s1", true)
	require.NoError(t, err)
	assert.Equal(t, `{"model":"m","text":{"format":{"type":"json_schema","name":"r","schema":{"properties":{"b":{},"a":{}}}}},"temperature":1.0,"type":"response.create","stream_id":"s1","generate":false}`, string(event))

	_, _, err = normalizeResponsesWSTestMessage([]byte(`{"type":"response.create","response":["m"]}`))
	assert.Error(t, err)
}

func TestBuildResponsesWSCreateEventIsFlat(t *testing.T) {
	for _, tc := range []struct {
		name, body, generate, streamID, want string
	}{
		{
			name: "flat event", generate: "false",
			body: `{"model":"gpt-5.3-codex-spark","input":"hi","store":false,"event_id":"evt_upstream","stream":true,"background":true,"stream_options":{"include_usage":true}}`,
			want: `{"type":"response.create","generate":false,"model":"gpt-5.3-codex-spark","input":"hi","store":false}`,
		},
		{
			name: "envelope wins", generate: "false", streamID: "planner.A-1",
			body: `{"type":"wrong","type":"wrong-again","stream_id":"override","generate":true,"event_id":"event","background":true,"stream":false,"stream_options":{},"input":[]}`,
			want: `{"type":"response.create","stream_id":"planner.A-1","generate":false,"input":[]}`,
		},
		{
			name: "absent envelope generate keeps override",
			body: `{"stream_id":"override","generate":false,"input":null}`,
			want: `{"type":"response.create","generate":false,"input":null}`,
		},
		{
			name: "escaped and duplicate keys",
			body: `{"\u0074ype":"wrong","str\u0065am":true,"str\u0065am_id":"override","vendor":1,"vend\u006fr":2,"vendor":3,"input":{"stream":true,"event_id":"nested"},"a.b":0,"a\\b":false}`,
			want: `{"type":"response.create","vendor":3,"input":{"stream":true,"event_id":"nested"},"a.b":0,"a\\b":false}`,
		},
		{name: "empty object", body: " \n{ }\t", want: `{"type":"response.create"}`},
		{name: "null generate", body: `{"generate":true}`, generate: "null", want: `{"type":"response.create","generate":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := []byte(tc.body)
			got, err := buildResponsesWSCreateEvent(payload, common.RawMessage(tc.generate), tc.streamID, false)
			require.NoError(t, err)
			assert.JSONEq(t, tc.want, string(got))
			assert.Equal(t, tc.body, string(payload))
		})
	}
	for _, invalid := range []string{"", "{", "[]", "null", `"text"`, "{} trailing", `{"input":1,}`} {
		t.Run("invalid_"+invalid, func(t *testing.T) {
			_, err := buildResponsesWSCreateEvent([]byte(invalid), nil, "", false)
			require.Error(t, err)
		})
	}
	_, err := buildResponsesWSCreateEvent([]byte(`{}`), common.RawMessage(`{`), "", false)
	require.Error(t, err)
}

func TestBuildResponsesWSCreateEventPreservesLargeRawInput(t *testing.T) {
	input := `[{"type":"input_image","image_url":"data:image/png;base64,` + strings.Repeat("a", 1<<20) + `"}]`
	payload := []byte(`{"input":` + input + `,"vendor":{"id":9007199254740993,"price":1.2300e+4,"nested":{"stream":true}}}`)
	original := bytes.Clone(payload)
	got, err := buildResponsesWSCreateEvent(payload, nil, "", true)
	require.NoError(t, err)
	var event map[string]common.RawMessage
	require.NoError(t, common.Unmarshal(got, &event))
	assert.Equal(t, input, string(event["input"]))
	assert.Equal(t, `{"id":9007199254740993,"price":1.2300e+4,"nested":{"stream":true}}`, string(event["vendor"]))
	got[0] = '!'
	assert.Equal(t, original, payload, "the output must not alias the input storage")
}

func TestResponsesWSCreatePayloadStorageAndOverrides(t *testing.T) {
	previousConfig := common.GetDiskCacheConfig()
	t.Cleanup(func() { common.SetDiskCacheConfig(previousConfig) })
	for _, disk := range []bool{false, true} {
		for _, passthrough := range []bool{false, true} {
			t.Run(fmt.Sprintf("disk_%t/passthrough_%t", disk, passthrough), func(t *testing.T) {
				common.SetDiskCacheConfig(common.DiskCacheConfig{Enabled: disk, ThresholdMB: 0, MaxSizeMB: 64, Path: t.TempDir()})
				raw := []byte(`{"model":"gpt-4.1","input":"hello","service_tier":"priority","vendor":9007199254740993}`)
				var request dto.OpenAIResponsesRequest
				require.NoError(t, common.Unmarshal(raw, &request))
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(raw))
				common.SetContextKey(c, constant.ContextKeyOriginalModel, request.Model)
				common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeOpenAI)
				common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{PassThroughBodyEnabled: passthrough})
				common.SetContextKey(c, constant.ContextKeyChannelParamOverride, map[string]any{
					"type": "wrong", "event_id": "override", "background": true, "stream": true,
					"stream_id": "override", "stream_options": map[string]any{"include_usage": true, "include_obfuscation": false, "vendor": "ignored"},
					"generate": true, "input": "updated", "service_tier": "auto",
				})
				info := relaycommon.GenRelayInfoResponses(c, &request)
				storage, err := common.GetBodyStorage(c)
				require.NoError(t, err)
				defer storage.Close()
				assert.Equal(t, disk, storage.IsDisk())
				before := common.GetDiskCacheStats()
				payload, apiErr := buildResponsesWSCreatePayload(c, info, &responsesWSCreateRequest{Request: request, Generate: common.RawMessage(`false`), StreamID: "planner"})
				require.Nil(t, apiErr)
				assert.Equal(t, before, common.GetDiskCacheStats(), "event construction must not create outbound storage")
				if passthrough {
					assert.JSONEq(t, `{"type":"response.create","stream_id":"planner","generate":false,"model":"gpt-4.1","input":"hello","service_tier":"priority","vendor":9007199254740993}`, string(payload))
				} else {
					assert.JSONEq(t, `{"type":"response.create","stream_id":"planner","generate":false,"model":"gpt-4.1","input":"updated","service_tier":"auto","stream_options":{"include_obfuscation":false}}`, string(payload))
				}
				stored, err := storage.Bytes()
				require.NoError(t, err)
				assert.Equal(t, raw, stored)
				assert.Equal(t, common.RawMessage(`"hello"`), request.Input)
			})
		}
	}
}

func TestHTTPResponsesRequestOmitsWebSocketMetadata(t *testing.T) {
	var req dto.OpenAIResponsesRequest
	require.NoError(t, common.Unmarshal([]byte(`{"model":"gpt-5.3-codex-spark","input":"hi","stream":true,"generate":false,"stream_id":"planner","stream_options":{"include_obfuscation":false,"reasoning_summary_delivery":"sequential_cutoff"},"access_programs":{"cyber":"standard"}}`), &req))
	got, err := common.Marshal(req)
	require.NoError(t, err)
	assert.JSONEq(t, `{"model":"gpt-5.3-codex-spark","input":"hi","stream":true,"stream_options":{"include_obfuscation":false,"reasoning_summary_delivery":"sequential_cutoff"},"access_programs":{"cyber":"standard"}}`, string(got))
}

func TestBuildResponsesWSErrorPayloadIncludesStatus(t *testing.T) {
	payload, err := buildResponsesWSErrorPayload("evt_err", "", types.NewErrorWithStatusCode(
		errors.New("model is required"),
		types.ErrorCodeInvalidRequest,
		http.StatusBadRequest,
		types.ErrOptionWithSkipRetry(),
	))
	if err != nil {
		t.Fatalf("buildResponsesWSErrorPayload() error = %v", err)
	}
	var data struct {
		Type    string             `json:"type"`
		Status  int                `json:"status"`
		EventID string             `json:"event_id"`
		Error   *types.OpenAIError `json:"error"`
	}
	if err := common.Unmarshal(payload, &data); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if data.Type != "error" || data.Status != http.StatusBadRequest || data.EventID != "evt_err" {
		t.Fatalf("unexpected error event: %s", payload)
	}
	if data.Error == nil || data.Error.Code != string(types.ErrorCodeInvalidRequest) {
		t.Fatalf("unexpected error body: %#v", data.Error)
	}
}

func TestResponsesWSInvalidRequestErrorUsesBadRequestStatus(t *testing.T) {
	payload, err := buildResponsesWSErrorPayload("", "", newResponsesWSInvalidRequestError(errors.New("bad event")))
	if err != nil {
		t.Fatalf("buildResponsesWSErrorPayload() error = %v", err)
	}
	var data struct {
		Status int `json:"status"`
	}
	if err := common.Unmarshal(payload, &data); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if data.Status != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", data.Status, http.StatusBadRequest)
	}
}

func newTestResponsesWSTarget(t *testing.T) (*websocket.Conn, func()) {
	t.Helper()
	target, _, cleanup := newTestWebSocketPair(t)
	return target, cleanup
}

func newTestWebSocketPair(t *testing.T) (*websocket.Conn, *websocket.Conn, func()) {
	t.Helper()
	upgrader := websocket.Upgrader{}
	serverConnCh := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade websocket: %v", err)
			return
		}
		serverConnCh <- conn
	}))

	targetURL := "ws" + strings.TrimPrefix(server.URL, "http")
	target, _, err := websocket.DefaultDialer.Dial(targetURL, nil)
	if err != nil {
		server.Close()
		t.Fatalf("dial websocket: %v", err)
	}
	serverConn := <-serverConnCh
	cleanup := func() {
		_ = target.Close()
		_ = serverConn.Close()
		server.Close()
	}
	return target, serverConn, cleanup
}

func TestResponsesWSMessageSizeLimit(t *testing.T) {
	previous := constant.MaxRequestBodyMB
	constant.MaxRequestBodyMB = 1
	t.Cleanup(func() { constant.MaxRequestBodyMB = previous })
	client, server, cleanup := newTestWebSocketPair(t)
	defer cleanup()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
	var admitted atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		ResponsesWebSocketHelper(c, server, func(*http.Request, string, func(*gin.Context) *types.NewAPIError) *types.NewAPIError {
			admitted.Store(true)
			return nil
		})
	}()
	_ = client.WriteMessage(websocket.TextMessage, []byte(strings.Repeat("x", (1<<20)+1)))
	require.NoError(t, client.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, _, err := client.ReadMessage()
	assert.True(t, websocket.IsCloseError(err, websocket.CloseMessageTooBig), "oversized message must be rejected before admission: %v", err)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("websocket request did not exit after oversized message")
	}
	assert.False(t, admitted.Load())
}

func TestResponsesWSQueuedCreateRetainsOnlyFrame(t *testing.T) {
	queued := []byte(`{"type":"response.create","stream_id":"busy","event_id":"evt\u002dqueued","response_id":"unused\u002did","response":[]}`)
	fresh := []byte(`{"type":"response.create","stream_id":"other","event_id":"evt\u002dfresh","response":false}`)
	client, server, cleanup := newTestWebSocketPair(t)
	defer cleanup()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	busy := &responsesWSStream{current: &responsesWSCallState{}}
	s := &responsesWSSession{
		ctx:            ctx,
		cancel:         cancel,
		client:         server,
		request:        httptest.NewRequest(http.MethodGet, "/v1/responses", nil),
		connected:      true,
		active:         1,
		streams:        map[string]*responsesWSStream{"busy": busy},
		namedStreams:   1,
		changed:        make(chan struct{}),
		maxQueuedBytes: int64(len(queued) + len(fresh)),
		runner: func(r *http.Request, _ string, run func(*gin.Context) *types.NewAPIError) *types.NewAPIError {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = r
			return run(c)
		},
	}
	envelope, streamID, err := parseResponsesWSEnvelope(queued)
	require.NoError(t, err)
	require.Nil(t, s.enqueue(streamID, queued, envelope))
	require.Equal(t, []responsesWSPendingRequest{{body: queued}}, busy.queue)
	assert.Same(t, &queued[0], &busy.queue[0].body[0])
	assert.Equal(t, int64(len(queued)), s.queuedBytes)

	// Dispatch the waiting frame and the fresh frame in the same scheduling pass.
	busy.current = nil
	s.active = 0
	envelope, streamID, err = parseResponsesWSEnvelope(fresh)
	require.NoError(t, err)
	require.Nil(t, s.enqueue(streamID, fresh, envelope))
	s.workers.Wait()
	assert.Zero(t, s.queuedBytes)
	require.NoError(t, client.SetReadDeadline(time.Now().Add(time.Second)))
	ids := make(map[string]string)
	for range 2 {
		_, body, err := client.ReadMessage()
		require.NoError(t, err)
		var reply responsesWSErrorEvent
		require.NoError(t, common.Unmarshal(body, &reply))
		assert.Equal(t, "error", reply.Type)
		assert.Equal(t, http.StatusBadRequest, reply.Status)
		ids[reply.StreamID] = reply.EventID
	}
	assert.Equal(t, map[string]string{"busy": "evt-queued", "other": "evt-fresh"}, ids)
}

func TestResponsesWSKeepAliveTracksEachConnection(t *testing.T) {
	client, server, cleanupClient := newTestWebSocketPair(t)
	defer cleanupClient()
	target, upstream, cleanupTarget := newTestWebSocketPair(t)
	defer cleanupTarget()

	// Advance the relay's virtual clock, then inspect the ordered frames
	// buffered on each real socket. Neither peer sends Pongs in this test.
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s := &responsesWSSession{ctx: ctx, client: server, pingInterval: time.Minute}
		s.clientPing = wsmanager.StartKeepAlive(ctx, server, s.pingInterval)
		require.True(t, s.setTarget(target))
		synctest.Wait()
		time.Sleep(45 * time.Second)
		require.NoError(t, s.writeClient(nil, responsesWSMessage{kind: websocket.TextMessage, body: []byte("first")}))
		time.Sleep(45 * time.Second)
		require.NoError(t, s.writeClient(nil, responsesWSMessage{kind: websocket.TextMessage, body: []byte("second")}))
		require.NoError(t, s.writeTarget(websocket.TextMessage, []byte("request")))
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		cancel()
		s.clientPing.Stop()
		s.targetPing.Stop()
		time.Sleep(2 * time.Minute)
	})

	for _, tc := range []struct {
		sender, peer *websocket.Conn
		messages     []string
		pingsBefore  []int
	}{
		{server, client, []string{"first", "second", "end"}, []int{0, 0, 2}},
		{target, upstream, []string{"request", "end"}, []int{1, 3}},
	} {
		pings := 0
		tc.peer.SetPingHandler(func(string) error { pings++; return nil })
		require.NoError(t, tc.peer.SetReadDeadline(time.Now().Add(3*time.Second)))
		require.NoError(t, tc.sender.SetWriteDeadline(time.Now().Add(3*time.Second)))
		require.NoError(t, tc.sender.WriteMessage(websocket.TextMessage, []byte("end")))
		for i, want := range tc.messages {
			kind, data, err := tc.peer.ReadMessage()
			require.NoError(t, err)
			assert.Equal(t, websocket.TextMessage, kind)
			assert.Equal(t, want, string(data))
			assert.Equal(t, tc.pingsBefore[i], pings)
		}
	}
}

func TestRealtimeControlFramesPreserveUsageAndCancellation(t *testing.T) {
	client, server, closeClient := newTestWebSocketPair(t)
	defer closeClient()
	target, upstream, closeTarget := newTestWebSocketPair(t)
	defer closeTarget()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/realtime", nil)
	info := relaycommon.GenRelayInfoWs(c, server)
	info.ChannelMeta = &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o-realtime"}
	info.UsePrice = true
	info.TargetWs = target
	info.ClientPing = wsmanager.StartKeepAlive(ctx, server, time.Minute)
	info.TargetPing = wsmanager.StartKeepAlive(ctx, target, time.Minute)
	defer info.ClientPing.Stop()
	defer info.TargetPing.Stop()
	result := make(chan *dto.RealtimeUsage, 1)
	go func() {
		_, usage := openai.OpenaiRealtimeHandler(c, info)
		result <- usage
	}()

	const input = `{"type":"input_audio_buffer.commit"}`
	const output = `{"type":"response.done","response":{"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}}`
	deadline := time.Now().Add(3 * time.Second)
	for _, peer := range []*websocket.Conn{client, upstream} {
		require.NoError(t, peer.SetReadDeadline(deadline))
		require.NoError(t, peer.WriteControl(websocket.PingMessage, []byte("probe"), deadline))
	}
	require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(input)))
	require.NoError(t, upstream.WriteMessage(websocket.TextMessage, []byte(output)))
	for peer, want := range map[*websocket.Conn]string{client: output, upstream: input} {
		_, data, err := peer.ReadMessage()
		require.NoError(t, err)
		assert.Equal(t, want, string(data))
	}
	cancel()
	select {
	case usage := <-result:
		require.NotNil(t, usage)
		assert.Equal(t, dto.RealtimeUsage{InputTokens: 3, OutputTokens: 2, TotalTokens: 5}, *usage)
	case <-time.After(3 * time.Second):
		t.Fatal("Realtime readers did not stop after cancellation")
	}
}

func TestResponsesWSShutdownInterruptsBusyWriter(t *testing.T) {
	client, server, cleanupClient := newTestWebSocketPair(t)
	defer cleanupClient()
	target, peer, cleanupTarget := newTestWebSocketPair(t)
	defer cleanupTarget()
	ctx, cancel := context.WithCancel(context.Background())
	s := &responsesWSSession{ctx: ctx, cancel: cancel, client: server, target: target}
	// Blocked network writers own these locks. Shutdown must not wait for
	// them: its close frames are bounded control writes, and closing the
	// sockets is what interrupts those writers.
	s.clientWriteMu.Lock()
	defer s.clientWriteMu.Unlock()
	s.targetWriteMu.Lock()
	defer s.targetWriteMu.Unlock()
	done := make(chan struct{})
	go func() { s.shutdown(websocket.CloseInternalServerErr, "upstream connection closed"); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown waited for a network writer")
	}
	// A dropped socket would read as a synthetic 1006; 1011 is the frame.
	for _, conn := range []*websocket.Conn{client, peer} {
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
		_, _, err := conn.ReadMessage()
		assert.True(t, websocket.IsCloseError(err, websocket.CloseInternalServerErr), "want a 1011 close frame, got %v", err)
	}
	assert.Nil(t, s.getTarget())

	// An upstream dial that completes after shutdown is closed with a frame too.
	late, latePeer, cleanupLate := newTestWebSocketPair(t)
	defer cleanupLate()
	assert.False(t, s.setTarget(late))
	require.NoError(t, latePeer.SetReadDeadline(time.Now().Add(time.Second)))
	_, _, err := latePeer.ReadMessage()
	assert.True(t, websocket.IsCloseError(err, websocket.CloseNormalClosure), "want a 1000 close frame, got %v", err)
}

func TestResponsesWSPassthroughPreservesRawPricingParameters(t *testing.T) {
	create, _, err := normalizeResponsesWSTestMessage([]byte(`{"type":"response.create","generate":false,"response":{"model":"gpt-5.1","input":"hi","vendor":{"tier":"premium"},"stream":true}}`))
	require.NoError(t, err)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(string(create.Body)))
	c.Request.Header.Set("Content-Type", "application/json")
	common.SetContextKey(c, constant.ContextKeyOriginalModel, create.Request.Model)
	common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeOpenAI)
	common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{PassThroughBodyEnabled: true})
	info := relaycommon.GenRelayInfoResponses(c, &create.Request)
	payload, apiErr := buildResponsesWSCreatePayload(c, info, &create)
	require.Nil(t, apiErr)
	assert.JSONEq(t, `{"type":"response.create","generate":false,"model":"gpt-5.1","input":"hi","vendor":{"tier":"premium"}}`, string(payload))
	storage, err := common.GetBodyStorage(c)
	require.NoError(t, err)
	require.NoError(t, storage.Close())
}

func TestResponsesWSStreamIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, fields, want string
		invalid            bool
	}{
		{name: "default", fields: `"model":"gpt-4o"`},
		{name: "named", fields: `"model":"gpt-4o","stream_id":"planner.A-1_2"`, want: "planner.A-1_2"},
		{name: "wrapped", fields: `"response":{"model":"gpt-4o","stream_id":"wrapped"}`, want: "wrapped"},
		{name: "top-level-wins", fields: `"stream_id":"outer","response":{"model":"gpt-4o","stream_id":"inner"}`, want: "outer"},
		{name: "maximum", fields: `"model":"gpt-4o","stream_id":"` + strings.Repeat("a", 256) + `"`, want: strings.Repeat("a", 256)},
		{name: "too-long", fields: `"stream_id":"` + strings.Repeat("a", 257) + `"`, invalid: true},
		{name: "empty", fields: `"stream_id":""`, invalid: true},
		{name: "null", fields: `"stream_id":null`, invalid: true},
		{name: "number", fields: `"stream_id":123`, invalid: true},
		{name: "unicode", fields: `"stream_id":"计划"`, invalid: true},
		{name: "spaces", fields: `"stream_id":"a b"`, invalid: true},
		{name: "invalid-top-level", fields: `"stream_id":"","response":{"stream_id":"inner"}`, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			create, eventID, err := normalizeResponsesWSTestMessage([]byte(`{"type":"response.create","event_id":"test",` + tc.fields + `}`))
			assert.Equal(t, "test", eventID)
			if tc.invalid {
				require.ErrorContains(t, err, "stream_id")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, create.StreamID)
			assert.NotContains(t, string(create.Body), "stream_id")
			for _, passthrough := range []bool{false, true} {
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(string(create.Body)))
				common.SetContextKey(c, constant.ContextKeyOriginalModel, create.Request.Model)
				common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeOpenAI)
				common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{PassThroughBodyEnabled: passthrough})
				info := relaycommon.GenRelayInfoResponses(c, &create.Request)
				payload, apiErr := buildResponsesWSCreatePayload(c, info, &create)
				require.Nil(t, apiErr)
				var event map[string]any
				require.NoError(t, common.Unmarshal(payload, &event))
				if tc.want == "" {
					assert.NotContains(t, event, "stream_id")
				} else {
					assert.Equal(t, tc.want, event["stream_id"])
				}
				if storage, err := common.GetBodyStorage(c); err == nil {
					require.NoError(t, storage.Close())
				}
			}
		})
	}
}

func TestResponsesWSErrorAttribution(t *testing.T) {
	for _, tc := range []struct {
		name, payload, control            string
		terminal, ambiguous, controlError bool
	}{
		{name: "active-server-failure", payload: `{"status":500,"error":{"type":"server_error"}}`, terminal: true},
		{name: "other-stream", payload: `{"stream_id":"other","status":500}`},
		{name: "previous-response", payload: `{"response_id":"previous","status":500}`},
		{name: "cancel-event-id", payload: `{"event_id":"cancel","status":500}`, control: `{"event_id":"cancel"}`, controlError: true},
		{name: "cancel-target", payload: `{"response_id":"missing","status":400}`, control: `{"response_id":"missing"}`, controlError: true},
		{name: "cancel-code", payload: `{"error":{"type":"invalid_request_error","code":"response_not_found"}}`, control: `{"response_id":"missing"}`, controlError: true},
		{name: "ambiguous-after-cancel", payload: `{"status":500}`, control: `{"response_id":"active"}`, terminal: true, ambiguous: true},
		{name: "explicit-generation-failure", payload: `{"response_id":"active","status":500}`, control: `{"response_id":"active"}`, terminal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var event responsesWSErrorEvent
			require.NoError(t, common.Unmarshal([]byte(tc.payload), &event))
			terminal, ambiguous, controlError := responsesWSErrorEndsRequest(event, "planner", "active", []byte(tc.control))
			assert.Equal(t, tc.terminal, terminal)
			assert.Equal(t, tc.ambiguous, ambiguous)
			assert.Equal(t, tc.controlError, controlError)
		})
	}
}
