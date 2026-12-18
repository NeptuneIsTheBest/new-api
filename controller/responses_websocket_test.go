package controller

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/setting/request_plugin_setting"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"gorm.io/gorm"
)

var responsesWSTestUserSequence atomic.Int64

func setupResponsesWSRequestTest(t *testing.T) (*model.User, *model.Token) {
	t.Helper()
	require.NoError(t, i18n.Init())
	previousDB := model.DB
	previousLogDB := model.LOG_DB
	previousType := common.MainDatabaseType()
	previousLogType := common.LogDatabaseType()
	previousRedis := common.RedisEnabled
	previousRDB := common.RDB
	previousMaster, previousMemory, previousSQLite := common.IsMasterNode, common.MemoryCacheEnabled, common.SQLitePath
	previousEnabled := setting.ModelRequestRateLimitEnabled
	previousDuration := setting.ModelRequestRateLimitDurationMinutes
	previousTotal := setting.ModelRequestRateLimitCount
	previousSuccess := setting.ModelRequestRateLimitSuccessCount
	setting.ModelRequestRateLimitMutex.Lock()
	previousGroups := setting.ModelRequestRateLimitGroup
	setting.ModelRequestRateLimitGroup = nil
	setting.ModelRequestRateLimitMutex.Unlock()
	t.Setenv("SQL_DSN", os.Getenv("TEST_RESPONSES_SQL_DSN"))
	t.Setenv("LOG_SQL_DSN", os.Getenv("TEST_RESPONSES_LOG_SQL_DSN"))
	common.IsMasterNode, common.MemoryCacheEnabled, common.RedisEnabled = false, false, false
	common.SQLitePath = filepath.Join(t.TempDir(), "responses.db")
	require.NoError(t, model.InitDB())
	db := model.DB
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, model.InitLogDB())
	if model.LOG_DB != db {
		logSQL, err := model.LOG_DB.DB()
		require.NoError(t, err)
		logSQL.SetMaxOpenConns(1)
		t.Cleanup(func() { require.NoError(t, logSQL.Close()) })
	}
	setting.ModelRequestRateLimitEnabled = false
	t.Cleanup(func() {
		model.DB = previousDB
		model.LOG_DB = previousLogDB
		common.SetDatabaseTypes(previousType, previousLogType)
		common.RedisEnabled = previousRedis
		common.RDB = previousRDB
		common.IsMasterNode, common.MemoryCacheEnabled, common.SQLitePath = previousMaster, previousMemory, previousSQLite
		setting.ModelRequestRateLimitEnabled = previousEnabled
		setting.ModelRequestRateLimitDurationMinutes = previousDuration
		setting.ModelRequestRateLimitCount = previousTotal
		setting.ModelRequestRateLimitSuccessCount = previousSuccess
		setting.ModelRequestRateLimitMutex.Lock()
		setting.ModelRequestRateLimitGroup = previousGroups
		setting.ModelRequestRateLimitMutex.Unlock()
		require.NoError(t, sqlDB.Close())
	})
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}))
	// The shared in-memory limiter outlives each database fixture. Give every
	// user a separate quota bucket, including when the tests run with -count.
	user := &model.User{Id: 5062000 + int(responsesWSTestUserSequence.Add(1)), Username: "responses-ws-user", Status: common.UserStatusEnabled, Group: "default", Quota: 1000, AuthVersion: 1}
	require.NoError(t, db.Create(user).Error)
	token := &model.Token{UserId: user.Id, Key: "responseswstoken", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 100}
	require.NoError(t, db.Create(token).Error)
	t.Cleanup(func() {
		require.NoError(t, db.Unscoped().Delete(token).Error)
		require.NoError(t, db.Unscoped().Delete(user).Error)
	})
	return user, token
}

func newResponsesWSTestRunner(t *testing.T, token *model.Token) (relay.ResponsesWSRequestRunner, *http.Request) {
	t.Helper()
	var runner relay.ResponsesWSRequestRunner
	engine := gin.New()
	require.NoError(t, engine.SetTrustedProxies([]string{"127.0.0.1"}))
	engine.GET("/v1/responses", middleware.TokenAuth(), func(c *gin.Context) {
		runner = newResponsesWSRequestRunner(c)
	})
	request := httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
	request.RemoteAddr = "127.0.0.1:12345"
	request.Header.Set("Authorization", "Bearer sk-"+token.Key)
	request.Header.Set("X-Forwarded-For", "203.0.113.8")
	request.Header.Set("Connection", "Upgrade")
	request.Header.Set("Upgrade", "websocket")
	request.Header.Set("Sec-WebSocket-Key", "handshake-key")
	request.Header.Set("Sec-WebSocket-Version", "13")
	request.Header.Set("Sec-WebSocket-Extensions", "permessage-deflate")
	request.Header.Set("Sec-WebSocket-Protocol", "responses")
	request.Header.Set("Content-Length", "99")
	request.Header.Set("Content-Encoding", "gzip")
	request.Header.Set("X-Application-Header", "preserved")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	require.NotNil(t, runner)
	return runner, request
}

func TestResponsesWSRequestRunnerRefreshesBillingContextAndCleansBody(t *testing.T) {
	user, token := setupResponsesWSRequestTest(t)
	allowedIP := "203.0.113.8"
	require.NoError(t, model.DB.Model(token).Update("allow_ips", allowedIP).Error)
	runner, handshake := newResponsesWSTestRunner(t, token)
	// A later upstream header mutation must not replace the client's credential.
	handshake.Header.Set("Authorization", "Bearer upstream-secret")
	handshake.Header.Set("X-Forwarded-For", "198.51.100.99")
	var storage common.BodyStorage
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"input":"first"}`))
	require.Nil(t, runner(request, "ws-first", func(c *gin.Context) *types.NewAPIError {
		assert.Equal(t, user.Id, c.GetInt("id"))
		assert.Equal(t, 100, c.GetInt("token_quota"))
		assert.Equal(t, "203.0.113.8", c.ClientIP())
		assert.Equal(t, "ws-first", c.GetString(common.RequestIdKey))
		assert.Equal(t, "ws-first", c.Request.Context().Value(common.RequestIdKey))
		for _, header := range []string{"Connection", "Upgrade", "Sec-WebSocket-Key", "Sec-WebSocket-Version", "Sec-WebSocket-Extensions", "Sec-WebSocket-Protocol", "Content-Length", "Content-Encoding"} {
			assert.Empty(t, c.GetHeader(header))
		}
		assert.Equal(t, "preserved", c.GetHeader("X-Application-Header"))
		c.Set("previous_turn", true)
		var err error
		storage, err = common.GetBodyStorage(c)
		require.NoError(t, err)
		data, err := storage.Bytes()
		require.NoError(t, err)
		assert.JSONEq(t, `{"input":"first"}`, string(data))
		return nil
	}))
	_, err := storage.Bytes()
	assert.ErrorIs(t, err, common.ErrStorageClosed)
	require.NoError(t, model.DB.Model(token).Updates(map[string]any{
		"remain_quota": 2, "model_limits_enabled": true, "model_limits": "gpt-5.1",
	}).Error)
	require.NoError(t, model.DB.Model(user).Updates(map[string]any{
		"group": "updated", "setting": `{"billing_preference":"wallet_only"}`,
	}).Error)
	request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"input":"second"}`))
	require.Nil(t, runner(request, "ws-second", func(c *gin.Context) *types.NewAPIError {
		assert.Equal(t, 2, c.GetInt("token_quota"))
		assert.True(t, c.GetBool("token_model_limit_enabled"))
		modelLimits, _ := c.Get("token_model_limit")
		assert.Equal(t, map[string]bool{"gpt-5.1": true}, modelLimits)
		assert.Equal(t, "updated", common.GetContextKeyString(c, constant.ContextKeyUsingGroup))
		userSetting, ok := common.GetContextKeyType[dto.UserSetting](c, constant.ContextKeyUserSetting)
		require.True(t, ok)
		assert.Equal(t, "wallet_only", userSetting.BillingPreference)
		assert.Equal(t, "ws-second", c.GetString(common.RequestIdKey))
		_, leaked := c.Get("previous_turn")
		assert.False(t, leaked)
		_, leaked = c.Get(common.KeyBodyStorage)
		assert.False(t, leaked)
		return nil
	}))
}

func TestResponsesWSRequestRunnerRejectsRevokedCredentials(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		update func(*testing.T, *model.User, *model.Token)
	}{
		{name: "disabled token", status: http.StatusUnauthorized, update: func(t *testing.T, _ *model.User, token *model.Token) {
			require.NoError(t, model.DB.Model(token).Update("status", common.TokenStatusDisabled).Error)
		}},
		{name: "expired token", status: http.StatusUnauthorized, update: func(t *testing.T, _ *model.User, token *model.Token) {
			require.NoError(t, model.DB.Model(token).Update("expired_time", time.Now().Add(-time.Minute).Unix()).Error)
		}},
		{name: "exhausted token", status: http.StatusUnauthorized, update: func(t *testing.T, _ *model.User, token *model.Token) {
			require.NoError(t, model.DB.Model(token).Update("remain_quota", 0).Error)
		}},
		{name: "disabled user", status: http.StatusForbidden, update: func(t *testing.T, user *model.User, _ *model.Token) {
			require.NoError(t, model.DB.Model(user).Update("status", common.UserStatusDisabled).Error)
		}},
		{name: "deleted token", status: http.StatusUnauthorized, update: func(t *testing.T, _ *model.User, token *model.Token) {
			require.NoError(t, model.DB.Delete(token).Error)
		}},
		{name: "changed IP restriction", status: http.StatusForbidden, update: func(t *testing.T, _ *model.User, token *model.Token) {
			require.NoError(t, model.DB.Model(token).Update("allow_ips", "198.51.100.0/24").Error)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user, token := setupResponsesWSRequestTest(t)
			runner, _ := newResponsesWSTestRunner(t, token)
			require.Nil(t, runner(httptest.NewRequest(http.MethodPost, "/v1/responses", nil), "before", func(*gin.Context) *types.NewAPIError { return nil }))
			tc.update(t, user, token)
			called := false
			apiError := runner(httptest.NewRequest(http.MethodPost, "/v1/responses", nil), "after", func(*gin.Context) *types.NewAPIError {
				called = true
				return nil
			})
			require.NotNil(t, apiError)
			assert.Equal(t, tc.status, apiError.StatusCode)
			assert.False(t, called)
			assert.NotContains(t, apiError.Error(), token.Key)
		})
	}
}

func TestResponsesWSRequestRunnerUsesExistingMemoryRateLimit(t *testing.T) {
	require.NoError(t, i18n.Init())
	_, token := setupResponsesWSRequestTest(t)
	setting.ModelRequestRateLimitEnabled = true
	setting.ModelRequestRateLimitDurationMinutes = 1
	setting.ModelRequestRateLimitCount = 1
	setting.ModelRequestRateLimitSuccessCount = 100
	runner, _ := newResponsesWSTestRunner(t, token)
	called := 0
	handle := func(*gin.Context) *types.NewAPIError { called++; return nil }
	require.Nil(t, runner(httptest.NewRequest(http.MethodPost, "/v1/responses", nil), "first", handle))
	apiError := runner(httptest.NewRequest(http.MethodPost, "/v1/responses", nil), "limited", handle)
	require.NotNil(t, apiError)
	assert.Equal(t, http.StatusTooManyRequests, apiError.StatusCode)
	message := i18n.Translate("", i18n.MsgRateLimitTotalReached, map[string]any{"Minutes": 1, "Max": 1})
	assert.Equal(t, common.MessageWithRequestId(message, "limited"), apiError.Error())
	assert.Equal(t, 1, called)
}

func TestResponsesWSRequestRunnerSharesRedisSuccessLimitWithHTTP(t *testing.T) {
	_, token := setupResponsesWSRequestTest(t)
	redisServer := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: redisServer.Addr()})
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	common.RedisEnabled = true
	common.RDB = client
	setting.ModelRequestRateLimitEnabled = true
	setting.ModelRequestRateLimitDurationMinutes = 1
	setting.ModelRequestRateLimitCount = 0
	setting.ModelRequestRateLimitSuccessCount = 1
	runner, _ := newResponsesWSTestRunner(t, token)
	failed := types.NewErrorWithStatusCode(errors.New("invalid input"), types.ErrorCodeInvalidRequest, http.StatusBadRequest)
	assert.Same(t, failed, runner(httptest.NewRequest(http.MethodPost, "/v1/responses", nil), "failed", func(*gin.Context) *types.NewAPIError { return failed }))
	require.Nil(t, runner(httptest.NewRequest(http.MethodPost, "/v1/responses", nil), "successful", func(*gin.Context) *types.NewAPIError { return nil }))
	engine := gin.New()
	called := false
	engine.POST("/v1/responses", middleware.TokenAuth(), middleware.ModelRequestRateLimit(), func(c *gin.Context) { called = true })
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	request.Header.Set("Authorization", "Bearer sk-"+token.Key)
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	assert.Equal(t, http.StatusTooManyRequests, response.Code)
	assert.False(t, called)
}

type responsesWSBillingTest struct {
	httpUpstream http.HandlerFunc
	httpDone     chan struct{}
	user         *model.User
	token        *model.Token
	channel      *model.Channel
	client       *websocket.Conn
	done         chan struct{}
	upstreamDone chan struct{}
	connections  atomic.Int32
	gatewayURL   string
}

func (fixture *responsesWSBillingTest) closeAndWait(t *testing.T) {
	t.Helper()
	_ = fixture.client.Close()
	select {
	case <-fixture.done:
	case <-time.After(3 * time.Second):
		t.Error("gateway handler did not stop after closing its client")
	}
	if fixture.connections.Load() > 0 {
		select {
		case <-fixture.upstreamDone:
		case <-time.After(3 * time.Second):
			t.Error("upstream connection was not closed")
		}
	}
	// Health classification is synchronous at the request boundary; only the
	// Redis write is asynchronous, see waitPerfCounters.
}

func (fixture *responsesWSBillingTest) addModel(t *testing.T, name, upstreamModel, expression string) {
	t.Helper()
	modes, expressions := billing_setting.GetBillingModeCopy(), billing_setting.GetBillingExprCopy()
	modes[name], expressions[name] = billing_setting.BillingModeTieredExpr, expression
	modeJSON, err := common.Marshal(modes)
	require.NoError(t, err)
	expressionJSON, err := common.Marshal(expressions)
	require.NoError(t, err)
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"billing_setting.billing_mode": string(modeJSON),
		"billing_setting.billing_expr": string(expressionJSON),
	}))
	mapping := make(map[string]string)
	require.NoError(t, common.UnmarshalJsonStr(fixture.channel.GetModelMapping(), &mapping))
	mapping[name] = upstreamModel
	mappingJSON, err := common.Marshal(mapping)
	require.NoError(t, err)
	fixture.channel.Models += "," + name
	fixture.channel.ModelMapping = common.GetPointer(string(mappingJSON))
	require.NoError(t, model.DB.Model(fixture.channel).Updates(map[string]any{
		"models": fixture.channel.Models, "model_mapping": *fixture.channel.ModelMapping,
	}).Error)
	require.NoError(t, model.DB.Create(&model.Ability{ChannelId: fixture.channel.Id, Model: name, Group: "default", Enabled: true}).Error)
}

// waitPerfCounters waits for the asynchronous health samples of the fixture
// model to reach wantRequests and returns the request and success counters.
func waitPerfCounters(t *testing.T, wantRequests int64) (requests, successes int64) {
	t.Helper()
	require.Eventually(t, func() bool {
		requests, successes = 0, 0
		keys, err := common.RDB.Keys(context.Background(), "perf:ws-billing:*").Result()
		if err != nil {
			return false
		}
		for _, key := range keys {
			n, _ := common.RDB.HGet(context.Background(), key, "req").Int64()
			requests += n
			n, _ = common.RDB.HGet(context.Background(), key, "ok").Int64()
			successes += n
		}
		return requests >= wantRequests
	}, 3*time.Second, 10*time.Millisecond)
	return requests, successes
}

func newResponsesWSBillingTest(t *testing.T, expression string, handle func(*websocket.Conn, *http.Request), httpEvents ...string) *responsesWSBillingTest {
	t.Helper()
	user, token := setupResponsesWSRequestTest(t)
	previousTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = previousTimeout })
	previousBatch, previousLogs, previousCount, previousQuota := common.BatchUpdateEnabled, common.LogConsumeEnabled, constant.CountToken, common.QuotaPerUnit
	common.BatchUpdateEnabled, common.LogConsumeEnabled, constant.CountToken, common.QuotaPerUnit = false, true, false, 500000
	saved := map[string]string{}
	require.NoError(t, config.GlobalConfig.SaveToDB(func(key, value string) error {
		switch key {
		case "billing_setting.billing_mode", "billing_setting.billing_expr", "group_ratio_setting.group_ratio", "perf_metrics_setting.enabled":
			saved[key] = value
		}
		return nil
	}))
	t.Cleanup(func() {
		common.BatchUpdateEnabled, common.LogConsumeEnabled, constant.CountToken, common.QuotaPerUnit = previousBatch, previousLogs, previousCount, previousQuota
		require.NoError(t, config.GlobalConfig.LoadFromDB(saved))
	})
	expressions, err := common.Marshal(map[string]string{"ws-billing": expression})
	require.NoError(t, err)
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"billing_setting.billing_mode":    `{"ws-billing":"tiered_expr"}`,
		"billing_setting.billing_expr":    string(expressions),
		"group_ratio_setting.group_ratio": `{"default":1}`,
		"perf_metrics_setting.enabled":    "true",
	}))
	require.NoError(t, model.DB.AutoMigrate(&model.Channel{}, &model.Ability{}))
	require.NoError(t, model.LOG_DB.AutoMigrate(&model.Log{}))
	require.NoError(t, model.DB.Model(user).Updates(map[string]any{"quota": 100000, "setting": `{"billing_preference":"wallet_only"}`}).Error)
	require.NoError(t, model.DB.Model(token).Update("remain_quota", 3000).Error)

	fixture := &responsesWSBillingTest{user: user, token: token, done: make(chan struct{}), upstreamDone: make(chan struct{}), httpDone: make(chan struct{}, 1)}
	redisServer := miniredis.RunT(t)
	redisClient := redis.NewClient(&redis.Options{Addr: redisServer.Addr()})
	common.RDB, common.RedisEnabled = redisClient, true
	t.Cleanup(func() { require.NoError(t, redisClient.Close()) })
	var upstreamClosed sync.Once
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			if fixture.httpUpstream != nil {
				fixture.httpUpstream(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			for _, event := range httpEvents {
				_, _ = fmt.Fprintf(w, "data: %s\n\n", event)
			}
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if !assert.NoError(t, err) {
			return
		}
		fixture.connections.Add(1)
		defer ws.Close()
		defer upstreamClosed.Do(func() { close(fixture.upstreamDone) })
		handle(ws, r)
	}))
	t.Cleanup(upstream.Close)
	channel := &model.Channel{Name: "responses-ws-upstream", Key: "upstream-first\nupstream-second", Status: common.ChannelStatusEnabled, Type: constant.ChannelTypeOpenAI, Group: "default", Models: "ws-billing", BaseURL: &upstream.URL,
		ChannelInfo: model.ChannelInfo{IsMultiKey: true, MultiKeySize: 2, MultiKeyMode: constant.MultiKeyModePolling}}
	modelMapping := `{"ws-billing":"gpt-4o"}`
	channel.ModelMapping = &modelMapping
	channel.SetSetting(dto.ChannelSettings{ResponsesWebSocketEnabled: true})
	channel.SetOtherSettings(dto.ChannelOtherSettings{AllowServiceTier: true})
	require.NoError(t, model.DB.Create(channel).Error)
	fixture.channel = channel
	require.NoError(t, model.DB.Create(&model.Ability{ChannelId: channel.Id, Model: "ws-billing", Group: "default", Enabled: true}).Error)
	t.Cleanup(func() {
		require.NoError(t, model.LOG_DB.Where("token_id = ?", token.Id).Delete(&model.Log{}).Error)
		require.NoError(t, model.DB.Where("channel_id = ?", channel.Id).Delete(&model.Ability{}).Error)
		require.NoError(t, model.DB.Delete(channel).Error)
	})
	engine := gin.New()
	engine.GET("/v1/responses", middleware.TokenAuth(), func(c *gin.Context) {
		defer close(fixture.done)
		c.Set(common.RequestIdKey, "responses-ws-billing")
		ResponsesWebSocket(c)
	})
	engine.POST("/v1/responses", middleware.TokenAuth(), middleware.ModelRequestRateLimit(), middleware.Distribute(), func(c *gin.Context) {
		defer func() { fixture.httpDone <- struct{}{} }()
		c.Set(common.RequestIdKey, "responses-http-billing")
		Relay(c, types.RelayFormatOpenAIResponses)
	})
	gateway := httptest.NewServer(engine)
	fixture.gatewayURL = gateway.URL
	t.Cleanup(gateway.Close)
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gateway.URL, "http")+"/v1/responses", http.Header{"Authorization": []string{"Bearer sk-" + token.Key}})
	require.NoError(t, err)
	fixture.client = client
	t.Cleanup(func() { fixture.closeAndWait(t) })
	return fixture
}

func TestResponsesInterruptedStreamHealth(t *testing.T) {
	for _, scenario := range []string{"websocket timeout", "sse timeout", "sse client cancel"} {
		t.Run(scenario, func(t *testing.T) {
			events := []string{`{"type":"response.created","response":{"id":"partial","status":"in_progress"}}`, `{"type":"response.output_text.delta","delta":"hello"}`}
			fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, func(ws *websocket.Conn, _ *http.Request) {
				if _, _, err := ws.ReadMessage(); !assert.NoError(t, err) {
					return
				}
				for _, event := range events {
					if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(event))) {
						return
					}
				}
				_, _, _ = ws.ReadMessage()
			})
			constant.StreamingTimeout = 1
			fixture.httpUpstream = func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				for _, event := range events {
					_, _ = fmt.Fprintf(w, "data: %s\n\n", event)
				}
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}
			if scenario == "websocket timeout" {
				require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"hello"}`)))
				assert.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
				assert.Equal(t, "response.output_text.delta", readResponsesWSTestEvent(t, fixture.client)["type"])
				_, _, err := fixture.client.ReadMessage()
				require.Error(t, err, "idle timeout closes the incomplete stream")
			} else {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				request, err := http.NewRequestWithContext(ctx, http.MethodPost, fixture.gatewayURL+"/v1/responses", strings.NewReader(`{"model":"ws-billing","input":"hello","stream":true}`))
				require.NoError(t, err)
				request.Header.Set("Authorization", "Bearer sk-"+fixture.token.Key)
				request.Header.Set("Content-Type", "application/json")
				response, err := (&http.Client{Timeout: 3 * time.Second}).Do(request)
				require.NoError(t, err)
				if scenario == "sse client cancel" {
					reader := bufio.NewReader(response.Body)
					for {
						line, err := reader.ReadString('\n')
						require.NoError(t, err)
						if strings.Contains(line, "response.output_text.delta") {
							break
						}
					}
					cancel()
				} else {
					_, err = io.Copy(io.Discard, response.Body)
					require.NoError(t, err)
				}
				require.NoError(t, response.Body.Close())
				select {
				case <-fixture.httpDone:
				case <-time.After(3 * time.Second):
					t.Fatal("interrupted SSE request did not finish")
				}
			}
			fixture.closeAndWait(t)
			assertResponsesWSAccounting(t, fixture, []int{1000})
			if scenario == "sse client cancel" {
				keys, err := common.RDB.Keys(context.Background(), "perf:ws-billing:*").Result()
				require.NoError(t, err)
				assert.Empty(t, keys, "client cancellation must not affect model health")
				return
			}
			requests, successes := waitPerfCounters(t, 1)
			assert.Equal(t, int64(1), requests)
			assert.Zero(t, successes)
		})
	}
}

func readResponsesWSTestEvent(t *testing.T, client *websocket.Conn) map[string]any {
	t.Helper()
	require.NoError(t, client.SetReadDeadline(time.Now().Add(3*time.Second)))
	_, data, err := client.ReadMessage()
	require.NoError(t, err)
	var event map[string]any
	require.NoError(t, common.Unmarshal(data, &event))
	return event
}

func assertResponsesWSAccounting(t *testing.T, fixture *responsesWSBillingTest, expectedQuotas []int) {
	t.Helper()
	var logs []model.Log
	require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Order("id").Find(&logs).Error)
	require.Len(t, logs, len(expectedQuotas))
	var charged int
	for index, quota := range expectedQuotas {
		assert.Equal(t, quota, logs[index].Quota)
		charged += quota
	}
	require.NoError(t, model.DB.First(fixture.token, fixture.token.Id).Error)
	require.NoError(t, model.DB.First(fixture.user, fixture.user.Id).Error)
	assert.Equal(t, 3000-charged, fixture.token.RemainQuota)
	assert.Equal(t, charged, fixture.token.UsedQuota)
	assert.Equal(t, 100000-charged, fixture.user.Quota)
	assert.Equal(t, charged, fixture.user.UsedQuota)
}

func TestResponsesWarmupWebSocketContinuation(t *testing.T) {
	const price = `param("service_tier") == "priority" ? tier("next", fixed(0.002)) : tier("warm", fixed(0.25))`
	const first = `{"type":"response.completed","response":{"id":"resp_warm","status":"completed","output":[],"usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0}}}`
	const warmedAgain = `{"type":"response.done","response":{"id":"resp_warm_again","status":"completed","output":[],"usage":{"total_tokens":0}}}`
	const next = `{"type":"response.completed","response":{"id":"resp_next","status":"completed","usage":{"input_tokens":7,"output_tokens":3,"total_tokens":10}}}`
	fixture := newResponsesWSBillingTest(t, price, func(ws *websocket.Conn, _ *http.Request) {
		for i, terminal := range []string{first, warmedAgain, next} {
			_, data, err := ws.ReadMessage()
			if !assert.NoError(t, err) {
				return
			}
			switch i {
			case 0:
				assert.Equal(t, gjson.False, gjson.GetBytes(data, "generate").Type)
			case 1:
				assert.Equal(t, "resp_warm", gjson.GetBytes(data, "previous_response_id").Str)
				assert.Equal(t, gjson.True, gjson.GetBytes(data, "generate").Type)
				assert.Equal(t, gjson.True, gjson.GetBytes(data, "prompt_cache_options.prewarm").Type)
			case 2:
				assert.Equal(t, "resp_warm_again", gjson.GetBytes(data, "previous_response_id").Str)
				assert.False(t, gjson.GetBytes(data, "generate").Exists())
			}
			if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(terminal))) {
				return
			}
		}
		_, _, _ = ws.ReadMessage()
	})
	constant.CountToken = true
	// Both balances are smaller than the first model price. The invalid image
	// would also fail input estimation if preparation tried to measure it.
	previousMedia := constant.GetMediaToken
	constant.GetMediaToken = true
	t.Cleanup(func() { constant.GetMediaToken = previousMedia })
	firstRequest := `{"type":"response.create","response":{"model":"ws-billing","generate":false,"input":[{"role":"user","content":[{"type":"input_image","detail":"high","image_url":"data:image/png;base64,broken"}]}]}}`
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(firstRequest)))
	require.NoError(t, fixture.client.SetReadDeadline(time.Now().Add(3*time.Second)))
	_, data, err := fixture.client.ReadMessage()
	require.NoError(t, err)
	require.JSONEq(t, first, string(data))
	id := gjson.GetBytes(data, "response.id").Str
	sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "generate": true, "prompt_cache_options": map[string]any{"prewarm": true}, "previous_response_id": id, "input": "another warmup"})
	_, data, err = fixture.client.ReadMessage()
	require.NoError(t, err)
	require.JSONEq(t, warmedAgain, string(data))
	id = gjson.GetBytes(data, "response.id").Str
	sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "previous_response_id": id, "input": "continue", "service_tier": "priority"})
	_, data, err = fixture.client.ReadMessage()
	require.NoError(t, err)
	require.JSONEq(t, next, string(data))
	assertResponsesWSAccounting(t, fixture, []int{0, 0, 1000})
	var logs []model.Log
	require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Order("id").Find(&logs).Error)
	assert.Zero(t, logs[0].PromptTokens)
	assert.True(t, gjson.Get(logs[0].Other, "responses_warmup").Bool())
	assert.Equal(t, "completed", gjson.Get(logs[0].Other, "stream_status.response_status").Str)
	assert.NotContains(t, logs[0].Content, "timeout")
	assert.True(t, gjson.Get(logs[1].Other, "responses_warmup").Bool())
	assert.False(t, gjson.Get(logs[2].Other, "responses_warmup").Exists())
	assert.Equal(t, 7, logs[2].PromptTokens)
	assert.Equal(t, 3, logs[2].CompletionTokens)
}

