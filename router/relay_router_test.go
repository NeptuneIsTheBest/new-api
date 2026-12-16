package router

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/plugins"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListModelsSupportsOpenAIAndGeminiAuthentication(t *testing.T) {
	setupRelayRouterTestDB(t)

	user := model.User{
		Username: "models-user",
		Status:   common.UserStatusEnabled,
		Group:    "default",
		Quota:    100,
	}
	require.NoError(t, model.DB.Create(&user).Error)
	require.NoError(t, model.DB.Create(&model.Token{
		UserId:         user.Id,
		Key:            "modelstestkey",
		Status:         common.TokenStatusEnabled,
		ExpiredTime:    -1,
		UnlimitedQuota: true,
	}).Error)

	engine := gin.New()
	SetRelayRouter(engine)

	tests := []struct {
		name           string
		path           string
		headerName     string
		expectedObject string
		expectedField  string
	}{
		{
			name:           "OpenAI bearer token",
			path:           "/v1/models",
			headerName:     "Authorization",
			expectedObject: "list",
			expectedField:  "data",
		},
		{
			name:          "Gemini API key header",
			path:          "/v1/models",
			headerName:    "x-goog-api-key",
			expectedField: "models",
		},
		{
			name:          "Gemini API key query",
			path:          "/v1/models?key=modelstestkey&client_version=0.178.0",
			expectedField: "models",
		},
		{
			name:           "unrelated version parameter",
			path:           "/v1/models?client_version=invalid",
			headerName:     "Authorization",
			expectedObject: "list",
			expectedField:  "data",
		},
		{
			name:          "Anthropic takes precedence over Codex",
			path:          "/v1/models?client_version=0.178.0",
			headerName:    "x-api-key",
			expectedField: "has_more",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, test.path, nil)
			if test.headerName != "" {
				value := "modelstestkey"
				if test.headerName == "Authorization" {
					value = "Bearer " + value
				}
				if test.headerName == "x-api-key" {
					request.Header.Set("anthropic-version", "2023-06-01")
				}
				request.Header.Set(test.headerName, value)
			}

			engine.ServeHTTP(recorder, request)

			require.Equal(t, http.StatusOK, recorder.Code)
			var payload map[string]any
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &payload))
			assert.Contains(t, payload, test.expectedField)
			assert.NotContains(t, payload, "error")
			if test.expectedField == "models" {
				assert.Contains(t, payload, "nextPageToken")
			}
			if test.expectedObject != "" {
				assert.Equal(t, test.expectedObject, payload["object"])
			}
		})
	}
}

