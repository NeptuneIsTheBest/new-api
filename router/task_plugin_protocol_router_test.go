package router

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHostProtocolRegistryDrivesProtocolRoutesOnce(t *testing.T) {
	engine := gin.New()
	SetTaskPluginProtocolRouter(engine)

	expected := []string{
		"POST /v1/responses",
		"GET /v1/responses/:response_id",
		"POST /v1/videos",
		"GET /v1/videos/:task_id",
		"GET /v1/videos/:task_id/content",
		"HEAD /v1/videos/:task_id/content",
		"POST /v1/images/generations",
		"POST /v1/images/edits",
	}
	actual := make([]string, 0, len(engine.Routes()))
	for _, route := range engine.Routes() {
		actual = append(actual, fmt.Sprintf("%s %s", route.Method, route.Path))
	}
	sort.Strings(expected)
	sort.Strings(actual)
	assert.Equal(t, expected, actual)
}

func TestImageEndpointModels(t *testing.T) {
	const (
		edit     = "/v1/images/edits"
		generate = "/v1/images/generations"
		sunburst = "gpt-image-2.6-sunburst"
	)
	h := newRelayHarness(t)
	channel := h.newChannel(constant.ChannelTypeOpenAI, "image-key")
	channel.Models = sunburst + ",gpt-image-2"
	h.install(t, channel)
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", h.tokenID).Updates(model.Token{
		ModelLimitsEnabled: true, ModelLimits: channel.Models,
	}).Error)
	h.upstream.respond = func(w http.ResponseWriter, _ int, _ capturedRequest) {
		w.Header().Set("Content-Type", gin.MIMEJSON)
		_, _ = io.WriteString(w, `{"data":[{"b64_json":"AQ=="}],"usage":{"input_tokens":1000,"output_tokens":100,"total_tokens":1100}}`)
	}

	for _, tc := range []struct {
		name, path, body, wantModel string
		form                        map[string]string
	}{
		{name: "JSON edit", path: edit, body: `{"prompt":"edit","images":[{"file_id":"file-1"}]}`, wantModel: sunburst},
		{name: "null model", path: edit, body: `{"model":null,"prompt":"edit","images":[{"file_id":"file-1"}]}`, wantModel: sunburst},
		{name: "multipart edit", path: edit, form: map[string]string{}, wantModel: sunburst},
		{name: "explicit edit", path: edit, body: `{"model":"gpt-image-2","prompt":"edit","images":[{"file_id":"file-1"}]}`, wantModel: "gpt-image-2"},
		{name: "explicit multipart edit", path: edit, form: map[string]string{"model": "gpt-image-2"}, wantModel: "gpt-image-2"},
		{name: "explicit generation", path: generate, body: `{"model":"gpt-image-2","prompt":"draw"}`, wantModel: "gpt-image-2"},
		{name: "null edit body", path: edit, body: `null`},
		{name: "duplicate edit model", path: edit, body: `{"model":null,"model":"gpt-image-2"}`},
		{name: "non-string edit model", path: edit, body: `{"model":false}`},
		{name: "empty edit model", path: edit, body: `{"model":""}`},
		{name: "blank edit model", path: edit, body: `{"model":"  "}`},
		{name: "empty form model", path: edit, form: map[string]string{"model": ""}},
		{name: "blank form model", path: edit, form: map[string]string{"model": "  "}},
		{name: "missing generation model", path: generate, body: `{"prompt":"draw"}`},
		{name: "null generation model", path: generate, body: `{"model":null,"prompt":"draw"}`},
		{name: "blank generation model", path: generate, body: `{"model":"  ","prompt":"draw"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			contentType, body := gin.MIMEJSON, tc.body
			if tc.form != nil {
				tc.form["prompt"], tc.form["stream"] = "edit", "true"
				contentType, body = multipartRequest(t, tc.form, formFile{field: "image", filename: "input.png", contentType: "image/png", content: []byte("image bytes")})
			}
			h.upstream.reset()
			outcome := h.send(t, tc.path, contentType, body)
			requests := h.upstream.captured()
			if tc.wantModel == "" {
				assert.Equal(t, http.StatusBadRequest, outcome.status, outcome.body)
				assert.Empty(t, requests)
				assert.Zero(t, outcome.quota)
				return
			}
			require.Equal(t, http.StatusOK, outcome.status, outcome.body)
			require.Len(t, requests, 1)
			assert.Equal(t, tc.wantModel, outcome.log.ModelName)
			assert.Positive(t, outcome.quota)
			assert.Equal(t, outcome.log.Quota, outcome.quota)
			if tc.form == nil {
				var sent struct {
					Model string `json:"model"`
				}
				require.NoError(t, common.UnmarshalJsonStr(requests[0].Body, &sent))
				assert.Equal(t, tc.wantModel, sent.Model)
				return
			}
			upstream := httptest.NewRequest(http.MethodPost, edit, strings.NewReader(requests[0].Body))
			upstream.Header.Set("Content-Type", requests[0].Header.Get("Content-Type"))
			require.NoError(t, upstream.ParseMultipartForm(1<<20))
			assert.Equal(t, []string{tc.wantModel}, upstream.PostForm["model"])
			assert.Equal(t, "true", upstream.PostForm.Get("stream"))
			assert.Len(t, upstream.MultipartForm.File["image"], 1)
		})
	}
}