func TestResponsesWarmupWebSocketDuplicateDelta(t *testing.T) {
	const terminal = `{"type":"response.completed","response":{"id":"resp_warm","status":"completed","output":[],"usage":{"total_tokens":0}}}`
	for _, tc := range []struct{ name, delta string }{
		{"flat", `{"type":"response.output_text.delta","delta":"hello","delta":null}`},
		{"nested", `{"type":"response.output_text.delta","response":{"id":"resp_warm"},"delta":"hello","delta":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, func(ws *websocket.Conn, _ *http.Request) {
				if _, _, err := ws.ReadMessage(); !assert.NoError(t, err) {
					return
				}
				for _, event := range []string{tc.delta, terminal} {
					if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(event))) {
						return
					}
				}
				_, _, _ = ws.ReadMessage()
			})
			constant.CountToken = true
			require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"hi","generate":false}`)))
			require.NoError(t, fixture.client.SetReadDeadline(time.Now().Add(3*time.Second)))
			_, data, err := fixture.client.ReadMessage()
			require.NoError(t, err)
			assert.Equal(t, tc.delta, string(data))
			assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
			assertResponsesWSAccounting(t, fixture, []int{1000})
			var log model.Log
			require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).First(&log).Error)
			assert.True(t, gjson.Get(log.Other, "responses_warmup").Bool())
			assert.Equal(t, 1, log.CompletionTokens)
		})
	}
}

func (fixture *responsesWSBillingTest) postResponses(t *testing.T, body string) (int, string) {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, fixture.gatewayURL+"/v1/responses", strings.NewReader(body))
	require.NoError(t, err)
	request.Header.Set("Authorization", "Bearer sk-"+fixture.token.Key)
	request.Header.Set("Content-Type", "application/json")
	response, err := (&http.Client{Timeout: 3 * time.Second}).Do(request)
	require.NoError(t, err)
	data, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	select {
	case <-fixture.httpDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Responses request did not finish settlement")
	}
	return response.StatusCode, string(data)
}

func TestResponsesWarmupHTTPAccounting(t *testing.T) {
	const fixed = `tier("request", fixed(0.002))`
	const expensive = `tier("request", fixed(0.25))`
	const tokenPrice = `tier("tokens", p * 2 + cc * 6 + c * 4)`
	for _, tc := range []struct {
		name, price, usage, output, delta, override, model string
		passthroughOptions                                 string
		stream, ordinary, reject, estimate                 bool
		wantQuota, prompt, completion                      int
		legacyPrice                                        float64
	}{
		{name: "json total zero", price: expensive, usage: `{"total_tokens":0}`},
		{name: "stream input and output zero", stream: true, price: expensive, usage: `{"input_tokens":0,"output_tokens":0}`},
		{name: "cache write charged", stream: true, price: tokenPrice, usage: `{"input_tokens":12,"output_tokens":0,"total_tokens":12,"input_tokens_details":{"cache_write_tokens":5}}`, wantQuota: 22, prompt: 12},
		{name: "compatible upstream reports prompt tokens", price: tokenPrice, usage: `{"prompt_tokens":12,"completion_tokens":0,"total_tokens":12,"prompt_tokens_details":{"cache_write_tokens":5}}`, wantQuota: 22, prompt: 12},
		{name: "cache write without aggregate tokens", price: tokenPrice, usage: `{"input_tokens":0,"output_tokens":0,"total_tokens":0,"input_tokens_details":{"cache_write_tokens":5}}`, wantQuota: 15},
		{name: "total only positive", price: tokenPrice, usage: `{"total_tokens":9}`, wantQuota: 9, prompt: 9},
		{name: "intermediate usage kept", stream: true, price: tokenPrice, delta: `{"type":"response.in_progress","response":{"id":"resp_prewarm_http","usage":{"input_tokens":7,"output_tokens":0,"total_tokens":7}}}`, usage: `{"total_tokens":0}`, wantQuota: 7, prompt: 7},
		{name: "reported zero input preserved", price: tokenPrice, usage: `{"input_tokens":0,"output_tokens":3,"total_tokens":3}`, wantQuota: 6, completion: 3},
		{name: "missing usage", price: fixed, estimate: true, wantQuota: 1000},
		{name: "null usage", price: fixed, usage: "null", estimate: true, wantQuota: 1000},
		{name: "empty usage", stream: true, price: fixed, usage: "{}", estimate: true, wantQuota: 1000},
		{name: "output before zero terminal", stream: true, price: fixed, usage: `{"total_tokens":0}`, delta: `{"type":"response.output_text.delta","delta":"hello"}`, estimate: true, wantQuota: 1000, completion: 1},
		{name: "duplicate null delta", stream: true, price: fixed, usage: `{"total_tokens":0}`, delta: `{"type":"response.output_text.delta","delta":"hello","delta":null}`, estimate: true, wantQuota: 1000, completion: 1},
		{name: "null delta only", stream: true, price: fixed, usage: `{"total_tokens":0}`, delta: `{"type":"response.output_text.delta","delta":null}`},
		{name: "shell output before zero terminal", stream: true, price: fixed, usage: `{"total_tokens":0}`, delta: `{"type":"response.shell_call_output_content.delta","delta":{"stderr":"warning"}}`, estimate: true, wantQuota: 1000},
		{name: "duplicate null shell delta", stream: true, price: fixed, usage: `{"total_tokens":0}`, delta: `{"type":"response.shell_call_output_content.delta","delta":{"stderr":"warning"},"delta":null}`, estimate: true, wantQuota: 1000},
		{name: "empty shell output", stream: true, price: fixed, usage: `{"total_tokens":0}`, delta: `{"type":"response.shell_call_output_content.delta","delta":{"stdout":""}}`},
		{name: "text only in done frame", stream: true, price: fixed, usage: `{"total_tokens":0}`, delta: `{"type":"response.output_text.done","text":"hello"}`, estimate: true, wantQuota: 1000, completion: 1},
		{name: "partial count is not explicit zero", price: fixed, usage: `{"input_tokens":0}`, estimate: true, wantQuota: 1000},
		{name: "nontext item on terminal", price: fixed, usage: `{"total_tokens":0}`, output: `[{"type":"function_call","name":"lookup","arguments":"{}"}]`, estimate: true, wantQuota: 1000},
		{name: "ordinary generation", ordinary: true, price: fixed, usage: `{"total_tokens":0}`, wantQuota: 1000},
		{name: "channel enables warmup", ordinary: true, override: "true", price: expensive, usage: `{"total_tokens":0}`},
		{name: "channel restores generation", override: "false", price: expensive, reject: true},
		{name: "disk passthrough last cache options", price: expensive, usage: `{"total_tokens":0}`, passthroughOptions: `"prompt_cache_options":{"prewarm":false},"prompt_cache_options":{"prewarm":"true","prewarm":true}`},
		{name: "legacy per-call warmup", price: fixed, legacyPrice: 0.25, usage: `{"total_tokens":0}`},
		{name: "audio fixed warmup", price: expensive, model: "gpt-4o-audio-warmup", usage: `{"total_tokens":0}`},
		{name: "legacy audio measured", price: fixed, legacyPrice: 0.002, model: "gpt-4o-audio-warmup", usage: `{"input_tokens":2,"output_tokens":0,"total_tokens":2}`, prompt: 2, wantQuota: 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newResponsesWSBillingTest(t, tc.price, nil)
			constant.CountToken = true
			if tc.passthroughOptions != "" {
				oldDisk := common.GetDiskCacheConfig()
				t.Cleanup(func() { common.SetDiskCacheConfig(oldDisk) })
				common.SetDiskCacheConfig(common.DiskCacheConfig{Enabled: true, ThresholdMB: 0, MaxSizeMB: 64, Path: t.TempDir()})
				settings := fixture.channel.GetSetting()
				settings.PassThroughBodyEnabled = true
				fixture.channel.SetSetting(settings)
				require.NoError(t, model.DB.Model(fixture.channel).Update("setting", fixture.channel.Setting).Error)
			}
			modelName := "ws-billing"
			if tc.model != "" {
				modelName = tc.model
				fixture.addModel(t, modelName, "gpt-4o-audio-preview", tc.price)
			}
			if tc.legacyPrice > 0 {
				saved := ratio_setting.ModelPrice2JSONString()
				t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(saved)) })
				prices := ratio_setting.GetModelPriceCopy()
				prices[modelName] = tc.legacyPrice
				encoded, err := common.Marshal(prices)
				require.NoError(t, err)
				require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(string(encoded)))
				require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{"billing_setting.billing_mode": "{}"}))
			}
			if tc.override != "" {
				override := `{"operations":[{"path":"prompt_cache_options.prewarm","mode":"set","value":` + tc.override + `}]}`
				require.NoError(t, model.DB.Model(fixture.channel).Update("param_override", override).Error)
			}
			output := tc.output
			if output == "" {
				output = "[]"
			}
			result := `{"id":"resp_prewarm_http","status":"completed","output":` + output
			if tc.usage != "" {
				result += `,"usage":` + tc.usage
			}
			result += "}"
			fixture.httpUpstream = func(w http.ResponseWriter, request *http.Request) {
				if !assert.False(t, tc.reject, "ordinary price must be reserved before upstream") {
					return
				}
				body, err := io.ReadAll(request.Body)
				if !assert.NoError(t, err) {
					return
				}
				if tc.passthroughOptions != "" {
					assert.Contains(t, string(body), tc.passthroughOptions)
				} else {
					assert.Equal(t, !tc.ordinary || tc.override == "true", gjson.GetBytes(body, "prompt_cache_options.prewarm").Type == gjson.True)
				}
				if tc.stream {
					w.Header().Set("Content-Type", "text/event-stream")
					if tc.delta != "" {
						_, _ = fmt.Fprintf(w, "data: %s\n\n", tc.delta)
					}
					_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":%s}\n\ndata: [DONE]\n\n", result)
				} else {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, result)
				}
			}
			options := tc.passthroughOptions
			if options == "" {
				options = fmt.Sprintf(`"prompt_cache_options":{"prewarm":%t}`, !tc.ordinary)
			}
			request := fmt.Sprintf(`{"model":%q,"input":"a nonempty prompt","stream":%t,%s}`, modelName, tc.stream, options)
			status, body := fixture.postResponses(t, request)
			if tc.reject {
				require.Equal(t, http.StatusForbidden, status, body)
				assertResponsesWSAccounting(t, fixture, nil)
				return
			}
			require.Equal(t, http.StatusOK, status, body)
			if tc.stream {
				assert.Contains(t, body, result)
				if tc.delta != "" {
					assert.Contains(t, body, "data: "+tc.delta+"\n\n")
				}
			} else {
				assert.JSONEq(t, result, body)
			}
			assertResponsesWSAccounting(t, fixture, []int{tc.wantQuota})
			var log model.Log
			require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).First(&log).Error)
			if tc.estimate {
				assert.Positive(t, log.PromptTokens)
			} else {
				assert.Equal(t, tc.prompt, log.PromptTokens)
			}
			assert.Equal(t, tc.completion, log.CompletionTokens)
			if tc.name == "cache write charged" {
				assert.Equal(t, int64(5), gjson.Get(log.Other, "cache_write_tokens").Int())
			}
		})
	}
}

func TestResponsesWarmupSubscriptionReservation(t *testing.T) {
	fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.25))`, nil)
	require.NoError(t, model.DB.AutoMigrate(&model.SubscriptionPlan{}, &model.UserSubscription{}, &model.SubscriptionPreConsumeRecord{}))
	plan := model.SubscriptionPlan{Title: "Warmup test"}
	require.NoError(t, model.DB.Create(&plan).Error)
	sub := model.UserSubscription{UserId: fixture.user.Id, PlanId: plan.Id, AmountTotal: 2, Status: "active", StartTime: time.Now().Unix(), EndTime: time.Now().Add(time.Hour).Unix()}
	require.NoError(t, model.DB.Create(&sub).Error)
	t.Cleanup(func() {
		require.NoError(t, model.DB.Where("user_id = ?", fixture.user.Id).Delete(&model.SubscriptionPreConsumeRecord{}).Error)
		require.NoError(t, model.DB.Delete(&sub).Error)
		require.NoError(t, model.DB.Delete(&plan).Error)
	})
	require.NoError(t, model.DB.First(fixture.user, fixture.user.Id).Error)
	fixture.user.SetSetting(dto.UserSetting{BillingPreference: "subscription_only"})
	require.NoError(t, fixture.user.Update(false))
	fixture.httpUpstream = func(w http.ResponseWriter, _ *http.Request) {
		var reserved model.UserSubscription
		if assert.NoError(t, model.DB.First(&reserved, sub.Id).Error) {
			assert.Equal(t, int64(1), reserved.AmountUsed)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"subscription_warmup","output":[],"usage":{"total_tokens":0}}`)
	}
	status, body := fixture.postResponses(t, `{"model":"ws-billing","input":"hello","prompt_cache_options":{"prewarm":true}}`)
	require.Equal(t, http.StatusOK, status, body)
	require.NoError(t, model.DB.First(&sub, sub.Id).Error)
	assert.Zero(t, sub.AmountUsed)
	assertResponsesWSAccounting(t, fixture, []int{0})
}

func TestResponsesWarmupRetryUsesFinalCreateAndFrozenPrice(t *testing.T) {
	for _, tc := range []struct {
		name, price  string
		firstWarmup  bool
		wantAttempts int32
		status       int
	}{
		{"warmup becomes unaffordable generation", `tier("request", fixed(0.25))`, true, 1, http.StatusForbidden},
		{"reserved generation becomes free warmup", `tier("request", fixed(0.002))`, false, 2, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newResponsesWSBillingTest(t, tc.price, nil)
			oldRetries := common.RetryTimes
			common.RetryTimes = 1
			t.Cleanup(func() { common.RetryTimes = oldRetries })
			var attempts atomic.Int32
			fixture.httpUpstream = func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				raw, err := io.ReadAll(r.Body)
				if !assert.NoError(t, err) {
					return
				}
				if attempts.Add(1) == 1 {
					assert.Equal(t, tc.firstWarmup, gjson.GetBytes(raw, "prompt_cache_options.prewarm").Bool())
					override := fmt.Sprintf(`{"operations":[{"path":"prompt_cache_options.prewarm","mode":"set","value":%t}]}`, !tc.firstWarmup)
					assert.NoError(t, model.DB.Model(fixture.channel).Update("param_override", override).Error)
					assert.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{"billing_setting.billing_expr": `{"ws-billing":"tier(\"free\", fixed(0))"}`}))
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = io.WriteString(w, `{"error":{"code":"server_error","type":"server_error","message":"retry"}}`)
					return
				}
				assert.Equal(t, gjson.True, gjson.GetBytes(raw, "prompt_cache_options.prewarm").Type)
				_, _ = io.WriteString(w, `{"id":"retried","status":"completed","output":[],"usage":{"total_tokens":0}}`)
			}
			request := fmt.Sprintf(`{"model":"ws-billing","input":"hello","prompt_cache_options":{"prewarm":%t}}`, tc.firstWarmup)
			status, body := fixture.postResponses(t, request)
			require.Equal(t, tc.status, status, body)
			assert.Equal(t, tc.wantAttempts, attempts.Load())
			if tc.firstWarmup {
				assertResponsesWSAccounting(t, fixture, nil)
			} else {
				assertResponsesWSAccounting(t, fixture, []int{0})
			}
		})
	}
}

func TestResponsesWebSocketReusesConnectionAndSettlesEachRequest(t *testing.T) {
	const terminalFrame = `{ "type":"response.completed", "response":{
		"id":"resp_%d", "created_at":1.7865886E9, "status":"completed", "model":%q, "output":[],
		"tools":[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{"key":{"type":"string"}}}}],
		"vendor_extension":{"keep":[1,true,null]}, "usage":{"input_tokens":1000,"output_tokens":10,"total_tokens":1010}
	} }`
	type upstreamRequest struct {
		Authorization      string
		Type               string `json:"type"`
		Model              string `json:"model"`
		PreviousResponseID string `json:"previous_response_id"`
		ServiceTier        string `json:"service_tier"`
	}
	received := make(chan upstreamRequest, 4)
	fixture := newResponsesWSBillingTest(t, `param("service_tier") == "priority" ? tier("priority", p * 4) : tier("base", p * 2)`, func(ws *websocket.Conn, r *http.Request) {
		for index := 1; ; index++ {
			_, data, err := ws.ReadMessage()
			if err != nil {
				return
			}
			var event upstreamRequest
			if !assert.NoError(t, common.Unmarshal(data, &event)) {
				return
			}
			event.Authorization = r.Header.Get("Authorization")
			received <- event
			if index == 2 {
				duplicate := `{"type":"response.completed","response":{"id":"resp_1","status":"completed","usage":{"input_tokens":1000,"output_tokens":10,"total_tokens":1010}}}`
				if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(duplicate))) {
					return
				}
			}
			terminal := fmt.Sprintf(terminalFrame, index, event.Model)
			if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(terminal))) {
				return
			}
		}
	})
	client, user, token := fixture.client, fixture.user, fixture.token
	fixture.addModel(t, "ws-billing-other", "gpt-4.1", `tier("input", p)`)
	require.NoError(t, model.DB.Model(token).Update("remain_quota", 3500).Error)
	require.NoError(t, model.InvalidateUserTokensCache(user.Id))
	models := []string{"ws-billing", "ws-billing", "ws-billing-other"}
	upstreamModels := []string{"gpt-4o", "gpt-4o", "gpt-4.1"}

	for index, payload := range []string{
		`{"type":"response.create","model":"ws-billing","input":"first","service_tier":"default"}`,
		`{"type":"response.create","model":"ws-billing","input":"second","previous_response_id":"resp_1","service_tier":"priority"}`,
		`{"type":"response.create","response":{"model":"ws-billing-other","input":"third","previous_response_id":"resp_2","service_tier":"priority"}}`,
	} {
		require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(payload)))
		require.NoError(t, client.SetReadDeadline(time.Now().Add(3*time.Second)))
		_, data, err := client.ReadMessage()
		require.NoError(t, err)
		require.Equal(t, fmt.Sprintf(terminalFrame, index+1, upstreamModels[index]), string(data))
		observed := <-received
		assert.Equal(t, "Bearer upstream-first", observed.Authorization)
		assert.Equal(t, upstreamModels[index], observed.Model)
		assert.Equal(t, "response.create", observed.Type)
		if index == 0 {
			assert.Empty(t, observed.PreviousResponseID)
			assert.Equal(t, "default", observed.ServiceTier)
		} else {
			assert.Equal(t, fmt.Sprintf("resp_%d", index), observed.PreviousResponseID)
			assert.Equal(t, "priority", observed.ServiceTier)
		}
	}

	require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"exhausted"}`)))
	require.NoError(t, client.SetReadDeadline(time.Now().Add(3*time.Second)))
	_, data, err := client.ReadMessage()
	require.NoError(t, err)
	var rejection struct {
		Type   string `json:"type"`
		Status int    `json:"status"`
	}
	require.NoError(t, common.Unmarshal(data, &rejection))
	assert.Equal(t, "error", rejection.Type)
	assert.Equal(t, http.StatusUnauthorized, rejection.Status)
	assert.Equal(t, int32(1), fixture.connections.Load())
	assert.Empty(t, received, "exhausted token must be rejected before contacting upstream")
	var logs []model.Log
	require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Order("id").Find(&logs).Error)
	require.Len(t, logs, 3)
	for index, expectedQuota := range []int{1000, 2000, 500} {
		assert.Equal(t, expectedQuota, logs[index].Quota)
		assert.Equal(t, models[index], logs[index].ModelName)
		assert.Equal(t, fmt.Sprintf("responses-ws-billing-ws-%d", index), logs[index].RequestId)
		assert.Equal(t, 1000, logs[index].PromptTokens)
		assert.Equal(t, 10, logs[index].CompletionTokens)
	}
	// Routing decisions are persisted per request: the first create selects a
	// channel, later creates on the same connection reuse it as a pin.
	for index, wantDecision := range []string{"attempt:channel_selected", "select:pinned_channel", "select:pinned_channel"} {
		var other struct {
			AdminInfo struct {
				RequestPolicy []struct {
					ChannelID int `json:"channel_id"`
					Decision  struct {
						Action string `json:"action"`
						Reason string `json:"reason"`
					} `json:"decision"`
				} `json:"request_policy"`
			} `json:"admin_info"`
		}
		require.NoError(t, common.UnmarshalJsonStr(logs[index].Other, &other))
		var decisions []string
		for _, event := range other.AdminInfo.RequestPolicy {
			assert.Equal(t, fixture.channel.Id, event.ChannelID)
			decisions = append(decisions, event.Decision.Action+":"+event.Decision.Reason)
		}
		assert.Contains(t, decisions, wantDecision, "request %d policy events: %v", index, decisions)
	}
	require.NoError(t, model.DB.First(token, token.Id).Error)
	require.NoError(t, model.DB.First(user, user.Id).Error)
	assert.Zero(t, token.RemainQuota)
	assert.Equal(t, 3500, token.UsedQuota)
	assert.Equal(t, 96500, user.Quota)
	assert.Equal(t, 3500, user.UsedQuota)
}

// Both transports must reach the same upstream target with the same
// credential placement and settle identically for every supported channel type.
func TestResponsesWebSocketDialsNativeResponsesChannelTypes(t *testing.T) {
	type upstreamTarget struct {
		Path, Authorization, QueryKey string
	}
	queryAuthRoute := dto.ChannelOtherSettings{AdvancedCustom: &dto.AdvancedCustomConfig{Routes: []dto.AdvancedCustomRoute{{
		IncomingPath: "/v1/responses", UpstreamPath: "/upstream/responses",
		Auth: &dto.AdvancedCustomRouteAuth{Type: dto.AdvancedCustomAuthTypeQuery, Name: "api_key", Value: "{api_key}"},
	}}}}
	bearer := func(key string) upstreamTarget {
		return upstreamTarget{Path: "/v1/responses", Authorization: "Bearer " + key}
	}
	for _, tc := range []struct {
		name          string
		channelType   int
		otherSettings dto.ChannelOtherSettings
		want          func(key string) upstreamTarget
	}{
		{name: "new api", channelType: constant.ChannelTypeNewAPI, want: bearer},
		{name: "sub2api", channelType: constant.ChannelTypeSub2API, want: bearer},
		{name: "advanced custom query auth", channelType: constant.ChannelTypeAdvancedCustom, otherSettings: queryAuthRoute, want: func(key string) upstreamTarget {
			return upstreamTarget{Path: "/upstream/responses", QueryKey: key}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const terminal = `{"type":"response.completed","response":{"id":"first","status":"completed","usage":{"input_tokens":1000,"output_tokens":10,"total_tokens":1010}}}`
			targets := make(chan upstreamTarget, 2)
			observe := func(r *http.Request) {
				targets <- upstreamTarget{Path: r.URL.Path, Authorization: r.Header.Get("Authorization"), QueryKey: r.URL.Query().Get("api_key")}
			}
			fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, func(ws *websocket.Conn, r *http.Request) {
				observe(r)
				if _, _, err := ws.ReadMessage(); !assert.NoError(t, err) {
					return
				}
				if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(terminal))) {
					return
				}
				_, _, _ = ws.ReadMessage()
			})
			fixture.httpUpstream = func(w http.ResponseWriter, r *http.Request) {
				observe(r)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", terminal)
			}
			fixture.channel.SetOtherSettings(tc.otherSettings)
			require.NoError(t, model.DB.Model(fixture.channel).Updates(map[string]any{"type": tc.channelType, "settings": fixture.channel.OtherSettings}).Error)

			require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"hi"}`)))
			assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
			assert.Equal(t, tc.want("upstream-first"), <-targets)

			request, err := http.NewRequest(http.MethodPost, fixture.gatewayURL+"/v1/responses", strings.NewReader(`{"model":"ws-billing","input":"hi","stream":true}`))
			require.NoError(t, err)
			request.Header.Set("Authorization", "Bearer sk-"+fixture.token.Key)
			request.Header.Set("Content-Type", "application/json")
			response, err := (&http.Client{Timeout: 3 * time.Second}).Do(request)
			require.NoError(t, err)
			body, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
			assert.Equal(t, http.StatusOK, response.StatusCode)
			assert.Contains(t, string(body), terminal)
			select {
			case <-fixture.httpDone:
			case <-time.After(3 * time.Second):
				t.Fatal("HTTP request did not finish")
			}
			// The polling multi-key channel rotates to its second key for the HTTP request.
			assert.Equal(t, tc.want("upstream-second"), <-targets)
			fixture.closeAndWait(t)
			assertResponsesWSAccounting(t, fixture, []int{1000, 1000})
		})
	}
}