func TestListModelsCodexCatalog(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, i18n.Init())
	require.NoError(t, model.DB.AutoMigrate(&model.Channel{}))
	oldSelfUse := operation_setting.SelfUseModeEnabled
	oldGroups := setting.UserUsableGroups2JSONString()
	oldRatios := ratio_setting.GroupRatio2JSONString()
	t.Cleanup(func() {
		operation_setting.SelfUseModeEnabled = oldSelfUse
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(oldGroups))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(oldRatios))
	})
	operation_setting.SelfUseModeEnabled = true
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"auto":"Auto","default":"Default","vip":"VIP"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"vip":1}`))

	user := model.User{Username: "catalog", Group: "default", Status: common.UserStatusEnabled, Quota: 100}
	require.NoError(t, model.DB.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "catalogkey", Status: common.TokenStatusEnabled, UnlimitedQuota: true,
		Group: "auto", ModelLimitsEnabled: true, ModelLimits: "local,cycle,missing,foreign,disabled,other"}
	require.NoError(t, token.SetAutoGroups([]string{"vip", "default"}))
	require.NoError(t, model.DB.Create(&token).Error)
	token.Id, token.Key, token.ModelLimits = 0, "secondkey", "native"
	require.NoError(t, model.DB.Create(&token).Error)
	token.Id, token.Key, token.ModelLimits = 0, "retrykey", "local,slow"
	require.NoError(t, model.DB.Create(&token).Error)

	var requests atomic.Int32
	backupCalled := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		assert.Equal(t, "/backend-api/codex/models", r.URL.Path)
		assert.Equal(t, "Bearer upstream-secret", r.Header.Get("Authorization"))
		account := r.Header.Get("ChatGPT-Account-Id")
		version := r.URL.Query().Get("client_version")
		assert.Equal(t, "codex-cli/"+version, r.UserAgent())
		switch {
		case version == "0.180.0" && account == "slow":
			// An unrelated channel must not block a retry of the local alias.
			select {
			case <-backupCalled:
			case <-r.Context().Done():
			}
			w.WriteHeader(http.StatusBadGateway)
			return
		case version == "0.180.0" && account == "backup":
			close(backupCalled)
		case version != "0.178.0":
			assert.Equal(t, "preferred", account)
			http.Error(w, "private upstream failure", http.StatusBadGateway)
			return
		default:
			assert.Equal(t, "preferred", account)
			assert.Equal(t, "client_version=0.178.0", r.URL.RawQuery)
		}
		fmt.Fprint(w, `{"account_id":"private","models":[
			{"slug":"native","display_name":"Native","priority":1,"visibility":"list","supported_in_api":true,
			 "supported_reasoning_levels":[{"effort":"high","description":"High"}],"shell_type":"unified_exec",
			 "support_verbosity":false,"experimental_supported_tools":[],"truncation_policy":{"mode":"tokens","limit":10000},
			 "context_window":272000,"model_messages":{"instructions_template":"instructions"},"upgrade":{"model":"unlisted"},
			 "access_token":"private","extra":{"accountId":"private","capability":true}},
			{"slug":"unlisted"}]}`)
	}))
	defer upstream.Close()
	mapping := `{"local":"intermediate","intermediate":"native@effort:high","cycle":"redirect","redirect":"cycle",
		"foreign":"native","disabled":"native","other":"native"}`
	for _, ch := range []model.Channel{
		{Type: constant.ChannelTypeCodex, Name: "default", Group: "default", Models: "local", Priority: common.GetPointer(int64(99))},
		{Type: constant.ChannelTypeCodex, Name: "backup", Group: "vip", Models: "local", Priority: common.GetPointer(int64(1))},
		{Type: constant.ChannelTypeCodex, Name: "preferred", Group: "vip", Models: "local,native,cycle,missing", Priority: common.GetPointer(int64(2))},
		{Type: constant.ChannelTypeCodex, Name: "slow", Group: "vip", Models: "slow"},
		{Type: constant.ChannelTypeCodex, Name: "other", Group: "excluded", Models: "foreign"},
		{Type: constant.ChannelTypeCodex, Name: "disabled", Group: "vip", Models: "disabled", Status: common.ChannelStatusManuallyDisabled},
		{Type: constant.ChannelTypeOpenAI, Name: "unrelated", Group: "vip", Models: "other"},
	} {
		ch.Key = fmt.Sprintf(`{"access_token":"upstream-secret","account_id":%q}`, ch.Name)
		ch.ModelMapping, ch.BaseURL = &mapping, &upstream.URL
		require.NoError(t, model.DB.Create(&ch).Error)
		require.NoError(t, ch.AddAbilities(nil))
	}
	engine := gin.New()
	SetRelayRouter(engine)
	list := func(key, version string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, "/v1/models?client_version="+version, nil)
		request.Header.Set("Authorization", "Bearer "+key)
		request.Header.Set("Accept-Language", "en")
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, request)
		return recorder
	}
	assert.Equal(t, http.StatusUnauthorized, list("invalid", "0.178.0").Code)
	first := list("catalogkey", "0.178.0")
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	var payload struct {
		Models []map[string]any `json:"models"`
	}
	require.NoError(t, common.Unmarshal(first.Body.Bytes(), &payload))
	require.Len(t, payload.Models, 1)
	local := payload.Models[0]
	assert.Equal(t, "local", local["slug"])
	assert.Equal(t, "local", local["display_name"])
	assert.Equal(t, float64(272000), local["context_window"])
	assert.Equal(t, map[string]any{"instructions_template": "instructions"}, local["model_messages"])
	assert.Equal(t, map[string]any{"capability": true}, local["extra"])
	assert.NotContains(t, local, "upgrade")
	assert.NotContains(t, first.Body.String(), "private")
	assert.NotContains(t, first.Body.String(), "upstream-secret")

	second := list("secondkey", "0.178.0")
	require.Equal(t, http.StatusOK, second.Code)
	require.NoError(t, common.Unmarshal(second.Body.Bytes(), &payload))
	require.Len(t, payload.Models, 1)
	assert.Equal(t, "native", payload.Models[0]["slug"])
	assert.Equal(t, "Native", payload.Models[0]["display_name"])
	assert.EqualValues(t, 1, requests.Load())

	failed := list("secondkey", "0.179.0")
	assert.Equal(t, http.StatusServiceUnavailable, failed.Code)
	assert.Contains(t, failed.Body.String(), "codex_models_unavailable")
	assert.NotContains(t, failed.Body.String(), "private")
	partial := list("retrykey", "0.180.0")
	require.Equal(t, http.StatusOK, partial.Code)
	require.NoError(t, common.Unmarshal(partial.Body.Bytes(), &payload))
	require.Len(t, payload.Models, 1)
	assert.Equal(t, "local", payload.Models[0]["slug"])
	assert.EqualValues(t, 5, requests.Load())

	operation_setting.SelfUseModeEnabled = false
	assert.JSONEq(t, `{"models":[]}`, list("secondkey", "0.178.0").Body.String())
	assert.EqualValues(t, 5, requests.Load())
}

func TestGeminiRelayHandsLongRunningPredictionToPluginRoute(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, i18n.Init())
	user := model.User{Username: "veo-user", Status: common.UserStatusEnabled, Group: "default", Quota: 100}
	require.NoError(t, model.DB.Create(&user).Error)
	require.NoError(t, model.DB.Create(&model.Token{UserId: user.Id, Key: "veotestkey", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}).Error)

	engine := gin.New()
	SetRelayRouter(engine)
	source, err := plugins.Source("google")
	require.NoError(t, err)
	registry := jsplugin.NewRegistry()
	_, err = registry.RegisterFactory(source, jsplugin.Options{Key: "google"})
	require.NoError(t, err)
	// The plugin route authenticates as in production, then names itself.
	handlers := func(generation *jsplugin.RoutingGeneration, group jsplugin.RouteGroup) []gin.HandlerFunc {
		production := productionPluginRouteHandlers(generation, group)
		return []gin.HandlerFunc{production[0], production[1], production[2], func(c *gin.Context) {
			c.String(http.StatusOK, "plugin %s for user %d", group.Bindings[0].Plugin.Meta.Key, c.GetInt("id"))
		}}
	}
	require.NoError(t, registry.SetGenerationPreparer(newPluginGenerationBuilder(engine.Routes(), nil, handlers).prepare))
	require.Empty(t, registry.RoutingErrors())
	previousRegistry := defaultPluginDispatcher.registry
	defaultPluginDispatcher.registry = registry
	t.Cleanup(func() { defaultPluginDispatcher.registry = previousRegistry })
	engine.NoRoute(defaultPluginDispatcher.dispatch)

	for _, testCase := range []struct {
		method   string
		path     string
		toPlugin bool
	}{
		{method: http.MethodPost, path: "/v1beta/models/veo-3.1-generate-preview:predictLongRunning", toPlugin: true},
		{method: http.MethodGet, path: "/v1beta/models/veo-3.1-generate-preview/operations/task_sample", toPlugin: true},
		{method: http.MethodPost, path: "/v1beta/models/gemini-2.5-flash:generateContent"},
	} {
		t.Run(testCase.path, func(t *testing.T) {
			request := httptest.NewRequest(testCase.method, testCase.path, strings.NewReader(`{}`))
			request.Header.Set("x-goog-api-key", "veotestkey")
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, request)

			if testCase.toPlugin {
				assert.Equal(t, fmt.Sprintf("plugin google for user %d", user.Id), recorder.Body.String())
				return
			}
			// The relay looks for a Gemini channel serving the model; there is none.
			assert.Equal(t, http.StatusNotFound, recorder.Code)
			assert.Contains(t, recorder.Body.String(), `"code":"model_not_found"`)
		})
	}
}

func setupRelayRouterTestDB(t *testing.T) {
	t.Helper()

	gin.SetMode(gin.TestMode)
	originalIsMasterNode := common.IsMasterNode
	originalRedisEnabled := common.RedisEnabled
	originalSQLitePath := common.SQLitePath
	originalMainDatabaseType := common.MainDatabaseType()
	originalLogDatabaseType := common.LogDatabaseType()
	originalSQLDSN, hadSQLDSN := os.LookupEnv("SQL_DSN")

	common.IsMasterNode = false
	common.RedisEnabled = false
	common.SQLitePath = fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	require.NoError(t, os.Setenv("SQL_DSN", "local"))
	require.NoError(t, model.InitDB())
	model.LOG_DB = model.DB
	require.NoError(t, model.DB.AutoMigrate(&model.User{}, &model.Token{}, &model.Ability{}))

	t.Cleanup(func() {
		if sqlDB, err := model.DB.DB(); err == nil {
			_ = sqlDB.Close()
		}
		common.IsMasterNode = originalIsMasterNode
		common.RedisEnabled = originalRedisEnabled
		common.SQLitePath = originalSQLitePath
		common.SetDatabaseTypes(originalMainDatabaseType, originalLogDatabaseType)
		if hadSQLDSN {
			require.NoError(t, os.Setenv("SQL_DSN", originalSQLDSN))
		} else {
			require.NoError(t, os.Unsetenv("SQL_DSN"))
		}
	})
}