func TestResponsesWebSocketDisconnectSettlesDeliveredOutputOnce(t *testing.T) {
	fixture := newResponsesWSBillingTest(t, `tier("output", c * 2)`, func(ws *websocket.Conn, _ *http.Request) {
		if _, _, err := ws.ReadMessage(); !assert.NoError(t, err) {
			return
		}
		for _, event := range []string{
			`{"type":"response.created","response":{"id":"partial","status":"in_progress"}}`,
			`{"type":"response.output_text.delta","delta":"hello"}`,
		} {
			if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(event))) {
				return
			}
		}
		_, _, _ = ws.ReadMessage()
	})
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"hi","max_output_tokens":1}`)))
	assert.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
	delta := readResponsesWSTestEvent(t, fixture.client)
	require.Equal(t, "response.output_text.delta", delta["type"])
	assert.Equal(t, "hello", delta["delta"])
	fixture.closeAndWait(t)
	assertResponsesWSAccounting(t, fixture, []int{1})
	keys, err := common.RDB.Keys(context.Background(), "perf:ws-billing:*").Result()
	require.NoError(t, err)
	assert.Empty(t, keys, "client cancellation must not affect model health")
}

func TestResponsesWebSocketCancelErrorDoesNotFinishActiveRequest(t *testing.T) {
	complete := make(chan struct{})
	defer close(complete)
	allowCreated := make(chan struct{}, 1)
	defer close(allowCreated)
	receivedCreate := make(chan struct{}, 1)
	fixture := newResponsesWSBillingTest(t, `tier("base", p * 2)`, func(ws *websocket.Conn, _ *http.Request) {
		_, create, err := ws.ReadMessage()
		if !assert.NoError(t, err) || !assert.Contains(t, string(create), `"type":"response.create"`) {
			return
		}
		receivedCreate <- struct{}{}
		<-allowCreated
		if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"active","status":"in_progress"}}`))) {
			return
		}
		_, cancel, err := ws.ReadMessage()
		if !assert.NoError(t, err) || !assert.JSONEq(t, `{"type":"response.cancel","response_id":"wrong"}`, string(cancel)) {
			return
		}
		if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","status":400,"error":{"type":"invalid_request_error","code":"response_not_found","message":"No such response"}}`))) {
			return
		}
		<-complete
		if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"active","status":"completed","usage":{"input_tokens":1000,"output_tokens":10,"total_tokens":1010}}}`))) {
			return
		}
		_, _, _ = ws.ReadMessage()
	})
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"hi"}`)))
	select {
	case <-receivedCreate:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream did not receive the initial request")
	}
	// Queue cancellation before upstream acceptance. An unsupported event
	// acknowledges that the read loop processed the preceding control.
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.cancel","response_id":"wrong"}`)))
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"unsupported"}`)))
	assert.Equal(t, float64(http.StatusBadRequest), readResponsesWSTestEvent(t, fixture.client)["status"])
	allowCreated <- struct{}{}
	assert.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
	cancelError := readResponsesWSTestEvent(t, fixture.client)
	assert.Equal(t, "error", cancelError["type"])
	assert.Equal(t, float64(http.StatusBadRequest), cancelError["status"])
	complete <- struct{}{}
	assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
	fixture.closeAndWait(t)
	assertResponsesWSAccounting(t, fixture, []int{1000})
}

func TestResponsesWebSocketInitialUpstreamRejectionRefundsReservation(t *testing.T) {
	for _, tc := range []struct {
		name, upstream, wantType, wantMessage string
		status                                int
	}{
		{name: "structured error", upstream: `{"type":"error","response_id":"rejected","status":400,"error":{"type":"invalid_request_error","code":"invalid_input","message":"Invalid input"}}`, status: http.StatusBadRequest, wantType: "invalid_request_error", wantMessage: "Invalid input"},
		// A frame without an error object is still reported as a request error.
		{name: "bare error", upstream: `{"type":"error","status":500,"message":"upstream rejected","headers":{"retry-after":"4"}}`, status: http.StatusInternalServerError, wantType: "invalid_request_error", wantMessage: "upstream rejected"},
		{name: "alias rate limit", upstream: `{"type":"error","status_code":429,"headers":{"retry-after":"3","x-count":2},"error":{"type":"invalid_request_error","message":"Rejected","headers":{"retry-after":2,"x-values":["a","b"]}},"unknown":"drop"}`, status: 429, wantType: "invalid_request_error", wantMessage: "Rejected"},
		{name: "alias server error", upstream: `{"type":"error","status_code":500,"error":{"type":"invalid_request_error","message":"Rejected","headers":{"retry-after":2,"x-values":["a","b"]}},"unknown":"drop"}`, status: 500, wantType: "invalid_request_error", wantMessage: "Rejected"},
		{name: "nested headers", upstream: `{"type":"error","status":429,"headers":{"retry-after":"9"},"error":{"type":"invalid_request_error","message":"Rejected","headers":{"retry-after":2,"x-values":["a","b"]}},"unknown":"drop"}`, status: 429, wantType: "invalid_request_error", wantMessage: "Rejected"},
		{name: "status precedence", upstream: `{"type":"error","status":503,"status_code":429,"error":{"type":"invalid_request_error","message":"Rejected","headers":{"retry-after":2,"x-values":["a","b"]}},"unknown":"drop"}`, status: 503, wantType: "invalid_request_error", wantMessage: "Rejected"},
		{name: "zero status alias", upstream: `{"type":"error","status":0,"status_code":500,"error":{"type":"invalid_request_error","message":"Rejected","headers":{"retry-after":2,"x-values":["a","b"]}},"unknown":"drop"}`, status: 500, wantType: "invalid_request_error", wantMessage: "Rejected"},
		{name: "missing status", upstream: `{"type":"error","extra":true,"error":{"type":"invalid_request_error","message":"Rejected","headers":{"retry-after":2,"x-values":["a","b"]}},"unknown":"drop"}`, status: 400, wantType: "invalid_request_error", wantMessage: "Rejected"},
		{name: "invalid status", upstream: `{"type":"error","status":200,"status_code":500,"error":{"type":"invalid_request_error","message":"Rejected","headers":{"retry-after":2,"x-values":["a","b"]}},"unknown":"drop"}`, status: 400, wantType: "invalid_request_error", wantMessage: "Rejected"},
		{name: "invalid alias", upstream: `{"type":"error","status_code":600,"error":{"type":"invalid_request_error","message":"Rejected","headers":{"retry-after":2,"x-values":["a","b"]}},"unknown":"drop"}`, status: 400, wantType: "invalid_request_error", wantMessage: "Rejected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			preConsumed := make(chan int, 1)
			tokenID := make(chan int, 1)
			// Pre-consume no longer estimates completion tokens, so an output-priced expression reserves nothing to refund.
			fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, func(ws *websocket.Conn, _ *http.Request) {
				if _, _, err := ws.ReadMessage(); !assert.NoError(t, err) {
					return
				}
				var token model.Token
				if !assert.NoError(t, model.DB.First(&token, <-tokenID).Error) {
					return
				}
				preConsumed <- token.RemainQuota
				if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(tc.upstream))) {
					return
				}
				_, _, _ = ws.ReadMessage()
			})
			tokenID <- fixture.token.Id
			// Refund is asynchronous. Observe committed token writes instead of waiting
			// a fixed delay or returning while its worker still uses the test database.
			updates := make(chan struct{}, 4)
			require.NoError(t, model.DB.Callback().Update().After("gorm:commit_or_rollback_transaction").Register("responses-ws-refund", func(tx *gorm.DB) {
				if tx.Error == nil && tx.Statement.Table == "tokens" {
					select {
					case updates <- struct{}{}:
					default:
					}
				}
			}))
			require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"hi","max_output_tokens":10}`)))
			rejection := readResponsesWSTestEvent(t, fixture.client)
			assert.Equal(t, "error", rejection["type"])
			assert.Equal(t, float64(tc.status), rejection["status"])
			rejectionError, _ := rejection["error"].(map[string]any)
			assert.Equal(t, tc.wantType, rejectionError["type"])
			assert.Equal(t, tc.wantMessage, rejectionError["message"])
			var upstream map[string]any
			require.NoError(t, common.Unmarshal([]byte(tc.upstream), &upstream))
			assert.Equal(t, upstream["headers"], rejection["headers"])
			if upstreamError, ok := upstream["error"].(map[string]any); ok {
				assert.Equal(t, upstreamError["headers"], rejectionError["headers"])
			}
			assert.NotContains(t, rejection, "unknown")
			assert.Equal(t, 2000, <-preConsumed, "the rejected request reserved quota before contacting upstream")
			deadline := time.NewTimer(3 * time.Second)
			defer deadline.Stop()
			for {
				require.NoError(t, model.DB.First(fixture.token, fixture.token.Id).Error)
				if fixture.token.RemainQuota == 3000 {
					break
				}
				select {
				case <-updates:
				case <-deadline.C:
					t.Fatal("initial rejection did not refund the token reservation")
				}
			}
			fixture.closeAndWait(t)
			assertResponsesWSAccounting(t, fixture, nil)
		})
	}
}

func TestClaudeResponsesFailureFixedPrice(t *testing.T) {
	for _, tc := range []struct {
		name   string
		output bool
		quotas []int
	}{
		{name: "refund after creation"},
		{name: "charge once after output", output: true, quotas: []int{1000}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, nil)
			require.NoError(t, model.DB.Model(fixture.channel).Update("type", constant.ChannelTypeAnthropic).Error)
			var attempts atomic.Int32
			fixture.httpUpstream = func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				var token model.Token
				if assert.NoError(t, model.DB.First(&token, fixture.token.Id).Error) {
					assert.Equal(t, 2000, token.RemainQuota, "the fixed price is reserved before the request")
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, `data: {"type":"message_start","message":{"id":"m1","model":"claude-test","usage":{"input_tokens":12,"output_tokens":1}}}`+"\n\n")
				if tc.output {
					_, _ = fmt.Fprint(w, `data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"hello"}}`+"\n\n")
				}
				_, _ = fmt.Fprint(w, `data: {"type":"error","error":{"type":"overloaded_error","message":"dial tcp backend.test:8080: i/o timeout"}}`+"\n\n")
			}
			request, err := http.NewRequest(http.MethodPost, fixture.gatewayURL+"/v1/responses", strings.NewReader(`{"model":"ws-billing","input":"hello","stream":true}`))
			require.NoError(t, err)
			request.Header.Set("Authorization", "Bearer sk-"+fixture.token.Key)
			request.Header.Set("Content-Type", "application/json")
			response, err := (&http.Client{Timeout: 3 * time.Second}).Do(request)
			require.NoError(t, err)
			body, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
			require.Equal(t, http.StatusOK, response.StatusCode, string(body))
			assert.Equal(t, int32(1), attempts.Load())
			assert.Equal(t, 1, strings.Count(string(body), "event: error\n"))
			assert.Equal(t, 1, strings.Count(string(body), "event: response.failed\n"))
			assert.NotContains(t, string(body), "[DONE]")
			assert.NotContains(t, string(body), "backend.test")
			assert.Equal(t, 2, strings.Count(string(body), "Network connection failed or server not responding"))
			if tc.output {
				var log model.Log
				require.NoError(t, model.LOG_DB.Where("token_id = ? AND type = ?", fixture.token.Id, model.LogTypeConsume).Take(&log).Error)
				assert.NotContains(t, log.Other, "backend.test")
				assert.Contains(t, log.Other, "Network connection failed or server not responding")
			} else {
				// Refund runs asynchronously and restores the token after the wallet.
				require.EventuallyWithT(t, func(check *assert.CollectT) {
					var token model.Token
					require.NoError(check, model.DB.First(&token, fixture.token.Id).Error)
					assert.Equal(check, 3000, token.RemainQuota)
				}, 3*time.Second, 10*time.Millisecond)
			}
			assertResponsesWSAccounting(t, fixture, tc.quotas)
		})
	}
}

// TEST_RESPONSES_SQL_DSN / TEST_RESPONSES_LOG_SQL_DSN optionally run these
// entry-point regressions against isolated real MySQL/PostgreSQL databases.
func TestResponsesStreamOutcomesPreserveAccounting(t *testing.T) {
	const completed = `{"type":"response.completed","response":{"id":"first","status":"completed","usage":{"input_tokens":1000,"output_tokens":1,"total_tokens":1001}}}`
	for _, transport := range []string{"websocket", "http-sse"} {
		created := `{"type":"response.created","response":{"id":"first","status":"in_progress"}}`
		if transport == "websocket" {
			created = `{"type":"response.created","stream_id":"planner","response":{"id":"first","status":"in_progress"}}`
		}
		for _, tc := range []struct {
			name, expression, terminal string
			// sseTerminal is the flat error envelope used by the Responses SSE
			// protocol; the WebSocket protocol nests the error instead.
			sseTerminal     string
			deltas          []string
			failed          bool
			ignored         bool
			invalidDelta    bool
			invalidTerminal bool
		}{
			{name: "failed-null-fixed", expression: `tier("request", fixed(0.002))`, terminal: `{"type":"response.failed","response":{"id":"first","status":"failed","usage":null,"error":{"code":"server_error","message":"sensitive upstream detail"}}}`, failed: true},
			{name: "failed-missing-fixed", expression: `tier("request", fixed(0.002))`, terminal: `{"type":"response.failed","response":{"id":"first","status":"failed"}}`, failed: true},
			{name: "failed-actual-usage", expression: `tier("input", p * 2)`, terminal: `{"type":"response.failed","response":{"id":"first","status":"failed","usage":{"input_tokens":1000,"output_tokens":10,"total_tokens":1010}}}`, failed: true},
			{name: "failed-estimated-output", expression: `tier("output", c * 2000)`, terminal: `{"type":"response.failed","response":{"id":"first","status":"failed","usage":null}}`, deltas: []string{`{"type":"response.output_text.delta","delta":"hello"}`}, failed: true},
			{name: "error-after-created", expression: `tier("request", fixed(0.002))`, terminal: `{"type":"error","status":500,"error":{"type":"server_error","code":"server_error","message":"Internal server error"}}`, sseTerminal: `{"type":"error","code":"server_error","message":"Internal server error","param":null,"sequence_number":2}`, failed: true},
			{name: "business-error-after-created", expression: `tier("request", fixed(0.002))`, terminal: `{"type":"error","status":400,"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"Input too long"}}`, sseTerminal: `{"type":"error","code":"context_length_exceeded","message":"Input too long","param":null,"sequence_number":2}`, failed: true, ignored: true},
			{name: "completed-at-output-limit", expression: `tier("request", fixed(0.002))`, terminal: `{"type":"response.incomplete","response":{"id":"first","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":1000,"output_tokens":1,"total_tokens":1001}}}`},
			{name: "completed-terminal-output-only", expression: `tier("output", c * 2000)`, terminal: `{"type":"response.completed","response":{"id":"first","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]}]}}`},
			{name: "completed-zero-fixed", expression: `tier("request", fixed(0.002))`, terminal: `{"type":"response.completed","response":{"id":"first","status":"completed","usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0}}}`},
			{
				name:       "completed-shell-output",
				expression: `tier("input", p * 2)`,
				deltas: []string{
					`{"type":"response.shell_call_output_content.delta","sequence_number":1,"item_id":"item_1","output_index":0,"command_index":0,"delta":{"stdout":"result\n","stderr":"warning"}}`,
					`{"type":"response.shell_call_output_content.delta","response":{"id":"first"},"delta":{"stdout":"more"}}`,
					`{"type":"response.shell_call_output_content.delta","delta":"legacy output"}`,
				},
				terminal: completed,
			},
			{
				name:         "malformed-shell-output",
				expression:   `tier("input", p * 2)`,
				deltas:       []string{`{"type":"response.shell_call_output_content.delta","delta":{"stdout":42}}`},
				terminal:     completed,
				invalidDelta: true,
			},
			{
				name:            "completed-invalid-created-at",
				expression:      `tier("input", p * 2)`,
				terminal:        `{"type":"response.completed","response":{"id":"first","status":"completed","usage":{"input_tokens":1000,"output_tokens":0,"total_tokens":1000},"created_at":"invalid"}}`,
				invalidTerminal: true,
			},
		} {
			t.Run(transport+"/"+tc.name, func(t *testing.T) {
				events := append([]string{created}, tc.deltas...)
				terminal := tc.terminal
				if transport == "http-sse" && tc.sseTerminal != "" {
					terminal = tc.sseTerminal
				}
				events = append(events, terminal)
				fixture := newResponsesWSBillingTest(t, tc.expression, func(ws *websocket.Conn, _ *http.Request) {
					for turn := 0; ; turn++ {
						_, request, err := ws.ReadMessage()
						if err != nil {
							return
						}
						var body map[string]any
						if !assert.NoError(t, common.Unmarshal(request, &body)) {
							return
						}
						assert.Equal(t, "planner", body["stream_id"])
						assert.Equal(t, "gpt-4o", body["model"])
						output := events
						if transport == "http-sse" || turn > 0 {
							output = []string{`{"type":"response.completed","stream_id":"planner","response":{"id":"second","status":"completed","usage":{"input_tokens":1000,"output_tokens":1,"total_tokens":1001}}}`}
						}
						for _, event := range output {
							if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(event))) {
								return
							}
						}
					}
				}, events...)
				setting.ModelRequestRateLimitEnabled = true
				setting.ModelRequestRateLimitDurationMinutes = 1
				setting.ModelRequestRateLimitSuccessCount = 1
				setting.ModelRequestRateLimitCount = 0
				if transport == "http-sse" {
					request, err := http.NewRequest(http.MethodPost, fixture.gatewayURL+"/v1/responses", strings.NewReader(`{"model":"ws-billing","input":"hi","stream":true,"max_output_tokens":1}`))
					require.NoError(t, err)
					request.Header.Set("Authorization", "Bearer sk-"+fixture.token.Key)
					request.Header.Set("Content-Type", "application/json")
					response, err := (&http.Client{Timeout: 3 * time.Second}).Do(request)
					require.NoError(t, err)
					body, err := io.ReadAll(response.Body)
					require.NoError(t, err)
					require.NoError(t, response.Body.Close())
					assert.Equal(t, http.StatusOK, response.StatusCode)
					for _, delta := range tc.deltas {
						if tc.invalidDelta {
							assert.NotContains(t, string(body), delta)
						} else {
							assert.Equal(t, 1, strings.Count(string(body), "data: "+delta+"\n\n"))
						}
					}
					assert.Equal(t, !tc.invalidTerminal, strings.Contains(string(body), terminal), "unexpected SSE body: %s", body)
				} else {
					require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"planner","model":"ws-billing","input":"hi","max_output_tokens":1}`)))
					for _, expected := range events {
						actual, err := common.Marshal(readResponsesWSTestEvent(t, fixture.client))
						require.NoError(t, err)
						assert.JSONEq(t, expected, string(actual), "upstream frames must be delivered once and unchanged")
					}
				}
				quotas := []int{1000}
				expectedSuccesses := int64(1)
				if tc.invalidTerminal {
					quotas[0] = 0
				}
				if tc.invalidTerminal || tc.invalidDelta {
					expectedSuccesses = 0
				}
				if tc.failed {
					// The first terminal must complete settlement and middleware before
					// admitting this immediately following request.
					require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"planner","model":"ws-billing","input":"next","max_output_tokens":1}`)))
					assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
					quotas = append(quotas, 1000)
				}
				require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","event_id":"limited","stream_id":"planner","model":"ws-billing","input":"limited"}`)))
				limited := readResponsesWSTestEvent(t, fixture.client)
				assert.Equal(t, float64(http.StatusTooManyRequests), limited["status"])
				assert.Equal(t, "planner", limited["stream_id"])
				assert.Equal(t, "limited", limited["event_id"])
				fixture.closeAndWait(t)
				assertResponsesWSAccounting(t, fixture, quotas)
				var logs []model.Log
				require.NoError(t, model.LOG_DB.Where("token_id = ? AND type = ?", fixture.token.Id, model.LogTypeConsume).Order("id").Find(&logs).Error)
				require.Len(t, logs, len(quotas))
				if terminal == completed {
					assert.Equal(t, 1000, logs[0].PromptTokens)
					assert.Equal(t, 1, logs[0].CompletionTokens)
				}
				var other map[string]any
				require.NoError(t, common.UnmarshalJsonStr(logs[0].Other, &other))
				stream := other["stream_status"].(map[string]any)
				switch {
				case tc.invalidTerminal, tc.invalidDelta:
					assert.Equal(t, "error", stream["status"])
					assert.Equal(t, float64(1), stream["error_count"])
					if tc.invalidTerminal {
						assert.NotContains(t, stream, "response_status")
						assert.Zero(t, logs[0].PromptTokens)
					} else {
						assert.Equal(t, "completed", stream["response_status"])
					}
				case tc.failed:
					assert.Equal(t, "error", stream["status"])
					assert.Equal(t, "failed", stream["response_status"])
				default:
					assert.Equal(t, "ok", stream["status"])
					assert.NotContains(t, stream, "error_count")
					assert.NotContains(t, stream, "errors")
					if tc.name == "completed-at-output-limit" {
						assert.Equal(t, "incomplete", stream["response_status"])
					} else {
						assert.Equal(t, "completed", stream["response_status"])
					}
				}
				assert.NotContains(t, logs[0].Other, "sensitive upstream detail")
				expectedRequests := int64(len(quotas))
				if tc.ignored {
					expectedRequests--
				}
				requests, successes := waitPerfCounters(t, expectedRequests)
				assert.Equal(t, expectedRequests, requests)
				assert.Equal(t, expectedSuccesses, successes)
			})
		}
	}
}

func TestResponsesHTTPHealthCountsFinalResult(t *testing.T) {
	for _, tc := range []struct {
		name, code            string
		firstStatus, attempts int
		success               bool
		ignored               bool
	}{
		{"business rejection", "context_length_exceeded", 400, 1, false, true},
		{"credentials rejected as 400", "invalid_api_key", 400, 1, false, false},
		{"retry succeeds", "server_error", 500, 2, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, func(*websocket.Conn, *http.Request) {})
			oldRetries := common.RetryTimes
			common.RetryTimes = 1
			t.Cleanup(func() { common.RetryTimes = oldRetries })
			var attempts atomic.Int64
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if attempts.Add(1) == 1 {
					w.WriteHeader(tc.firstStatus)
					_, _ = fmt.Fprintf(w, `{"error":{"type":"%s","code":"%s","message":"test rejection"}}`, tc.code, tc.code)
					return
				}
				_, _ = fmt.Fprint(w, `{"id":"completed","status":"completed","usage":{"input_tokens":1000,"output_tokens":1,"total_tokens":1001}}`)
			}))
			t.Cleanup(upstream.Close)
			require.NoError(t, model.DB.Model(&model.Channel{}).Where("name = ?", "responses-ws-upstream").Update("base_url", upstream.URL).Error)
			request, err := http.NewRequest(http.MethodPost, fixture.gatewayURL+"/v1/responses", strings.NewReader(`{"model":"ws-billing","input":"hello"}`))
			require.NoError(t, err)
			request.Header.Set("Authorization", "Bearer sk-"+fixture.token.Key)
			request.Header.Set("Content-Type", "application/json")
			response, err := http.DefaultClient.Do(request)
			require.NoError(t, err)
			_, err = io.Copy(io.Discard, response.Body)
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
			select {
			case <-fixture.httpDone:
			case <-time.After(3 * time.Second):
				t.Fatal("HTTP request did not finish")
			}
			fixture.closeAndWait(t)
			assert.Equal(t, int64(tc.attempts), attempts.Load())
			if !tc.success {
				assert.Equal(t, tc.firstStatus, response.StatusCode)
			} else {
				assert.Equal(t, http.StatusOK, response.StatusCode)
			}
			if tc.ignored {
				keys, err := common.RDB.Keys(context.Background(), "perf:ws-billing:*").Result()
				require.NoError(t, err)
				assert.Empty(t, keys)
				return
			}
			requests, successes := waitPerfCounters(t, 1)
			assert.Equal(t, int64(1), requests)
			if tc.success {
				assert.Equal(t, int64(1), successes)
			} else {
				assert.Zero(t, successes)
			}
		})
	}
}

func TestResponsesWebSocketLocalErrorsKeepStreamIdentity(t *testing.T) {
	fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, func(*websocket.Conn, *http.Request) {
		t.Error("local rejection reached upstream")
	})
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","event_id":"invalid","stream_id":"planner","model":"ws-billing","max_output_tokens":18446744073709551615}`)))
	invalid := readResponsesWSTestEvent(t, fixture.client)
	assert.Equal(t, float64(http.StatusBadRequest), invalid["status"])
	assert.Equal(t, "planner", invalid["stream_id"])
	assert.Equal(t, "invalid", invalid["event_id"])
	fixture.token.Status = common.TokenStatusDisabled
	require.NoError(t, fixture.token.SelectUpdate())
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","event_id":"revoked","stream_id":"planner","model":"ws-billing","input":"hi"}`)))
	revoked := readResponsesWSTestEvent(t, fixture.client)
	assert.Equal(t, float64(http.StatusUnauthorized), revoked["status"])
	assert.Equal(t, "planner", revoked["stream_id"])
	assert.Equal(t, "revoked", revoked["event_id"])
	fixture.closeAndWait(t)
	assertResponsesWSAccounting(t, fixture, nil)
}

func TestResponsesWebSocketAmbiguousControlErrorClosesAndSettlesOnce(t *testing.T) {
	const terminal = `{"type":"error","status":500,"error":{"type":"server_error","code":"server_error","message":"Internal server error"}}`
	fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, func(ws *websocket.Conn, _ *http.Request) {
		if _, _, err := ws.ReadMessage(); !assert.NoError(t, err) {
			return
		}
		if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"active","status":"in_progress"}}`))) {
			return
		}
		_, cancel, err := ws.ReadMessage()
		if !assert.NoError(t, err) {
			return
		}
		assert.Contains(t, string(cancel), `"type":"response.cancel"`)
		if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(terminal))) {
			return
		}
		_, _, _ = ws.ReadMessage()
	})
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"hi"}`)))
	assert.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.cancel","response_id":"active"}`)))
	body, err := common.Marshal(readResponsesWSTestEvent(t, fixture.client))
	require.NoError(t, err)
	assert.JSONEq(t, terminal, string(body))
	_, _, err = fixture.client.ReadMessage()
	// A dropped socket would read as a synthetic 1006; 1011 is the gateway's frame.
	var closeErr *websocket.CloseError
	require.ErrorAs(t, err, &closeErr, "an unattributed error must close the connection instead of remaining busy")
	assert.Equal(t, websocket.CloseInternalServerErr, closeErr.Code)
	fixture.closeAndWait(t)
	assertResponsesWSAccounting(t, fixture, []int{1000})
}

// Every way a session ends sends the client a close frame whose code says
// why. A dropped socket would read as a synthetic 1006 close error, so a
// received 1000, 1001, 1008, 1009 or 1011 proves the gateway sent the frame.
func TestResponsesWebSocketCloseCodes(t *testing.T) {
	require.NoError(t, i18n.Init())
	const (
		created   = `{"type":"response.created","response":{"id":"active","status":"in_progress"}}`
		delta     = `{"type":"response.output_text.delta","delta":"hello"}`
		completed = `{"type":"response.completed","response":{"id":"active","status":"completed","usage":{"input_tokens":1000,"output_tokens":10,"total_tokens":1010}}}`
	)
	for _, tc := range []struct {
		name   string
		events []string // upstream events after the create, all relayed
		// After the events, and after the client read them with waitClient,
		// upstream sends upstreamClose or drops the socket. Otherwise it reads
		// until the gateway closes the connection.
		upstreamClose    int
		drop, waitClient bool
		timeout          bool
		end              func(*testing.T, *responsesWSBillingTest)
		code             int
		reason           string
		upstreamCode     int // the close code upstream receives, when checked
	}{
		{name: "upstream closes after completion", events: []string{completed}, upstreamClose: websocket.CloseNormalClosure, code: websocket.CloseNormalClosure, reason: "upstream connection closed"},
		{name: "idle upstream goes away", events: []string{completed}, waitClient: true, upstreamClose: websocket.CloseGoingAway, code: websocket.CloseGoingAway, reason: "upstream connection closed"},
		{name: "idle upstream drops", events: []string{completed}, waitClient: true, drop: true, code: websocket.CloseInternalServerErr, reason: "upstream connection closed"},
		{name: "upstream message too big before first text event", upstreamClose: websocket.CloseMessageTooBig, code: websocket.CloseMessageTooBig, reason: "upstream connection closed"},
		{name: "upstream message too big after first text event", events: []string{created}, upstreamClose: websocket.CloseMessageTooBig, code: websocket.CloseMessageTooBig, reason: "upstream connection closed"},
		// A normal upstream close still truncates the active response.
		{name: "upstream closes mid-response", events: []string{created, delta}, upstreamClose: websocket.CloseNormalClosure, code: websocket.CloseInternalServerErr, reason: "upstream connection closed"},
		{name: "upstream drops mid-response", events: []string{created, delta}, drop: true, code: websocket.CloseInternalServerErr, reason: "upstream connection closed"},
		{name: "upstream response times out", events: []string{created}, timeout: true, code: websocket.CloseInternalServerErr, reason: "upstream response timed out", upstreamCode: websocket.CloseInternalServerErr},
		{name: "client closes", events: []string{completed}, end: func(t *testing.T, fixture *responsesWSBillingTest) {
			require.NoError(t, fixture.client.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second)))
		}, code: websocket.CloseNormalClosure, upstreamCode: websocket.CloseNormalClosure},
		{name: "channel disabled", events: []string{completed}, end: func(t *testing.T, fixture *responsesWSBillingTest) {
			require.Equal(t, 1, service.CloseActiveWebSocketsForChannel(fixture.channel.Id, service.ChannelDisabledCloseReason))
		}, code: websocket.ClosePolicyViolation, reason: service.ChannelDisabledCloseReason, upstreamCode: websocket.ClosePolicyViolation},
		{name: "token revoked", events: []string{completed}, end: func(t *testing.T, fixture *responsesWSBillingTest) {
			fixture.token.Status = common.TokenStatusDisabled
			require.NoError(t, fixture.token.SelectUpdate())
			require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"again"}`)))
			assert.Equal(t, float64(http.StatusUnauthorized), readResponsesWSTestEvent(t, fixture.client)["status"])
		}, code: websocket.ClosePolicyViolation, upstreamCode: websocket.ClosePolicyViolation},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clientRead := make(chan struct{})
			upstreamCodes := make(chan int, 2)
			fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, func(ws *websocket.Conn, _ *http.Request) {
				defaultClose := ws.CloseHandler()
				ws.SetCloseHandler(func(code int, text string) error {
					upstreamCodes <- code
					return defaultClose(code, text)
				})
				if _, _, err := ws.ReadMessage(); !assert.NoError(t, err) {
					return
				}
				for _, event := range tc.events {
					if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(event))) {
						return
					}
				}
				if tc.waitClient {
					<-clientRead
				}
				if tc.drop {
					return
				}
				if tc.upstreamClose != 0 && !assert.NoError(t, ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(tc.upstreamClose, "upstream shutdown"), time.Now().Add(time.Second))) {
					return
				}
				for {
					if _, _, err := ws.ReadMessage(); err != nil {
						return
					}
				}
			})
			if tc.timeout {
				constant.StreamingTimeout = 1
			}
			require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"hi"}`)))
			for _, event := range tc.events {
				require.NoError(t, fixture.client.SetReadDeadline(time.Now().Add(3*time.Second)))
				kind, actual, err := fixture.client.ReadMessage()
				require.NoError(t, err)
				assert.Equal(t, websocket.TextMessage, kind)
				assert.JSONEq(t, event, string(actual))
			}
			close(clientRead)
			if tc.end != nil {
				tc.end(t, fixture)
			}
			require.NoError(t, fixture.client.SetReadDeadline(time.Now().Add(5*time.Second)))
			_, _, err := fixture.client.ReadMessage()
			var closeErr *websocket.CloseError
			require.ErrorAs(t, err, &closeErr)
			assert.Equal(t, tc.code, closeErr.Code)
			assert.Equal(t, tc.reason, closeErr.Text)
			fixture.closeAndWait(t)
			assertResponsesWSAccounting(t, fixture, []int{1000})
			if tc.upstreamCode != 0 {
				require.Len(t, upstreamCodes, 1)
				assert.Equal(t, tc.upstreamCode, <-upstreamCodes)
			}
		})
	}
}

// A control event queued while another is still outstanding is rejected
// locally instead of reaching upstream twice.
func TestResponsesWebSocketRejectsSecondControlWhileOnePending(t *testing.T) {
	receivedCancel := make(chan struct{}, 1)
	release := make(chan struct{})
	defer close(release)
	fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, func(ws *websocket.Conn, _ *http.Request) {
		if _, _, err := ws.ReadMessage(); !assert.NoError(t, err) {
			return
		}
		if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"active","status":"in_progress"}}`))) {
			return
		}
		_, cancel, err := ws.ReadMessage()
		if !assert.NoError(t, err) || !assert.Contains(t, string(cancel), `"event_id":"first-cancel"`) {
			return
		}
		receivedCancel <- struct{}{}
		<-release
		if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"active","status":"completed","usage":{"input_tokens":1000,"output_tokens":10,"total_tokens":1010}}}`))) {
			return
		}
		_, _, _ = ws.ReadMessage()
	})
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"hi"}`)))
	assert.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.cancel","event_id":"first-cancel","response_id":"active"}`)))
	select {
	case <-receivedCancel:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream did not receive the first cancel")
	}
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.cancel","event_id":"second-cancel","response_id":"active"}`)))
	rejected := readResponsesWSTestEvent(t, fixture.client)
	assert.Equal(t, "error", rejected["type"])
	assert.Equal(t, float64(http.StatusBadRequest), rejected["status"])
	assert.Equal(t, "second-cancel", rejected["event_id"])
	rejectedError, _ := rejected["error"].(map[string]any)
	assert.Contains(t, rejectedError["message"], "already pending")
	release <- struct{}{}
	assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
	fixture.closeAndWait(t)
	assertResponsesWSAccounting(t, fixture, []int{1000})
}

// A control error resolves the outstanding control, so a corrected cancel is
// forwarded instead of being rejected as still pending.
func TestResponsesWebSocketAcceptsCancelAfterControlError(t *testing.T) {
	fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, func(ws *websocket.Conn, _ *http.Request) {
		if _, _, err := ws.ReadMessage(); !assert.NoError(t, err) {
			return
		}
		if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"active","status":"in_progress"}}`))) {
			return
		}
		_, cancel, err := ws.ReadMessage()
		if !assert.NoError(t, err) || !assert.JSONEq(t, `{"type":"response.cancel","response_id":"wrong"}`, string(cancel)) {
			return
		}
		if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","status":400,"error":{"type":"invalid_request_error","code":"response_not_found","message":"No such response"}}`))) {
			return
		}
		_, cancel, err = ws.ReadMessage()
		if !assert.NoError(t, err) || !assert.JSONEq(t, `{"type":"response.cancel","response_id":"active"}`, string(cancel)) {
			return
		}
		if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.cancelled","response":{"id":"active","status":"cancelled","usage":{"input_tokens":1000,"output_tokens":0,"total_tokens":1000}}}`))) {
			return
		}
		_, _, _ = ws.ReadMessage()
	})
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"hi"}`)))
	assert.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.cancel","response_id":"wrong"}`)))
	cancelError := readResponsesWSTestEvent(t, fixture.client)
	assert.Equal(t, "error", cancelError["type"])
	assert.Equal(t, float64(http.StatusBadRequest), cancelError["status"])
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.cancel","response_id":"active"}`)))
	assert.Equal(t, "response.cancelled", readResponsesWSTestEvent(t, fixture.client)["type"])
	fixture.closeAndWait(t)
	assertResponsesWSAccounting(t, fixture, []int{1000})
}

// A late error that names the previous response must not end the request
// that follows it on the same connection, whether that response completed or
// failed.
func TestResponsesWebSocketIgnoresLateErrorForPreviousResponse(t *testing.T) {
	for _, tc := range []struct {
		name, firstTerminal, firstTerminalType string
	}{
		{name: "after completed", firstTerminalType: "response.completed", firstTerminal: `{"type":"response.completed","response":{"id":"first","status":"completed","usage":{"input_tokens":1000,"output_tokens":10,"total_tokens":1010}}}`},
		{name: "after error", firstTerminalType: "error", firstTerminal: `{"type":"error","response_id":"first","status":500,"error":{"type":"server_error","code":"server_error","message":"Internal server error"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, func(ws *websocket.Conn, _ *http.Request) {
				for _, turn := range [][]string{
					{`{"type":"response.created","response":{"id":"first","status":"in_progress"}}`, tc.firstTerminal},
					{
						`{"type":"error","response_id":"first","status":500,"error":{"type":"server_error","code":"server_error","message":"late failure"}}`,
						`{"type":"response.created","response":{"id":"second","status":"in_progress"}}`,
						`{"type":"response.completed","response":{"id":"second","status":"completed","usage":{"input_tokens":1000,"output_tokens":10,"total_tokens":1010}}}`,
					},
				} {
					if _, _, err := ws.ReadMessage(); !assert.NoError(t, err) {
						return
					}
					for _, event := range turn {
						if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(event))) {
							return
						}
					}
				}
				_, _, _ = ws.ReadMessage()
			})
			require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"first"}`)))
			assert.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
			assert.Equal(t, tc.firstTerminalType, readResponsesWSTestEvent(t, fixture.client)["type"])
			require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"second"}`)))
			created := readResponsesWSTestEvent(t, fixture.client)
			require.Equal(t, "response.created", created["type"], "the late error must not reach the client or end the request: %v", created)
			assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
			fixture.closeAndWait(t)
			assertResponsesWSAccounting(t, fixture, []int{1000, 1000})
		})
	}
}

// An error that names a different response than the active one is relayed to
// the client and leaves the active generation running.
func TestResponsesWebSocketForwardsErrorForOtherResponseWithoutEndingRequest(t *testing.T) {
	const strayError = `{"type":"error","response_id":"other","status":500,"error":{"type":"server_error","code":"server_error","message":"unrelated failure"}}`
	fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, func(ws *websocket.Conn, _ *http.Request) {
		if _, _, err := ws.ReadMessage(); !assert.NoError(t, err) {
			return
		}
		for _, event := range []string{
			`{"type":"response.created","response":{"id":"active","status":"in_progress"}}`,
			strayError,
			`{"type":"response.completed","response":{"id":"active","status":"completed","usage":{"input_tokens":1000,"output_tokens":10,"total_tokens":1010}}}`,
		} {
			if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(event))) {
				return
			}
		}
		_, _, _ = ws.ReadMessage()
	})
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"hi"}`)))
	assert.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
	stray, err := common.Marshal(readResponsesWSTestEvent(t, fixture.client))
	require.NoError(t, err)
	assert.JSONEq(t, strayError, string(stray))
	assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
	fixture.closeAndWait(t)
	assertResponsesWSAccounting(t, fixture, []int{1000})
	var logs []model.Log
	require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Find(&logs).Error)
	require.Len(t, logs, 1)
	var other map[string]any
	require.NoError(t, common.UnmarshalJsonStr(logs[0].Other, &other))
	stream, _ := other["stream_status"].(map[string]any)
	assert.Equal(t, "ok", stream["status"])
	assert.Equal(t, "completed", stream["response_status"])
}

// Requests rejected before a RelayInfo exists reach the model health sampler
// with the HTTP classification: routing failures count against the model,
// business rejections such as a token model limit do not.
func TestResponsesWebSocketPreRoutingRejectionsFollowHealthClassification(t *testing.T) {
	require.NoError(t, i18n.Init())
	for _, tc := range []struct {
		name    string
		reject  func(*testing.T, *responsesWSBillingTest)
		status  int
		sampled bool
	}{
		{name: "no eligible channel", status: http.StatusServiceUnavailable, sampled: true, reject: func(t *testing.T, fixture *responsesWSBillingTest) {
			require.NoError(t, model.DB.Model(&model.Ability{}).Where("channel_id = ?", fixture.channel.Id).Update("enabled", false).Error)
		}},
		{name: "token model limit", status: http.StatusForbidden, reject: func(t *testing.T, fixture *responsesWSBillingTest) {
			// Update through the model so the cached token is invalidated.
			fixture.token.ModelLimitsEnabled = true
			fixture.token.ModelLimits = "other-model"
			require.NoError(t, fixture.token.Update())
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, func(*websocket.Conn, *http.Request) {
				t.Error("rejected request reached upstream")
			})
			tc.reject(t, fixture)
			require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"hi"}`)))
			rejected := readResponsesWSTestEvent(t, fixture.client)
			assert.Equal(t, "error", rejected["type"])
			assert.Equal(t, float64(tc.status), rejected["status"])
			fixture.closeAndWait(t)
			assertResponsesWSAccounting(t, fixture, nil)
			if !tc.sampled {
				keys, err := common.RDB.Keys(context.Background(), "perf:ws-billing:*").Result()
				require.NoError(t, err)
				assert.Empty(t, keys, "a business rejection must not affect model health")
				return
			}
			requests, successes := waitPerfCounters(t, 1)
			assert.Equal(t, int64(1), requests)
			assert.Zero(t, successes)
		})
	}
}

func TestResponsesWebSocketModelSwitchChecksUpstreamURL(t *testing.T) {
	for _, tc := range []struct {
		name, path, upstreamModel, wantURI, wantModel string
		absolute, remap, queued, reject               bool
	}{
		{name: "model path", path: "/models/{model}/responses", upstreamModel: "gpt-4.1", wantURI: "/models/gpt-4o/responses", reject: true},
		{name: "queued model path", path: "/models/{model}/responses", upstreamModel: "gpt-4.1", wantURI: "/models/gpt-4o/responses", queued: true, reject: true},
		{name: "chained aliases share endpoint", path: "/models/{model}/responses", upstreamModel: "ws-billing", wantURI: "/models/gpt-4o/responses", wantModel: "gpt-4o"},
		{name: "normalized model shares endpoint", path: "/models/{model}/responses", upstreamModel: "gpt-4o@effort:high", wantURI: "/models/gpt-4o/responses", wantModel: "gpt-4o"},
		{name: "updated mapping", path: "/models/{model}/responses", upstreamModel: "gpt-4.1", wantURI: "/models/gpt-4o/responses", remap: true, reject: true},
		{name: "fixed endpoint", path: "/v1/responses", upstreamModel: "gpt-4.1", wantURI: "/v1/responses", wantModel: "gpt-4.1"},
		{name: "absolute model path", path: "/models/{model}/responses", upstreamModel: "gpt-4.1", wantURI: "/models/gpt-4o/responses", absolute: true, reject: true},
		{name: "model query", path: "/responses?model={model}&version=1", upstreamModel: "gpt-4.1", wantURI: "/responses?model=gpt-4o&version=1", reject: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type upstreamRequest struct {
				uri, model string
			}
			received := make(chan upstreamRequest, 2)
			completeFirst := make(chan struct{}, 1)
			defer close(completeFirst)
			fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, func(ws *websocket.Conn, r *http.Request) {
				for index := 1; ; index++ {
					_, body, err := ws.ReadMessage()
					if err != nil {
						return
					}
					var event map[string]any
					if !assert.NoError(t, common.Unmarshal(body, &event)) {
						return
					}
					received <- upstreamRequest{uri: r.URL.RequestURI(), model: event["model"].(string)}
					if tc.queued && index == 1 {
						sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.created", "stream_id": "planner", "response": map[string]any{"id": "response-1", "status": "in_progress"}})
						<-completeFirst
					}
					completeResponsesWSTestRequest(t, ws, "planner", fmt.Sprintf("response-%d", index), 1000)
				}
			})
			fixture.addModel(t, "ws-billing-other", tc.upstreamModel, `tier("request", fixed(0.002))`)
			path := tc.path
			if tc.absolute {
				path = fixture.channel.GetBaseURL() + path
			}
			fixture.channel.SetOtherSettings(dto.ChannelOtherSettings{AdvancedCustom: &dto.AdvancedCustomConfig{Routes: []dto.AdvancedCustomRoute{{IncomingPath: "/v1/responses", UpstreamPath: path}}}})
			require.NoError(t, model.DB.Model(fixture.channel).Updates(map[string]any{"type": constant.ChannelTypeAdvancedCustom, "settings": fixture.channel.OtherSettings}).Error)
			sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "stream_id": "planner", "model": "ws-billing", "input": "first"})
			first := readResponsesWSTestEvent(t, fixture.client)
			if tc.queued {
				require.Equal(t, "response.created", first["type"])
			} else {
				require.Equal(t, "response.completed", first["type"])
			}
			assert.Equal(t, upstreamRequest{uri: tc.wantURI, model: "gpt-4o"}, <-received)

			nextModel := "ws-billing-other"
			if tc.remap {
				nextModel = "ws-billing"
				mapping, err := common.Marshal(map[string]string{"ws-billing": tc.upstreamModel})
				require.NoError(t, err)
				require.NoError(t, model.DB.Model(fixture.channel).Update("model_mapping", string(mapping)).Error)
			}
			sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "event_id": "switch-model", "stream_id": "planner", "model": nextModel, "input": "next"})
			if tc.queued {
				// A read-loop error acknowledges that the second create was queued
				// while the first response still owned this lane.
				sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "unsupported", "event_id": "queued"})
				assert.Equal(t, "queued", readResponsesWSTestEvent(t, fixture.client)["event_id"])
				completeFirst <- struct{}{}
				require.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
			}
			result := readResponsesWSTestEvent(t, fixture.client)
			quotas := []int{1000}
			if tc.reject {
				require.Equal(t, "error", result["type"])
				assert.Equal(t, float64(http.StatusForbidden), result["status"])
				assert.Equal(t, "switch-model", result["event_id"])
				assert.Equal(t, "planner", result["stream_id"])
				assert.Equal(t, "access_denied", result["error"].(map[string]any)["code"])
				assert.Contains(t, result["error"].(map[string]any)["message"], "upstream route changed; reconnect required")
				_, _, err := fixture.client.ReadMessage()
				var closeErr *websocket.CloseError
				require.ErrorAs(t, err, &closeErr)
				assert.Equal(t, websocket.ClosePolicyViolation, closeErr.Code)
			} else {
				require.Equal(t, "response.completed", result["type"])
				assert.Equal(t, upstreamRequest{uri: tc.wantURI, model: tc.wantModel}, <-received)
				quotas = append(quotas, 1000)
			}
			fixture.closeAndWait(t)
			assert.Empty(t, received, "a rejected model must not be sent on the established connection")
			assert.Equal(t, int32(1), fixture.connections.Load(), "changing the endpoint must require the client to reconnect")
			assertResponsesWSAccounting(t, fixture, quotas)
		})
	}
}

func TestResponsesWebSocketModelSwitchRechecksAccess(t *testing.T) {
	for _, tc := range []struct {
		name         string
		tokenLimited bool
		message      string
	}{
		{name: "token model limit", tokenLimited: true, message: "token is not allowed to use model ws-billing-other"},
		{name: "channel model access", message: "the connection channel is no longer allowed for this group and model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var forwarded atomic.Int32
			fixture := newResponsesWSBillingTest(t, `tier("input", p * 2)`, func(ws *websocket.Conn, _ *http.Request) {
				for {
					if _, _, err := ws.ReadMessage(); err != nil {
						return
					}
					index := forwarded.Add(1)
					completeResponsesWSTestRequest(t, ws, "planner", fmt.Sprintf("response-%d", index), 1000)
				}
			})
			fixture.addModel(t, "ws-billing-other", "gpt-4.1", `tier("input", p)`)
			if tc.tokenLimited {
				fixture.token.ModelLimitsEnabled = true
				fixture.token.ModelLimits = "ws-billing"
				require.NoError(t, fixture.token.Update())
			} else {
				require.NoError(t, model.DB.Where("channel_id = ? AND model = ?", fixture.channel.Id, "ws-billing-other").Delete(&model.Ability{}).Error)
			}
			sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "stream_id": "planner", "model": "ws-billing", "input": "first"})
			require.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
			sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "stream_id": "planner", "event_id": "switch-model", "model": "ws-billing-other", "input": "next"})
			rejected := readResponsesWSTestEvent(t, fixture.client)
			require.Equal(t, "error", rejected["type"])
			assert.Equal(t, float64(http.StatusForbidden), rejected["status"])
			assert.Equal(t, "switch-model", rejected["event_id"])
			assert.Equal(t, "planner", rejected["stream_id"])
			assert.Contains(t, rejected["error"].(map[string]any)["message"], tc.message)
			_, _, err := fixture.client.ReadMessage()
			var closeErr *websocket.CloseError
			require.ErrorAs(t, err, &closeErr)
			assert.Equal(t, websocket.ClosePolicyViolation, closeErr.Code)
			fixture.closeAndWait(t)
			assert.Equal(t, int32(1), forwarded.Load())
			assert.Equal(t, int32(1), fixture.connections.Load())
			assertResponsesWSAccounting(t, fixture, []int{1000})
		})
	}
}

// These helpers exercise actual gateway/upstream sockets; all writes use the
// same JSON wrapper as production and each fixture owns one upstream writer.
func sendResponsesWSTestEvent(t *testing.T, ws *websocket.Conn, event map[string]any) {
	t.Helper()
	body, err := common.Marshal(event)
	require.NoError(t, err)
	require.NoError(t, ws.WriteMessage(websocket.TextMessage, body))
}

func TestResponsesWebSocketSteeringSettlesEachResponse(t *testing.T) {
	for _, tc := range []struct {
		name, expression, terminal, stream string
		input                              any
		quotas                             []int
		warmup                             bool
	}{
		{name: "generation after cache warmup", warmup: true, expression: `param("prompt_cache_options.prewarm") == true ? tier("warmup", p * 6) : tier("generation", p * 2)`, terminal: "response.completed", quotas: []int{300, 200}, input: "continue"},
		{name: "tokens", expression: `tier("input", p * 2)`, terminal: "response.incomplete", quotas: []int{100, 200}, input: "Keep it short"},
		{name: "tiered-completed", expression: `len <= 150 ? tier("small", p * 2) : tier("large", p * 4)`, terminal: "response.completed", stream: "planner", quotas: []int{100, 400}, input: "Keep it short"},
		{name: "fixed-multimodal", expression: `tier("request", fixed(0.0002))`, terminal: "response.incomplete", stream: "planner", quotas: []int{100, 100}, input: []any{map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "input_text", "text": "Use these"},
			map[string]any{"type": "input_image", "file_id": "file-image"},
			map[string]any{"type": "input_file", "file_id": "file-document"},
		}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newResponsesWSBillingTest(t, tc.expression, func(ws *websocket.Conn, _ *http.Request) {
				initial := readResponsesWSTestEvent(t, ws)
				assert.Equal(t, "response.create", initial["type"])
				created := map[string]any{"type": "response.created", "response": map[string]any{"id": "parent", "status": "in_progress"}}
				if tc.stream != "" {
					created["stream_id"] = tc.stream
				}
				sendResponsesWSTestEvent(t, ws, created)
				steer := readResponsesWSTestEvent(t, ws)
				assert.Equal(t, "response.steer", steer["type"])
				assert.Equal(t, "parent", steer["previous_response_id"])
				assert.NotContains(t, steer, "stream_id")
				assert.Len(t, steer, 3)
				wantInput, err := common.Marshal(tc.input)
				require.NoError(t, err)
				gotInput, err := common.Marshal(steer["input"])
				require.NoError(t, err)
				assert.JSONEq(t, string(wantInput), string(gotInput))
				sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.steer.accepted", "steer": map[string]any{"id": "steer-1", "previous_response_id": "parent"}})
				parent := map[string]any{"type": tc.terminal, "response": map[string]any{"id": "parent", "status": strings.TrimPrefix(tc.terminal, "response."), "incomplete_details": map[string]any{"reason": "steered"}, "usage": map[string]any{"input_tokens": 100, "output_tokens": 0, "total_tokens": 100}}}
				if tc.stream != "" {
					parent["stream_id"] = tc.stream
				}
				sendResponsesWSTestEvent(t, ws, parent)
				child := map[string]any{"type": "response.created", "response": map[string]any{"id": "child", "previous_response_id": "parent", "status": "in_progress"}}
				if tc.stream != "" {
					child["stream_id"] = tc.stream
				}
				sendResponsesWSTestEvent(t, ws, child)
				// A duplicate parent terminal cannot settle the successor.
				sendResponsesWSTestEvent(t, ws, parent)
				completeResponsesWSTestRequest(t, ws, tc.stream, "child", 200)
				_, extra, err := ws.ReadMessage()
				assert.Error(t, err, "automatic continuation must not send an extra create: %s", extra)
			})
			initial := map[string]any{"type": "response.create", "model": "ws-billing", "input": "Plan"}
			if tc.warmup {
				initial["prompt_cache_options"] = map[string]any{"prewarm": true}
			}
			if tc.stream != "" {
				initial["stream_id"] = tc.stream
			}
			sendResponsesWSTestEvent(t, fixture.client, initial)
			require.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
			sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.steer", "previous_response_id": "parent", "input": tc.input})
			for _, expected := range []string{"response.steer.accepted", tc.terminal, "response.created", "response.completed"} {
				assert.Equal(t, expected, readResponsesWSTestEvent(t, fixture.client)["type"])
			}
			fixture.closeAndWait(t)
			assertResponsesWSAccounting(t, fixture, tc.quotas)
			var logs []model.Log
			require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Order("id").Find(&logs).Error)
			require.Len(t, logs, 2)
			assert.NotEqual(t, logs[0].RequestId, logs[1].RequestId)
			if tc.terminal == "response.incomplete" {
				var other map[string]any
				require.NoError(t, common.UnmarshalJsonStr(logs[0].Other, &other))
				assert.Equal(t, "steered", other["stream_status"].(map[string]any)["incomplete_reason"])
			}
			wantSamples := int64(2)
			if tc.terminal == "response.incomplete" {
				wantSamples = 1
			}
			requests, successes := waitPerfCounters(t, wantSamples)
			assert.Equal(t, wantSamples, requests)
			assert.Equal(t, wantSamples, successes)
		})
	}
}

func TestResponsesWebSocketSteeringQueuesAndContinuesAgain(t *testing.T) {
	fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.0002))`, func(ws *websocket.Conn, _ *http.Request) {
		readResponsesWSTestEvent(t, ws)
		for index, id := range []string{"parent", "child", "grandchild"} {
			response := map[string]any{"id": id, "status": "in_progress"}
			if index > 0 {
				response["previous_response_id"] = []string{"parent", "child"}[index-1]
			}
			sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.created", "stream_id": "planner", "response": response})
			if index < 2 {
				for n := range 2 {
					steer := readResponsesWSTestEvent(t, ws)
					assert.Equal(t, id, steer["previous_response_id"])
					assert.NotContains(t, steer, "stream_id")
					sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.steer.accepted", "steer": map[string]any{"id": fmt.Sprintf("%s-%d", id, n), "previous_response_id": id}})
				}
			}
			completeResponsesWSTestRequest(t, ws, "planner", id, 100)
		}
		_, _, _ = ws.ReadMessage()
	})
	sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "stream_id": "planner", "input": "Plan"})
	for index, id := range []string{"parent", "child", "grandchild"} {
		created := readResponsesWSTestEvent(t, fixture.client)
		require.Equal(t, "response.created", created["type"])
		assert.Equal(t, id, created["response"].(map[string]any)["id"])
		if index < 2 {
			for n := range 2 {
				sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.steer", "previous_response_id": id, "input": fmt.Sprintf("Update %d", n)})
				assert.Equal(t, "response.steer.accepted", readResponsesWSTestEvent(t, fixture.client)["type"])
			}
		}
		assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
	}
	fixture.closeAndWait(t)
	assertResponsesWSAccounting(t, fixture, []int{100, 100, 100})
}

func TestResponsesWebSocketSteeringPendingReleasesReservation(t *testing.T) {
	functionOutput := map[string]any{"type": "function_call_output", "call_id": "call-1", "output": "done"}
	for _, tc := range []struct {
		notification bool
		result       map[string]any
	}{
		{notification: true, result: functionOutput},
		{result: functionOutput},
		{result: map[string]any{
			"type": "tool_search_output", "call_id": "call-1", "execution": "client", "status": "completed",
			"tools": []any{map[string]any{"type": "function", "name": "get_time"}},
		}},
	} {
		t.Run(fmt.Sprintf("%s/notification=%t", tc.result["type"], tc.notification), func(t *testing.T) {
			input := []any{tc.result}
			fixture := newResponsesWSBillingTest(t, `param("service_tier") == "priority" ? tier("priority", fixed(0.004)) : tier("base", fixed(0.002))`, func(ws *websocket.Conn, _ *http.Request) {
				readResponsesWSTestEvent(t, ws)
				sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.created", "response": map[string]any{"id": "parent", "status": "in_progress"}})
				steer := readResponsesWSTestEvent(t, ws)
				assert.Equal(t, "response.steer", steer["type"])
				sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.steer.accepted", "steer": map[string]any{"id": "steer-1", "previous_response_id": "parent"}})
				completeResponsesWSTestRequest(t, ws, "", "parent", 100)
				if tc.notification {
					sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.steer.pending", "reason": "waiting_for_required_input", "steer": map[string]any{"id": "steer-1", "previous_response_id": "parent"}, "required_input": []any{map[string]any{"type": "function_call_output", "call_id": "call-1"}}})
				}
				next := readResponsesWSTestEvent(t, ws)
				assert.Equal(t, "response.create", next["type"])
				assert.Equal(t, "parent", next["previous_response_id"])
				assert.Equal(t, "priority", next["service_tier"])
				assert.Equal(t, input, next["input"], "steering input is already held by upstream")
				sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.created", "response": map[string]any{"id": "child", "previous_response_id": "parent", "status": "in_progress"}})
				completeResponsesWSTestRequest(t, ws, "", "child", 100)
				_, _, _ = ws.ReadMessage()
			})
			sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "input": "Plan"})
			assert.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
			sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.steer", "previous_response_id": "parent", "input": "Keep it short"})
			for _, expected := range []string{"response.steer.accepted", "response.completed"} {
				assert.Equal(t, expected, readResponsesWSTestEvent(t, fixture.client)["type"])
			}
			if tc.notification {
				assert.Equal(t, "response.steer.pending", readResponsesWSTestEvent(t, fixture.client)["type"])
				require.NoError(t, model.DB.First(fixture.token, fixture.token.Id).Error)
				assert.Equal(t, 2000, fixture.token.RemainQuota, "unused automatic reservation must be available before pending is delivered")
				sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "input": "unrelated request"})
				assert.Equal(t, float64(http.StatusBadRequest), readResponsesWSTestEvent(t, fixture.client)["status"])
			}
			sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "previous_response_id": "parent", "service_tier": "priority", "input": input})
			assert.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
			assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
			fixture.closeAndWait(t)
			assertResponsesWSAccounting(t, fixture, []int{1000, 2000})
		})
	}
}

func TestResponsesWebSocketSteeringFailureAndDisconnect(t *testing.T) {
	for _, mode := range []string{"rejected", "successor-failed", "disconnect-pending", "disconnect-child", "cancel-child", "timeout-pending", "client-disconnect-pending"} {
		t.Run(mode, func(t *testing.T) {
			fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, func(ws *websocket.Conn, _ *http.Request) {
				readResponsesWSTestEvent(t, ws)
				sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.created", "response": map[string]any{"id": "parent", "status": "in_progress"}})
				readResponsesWSTestEvent(t, ws)
				steer := map[string]any{"previous_response_id": "parent", "input": "Update"}
				if mode == "rejected" {
					sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.steer.failed", "steer": steer, "error": map[string]any{"code": "steering_not_supported", "message": "Unsupported"}})
					cancel := readResponsesWSTestEvent(t, ws)
					assert.Equal(t, "response.cancel", cancel["type"])
					completeResponsesWSTestRequest(t, ws, "", "parent", 100)
					_, _, _ = ws.ReadMessage()
					return
				}
				steer["id"] = "steer-1"
				sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.steer.accepted", "steer": steer})
				if mode == "client-disconnect-pending" {
					_, _, _ = ws.ReadMessage()
					return
				}
				completeResponsesWSTestRequest(t, ws, "", "parent", 100)
				if mode == "disconnect-pending" {
					return
				}
				if mode == "timeout-pending" {
					_, _, _ = ws.ReadMessage()
					return
				}
				if mode == "successor-failed" {
					sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.steer.failed", "steer": steer, "error": map[string]any{"code": "successor_creation_failed", "message": "Could not continue"}})
					_, _, _ = ws.ReadMessage()
					return
				}
				sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.created", "response": map[string]any{"id": "child", "previous_response_id": "parent", "status": "in_progress"}})
				sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.output_text.delta", "response_id": "child", "delta": "hello"})
				if mode == "cancel-child" {
					cancel := readResponsesWSTestEvent(t, ws)
					assert.Equal(t, "response.cancel", cancel["type"])
					assert.Equal(t, "child", cancel["response_id"])
					sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.cancelled", "response": map[string]any{"id": "child", "status": "cancelled", "usage": map[string]any{"input_tokens": 100, "output_tokens": 1, "total_tokens": 101}}})
					_, _, _ = ws.ReadMessage()
				}
			})
			if mode == "timeout-pending" {
				constant.StreamingTimeout = 1
			}
			sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "input": "Plan"})
			assert.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
			sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.steer", "previous_response_id": "parent", "input": "Update"})
			quotas := []int{1000}
			if mode == "rejected" {
				assert.Equal(t, "response.steer.failed", readResponsesWSTestEvent(t, fixture.client)["type"])
				require.NoError(t, model.DB.First(fixture.token, fixture.token.Id).Error)
				assert.Equal(t, 2000, fixture.token.RemainQuota)
				sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.cancel", "response_id": "parent"})
				assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
			} else {
				assert.Equal(t, "response.steer.accepted", readResponsesWSTestEvent(t, fixture.client)["type"])
				if mode == "client-disconnect-pending" {
					fixture.closeAndWait(t)
					assertResponsesWSAccounting(t, fixture, quotas)
					return
				}
				assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
				if mode == "successor-failed" {
					assert.Equal(t, "response.steer.failed", readResponsesWSTestEvent(t, fixture.client)["type"])
				} else if mode != "disconnect-pending" && mode != "timeout-pending" {
					assert.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
					assert.Equal(t, "response.output_text.delta", readResponsesWSTestEvent(t, fixture.client)["type"])
					quotas = append(quotas, 1000)
					if mode == "cancel-child" {
						sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.cancel", "response_id": "child"})
						assert.Equal(t, "response.cancelled", readResponsesWSTestEvent(t, fixture.client)["type"])
					}
				}
			}
			if strings.HasPrefix(mode, "disconnect") || mode == "timeout-pending" {
				_, _, err := fixture.client.ReadMessage()
				require.Error(t, err)
			}
			fixture.closeAndWait(t)
			assertResponsesWSAccounting(t, fixture, quotas)
		})
	}
}

func TestResponsesWebSocketSteeringAfterTerminal(t *testing.T) {
	for _, tc := range []struct {
		name, lane, terminal, status string
		input                        any
		nextSequence                 int
	}{
		{name: "text", terminal: "response.completed", status: "completed", input: "Use the second option"},
		{name: "message items", lane: "planner", terminal: "response.done", status: "completed", nextSequence: 8,
			input: []any{map[string]any{"type": "message", "role": "user", "content": []any{
				map[string]any{"type": "input_text", "text": "Use this file"}, map[string]any{"type": "input_file", "file_id": "file-1"},
			}}}},
		{name: "failed", terminal: "response.failed", status: "failed", input: "Update"},
		{name: "cancelled", terminal: "response.done", status: "cancelled", input: "Update"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.0002))`, func(ws *websocket.Conn, _ *http.Request) {
				initial := readResponsesWSTestEvent(t, ws)
				created := map[string]any{"type": "response.created", "response": map[string]any{"id": "parent", "status": "in_progress"}}
				terminal := map[string]any{"type": tc.terminal, "response": map[string]any{"id": "parent", "status": tc.status,
					"usage": map[string]any{"input_tokens": 100, "total_tokens": 100}}}
				if lane, ok := initial["stream_id"]; ok {
					created["stream_id"], terminal["stream_id"] = lane, lane
				}
				if tc.nextSequence > 0 {
					terminal["sequence_number"] = tc.nextSequence - 1
				}
				sendResponsesWSTestEvent(t, ws, created)
				sendResponsesWSTestEvent(t, ws, terminal)
				if tc.status == "completed" {
					recovery := readResponsesWSTestEvent(t, ws)
					require.Equal(t, "response.create", recovery["type"])
					assert.Equal(t, "parent", recovery["previous_response_id"])
					assert.Equal(t, initial["stream_id"], recovery["stream_id"])
					assert.Equal(t, tc.input, recovery["input"])
					completeResponsesWSTestRequest(t, ws, tc.lane, "child", 100)
				}
				_, unexpected, err := ws.ReadMessage()
				assert.Error(t, err, "unexpected upstream frame: %s", unexpected)
			})
			create := map[string]any{"type": "response.create", "model": "ws-billing", "input": "Plan"}
			if tc.lane != "" {
				create["stream_id"] = tc.lane
			}
			sendResponsesWSTestEvent(t, fixture.client, create)
			require.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
			require.Equal(t, tc.terminal, readResponsesWSTestEvent(t, fixture.client)["type"])
			steer := map[string]any{"type": "response.steer", "previous_response_id": "parent", "input": tc.input}
			sendResponsesWSTestEvent(t, fixture.client, steer)
			reply := readResponsesWSTestEvent(t, fixture.client)
			if tc.status != "completed" {
				require.Equal(t, "error", reply["type"])
				assert.Equal(t, "invalid_request", reply["error"].(map[string]any)["code"])
				return
			}
			require.Equal(t, "response.steer.failed", reply["type"])
			assert.Equal(t, float64(tc.nextSequence), reply["sequence_number"])
			failure := reply["error"].(map[string]any)
			assert.Equal(t, "invalid_request_error", failure["type"])
			assert.Equal(t, "response_already_completed", failure["code"])
			assert.NotEmpty(t, failure["message"])
			returned := reply["steer"].(map[string]any)
			require.Equal(t, map[string]any{"previous_response_id": "parent", "input": tc.input}, returned)
			recovery := map[string]any{"type": "response.create", "model": "ws-billing", "previous_response_id": returned["previous_response_id"], "input": returned["input"]}
			if tc.lane == "" {
				assert.NotContains(t, reply, "stream_id")
			} else {
				require.Equal(t, tc.lane, reply["stream_id"])
				recovery["stream_id"] = reply["stream_id"]
			}
			sendResponsesWSTestEvent(t, fixture.client, recovery)
			require.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
			// After the lane advances, the parent's next rejection uses its own history.
			sendResponsesWSTestEvent(t, fixture.client, steer)
			reply = readResponsesWSTestEvent(t, fixture.client)
			require.Equal(t, "response.steer.failed", reply["type"])
			assert.Equal(t, float64(tc.nextSequence+1), reply["sequence_number"])
			assert.Equal(t, returned, reply["steer"])
			assert.Equal(t, create["stream_id"], reply["stream_id"])
			fixture.closeAndWait(t)
			assertResponsesWSAccounting(t, fixture, []int{100, 100})
		})
	}
}

func TestResponsesWebSocketSteeringAndInterruptSequence(t *testing.T) {
	const ack = `{"type":"response.interrupt.accepted", "sequence_number":%d,"response_id":"first","vendor":{"integer":9007199254740993,"sequence_number":5,"zero":0.0}}`
	fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.0002))`, func(ws *websocket.Conn, _ *http.Request) {
		for _, id := range []string{"first", "second"} {
			require.Equal(t, "response.create", readResponsesWSTestEvent(t, ws)["type"])
			sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.completed", "sequence_number": 4,
				"response": map[string]any{"id": id, "status": "completed"}})
		}
		for _, sequence := range []int{5, 12} {
			control := readResponsesWSTestEvent(t, ws)
			require.Equal(t, "response.interrupt", control["type"])
			require.Equal(t, "first", control["response_id"])
			require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, fmt.Appendf(nil, ack, sequence)))
		}
		sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.steer.pending", "sequence_number": 12,
			"steer": map[string]any{"previous_response_id": "first"}})
		_, _, _ = ws.ReadMessage()
	})
	// The second response on this lane puts the first one in completion history.
	for _, id := range []string{"first", "second"} {
		sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "input": id})
		terminal := readResponsesWSTestEvent(t, fixture.client)
		require.Equal(t, "response.completed", terminal["type"])
		require.Equal(t, id, terminal["response"].(map[string]any)["id"])
		assert.Equal(t, float64(4), terminal["sequence_number"])
	}
	for _, tc := range []struct{ local, interrupt int }{{5, 6}, {7, 12}} {
		sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.steer", "previous_response_id": "first", "input": "Update"})
		reply := readResponsesWSTestEvent(t, fixture.client)
		require.Equal(t, "response.steer.failed", reply["type"])
		assert.Equal(t, float64(tc.local), reply["sequence_number"])
		sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.interrupt", "response_id": "first"})
		kind, body, err := fixture.client.ReadMessage()
		require.NoError(t, err)
		assert.Equal(t, websocket.BinaryMessage, kind)
		assert.Equal(t, fmt.Sprintf(ack, tc.interrupt), string(body))
	}
	pending := readResponsesWSTestEvent(t, fixture.client)
	require.Equal(t, "response.steer.pending", pending["type"])
	assert.Equal(t, float64(13), pending["sequence_number"])
	sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.steer", "previous_response_id": "second", "input": "Update"})
	reply := readResponsesWSTestEvent(t, fixture.client)
	require.Equal(t, "response.steer.failed", reply["type"])
	assert.Equal(t, float64(5), reply["sequence_number"])
}

func TestResponsesWebSocketSteeringDuringSettlement(t *testing.T) {
	finish := make(chan struct{})
	complete := sync.OnceFunc(func() { close(finish) })
	defer complete()
	settling, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	fixture := newResponsesWSBillingTest(t, `tier("input", p * 2)`, func(ws *websocket.Conn, _ *http.Request) {
		readResponsesWSTestEvent(t, ws)
		sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.created", "sequence_number": 4,
			"response": map[string]any{"id": "parent", "status": "in_progress"}})
		<-finish
		completeResponsesWSTestRequest(t, ws, "", "parent", 100)
		require.Equal(t, "response.interrupt", readResponsesWSTestEvent(t, ws)["type"])
		sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.interrupt.accepted", "response_id": "parent", "sequence_number": 5})
		// A reply with no owner is forwarded as soon as the parent's ack is queued.
		sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.interrupt.accepted", "response_id": "probe"})
		_, unexpected, err := ws.ReadMessage()
		assert.Error(t, err, "unexpected upstream frame: %s", unexpected)
	})
	// The parent starts settling while the ingress plugin rewrites the steer.
	fixture.httpUpstream = func(w http.ResponseWriter, r *http.Request) {
		complete()
		select {
		case <-settling:
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusNoContent)
	}
	const rewrite = `export const meta = {apiVersion: 1, key: "rp-steer-rewrite", name: "Rewrite", version: "1.0.0", author: {name: "Test"},
	  configSchema: {type: "object", properties: {url: {type: "string", title: "URL", format: "url"}}}};
	export function ingress(ctx, req) {
	  if (req.body.input !== "Update") return {action: "continue"};
	  utils.fetch({url: ctx.config.url, method: "GET"});
	  return {action: "continue", effects: [{type: "json.patch", ops: [{op: "replace", path: "/input", value: "Rewritten"}]}]};
	}`
	plugin, err := jsplugin.DefaultRegistry.Register(rewrite, jsplugin.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = jsplugin.DefaultRegistry.Unregister(plugin.Meta.Key) })
	previous, err := common.Marshal(request_plugin_setting.GetInstances())
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{request_plugin_setting.InstancesOption: string(previous)}))
	})
	instances := fmt.Sprintf(`[{"id":"rewrite","name":"Rewrite","plugin":"rp-steer-rewrite","enabled":true,"global":true,"config":{"url":%q}}]`, fixture.channel.GetBaseURL())
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{request_plugin_setting.InstancesOption: instances}))
	var block atomic.Bool
	require.NoError(t, model.DB.Callback().Update().Before("gorm:update").Register("responses-ws-steer-settlement", func(tx *gorm.DB) {
		if tx.Statement.Table == "tokens" && block.CompareAndSwap(true, false) {
			close(settling)
			<-release
		}
	}))
	sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "input": "Plan"})
	require.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
	block.Store(true)
	sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.steer", "previous_response_id": "parent", "input": "Update"})
	select {
	case <-settling:
	case <-time.After(3 * time.Second):
		t.Fatal("parent did not enter settlement")
	}
	// A separate error proves the client reader has already handled the steer.
	sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "unknown", "event_id": "barrier"})
	require.Equal(t, "barrier", readResponsesWSTestEvent(t, fixture.client)["event_id"])
	sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.interrupt", "response_id": "parent"})
	require.Equal(t, "probe", readResponsesWSTestEvent(t, fixture.client)["response_id"])
	unblock()
	require.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
	reply := readResponsesWSTestEvent(t, fixture.client)
	require.Equal(t, "response.steer.failed", reply["type"])
	assert.Equal(t, float64(5), reply["sequence_number"])
	assert.Equal(t, map[string]any{"previous_response_id": "parent", "input": "Update"}, reply["steer"])
	ack := readResponsesWSTestEvent(t, fixture.client)
	require.Equal(t, "response.interrupt.accepted", ack["type"])
	assert.Equal(t, float64(6), ack["sequence_number"])
	sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.steer", "previous_response_id": "parent", "input": "Again"})
	reply = readResponsesWSTestEvent(t, fixture.client)
	require.Equal(t, "response.steer.failed", reply["type"])
	assert.Equal(t, float64(7), reply["sequence_number"])
	fixture.closeAndWait(t)
	assertResponsesWSAccounting(t, fixture, []int{100})
}

func TestResponsesWebSocketSteeringAdmission(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"invalid-input", 400}, {"wrong-parent", 400}, {"extra-fields", 400},
		{"quota", 403}, {"revoked", 401}, {"expired", 401}, {"model-access", 403}, {"rate-limit", 429},
	} {
		t.Run(tc.name, func(t *testing.T) {
			finish := make(chan struct{})
			fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.004))`, func(ws *websocket.Conn, _ *http.Request) {
				readResponsesWSTestEvent(t, ws)
				sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.created", "response": map[string]any{"id": "parent", "status": "in_progress"}})
				<-finish
				completeResponsesWSTestRequest(t, ws, "", "parent", 100)
				_, unexpected, err := ws.ReadMessage()
				assert.Error(t, err, "rejected steer reached upstream: %s", unexpected)
			})
			if tc.name != "quota" {
				require.NoError(t, model.InvalidateUserTokensCache(fixture.user.Id))
				require.NoError(t, model.DB.Model(fixture.token).Update("remain_quota", 10000).Error)
			}
			if tc.name == "rate-limit" {
				setting.ModelRequestRateLimitEnabled = true
				setting.ModelRequestRateLimitDurationMinutes = 1
				setting.ModelRequestRateLimitCount = 1
				setting.ModelRequestRateLimitSuccessCount = 0
			}
			sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "input": "Plan"})
			assert.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
			steer := map[string]any{"type": "response.steer", "previous_response_id": "parent", "input": "Update"}
			require.NoError(t, model.InvalidateUserTokensCache(fixture.user.Id))
			switch tc.name {
			case "invalid-input":
				steer["input"] = []any{map[string]any{"role": "system", "content": "Update"}}
			case "wrong-parent":
				steer["previous_response_id"] = "another-connection"
			case "extra-fields":
				steer["max_output_tokens"] = uint64(18446744073709551615)
			case "revoked":
				require.NoError(t, model.DB.Model(fixture.token).Update("status", common.TokenStatusDisabled).Error)
			case "expired":
				require.NoError(t, model.DB.Model(fixture.token).Update("expired_time", time.Now().Unix()-1).Error)
			case "model-access":
				require.NoError(t, model.DB.Model(fixture.token).Updates(map[string]any{"model_limits_enabled": true, "model_limits": "other"}).Error)
			}
			sendResponsesWSTestEvent(t, fixture.client, steer)
			event := readResponsesWSTestEvent(t, fixture.client)
			assert.Equal(t, "error", event["type"])
			assert.Equal(t, float64(tc.status), event["status"])
			close(finish)
			assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
			fixture.closeAndWait(t)
			var logs []model.Log
			require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Find(&logs).Error)
			require.Len(t, logs, 1)
			assert.Equal(t, 2000, logs[0].Quota)
			require.NoError(t, model.DB.First(fixture.token, fixture.token.Id).Error)
			assert.Equal(t, 2000, fixture.token.UsedQuota)
		})
	}
}

func TestResponsesWebSocketSteeringAdjustsFrozenReservation(t *testing.T) {
	for _, rejectSecond := range []bool{false, true} {
		t.Run(fmt.Sprintf("reject-second=%t", rejectSecond), func(t *testing.T) {
			settle := make(chan struct{})
			fixture := newResponsesWSBillingTest(t, `param("input.#") == 2 ? tier("two", fixed(0.004)) : tier("one", fixed(0.002))`, func(ws *websocket.Conn, _ *http.Request) {
				readResponsesWSTestEvent(t, ws)
				sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.created", "response": map[string]any{"id": "parent", "status": "in_progress"}})
				for n := range 2 {
					steer := readResponsesWSTestEvent(t, ws)
					assert.Equal(t, "response.steer", steer["type"])
					sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.steer.accepted", "steer": map[string]any{"id": fmt.Sprintf("steer-%d", n), "previous_response_id": "parent"}})
				}
				<-settle
				if rejectSecond {
					sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.steer.failed", "steer": map[string]any{"id": "steer-1", "previous_response_id": "parent", "input": "Update 1"}, "error": map[string]any{"code": "invalid_input", "message": "Rejected"}})
				}
				completeResponsesWSTestRequest(t, ws, "", "parent", 100)
				sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.created", "response": map[string]any{"id": "child", "previous_response_id": "parent", "status": "in_progress"}})
				completeResponsesWSTestRequest(t, ws, "", "child", 100)
				_, _, _ = ws.ReadMessage()
			})
			t.Cleanup(func() {
				select {
				case <-settle:
				default:
					close(settle)
				}
			})
			sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "input": "Plan"})
			require.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
			for n := range 2 {
				sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.steer", "previous_response_id": "parent", "input": fmt.Sprintf("Update %d", n)})
				require.Equal(t, "response.steer.accepted", readResponsesWSTestEvent(t, fixture.client)["type"])
				if n == 0 {
					require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{"billing_setting.billing_expr": `{"ws-billing":"tier(\"changed\", fixed(0.01))"}`}))
				}
			}
			require.NoError(t, model.DB.First(fixture.token, fixture.token.Id).Error)
			assert.Zero(t, fixture.token.RemainQuota, "the second input must increase the existing reservation")
			close(settle)
			quotas := []int{1000, 2000}
			if rejectSecond {
				require.Equal(t, "response.steer.failed", readResponsesWSTestEvent(t, fixture.client)["type"])
				quotas[1] = 1000
			}
			for _, eventType := range []string{"response.completed", "response.created", "response.completed"} {
				require.Equal(t, eventType, readResponsesWSTestEvent(t, fixture.client)["type"])
			}
			fixture.closeAndWait(t)
			assertResponsesWSAccounting(t, fixture, quotas)
		})
	}
}

func completeResponsesWSTestRequest(t *testing.T, ws *websocket.Conn, streamID, responseID string, inputTokens int) {
	t.Helper()
	event := map[string]any{"type": "response.completed", "response": map[string]any{
		"id": responseID, "status": "completed", "usage": map[string]any{"input_tokens": inputTokens, "output_tokens": 0, "total_tokens": inputTokens},
	}}
	if streamID != "" {
		event["stream_id"] = streamID
	}
	sendResponsesWSTestEvent(t, ws, event)
}

func TestResponsesWebSocketMultiplexesAndQueues(t *testing.T) {
	shellOutput := map[string]any{
		"type": "response.shell_call_output_content.delta", "stream_id": "research",
		"response_id": "first-research", "delta": map[string]any{"stderr": "warning"},
	}
	for _, lane := range []string{"planner", ""} {
		t.Run("lane="+lane, func(t *testing.T) {
			fixture := newResponsesWSBillingTest(t, `tier("input", p * 2)`, func(ws *websocket.Conn, _ *http.Request) {
				first := readResponsesWSTestEvent(t, ws)
				assert.Equal(t, "first", first["input"])
				assert.Equal(t, "gpt-4o", first["model"])
				// The busy lane's second request must not block another lane.
				other := readResponsesWSTestEvent(t, ws)
				assert.Equal(t, "research", other["stream_id"])
				assert.Equal(t, "other", other["input"])
				assert.Equal(t, "gpt-4.1", other["model"])
				for _, stream := range []string{lane, "research"} {
					event := map[string]any{"type": "response.created", "response": map[string]any{"id": "first-" + stream, "status": "in_progress"}}
					if stream != "" {
						event["stream_id"] = stream
					}
					sendResponsesWSTestEvent(t, ws, event)
				}
				sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.output_text.delta", "stream_id": "research", "delta": "research output"})
				sendResponsesWSTestEvent(t, ws, shellOutput)
				completeResponsesWSTestRequest(t, ws, "research", "first-research", 2000)
				completeResponsesWSTestRequest(t, ws, lane, "first-"+lane, 500)
				second := readResponsesWSTestEvent(t, ws)
				assert.Equal(t, "second", second["input"])
				assert.Equal(t, "gpt-4.1", second["model"])
				assert.Equal(t, "first-"+lane, second["previous_response_id"])
				// The completed response ID also suppresses a late delta.
				sendResponsesWSTestEvent(t, ws, shellOutput)
				// Neither another lane's terminal nor this lane's previous terminal
				// may complete or bill the next request a second time.
				completeResponsesWSTestRequest(t, ws, "research", "first-research", 2000)
				completeResponsesWSTestRequest(t, ws, lane, "first-"+lane, 500)
				completeResponsesWSTestRequest(t, ws, lane, "second", 250)
				_, _, _ = ws.ReadMessage()
			})
			fixture.addModel(t, "ws-billing-other", "gpt-4.1", `tier("input", p)`)
			for _, input := range []string{"first", "second", "other"} {
				event := map[string]any{"type": "response.create", "model": "ws-billing", "input": input}
				if input != "first" {
					event["model"] = "ws-billing-other"
				}
				if lane != "" {
					event["stream_id"] = lane
				}
				if input == "second" {
					event["previous_response_id"] = "first-" + lane
				}
				if input == "other" {
					event["stream_id"] = "research"
				}
				sendResponsesWSTestEvent(t, fixture.client, event)
			}
			completed := make(map[string]bool)
			var researchEvents []string
			for len(completed) < 3 {
				event := readResponsesWSTestEvent(t, fixture.client)
				require.NotEqual(t, "error", event["type"], "%v", event)
				if event["stream_id"] == "research" {
					researchEvents = append(researchEvents, event["type"].(string))
				}
				if event["type"] == "response.shell_call_output_content.delta" {
					assert.Equal(t, shellOutput, event)
				}
				if event["type"] != "response.completed" {
					continue
				}
				id := event["response"].(map[string]any)["id"].(string)
				assert.False(t, completed[id], "duplicate terminal %s", id)
				completed[id] = true
				if id == "first-research" {
					assert.Equal(t, "research", event["stream_id"])
				} else if lane == "" {
					assert.NotContains(t, event, "stream_id")
				} else {
					assert.Equal(t, lane, event["stream_id"])
				}
			}
			fixture.closeAndWait(t)
			assert.Equal(t, []string{"response.created", "response.output_text.delta", "response.shell_call_output_content.delta", "response.completed"}, researchEvents)
			assert.Equal(t, int32(1), fixture.connections.Load())
			var logs []model.Log
			require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Find(&logs).Error)
			quotas := make(map[string]int)
			models := make(map[string]string)
			for _, log := range logs {
				quotas[log.RequestId] = log.Quota
				models[log.RequestId] = log.ModelName
			}
			assert.Equal(t, map[string]int{"responses-ws-billing-ws-0": 500, "responses-ws-billing-ws-1": 125, "responses-ws-billing-ws-2": 1000}, quotas)
			assert.Equal(t, map[string]string{"responses-ws-billing-ws-0": "ws-billing", "responses-ws-billing-ws-1": "ws-billing-other", "responses-ws-billing-ws-2": "ws-billing-other"}, models)
			require.NoError(t, model.DB.First(fixture.token, fixture.token.Id).Error)
			require.NoError(t, model.DB.First(fixture.user, fixture.user.Id).Error)
			assert.Equal(t, 1375, fixture.token.RemainQuota)
			assert.Equal(t, 1625, fixture.token.UsedQuota)
			assert.Equal(t, 98375, fixture.user.Quota)
		})
	}
}

func TestResponsesWebSocketForkSharesUpstreamConnection(t *testing.T) {
	fixture := newResponsesWSBillingTest(t, `tier("input", p * 2)`, func(ws *websocket.Conn, _ *http.Request) {
		parent := readResponsesWSTestEvent(t, ws)
		assert.Equal(t, "planner", parent["stream_id"])
		completeResponsesWSTestRequest(t, ws, "planner", "parent", 100)
		fork := readResponsesWSTestEvent(t, ws)
		assert.Equal(t, "critic", fork["stream_id"])
		assert.Equal(t, "parent", fork["previous_response_id"])
		sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.in_progress", "stream_id": "critic", "response": map[string]any{"id": "fork", "status": "in_progress"}})
		continued := readResponsesWSTestEvent(t, ws)
		assert.Equal(t, "planner", continued["stream_id"])
		assert.Equal(t, "parent", continued["previous_response_id"])
		completeResponsesWSTestRequest(t, ws, "planner", "continued", 100)
		completeResponsesWSTestRequest(t, ws, "critic", "fork", 100)
		_, _, _ = ws.ReadMessage()
	})
	sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "stream_id": "planner", "input": "parent", "store": false})
	assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
	sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "stream_id": "critic", "previous_response_id": "parent", "input": "fork", "store": false})
	assert.Equal(t, "response.in_progress", readResponsesWSTestEvent(t, fixture.client)["type"])
	sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "stream_id": "planner", "previous_response_id": "parent", "input": "continue", "store": false})
	for range 2 {
		assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
	}
	fixture.closeAndWait(t)
	assert.Equal(t, int32(1), fixture.connections.Load())
	assertResponsesWSAccounting(t, fixture, []int{100, 100, 100})
}

func TestResponsesWebSocketForkToDefaultStreamWhileSteeringPending(t *testing.T) {
	toolResult := []any{map[string]any{"type": "function_call_output", "call_id": "call-1", "output": "done"}}
	branches := []struct {
		streamID, responseID string
		inputTokens          int
	}{
		{"", "fork", 200},
		{"planner", "continued", 300},
	}
	fixture := newResponsesWSBillingTest(t, `tier("input", p * 2)`, func(ws *websocket.Conn, _ *http.Request) {
		assert.Equal(t, "planner", readResponsesWSTestEvent(t, ws)["stream_id"])
		sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.created", "stream_id": "planner", "response": map[string]any{"id": "parent"}})
		assert.Equal(t, "response.steer", readResponsesWSTestEvent(t, ws)["type"])
		steer := map[string]any{"id": "steer-1", "previous_response_id": "parent"}
		sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.steer.accepted", "steer": steer})
		completeResponsesWSTestRequest(t, ws, "planner", "parent", 100)
		sendResponsesWSTestEvent(t, ws, map[string]any{
			"type": "response.steer.pending", "steer": steer, "reason": "waiting_for_required_input",
			"required_input": []any{map[string]any{"type": "function_call_output", "call_id": "call-1"}},
		})
		for _, branch := range branches {
			create := readResponsesWSTestEvent(t, ws)
			assert.Equal(t, "parent", create["previous_response_id"])
			assert.Equal(t, toolResult, create["input"])
			created := map[string]any{"type": "response.created", "response": map[string]any{"id": branch.responseID, "previous_response_id": "parent"}}
			if streamID, ok := create["stream_id"]; ok {
				created["stream_id"] = streamID
			}
			sendResponsesWSTestEvent(t, ws, created)
			completeResponsesWSTestRequest(t, ws, branch.streamID, branch.responseID, branch.inputTokens)
		}
		_, _, _ = ws.ReadMessage()
	})

	client := fixture.client
	sendResponsesWSTestEvent(t, client, map[string]any{"type": "response.create", "model": "ws-billing", "stream_id": "planner", "input": "Plan"})
	require.Equal(t, "response.created", readResponsesWSTestEvent(t, client)["type"])
	sendResponsesWSTestEvent(t, client, map[string]any{"type": "response.steer", "previous_response_id": "parent", "input": "Keep it short"})
	for _, kind := range []string{"response.steer.accepted", "response.completed", "response.steer.pending"} {
		require.Equal(t, kind, readResponsesWSTestEvent(t, client)["type"])
	}
	for _, branch := range branches {
		create := map[string]any{"type": "response.create", "model": "ws-billing", "previous_response_id": "parent", "input": toolResult}
		if branch.streamID != "" {
			// The fork has finished, but the original stream still needs its tool result.
			sendResponsesWSTestEvent(t, client, map[string]any{"type": "response.create", "model": "ws-billing", "stream_id": branch.streamID, "input": "unrelated"})
			rejection := readResponsesWSTestEvent(t, client)
			require.Equal(t, "error", rejection["type"])
			assert.Equal(t, float64(http.StatusBadRequest), rejection["status"])
			assert.Equal(t, branch.streamID, rejection["stream_id"])
			create["stream_id"] = branch.streamID
		}
		sendResponsesWSTestEvent(t, client, create)
		for _, kind := range []string{"response.created", "response.completed"} {
			event := readResponsesWSTestEvent(t, client)
			require.Equal(t, kind, event["type"])
			assert.Equal(t, branch.responseID, event["response"].(map[string]any)["id"])
			if branch.streamID == "" {
				assert.NotContains(t, event, "stream_id")
			} else {
				assert.Equal(t, branch.streamID, event["stream_id"])
			}
		}
	}
	fixture.closeAndWait(t)
	assert.Equal(t, int32(1), fixture.connections.Load())
	assertResponsesWSAccounting(t, fixture, []int{100, 200, 300})
}

func TestResponsesWebSocketMultiplexRejectsUnreservedDefaultResponse(t *testing.T) {
	fixture := newResponsesWSBillingTest(t, `tier("input", p * 2)`, func(ws *websocket.Conn, _ *http.Request) {
		assert.Equal(t, "planner", readResponsesWSTestEvent(t, ws)["stream_id"])
		sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.created", "response": map[string]any{"id": "unexpected"}})
		_, _, _ = ws.ReadMessage()
	})
	sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "stream_id": "planner", "input": "Plan"})
	require.NoError(t, fixture.client.SetReadDeadline(time.Now().Add(3*time.Second)))
	_, _, err := fixture.client.ReadMessage()
	var closeErr *websocket.CloseError
	require.ErrorAs(t, err, &closeErr)
	assert.Equal(t, websocket.CloseInternalServerErr, closeErr.Code)
	assert.Equal(t, "unreserved upstream response", closeErr.Text)
}

func TestResponsesWebSocketConnectionLimits(t *testing.T) {
	fixture := newResponsesWSBillingTest(t, `tier("input", p * 2)`, func(ws *websocket.Conn, _ *http.Request) {
		active := make(map[string]bool)
		for range 16 {
			event := readResponsesWSTestEvent(t, ws)
			stream := event["stream_id"].(string)
			active[stream] = true
			sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.created", "stream_id": stream, "response": map[string]any{"id": "resp-" + stream, "status": "in_progress"}})
		}
		// A control sent after all 17 creates must reach upstream before the
		// seventeenth create, proving admission stops at 16 active responses.
		control := readResponsesWSTestEvent(t, ws)
		require.Equal(t, "response.cancel", control["type"])
		sendResponsesWSTestEvent(t, ws, map[string]any{"type": "error", "stream_id": "lane-0", "status": 400, "error": map[string]any{"type": "invalid_request_error", "code": "response_not_active", "message": "Control rejected"}})
		completeResponsesWSTestRequest(t, ws, "lane-0", "resp-lane-0", 1)
		delete(active, "lane-0")
		seventeenth := readResponsesWSTestEvent(t, ws)
		require.Equal(t, "lane-16", seventeenth["stream_id"])
		active["lane-16"] = true
		for stream := range active {
			completeResponsesWSTestRequest(t, ws, stream, "resp-"+stream, 1)
		}
		for {
			_, body, err := ws.ReadMessage()
			if err != nil {
				return
			}
			var event map[string]any
			require.NoError(t, common.Unmarshal(body, &event))
			stream, _ := event["stream_id"].(string)
			completeResponsesWSTestRequest(t, ws, stream, "resp-"+event["input"].(string), 1)
		}
	})
	for index := range 17 {
		stream := fmt.Sprintf("lane-%d", index)
		sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "stream_id": stream, "input": stream})
	}
	for range 16 {
		assert.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
	}
	sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.cancel", "event_id": "probe", "response_id": "resp-lane-0"})
	completed := 0
	for completed < 17 {
		event := readResponsesWSTestEvent(t, fixture.client)
		if event["type"] == "error" {
			assert.Equal(t, "lane-0", event["stream_id"])
		} else {
			require.Equal(t, "response.completed", event["type"])
			completed++
		}
	}
	for index := 17; index < 32; index++ {
		stream := fmt.Sprintf("lane-%d", index)
		sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "stream_id": stream, "input": stream})
		assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
	}
	sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "stream_id": "lane-32", "input": "too-many", "event_id": "limit"})
	limited := readResponsesWSTestEvent(t, fixture.client)
	assert.Equal(t, float64(400), limited["status"])
	assert.Equal(t, "lane-32", limited["stream_id"])
	assert.Equal(t, "limit", limited["event_id"])
	assert.Equal(t, "websocket_stream_limit_reached", limited["error"].(map[string]any)["code"])
	assert.Equal(t, "stream_id", limited["error"].(map[string]any)["param"])
	for _, stream := range []string{"", "lane-0"} {
		event := map[string]any{"type": "response.create", "model": "ws-billing", "input": "reuse-" + stream}
		if stream != "" {
			event["stream_id"] = stream
		}
		sendResponsesWSTestEvent(t, fixture.client, event)
		assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
	}
	for _, invalid := range []any{"", nil, 1, "bad stream", strings.Repeat("a", 257)} {
		sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "stream_id": invalid})
		event := readResponsesWSTestEvent(t, fixture.client)
		assert.Equal(t, float64(400), event["status"])
		assert.NotContains(t, event, "stream_id")
		assert.Equal(t, "invalid_stream_id", event["error"].(map[string]any)["code"])
		assert.Equal(t, "stream_id", event["error"].(map[string]any)["param"])
	}
	fixture.closeAndWait(t)
	assert.Equal(t, int32(1), fixture.connections.Load())
	quotas := make([]int, 34)
	for index := range quotas {
		quotas[index] = 1
	}
	assertResponsesWSAccounting(t, fixture, quotas)
}

func TestResponsesWebSocketRevalidatesQueuedCredentials(t *testing.T) {
	for _, expired := range []bool{false, true} {
		t.Run(fmt.Sprintf("expired=%t", expired), func(t *testing.T) {
			release := make(chan struct{})
			defer close(release)
			fixture := newResponsesWSBillingTest(t, `tier("input", p * 2)`, func(ws *websocket.Conn, _ *http.Request) {
				readResponsesWSTestEvent(t, ws)
				sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.created", "stream_id": "planner", "response": map[string]any{"id": "first", "status": "in_progress"}})
				<-release
				completeResponsesWSTestRequest(t, ws, "planner", "first", 100)
				_, _, err := ws.ReadMessage()
				assert.True(t, websocket.IsCloseError(err, websocket.ClosePolicyViolation), "queued request must never reach upstream: %v", err)
			})
			sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "stream_id": "planner", "input": "first"})
			assert.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
			sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "stream_id": "planner", "input": "queued"})
			sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "unsupported", "event_id": "queued-ack"})
			assert.Equal(t, "queued-ack", readResponsesWSTestEvent(t, fixture.client)["event_id"])
			if expired {
				require.NoError(t, model.DB.First(fixture.token, fixture.token.Id).Error)
				fixture.token.ExpiredTime = time.Now().Unix() - 1
				require.NoError(t, fixture.token.Update())
			} else {
				fixture.token.Status = common.TokenStatusDisabled
				require.NoError(t, fixture.token.SelectUpdate())
			}
			release <- struct{}{}
			assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
			rejection := readResponsesWSTestEvent(t, fixture.client)
			assert.Equal(t, float64(http.StatusUnauthorized), rejection["status"])
			assert.Equal(t, "planner", rejection["stream_id"])
			fixture.closeAndWait(t)
			assertResponsesWSAccounting(t, fixture, []int{100})
		})
	}
}

func TestResponsesWebSocketBoundsQueuedRequests(t *testing.T) {
	for _, tc := range []struct {
		name    string
		queued  int
		padding int
		close   bool
	}{
		{name: "count", queued: 128},
		{name: "bytes", queued: 1, padding: 600 << 10},
		{name: "close-while-full", queued: 128, close: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previousMax := constant.MaxRequestBodyMB
			constant.MaxRequestBodyMB = 1
			t.Cleanup(func() { constant.MaxRequestBodyMB = previousMax })
			release := make(chan struct{})
			defer close(release)
			fixture := newResponsesWSBillingTest(t, `tier("input", p * 2)`, func(ws *websocket.Conn, _ *http.Request) {
				readResponsesWSTestEvent(t, ws)
				sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.created", "response": map[string]any{"id": "first", "status": "in_progress"}})
				<-release
				if tc.close {
					_, _, _ = ws.ReadMessage()
					return
				}
				completeResponsesWSTestRequest(t, ws, "", "first", 1)
				for index := range tc.queued + 1 {
					event := readResponsesWSTestEvent(t, ws)
					assert.Equal(t, fmt.Sprintf("queued-%d", index), event["input"])
					completeResponsesWSTestRequest(t, ws, "", fmt.Sprintf("response-%d", index), 1)
				}
				_, _, _ = ws.ReadMessage()
			})
			sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "input": "first"})
			assert.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
			for index := range tc.queued {
				sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "input": fmt.Sprintf("queued-%d", index), "metadata": map[string]any{"padding": strings.Repeat("x", tc.padding)}})
			}
			sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "unsupported", "event_id": "queue-full"})
			assert.Equal(t, "queue-full", readResponsesWSTestEvent(t, fixture.client)["event_id"])
			sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "input": fmt.Sprintf("queued-%d", tc.queued), "metadata": map[string]any{"padding": strings.Repeat("x", tc.padding)}})
			sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "unsupported", "event_id": "after-backpressure"})
			if tc.close {
				require.Equal(t, 1, service.CloseActiveWebSocketsForChannel(fixture.channel.Id, service.ChannelDisabledCloseReason))
				release <- struct{}{}
				fixture.closeAndWait(t)
				assertResponsesWSAccounting(t, fixture, []int{0})
				return
			}
			release <- struct{}{}
			// Capacity is released only after the active terminal is written.
			require.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
			completed, resumed := 1, false
			for completed < tc.queued+2 || !resumed {
				event := readResponsesWSTestEvent(t, fixture.client)
				if event["type"] == "response.completed" {
					completed++
				} else {
					require.Equal(t, "after-backpressure", event["event_id"])
					resumed = true
				}
			}
			fixture.closeAndWait(t)
			quotas := make([]int, tc.queued+2)
			for index := range quotas {
				quotas[index] = 1
			}
			assertResponsesWSAccounting(t, fixture, quotas)
		})
	}
}

func TestResponsesWebSocketIsolatesLaneFailures(t *testing.T) {
	fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, func(ws *websocket.Conn, _ *http.Request) {
		for range 2 {
			readResponsesWSTestEvent(t, ws)
		}
		sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.created", "stream_id": "b", "response": map[string]any{"id": "response-b", "status": "in_progress"}})
		control := readResponsesWSTestEvent(t, ws)
		require.Equal(t, "response.cancel", control["type"])
		sendResponsesWSTestEvent(t, ws, map[string]any{"type": "error", "stream_id": "b", "response_id": "missing", "event_id": "cancel-b", "status": 400, "error": map[string]any{"type": "invalid_request_error", "code": "response_not_found", "message": "Missing response"}})
		// A request-scoped upstream 403 must not revoke the gateway session.
		sendResponsesWSTestEvent(t, ws, map[string]any{"type": "error", "stream_id": "a", "status": 403, "error": map[string]any{"type": "invalid_request_error", "code": "invalid_input", "message": "Rejected input"}})
		next := readResponsesWSTestEvent(t, ws)
		assert.Equal(t, "a", next["stream_id"])
		assert.Equal(t, "next", next["input"])
		completeResponsesWSTestRequest(t, ws, "a", "next-a", 100)
		completeResponsesWSTestRequest(t, ws, "b", "response-b", 200)
		_, _, _ = ws.ReadMessage()
	})
	updates := make(chan struct{}, 16)
	require.NoError(t, model.DB.Callback().Update().After("gorm:commit_or_rollback_transaction").Register("responses-ws-multiplex-refund", func(tx *gorm.DB) {
		if tx.Error == nil && tx.Statement.Table == "tokens" {
			select {
			case updates <- struct{}{}:
			default:
			}
		}
	}))
	for _, stream := range []string{"a", "b"} {
		sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "stream_id": stream, "input": "first", "event_id": "create-" + stream})
	}
	assert.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
	sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "stream_id": "a", "input": "next"})
	sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.cancel", "stream_id": "b", "response_id": "missing", "event_id": "cancel-b"})
	errorsByStream := make(map[string]map[string]any)
	completed := make(map[string]bool)
	for len(errorsByStream) < 2 || len(completed) < 2 {
		event := readResponsesWSTestEvent(t, fixture.client)
		stream := event["stream_id"].(string)
		if event["type"] == "error" {
			errorsByStream[stream] = event
		} else {
			require.Equal(t, "response.completed", event["type"])
			completed[stream] = true
		}
	}
	assert.Equal(t, float64(403), errorsByStream["a"]["status"])
	assert.Equal(t, "create-a", errorsByStream["a"]["event_id"])
	assert.Equal(t, "cancel-b", errorsByStream["b"]["event_id"])
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	for {
		require.NoError(t, model.DB.First(fixture.token, fixture.token.Id).Error)
		if fixture.token.RemainQuota == 1000 {
			break
		}
		select {
		case <-updates:
		case <-deadline.C:
			t.Fatal("rejected lane reservation was not refunded")
		}
	}
	fixture.closeAndWait(t)
	assertResponsesWSAccounting(t, fixture, []int{1000, 1000})
}

func TestResponsesWebSocketDefaultCreateErrorScope(t *testing.T) {
	for _, tc := range []struct {
		name, param, control string
		code                 any
		closeConnection      bool
	}{
		{name: "invalid_value", code: "invalid_value", param: "input"},
		{name: "invalid_input during interrupt", code: "invalid_input", control: "response.interrupt"},
		{name: "null code"},
		{name: "previous_response_not_found", code: "previous_response_not_found", param: "previous_response_id", control: "response.interrupt"},
		{name: "invalid_stream_id", code: "invalid_stream_id", closeConnection: true},
		{name: "websocket_stream_limit_reached", code: "websocket_stream_limit_reached", closeConnection: true},
		{name: "unmatched control target", code: "response_not_active", closeConnection: true},
		{name: "invalid interrupt parameter", code: "invalid_value", param: "mode", control: "response.interrupt", closeConnection: true},
		{name: "invalid interrupt event_id", code: "invalid_value", param: "event_id", control: "response.interrupt", closeConnection: true},
		{name: "invalid cancel event_id", code: "invalid_value", param: "event_id", control: "response.cancel", closeConnection: true},
		{name: "ambiguous interrupt error", code: "invalid_mode", control: "response.interrupt", closeConnection: true},
		{name: "websocket_connection_limit_reached", code: "websocket_connection_limit_reached", control: "response.interrupt", closeConnection: true},
		{name: "server_error", code: "server_error", closeConnection: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resumeNamed := make(chan struct{}, 1)
			defer close(resumeNamed)
			status, errorType := http.StatusBadRequest, "invalid_request_error"
			if tc.code == "server_error" {
				status, errorType = http.StatusInternalServerError, "server_error"
			}
			upstreamError := map[string]any{"type": errorType, "code": tc.code, "param": tc.param, "message": "Request rejected"}
			fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.0002))`, func(ws *websocket.Conn, _ *http.Request) {
				require.Equal(t, "named", readResponsesWSTestEvent(t, ws)["stream_id"])
				sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.created", "stream_id": "named", "response": map[string]any{"id": "named-response"}})
				create := readResponsesWSTestEvent(t, ws)
				if tc.control != "" {
					// The named cancel and default create run in separate workers.
					control := readResponsesWSTestEvent(t, ws)
					if create["type"] == tc.control {
						create, control = control, create
					}
					require.Equal(t, tc.control, control["type"])
					require.Equal(t, "control-named", control["event_id"])
				}
				require.Equal(t, "response.create", create["type"])
				require.NotContains(t, create, "stream_id")
				require.NotContains(t, create, "event_id")
				if tc.code == "previous_response_not_found" {
					require.Equal(t, "missing", create["previous_response_id"])
				}
				sendResponsesWSTestEvent(t, ws, map[string]any{"type": "error", "status": status, "error": upstreamError})
				if tc.closeConnection {
					_, _, _ = ws.ReadMessage()
					return
				}
				if _, ok := <-resumeNamed; !ok {
					return
				}
				if tc.control == "response.interrupt" {
					sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.interrupt.accepted", "response_id": "named-response"})
				}
				completeResponsesWSTestRequest(t, ws, "named", "named-response", 1)
				require.Equal(t, "retry", readResponsesWSTestEvent(t, ws)["input"])
				completeResponsesWSTestRequest(t, ws, "", "retry-response", 1)
				_, _, _ = ws.ReadMessage()
			})
			client := fixture.client
			sendResponsesWSTestEvent(t, client, map[string]any{"type": "response.create", "model": "ws-billing", "stream_id": "named", "input": "first"})
			require.Equal(t, "response.created", readResponsesWSTestEvent(t, client)["type"])
			if tc.control != "" {
				sendResponsesWSTestEvent(t, client, map[string]any{"type": tc.control, "response_id": "named-response", "event_id": "control-named"})
			}
			create := map[string]any{"type": "response.create", "model": "ws-billing", "event_id": "create-default", "input": "continue"}
			if tc.code == "previous_response_not_found" {
				create["previous_response_id"] = "missing"
			}
			sendResponsesWSTestEvent(t, client, create)
			rejection := readResponsesWSTestEvent(t, client)
			require.Equal(t, "error", rejection["type"])
			assert.Equal(t, float64(status), rejection["status"])
			assert.Equal(t, upstreamError, rejection["error"])
			assert.NotContains(t, rejection, "stream_id")
			if tc.closeConnection {
				require.NotContains(t, rejection, "event_id")
				_, _, err := client.ReadMessage()
				require.True(t, websocket.IsCloseError(err, websocket.CloseInternalServerErr), "unexpected close: %v", err)
				fixture.closeAndWait(t)
				assertResponsesWSAccounting(t, fixture, []int{100, 100})
				return
			}
			require.Equal(t, "create-default", rejection["event_id"])
			resumeNamed <- struct{}{}
			if tc.control == "response.interrupt" {
				require.Equal(t, map[string]any{"type": "response.interrupt.accepted", "response_id": "named-response"}, readResponsesWSTestEvent(t, client))
			}
			completed := readResponsesWSTestEvent(t, client)
			require.Equal(t, "response.completed", completed["type"])
			assert.Equal(t, "named", completed["stream_id"])
			sendResponsesWSTestEvent(t, client, map[string]any{"type": "response.create", "model": "ws-billing", "input": "retry"})
			completed = readResponsesWSTestEvent(t, client)
			require.Equal(t, "response.completed", completed["type"])
			assert.Equal(t, "retry-response", completed["response"].(map[string]any)["id"])
			fixture.closeAndWait(t)
			assertResponsesWSAccounting(t, fixture, []int{100, 100})
		})
	}
}

func TestResponsesWebSocketConnectionFailureSettlesAllLanes(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		ambiguous, defaultLane bool
	}{
		{name: "upstream-disconnect"},
		{name: "ambiguous-named", ambiguous: true},
		{name: "ambiguous-with-default", ambiguous: true, defaultLane: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			streams := []string{"a", "b"}
			if tc.defaultLane {
				streams[0] = ""
			}
			release := make(chan struct{})
			defer close(release)
			fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, func(ws *websocket.Conn, _ *http.Request) {
				for range 2 {
					readResponsesWSTestEvent(t, ws)
				}
				for _, stream := range streams {
					sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.created", "stream_id": stream, "response": map[string]any{"id": "response-" + stream, "status": "in_progress"}})
					sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.output_text.delta", "stream_id": stream, "delta": "delivered output"})
				}
				<-release
				if tc.ambiguous {
					sendResponsesWSTestEvent(t, ws, map[string]any{"type": "error", "status": 500, "error": map[string]any{"type": "server_error", "message": "Unattributed failure"}})
					_, _, _ = ws.ReadMessage()
				}
			})
			for _, stream := range streams {
				event := map[string]any{"type": "response.create", "model": "ws-billing", "input": "first"}
				if stream != "" {
					event["stream_id"] = stream
				}
				sendResponsesWSTestEvent(t, fixture.client, event)
			}
			for range 4 {
				require.NotEqual(t, "error", readResponsesWSTestEvent(t, fixture.client)["type"])
			}
			for _, stream := range streams {
				event := map[string]any{"type": "response.create", "model": "ws-billing", "input": "queued"}
				if stream != "" {
					event["stream_id"] = stream
				}
				sendResponsesWSTestEvent(t, fixture.client, event)
			}
			sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "unsupported", "event_id": "queued"})
			assert.Equal(t, "queued", readResponsesWSTestEvent(t, fixture.client)["event_id"])
			release <- struct{}{}
			if tc.ambiguous {
				assert.Equal(t, "error", readResponsesWSTestEvent(t, fixture.client)["type"])
			}
			_, _, err := fixture.client.ReadMessage()
			assert.True(t, websocket.IsCloseError(err, websocket.CloseInternalServerErr), "unexpected connection result: %v", err)
			fixture.closeAndWait(t)
			assertResponsesWSAccounting(t, fixture, []int{1000, 1000})
		})
	}
}

func TestResponsesWebSocketQueuedRequestWaitsForRefund(t *testing.T) {
	received := make(chan struct{}, 1)
	reject := make(chan struct{})
	defer close(reject)
	fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.006))`, func(ws *websocket.Conn, _ *http.Request) {
		readResponsesWSTestEvent(t, ws)
		received <- struct{}{}
		<-reject
		sendResponsesWSTestEvent(t, ws, map[string]any{"type": "error", "stream_id": "planner", "status": 400, "error": map[string]any{"type": "invalid_request_error", "message": "Rejected input"}})
		next := readResponsesWSTestEvent(t, ws)
		assert.Equal(t, "next", next["input"])
		completeResponsesWSTestRequest(t, ws, "planner", "next", 1)
		_, _, _ = ws.ReadMessage()
	})
	sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "stream_id": "planner", "input": "rejected"})
	select {
	case <-received:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream did not receive the reserved request")
	}
	require.NoError(t, model.DB.First(fixture.token, fixture.token.Id).Error)
	require.Zero(t, fixture.token.RemainQuota, "the first request reserves the entire token quota")
	sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "stream_id": "planner", "input": "next"})
	sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "unsupported", "event_id": "queued"})
	assert.Equal(t, "queued", readResponsesWSTestEvent(t, fixture.client)["event_id"])
	reject <- struct{}{}
	errorEvent := readResponsesWSTestEvent(t, fixture.client)
	assert.Equal(t, float64(400), errorEvent["status"])
	assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
	fixture.closeAndWait(t)
	assertResponsesWSAccounting(t, fixture, []int{3000})
}

func TestResponsesWebSocketInterruptLifecycle(t *testing.T) {
	const interrupt = `{"type":"response.interrupt","response_id":"first","mode":"discard_partial_items","vendor":{"integer":9007199254740993,"zero":0.0,"enabled":false}}`
	for _, tc := range []struct {
		name, lane, expression, errorEventID       string
		terminalFirst, late, nextBeforeAck, reject bool
		quotas                                     []int
	}{
		{name: "acknowledgement first", expression: `tier("request", fixed(0.0002))`, quotas: []int{100, 100}},
		{name: "terminal first", lane: "planner", terminalFirst: true, expression: `tier("input", p * 2)`, quotas: []int{100, 200}},
		{name: "next response before acknowledgement", lane: "planner", terminalFirst: true, nextBeforeAck: true, expression: `tier("input", p * 2)`, quotas: []int{100, 200}},
		{name: "interrupt after terminal", late: true, expression: `tier("input", p * 2)`, quotas: []int{100, 200}},
		{name: "late interrupt and acknowledgement", lane: "planner", late: true, nextBeforeAck: true, expression: `tier("input", p * 2)`, quotas: []int{100, 200}},
		{name: "generic rejection after completion", late: true, reject: true, expression: `tier("input", p * 2)`, quotas: []int{100, 200}},
		{name: "generic rejection after interrupted terminal", terminalFirst: true, reject: true, expression: `tier("input", p * 2)`, quotas: []int{100, 200}},
		{name: "generic rejection during next response", lane: "planner", late: true, nextBeforeAck: true, reject: true, expression: `tier("input", p * 2)`, quotas: []int{100, 200}},
		{name: "generic rejection with upstream event id", late: true, reject: true, errorEventID: "upstream-error", expression: `tier("input", p * 2)`, quotas: []int{100, 200}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nextSeen := make(chan struct{})
			releaseNext := sync.OnceFunc(func() { close(nextSeen) })
			defer releaseNext()
			created := map[string]any{"type": "response.created", "response": map[string]any{"id": "first", "status": "in_progress"}}
			delta := map[string]any{"type": "response.output_text.delta", "response_id": "first", "delta": "partial output"}
			status := "incomplete"
			if tc.late {
				status = "completed"
			}
			response := map[string]any{
				"id": "first", "status": status,
				"usage": map[string]any{"input_tokens": 100, "output_tokens": 10, "total_tokens": 110},
			}
			if !tc.late {
				response["incomplete_details"] = map[string]any{"reason": "interrupted"}
			}
			terminal := map[string]any{"type": "response." + status, "response": response}
			ack := map[string]any{"type": "response.interrupt.accepted", "response_id": "first", "vendor": "preserved"}
			if tc.reject {
				ack = map[string]any{"type": "error", "response_id": "first", "status": float64(http.StatusBadRequest), "error": map[string]any{"type": "invalid_request_error", "code": "invalid_mode", "message": "Unsupported interruption mode"}, "vendor": "preserved"}
				if tc.errorEventID != "" {
					ack["event_id"] = tc.errorEventID
				}
			}
			nextCreated := map[string]any{"type": "response.created", "response": map[string]any{"id": "second", "status": "in_progress"}}
			initial := map[string]any{"type": "response.create", "model": "ws-billing", "input": "first"}
			next := map[string]any{"type": "response.create", "model": "ws-billing", "input": "next", "previous_response_id": "first"}
			if tc.lane != "" {
				for _, event := range []map[string]any{created, delta, terminal, nextCreated, initial, next} {
					event["stream_id"] = tc.lane
				}
			}
			fixture := newResponsesWSBillingTest(t, tc.expression, func(ws *websocket.Conn, _ *http.Request) {
				require.Equal(t, "response.create", readResponsesWSTestEvent(t, ws)["type"])
				sendResponsesWSTestEvent(t, ws, created)
				sendResponsesWSTestEvent(t, ws, delta)
				if tc.late {
					sendResponsesWSTestEvent(t, ws, terminal)
				}
				_, body, err := ws.ReadMessage()
				require.NoError(t, err)
				assert.Equal(t, interrupt, string(body), "interrupt payload must be forwarded byte for byte")
				if !tc.late && !tc.terminalFirst {
					sendResponsesWSTestEvent(t, ws, ack)
				}
				if !tc.late {
					sendResponsesWSTestEvent(t, ws, terminal)
				}
				if !tc.nextBeforeAck && (tc.late || tc.terminalFirst) {
					sendResponsesWSTestEvent(t, ws, ack)
				}
				continuation := readResponsesWSTestEvent(t, ws)
				assert.Equal(t, "response.create", continuation["type"])
				assert.Equal(t, "first", continuation["previous_response_id"])
				sendResponsesWSTestEvent(t, ws, nextCreated)
				if tc.nextBeforeAck {
					<-nextSeen
					sendResponsesWSTestEvent(t, ws, ack)
				}
				if tc.reject {
					_, retry, err := ws.ReadMessage()
					require.NoError(t, err)
					assert.Equal(t, interrupt, string(retry), "a rejected interrupt must be retryable")
					sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.interrupt.accepted", "response_id": "first"})
				}
				// A repeated terminal must still be suppressed after the control reply.
				sendResponsesWSTestEvent(t, ws, terminal)
				completeResponsesWSTestRequest(t, ws, tc.lane, "second", 200)
				_, _, _ = ws.ReadMessage()
			})
			sendResponsesWSTestEvent(t, fixture.client, initial)
			assert.Equal(t, created, readResponsesWSTestEvent(t, fixture.client))
			assert.Equal(t, delta, readResponsesWSTestEvent(t, fixture.client))
			if tc.late {
				assert.Equal(t, terminal["type"], readResponsesWSTestEvent(t, fixture.client)["type"])
			}
			require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(interrupt)))
			if !tc.late && !tc.terminalFirst {
				assert.Equal(t, ack, readResponsesWSTestEvent(t, fixture.client))
			}
			if !tc.late {
				assert.Equal(t, terminal["type"], readResponsesWSTestEvent(t, fixture.client)["type"])
			}
			if !tc.nextBeforeAck && (tc.late || tc.terminalFirst) {
				assert.Equal(t, ack, readResponsesWSTestEvent(t, fixture.client))
			}
			sendResponsesWSTestEvent(t, fixture.client, next)
			assert.Equal(t, nextCreated, readResponsesWSTestEvent(t, fixture.client))
			releaseNext()
			if tc.nextBeforeAck {
				assert.Equal(t, ack, readResponsesWSTestEvent(t, fixture.client))
			}
			if tc.reject {
				require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(interrupt)))
				assert.Equal(t, "response.interrupt.accepted", readResponsesWSTestEvent(t, fixture.client)["type"])
			}
			assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
			fixture.closeAndWait(t)
			assert.Equal(t, int32(1), fixture.connections.Load())
			assertResponsesWSAccounting(t, fixture, tc.quotas)
			var log model.Log
			require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Order("id").First(&log).Error)
			assert.Equal(t, 100, log.PromptTokens)
			assert.Equal(t, 10, log.CompletionTokens)
			if !tc.late {
				var other map[string]any
				require.NoError(t, common.UnmarshalJsonStr(log.Other, &other))
				assert.Equal(t, "interrupted", other["stream_status"].(map[string]any)["incomplete_reason"])
			}
			wantSamples := int64(1)
			if tc.late {
				wantSamples = 2
			}
			requests, successes := waitPerfCounters(t, wantSamples)
			assert.Equal(t, wantSamples, requests)
			assert.Equal(t, wantSamples, successes)
		})
	}
}

func TestResponsesWebSocketInterruptDuringSettlement(t *testing.T) {
	for _, tc := range []struct {
		name, replyType string
		cancelFirst     bool
	}{
		{name: "accepted", replyType: "response.interrupt.accepted"},
		{name: "accepted after cancel", replyType: "response.interrupt.accepted", cancelFirst: true},
		{name: "failed", replyType: "response.interrupt.failed"},
		{name: "failed after cancel", replyType: "response.interrupt.failed", cancelFirst: true},
		{name: "generic rejection", replyType: "error"},
		{name: "generic rejection after cancel", replyType: "error", cancelFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			finish := make(chan struct{})
			releaseFinish := sync.OnceFunc(func() { close(finish) })
			defer releaseFinish()
			settling := make(chan struct{})
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			reply := `{"type":"` + tc.replyType + `","response_id":"first","vendor":{"integer":9007199254740993,"zero":0.0,"enabled":false}}`
			if tc.replyType != "response.interrupt.accepted" {
				reply = strings.TrimSuffix(reply, "}") + `,"status":400,"error":{"type":"invalid_request_error","code":"invalid_mode","message":"Unsupported interruption mode"}}`
			}
			delta := map[string]any{"type": "response.output_text.delta", "stream_id": "other", "response_id": "second", "delta": "other stream continues"}
			fixture := newResponsesWSBillingTest(t, `tier("input", p * 2)`, func(ws *websocket.Conn, _ *http.Request) {
				readResponsesWSTestEvent(t, ws)
				sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.created", "response": map[string]any{"id": "first", "status": "in_progress"}})
				assert.Equal(t, "other", readResponsesWSTestEvent(t, ws)["stream_id"])
				sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.created", "stream_id": "other", "response": map[string]any{"id": "second", "status": "in_progress"}})
				if tc.cancelFirst {
					assert.Equal(t, "response.cancel", readResponsesWSTestEvent(t, ws)["type"])
				}
				<-finish
				completeResponsesWSTestRequest(t, ws, "", "first", 100)
				control := readResponsesWSTestEvent(t, ws)
				assert.Equal(t, "response.interrupt", control["type"])
				assert.Equal(t, "first", control["response_id"])
				require.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(reply)))
				sendResponsesWSTestEvent(t, ws, delta)
				<-release
				completeResponsesWSTestRequest(t, ws, "other", "second", 100)
				_, _, _ = ws.ReadMessage()
			})
			var block atomic.Bool
			require.NoError(t, model.DB.Callback().Update().Before("gorm:update").Register("responses-ws-interrupt-settlement", func(tx *gorm.DB) {
				if tx.Statement.Table == "tokens" && block.CompareAndSwap(true, false) {
					close(settling)
					<-release
				}
			}))
			sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "input": "first"})
			assert.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
			sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "stream_id": "other", "model": "ws-billing", "input": "second"})
			assert.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
			if tc.cancelFirst {
				sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.cancel", "response_id": "first"})
			}
			block.Store(true)
			releaseFinish()
			select {
			case <-settling:
			case <-time.After(3 * time.Second):
				t.Fatal("response did not enter settlement")
			}
			sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.interrupt", "response_id": "first", "mode": "discard_partial_items"})
			assert.Equal(t, delta, readResponsesWSTestEvent(t, fixture.client), "another stream must advance before settlement is released")
			unblock()
			completed := make(map[string]bool)
			replies := 0
			for range 3 {
				_, body, err := fixture.client.ReadMessage()
				require.NoError(t, err)
				if string(body) == reply {
					assert.True(t, completed["first"], "the terminal must precede the unchanged interrupt reply")
					replies++
					continue
				}
				var event map[string]any
				require.NoError(t, common.Unmarshal(body, &event))
				require.Equal(t, "response.completed", event["type"])
				id := event["response"].(map[string]any)["id"].(string)
				assert.False(t, completed[id], "each terminal must be delivered once")
				completed[id] = true
			}
			assert.Equal(t, map[string]bool{"first": true, "second": true}, completed)
			assert.Equal(t, 1, replies)
			fixture.closeAndWait(t)
			assertResponsesWSAccounting(t, fixture, []int{100, 100})
		})
	}
}

func TestResponsesWebSocketInterruptBufferedReplies(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		replyCount, replyBytes     int
		overflow                   bool
		clientClose, upstreamClose bool
	}{
		{name: "count limit across lanes", replyCount: 128},
		{name: "count overflow across lanes", replyCount: 128, overflow: true},
		{name: "byte limit across lanes", replyCount: 2, replyBytes: 1 << 19},
		{name: "byte overflow across lanes", replyCount: 2, replyBytes: 1 << 19, overflow: true},
		{name: "client disconnect", replyCount: 4, clientClose: true},
		{name: "upstream close after replies", replyCount: 4, upstreamClose: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previousLimit := constant.MaxRequestBodyMB
			constant.MaxRequestBodyMB = 1
			t.Cleanup(func() { constant.MaxRequestBodyMB = previousLimit })
			finish, release, proceed := make(chan struct{}), make(chan struct{}), make(chan struct{})
			releaseFinish := sync.OnceFunc(func() { close(finish) })
			unblock := sync.OnceFunc(func() { close(release) })
			advance := sync.OnceFunc(func() { close(proceed) })
			defer releaseFinish()
			defer unblock()
			defer advance()
			settling := make(chan struct{})
			replies := make([]string, tc.replyCount)
			expected := make(map[string][]string)
			for i := range replies {
				id := "first"
				if i%2 != 0 {
					id = "second"
				}
				reply := fmt.Sprintf(`{"type":"response.interrupt.accepted","response_id":%q,"sequence":%d,"padding":""}`, id, i)
				if tc.replyBytes > 0 {
					reply = strings.TrimSuffix(reply, `"}`) + strings.Repeat("x", tc.replyBytes-len(reply)) + `"}`
				}
				replies[i] = reply
				expected[id] = append(expected[id], reply)
			}
			probeReply := map[string]any{"type": "response.interrupt.accepted", "response_id": "probe"}
			fixture := newResponsesWSBillingTest(t, `tier("input", p * 2)`, func(ws *websocket.Conn, _ *http.Request) {
				readResponsesWSTestEvent(t, ws)
				completeResponsesWSTestRequest(t, ws, "", "probe", 100)
				for _, id := range []string{"first", "second"} {
					create := readResponsesWSTestEvent(t, ws)
					sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.created", "stream_id": create["stream_id"], "response": map[string]any{"id": id, "status": "in_progress"}})
				}
				<-finish
				completeResponsesWSTestRequest(t, ws, "first", "first", 100)
				select {
				case <-settling:
				case <-release:
					return
				}
				// Both terminals are routed while the first settlement holds the
				// fixture's only database connection, so both queues remain full.
				completeResponsesWSTestRequest(t, ws, "second", "second", 100)
				for _, id := range []string{"first", "second", "probe"} {
					control := readResponsesWSTestEvent(t, ws)
					assert.Equal(t, "response.interrupt", control["type"])
					assert.Equal(t, id, control["response_id"])
				}
				for _, reply := range replies {
					require.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(reply)))
				}
				// A completed response has no worker to wait for. Its reply proves
				// all preceding replies were queued without blocking the reader.
				sendResponsesWSTestEvent(t, ws, probeReply)
				<-proceed
				if tc.overflow {
					sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.interrupt.accepted", "response_id": "first"})
				}
				if tc.upstreamClose {
					require.NoError(t, ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second)))
				}
				_, _, _ = ws.ReadMessage()
			})
			var block atomic.Bool
			require.NoError(t, model.DB.Callback().Update().Before("gorm:update").Register("responses-ws-buffered-interrupt-settlement", func(tx *gorm.DB) {
				if tx.Statement.Table == "tokens" && block.CompareAndSwap(true, false) {
					close(settling)
					<-release
				}
			}))
			sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "input": "probe"})
			assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
			for _, id := range []string{"first", "second"} {
				sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "stream_id": id, "model": "ws-billing", "input": id})
				assert.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
			}
			block.Store(true)
			releaseFinish()
			select {
			case <-settling:
			case <-time.After(3 * time.Second):
				t.Fatal("response did not enter settlement")
			}
			for _, id := range []string{"first", "second", "probe"} {
				sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.interrupt", "response_id": id})
			}
			require.Equal(t, probeReply, readResponsesWSTestEvent(t, fixture.client))
			advance()
			if tc.clientClose {
				require.NoError(t, fixture.client.Close())
			}
			if tc.clientClose || tc.upstreamClose {
				select {
				case <-fixture.upstreamDone:
				case <-time.After(3 * time.Second):
					t.Fatal("upstream connection did not close while settlement was pending")
				}
			}
			if tc.overflow {
				_, _, err := fixture.client.ReadMessage()
				require.True(t, websocket.IsCloseError(err, websocket.CloseInternalServerErr), "overflow must close without waiting for settlement: %v", err)
			}
			unblock()
			if !tc.clientClose && !tc.overflow {
				completed := make(map[string]bool)
				for range tc.replyCount + 2 {
					require.NoError(t, fixture.client.SetReadDeadline(time.Now().Add(3*time.Second)))
					_, body, err := fixture.client.ReadMessage()
					require.NoError(t, err)
					var event map[string]any
					require.NoError(t, common.Unmarshal(body, &event))
					if event["type"] == "response.completed" {
						id := event["response"].(map[string]any)["id"].(string)
						assert.False(t, completed[id], "each terminal must be delivered once")
						completed[id] = true
						continue
					}
					id, _ := event["response_id"].(string)
					assert.True(t, completed[id], "a reply must follow its own terminal")
					require.NotEmpty(t, expected[id])
					assert.Equal(t, expected[id][0], string(body), "replies must retain their bytes and lane order")
					expected[id] = expected[id][1:]
				}
				assert.Equal(t, map[string]bool{"first": true, "second": true}, completed)
				assert.Empty(t, expected["first"])
				assert.Empty(t, expected["second"])
				if tc.upstreamClose {
					_, _, err := fixture.client.ReadMessage()
					assert.True(t, websocket.IsCloseError(err, websocket.CloseNormalClosure), "upstream close must follow both lanes' replies: %v", err)
				}
			}
			fixture.closeAndWait(t)
			assertResponsesWSAccounting(t, fixture, []int{100, 100, 100})
		})
	}
}

func TestResponsesWebSocketInterruptAdmissionAndIsolation(t *testing.T) {
	const lateError = `{"type":"error","response_id":"a","status":400,"error":{"type":"invalid_request_error","code":"invalid_mode","message":"Unsupported interruption mode"},"vendor":{"integer":9007199254740993,"zero":0.0,"enabled":false}}`
	proceed := make(chan struct{})
	defer close(proceed)
	fixture := newResponsesWSBillingTest(t, `tier("input", p * 2)`, func(ws *websocket.Conn, _ *http.Request) {
		for range 2 {
			create := readResponsesWSTestEvent(t, ws)
			lane := create["stream_id"].(string)
			sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.created", "stream_id": lane, "response": map[string]any{"id": lane, "status": "in_progress"}})
		}
		first := readResponsesWSTestEvent(t, ws)
		assert.Equal(t, "response.interrupt", first["type"])
		assert.Equal(t, "a", first["response_id"])
		// Neither the wrong response nor the wrong lane acknowledges a's control.
		sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.interrupt.accepted", "response_id": "b"})
		sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.interrupt.accepted", "response_id": "a", "stream_id": "b"})
		<-proceed
		sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.interrupt.failed", "response_id": "a", "error": map[string]any{"type": "invalid_request_error", "code": "invalid_mode", "message": "Unsupported interruption mode"}})
		second := readResponsesWSTestEvent(t, ws)
		assert.Equal(t, "retry-a", second["event_id"])
		// An explicitly correlated generic rejection is also a control failure.
		sendResponsesWSTestEvent(t, ws, map[string]any{"type": "error", "event_id": "retry-a", "response_id": "a", "status": 400, "error": map[string]any{"type": "invalid_request_error", "code": "unsupported_event", "message": "Unsupported event"}})
		cancel := readResponsesWSTestEvent(t, ws)
		assert.Equal(t, "response.cancel", cancel["type"])
		sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.output_text.delta", "stream_id": "b", "response_id": "b", "delta": "still running"})
		<-proceed
		sendResponsesWSTestEvent(t, ws, map[string]any{"type": "error", "event_id": "cancel-a", "response_id": "a", "status": 400, "error": map[string]any{"type": "invalid_request_error", "code": "response_not_active", "message": "Cancel rejected"}})
		completeResponsesWSTestRequest(t, ws, "a", "a", 100)
		// A late interrupt still belongs to a, although b is now the only active lane.
		late := readResponsesWSTestEvent(t, ws)
		assert.Equal(t, "response.interrupt", late["type"])
		assert.Equal(t, "a", late["response_id"])
		assert.Equal(t, "late-a", late["event_id"])
		for _, unrelated := range []map[string]any{
			{"type": "error", "response_id": "missing", "event_id": "late-a"},
			{"type": "error", "response_id": "a", "stream_id": "b", "event_id": "late-a"},
			{"type": "error", "response_id": "a", "event_id": "another-control"},
		} {
			unrelated["status"] = http.StatusBadRequest
			unrelated["error"] = map[string]any{"type": "invalid_request_error", "code": "invalid_mode", "message": "Unrelated control error"}
			sendResponsesWSTestEvent(t, ws, unrelated)
		}
		// This delta proves all preceding errors have passed through the reader.
		sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.output_text.delta", "stream_id": "b", "response_id": "b", "delta": "still running after unrelated errors"})
		<-proceed
		require.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(lateError)))
		retry := readResponsesWSTestEvent(t, ws)
		assert.Equal(t, "response.interrupt", retry["type"])
		assert.Equal(t, "a", retry["response_id"])
		sendResponsesWSTestEvent(t, ws, map[string]any{"type": "error", "response_id": "a", "status": 400, "error": map[string]any{"type": "invalid_request_error", "code": "response_already_completed", "message": "Already completed"}})
		completeResponsesWSTestRequest(t, ws, "b", "b", 200)
		_, _, _ = ws.ReadMessage()
	})
	for _, lane := range []string{"a", "b"} {
		sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "stream_id": lane, "input": "first"})
		require.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
	}
	for _, control := range []map[string]any{
		{"type": "response.interrupt"},
		{"type": "response.interrupt", "response_id": nil},
		{"type": "response.interrupt", "response_id": 123},
		{"type": "response.interrupt", "response_id": "  "},
		{"type": "response.interrupt", "response_id": "missing"},
		{"type": "response.interrupt", "response_id": "a", "stream_id": "b"},
	} {
		control["event_id"] = "invalid"
		sendResponsesWSTestEvent(t, fixture.client, control)
		rejected := readResponsesWSTestEvent(t, fixture.client)
		assert.Equal(t, "error", rejected["type"])
		assert.Equal(t, float64(400), rejected["status"])
		assert.Equal(t, "invalid", rejected["event_id"])
		if id, ok := control["response_id"].(string); ok {
			assert.Equal(t, id, rejected["response_id"])
		}
	}
	sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.interrupt", "response_id": "a", "mode": "discard_partial_items"})
	for range 2 {
		assert.Equal(t, "response.interrupt.accepted", readResponsesWSTestEvent(t, fixture.client)["type"])
	}
	for _, kind := range []string{"response.interrupt", "response.cancel"} {
		sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": kind, "response_id": "a", "event_id": "pending"})
		rejected := readResponsesWSTestEvent(t, fixture.client)
		assert.Equal(t, "pending", rejected["event_id"])
		assert.Equal(t, float64(400), rejected["status"])
	}
	proceed <- struct{}{}
	assert.Equal(t, "response.interrupt.failed", readResponsesWSTestEvent(t, fixture.client)["type"])
	sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.interrupt", "response_id": "a", "event_id": "retry-a"})
	assert.Equal(t, "retry-a", readResponsesWSTestEvent(t, fixture.client)["event_id"])
	sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.cancel", "response_id": "a", "event_id": "cancel-a"})
	assert.Equal(t, "response.output_text.delta", readResponsesWSTestEvent(t, fixture.client)["type"])
	sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.interrupt", "response_id": "a", "event_id": "cancel-pending"})
	assert.Equal(t, "cancel-pending", readResponsesWSTestEvent(t, fixture.client)["event_id"])
	proceed <- struct{}{}
	assert.Equal(t, "cancel-a", readResponsesWSTestEvent(t, fixture.client)["event_id"])
	assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
	sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.interrupt", "response_id": "a", "event_id": "late-a", "mode": "discard_partial_items"})
	assert.Equal(t, "missing", readResponsesWSTestEvent(t, fixture.client)["response_id"])
	assert.Equal(t, "response.output_text.delta", readResponsesWSTestEvent(t, fixture.client)["type"])
	sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.interrupt", "response_id": "a", "event_id": "late-pending"})
	stillPending := readResponsesWSTestEvent(t, fixture.client)
	assert.Equal(t, "late-pending", stillPending["event_id"])
	assert.Equal(t, float64(http.StatusBadRequest), stillPending["status"])
	proceed <- struct{}{}
	_, body, err := fixture.client.ReadMessage()
	require.NoError(t, err)
	assert.Equal(t, lateError, string(body), "the rejection must be forwarded byte for byte")
	sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.interrupt", "response_id": "a", "mode": "discard_partial_items"})
	retried := readResponsesWSTestEvent(t, fixture.client)
	assert.Equal(t, "a", retried["response_id"])
	assert.Equal(t, "response_already_completed", retried["error"].(map[string]any)["code"])
	assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
	fixture.closeAndWait(t)
	assertResponsesWSAccounting(t, fixture, []int{100, 200})
}

func TestResponsesWebSocketInterruptPendingLimit(t *testing.T) {
	for _, reject := range []bool{false, true} {
		t.Run(fmt.Sprintf("reject=%t", reject), func(t *testing.T) {
			reply := map[string]any{"type": "response.interrupt.accepted", "response_id": "response-0"}
			if reject {
				reply = map[string]any{"type": "error", "response_id": "response-0", "status": float64(http.StatusBadRequest), "error": map[string]any{"type": "invalid_request_error", "code": "invalid_mode", "message": "Unsupported interruption mode"}}
			}
			reply["sequence_number"] = float64(0)
			wantReply := maps.Clone(reply)
			wantReply["sequence_number"] = float64(2)
			acknowledge := make(chan struct{})
			defer close(acknowledge)
			fixture := newResponsesWSBillingTest(t, `tier("input", p * 2)`, func(ws *websocket.Conn, _ *http.Request) {
				for i := range 129 {
					readResponsesWSTestEvent(t, ws)
					id := fmt.Sprintf("response-%d", i)
					completeResponsesWSTestRequest(t, ws, "", id, 1)
					if i < 128 {
						control := readResponsesWSTestEvent(t, ws)
						assert.Equal(t, "response.interrupt", control["type"])
						assert.Equal(t, id, control["response_id"])
					}
				}
				<-acknowledge
				// Only the pending interrupt still holds the first response's sequence.
				sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.steer.pending", "sequence_number": 0,
					"steer": map[string]any{"previous_response_id": "response-0"}})
				sendResponsesWSTestEvent(t, ws, reply)
				control := readResponsesWSTestEvent(t, ws)
				assert.Equal(t, "response-128", control["response_id"])
				sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.interrupt.accepted", "response_id": "response-128"})
				_, _, _ = ws.ReadMessage()
			})
			for i := range 129 {
				sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "input": "next"})
				assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
				if i == 0 {
					sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.steer", "previous_response_id": "response-0", "input": "Update"})
					local := readResponsesWSTestEvent(t, fixture.client)
					require.Equal(t, "response.steer.failed", local["type"])
					assert.Equal(t, float64(0), local["sequence_number"])
				}
				sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.interrupt", "response_id": fmt.Sprintf("response-%d", i)})
			}
			limited := readResponsesWSTestEvent(t, fixture.client)
			assert.Equal(t, float64(429), limited["status"])
			assert.Equal(t, "response-128", limited["response_id"])
			acknowledge <- struct{}{}
			pending := readResponsesWSTestEvent(t, fixture.client)
			require.Equal(t, "response.steer.pending", pending["type"])
			assert.Equal(t, float64(1), pending["sequence_number"])
			assert.Equal(t, wantReply, readResponsesWSTestEvent(t, fixture.client))
			sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.interrupt", "response_id": "response-128"})
			assert.Equal(t, "response.interrupt.accepted", readResponsesWSTestEvent(t, fixture.client)["type"])
			fixture.closeAndWait(t)
			quotas := make([]int, 129)
			for i := range quotas {
				quotas[i] = 1
			}
			assertResponsesWSAccounting(t, fixture, quotas)
		})
	}
}

func TestResponsesWebSocketInterruptDoesNotConsumeGenerationError(t *testing.T) {
	const failure = `{"type":"error","response_id":"first","status":500,"error":{"type":"server_error","code":"server_error","message":"Generation failed"}}`
	fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.0002))`, func(ws *websocket.Conn, _ *http.Request) {
		readResponsesWSTestEvent(t, ws)
		sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.created", "response": map[string]any{"id": "first", "status": "in_progress"}})
		control := readResponsesWSTestEvent(t, ws)
		assert.Equal(t, "response.interrupt", control["type"])
		assert.Equal(t, "first", control["response_id"])
		require.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(failure)))
		// A generation failure must finish the worker so the queued request runs.
		next := readResponsesWSTestEvent(t, ws)
		assert.Equal(t, "response.create", next["type"])
		assert.Equal(t, "next", next["input"])
		sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.interrupt.accepted", "response_id": "first"})
		completeResponsesWSTestRequest(t, ws, "", "second", 100)
		_, _, _ = ws.ReadMessage()
	})
	sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "input": "first"})
	assert.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
	sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.interrupt", "response_id": "first"})
	_, body, err := fixture.client.ReadMessage()
	require.NoError(t, err)
	assert.Equal(t, failure, string(body))
	sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "model": "ws-billing", "input": "next"})
	assert.Equal(t, "response.interrupt.accepted", readResponsesWSTestEvent(t, fixture.client)["type"])
	assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
	fixture.closeAndWait(t)
	assertResponsesWSAccounting(t, fixture, []int{100, 100})
}

func TestResponsesWebSocketInterruptLateErrorAttribution(t *testing.T) {
	for _, tc := range []struct {
		name, firstLane, nextLane, errorFields, interruptEvent string
		cancel, generationFailure, closeConnection             bool
	}{
		{name: "stream only", firstLane: "planner", nextLane: "planner", errorFields: `,"stream_id":"planner"`, closeConnection: true},
		{name: "server event only", errorFields: `,"event_id":"upstream-error"`, closeConnection: true},
		{name: "stream and server event", firstLane: "planner", nextLane: "planner", errorFields: `,"stream_id":"planner","event_id":"upstream-error"`, closeConnection: true},
		{name: "current response failure", firstLane: "planner", nextLane: "planner", errorFields: `,"response_id":"second","event_id":"upstream-error"`, generationFailure: true},
		{name: "current cancel event", firstLane: "planner", nextLane: "planner", errorFields: `,"event_id":"cancel-second"`, cancel: true},
		{name: "other lane failure", firstLane: "planner", nextLane: "research", errorFields: `,"stream_id":"research","event_id":"upstream-error"`, generationFailure: true},
		{name: "interrupt event", firstLane: "planner", nextLane: "planner", errorFields: `,"event_id":"interrupt-first"`, interruptEvent: "interrupt-first"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nextSeen := make(chan struct{})
			releaseNext := sync.OnceFunc(func() { close(nextSeen) })
			defer releaseNext()
			payload := `{"type":"error"` + tc.errorFields + `,"status":400,"error":{"type":"invalid_request_error","code":"invalid_mode","message":"Unsupported interruption mode"},"vendor":{"integer":9007199254740993,"zero":0.0,"enabled":false}}`
			if tc.generationFailure {
				payload = `{"type":"error"` + tc.errorFields + `,"status":500,"error":{"type":"server_error","code":"server_error","message":"Generation failed"}}`
			}
			initial := map[string]any{"type": "response.create", "model": "ws-billing", "input": "first"}
			next := map[string]any{"type": "response.create", "model": "ws-billing", "input": "second"}
			created := map[string]any{"type": "response.created", "response": map[string]any{"id": "second", "status": "in_progress"}}
			delta := map[string]any{"type": "response.output_text.delta", "response_id": "second", "delta": "still running"}
			if tc.firstLane != "" {
				initial["stream_id"] = tc.firstLane
			}
			if tc.nextLane != "" {
				for _, event := range []map[string]any{next, created, delta} {
					event["stream_id"] = tc.nextLane
				}
			}
			interrupt := map[string]any{"type": "response.interrupt", "response_id": "first", "mode": "discard_partial_items"}
			if tc.interruptEvent != "" {
				interrupt["event_id"] = tc.interruptEvent
			}
			fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.0002))`, func(ws *websocket.Conn, _ *http.Request) {
				require.Equal(t, "response.create", readResponsesWSTestEvent(t, ws)["type"])
				completeResponsesWSTestRequest(t, ws, tc.firstLane, "first", 100)
				assert.Equal(t, interrupt, readResponsesWSTestEvent(t, ws))
				require.Equal(t, "second", readResponsesWSTestEvent(t, ws)["input"])
				sendResponsesWSTestEvent(t, ws, created)
				<-nextSeen
				if tc.cancel {
					control := readResponsesWSTestEvent(t, ws)
					assert.Equal(t, "response.cancel", control["type"])
					assert.Equal(t, "cancel-second", control["event_id"])
				}
				require.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(payload)))
				if tc.closeConnection {
					_, _, err := ws.ReadMessage()
					assert.True(t, websocket.IsCloseError(err, websocket.CloseInternalServerErr), "ambiguous error must close upstream: %v", err)
					return
				}
				if tc.generationFailure {
					// A real failure must release B's worker and keep the socket reusable.
					require.Equal(t, "third", readResponsesWSTestEvent(t, ws)["input"])
					completeResponsesWSTestRequest(t, ws, tc.nextLane, "third", 100)
				} else {
					sendResponsesWSTestEvent(t, ws, delta)
					completeResponsesWSTestRequest(t, ws, tc.nextLane, "second", 200)
				}
				_, _, _ = ws.ReadMessage()
			})
			sendResponsesWSTestEvent(t, fixture.client, initial)
			assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
			sendResponsesWSTestEvent(t, fixture.client, interrupt)
			sendResponsesWSTestEvent(t, fixture.client, next)
			assert.Equal(t, created, readResponsesWSTestEvent(t, fixture.client))
			releaseNext()
			if tc.cancel {
				sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.cancel", "response_id": "second", "event_id": "cancel-second"})
			}
			_, body, err := fixture.client.ReadMessage()
			require.NoError(t, err)
			assert.Equal(t, payload, string(body), "the error must be forwarded unchanged")
			quotas := []int{100, 100}
			if tc.closeConnection {
				_, _, err = fixture.client.ReadMessage()
				var closeErr *websocket.CloseError
				require.ErrorAs(t, err, &closeErr)
				assert.Equal(t, websocket.CloseInternalServerErr, closeErr.Code)
			} else if tc.generationFailure {
				next["input"] = "third"
				sendResponsesWSTestEvent(t, fixture.client, next)
				assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
				quotas = append(quotas, 100)
			} else {
				assert.Equal(t, delta, readResponsesWSTestEvent(t, fixture.client))
				assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
			}
			fixture.closeAndWait(t)
			assertResponsesWSAccounting(t, fixture, quotas)
			var logs []model.Log
			require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Order("id").Find(&logs).Error)
			require.Len(t, logs, len(quotas))
			var other map[string]any
			require.NoError(t, common.UnmarshalJsonStr(logs[1].Other, &other))
			stream, ok := other["stream_status"].(map[string]any)
			require.True(t, ok)
			if tc.closeConnection {
				assert.NotEqual(t, "done", stream["end_reason"])
				assert.NotContains(t, stream, "response_status", "the old interrupt is not B's terminal")
				assert.NotContains(t, logs[1].Other, "invalid_mode")
			} else if tc.generationFailure {
				assert.Equal(t, "failed", stream["response_status"])
			} else {
				assert.Equal(t, "completed", stream["response_status"])
				assert.Equal(t, 200, logs[1].PromptTokens, "B must retain its real terminal usage")
			}
		})
	}
}

func TestResponsesWebSocketInterruptAmbiguousControlError(t *testing.T) {
	for _, tc := range []struct {
		name, secondControl, errorCode string
		late                           bool
	}{
		{name: "two interrupts", secondControl: "response.interrupt", errorCode: "response_not_active"},
		{name: "interrupt and cancel", secondControl: "response.cancel", errorCode: "response_not_active"},
		{name: "unscoped rejection after completion", late: true, errorCode: "unsupported_event"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.0002))`, func(ws *websocket.Conn, _ *http.Request) {
				for range 2 {
					create := readResponsesWSTestEvent(t, ws)
					lane := create["stream_id"].(string)
					sendResponsesWSTestEvent(t, ws, map[string]any{"type": "response.created", "stream_id": lane, "response": map[string]any{"id": lane, "status": "in_progress"}})
					if tc.late && lane == "a" {
						completeResponsesWSTestRequest(t, ws, "a", "a", 100)
					}
				}
				assert.Equal(t, "response.interrupt", readResponsesWSTestEvent(t, ws)["type"])
				if tc.secondControl != "" {
					assert.Equal(t, tc.secondControl, readResponsesWSTestEvent(t, ws)["type"])
				}
				sendResponsesWSTestEvent(t, ws, map[string]any{"type": "error", "status": 400, "error": map[string]any{"type": "invalid_request_error", "code": tc.errorCode, "message": "Control rejected"}})
				_, _, _ = ws.ReadMessage()
			})
			for _, lane := range []string{"a", "b"} {
				sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.create", "stream_id": lane, "model": "ws-billing", "input": "first"})
				assert.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
				if tc.late && lane == "a" {
					assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
				}
			}
			sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": "response.interrupt", "response_id": "a"})
			if tc.secondControl != "" {
				sendResponsesWSTestEvent(t, fixture.client, map[string]any{"type": tc.secondControl, "response_id": "b"})
			}
			assert.Equal(t, "error", readResponsesWSTestEvent(t, fixture.client)["type"])
			_, _, err := fixture.client.ReadMessage()
			var closeErr *websocket.CloseError
			require.ErrorAs(t, err, &closeErr)
			assert.Equal(t, websocket.CloseInternalServerErr, closeErr.Code)
			fixture.closeAndWait(t)
			assertResponsesWSAccounting(t, fixture, []int{100, 100})
		})
	}
}
