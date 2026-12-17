package relay

import (
	"bytes"
	"cmp"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	kitreasoning "github.com/QuantumNous/new-api/relaykit/relayconvert/reasoning"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"
	hosttypes "github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type imageReservation struct {
	held, limit int
}

func (s *imageReservation) Reserve(quota int) error {
	if quota > s.limit {
		return errors.New("insufficient image quota")
	}
	s.held = max(s.held, quota)
	return nil
}
func (s *imageReservation) GetPreConsumedQuota() int { return s.held }
func (*imageReservation) Settle(int) error           { return nil }
func (*imageReservation) Refund(*gin.Context)        {}
func (*imageReservation) NeedsRefund() bool          { return false }

func (s *imageReservation) ReserveBeforeSubmit(quota int) error { return s.Reserve(quota) }

type capturedImageRequest struct {
	header http.Header
	body   []byte
}

// Capture the outbound request and stop before quota settlement.
func newImageCaptureUpstream(t *testing.T) (*httptest.Server, <-chan capturedImageRequest) {
	t.Helper()
	received := make(chan capturedImageRequest, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err == nil {
			received <- capturedImageRequest{r.Header, body}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, `{"error":{"message":"fixture upstream failure","type":"upstream_error"}}`)
	}))
	t.Cleanup(upstream.Close)
	return upstream, received
}

func TestImageSafetyIdentifier(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service.InitHttpClient()
	settings := model_setting.GetGlobalSettings()
	previous := settings.PassThroughRequestEnabled
	t.Cleanup(func() { settings.PassThroughRequestEnabled = previous })

	var form strings.Builder
	writer := multipart.NewWriter(&form)
	require.NoError(t, writer.WriteField("model", "image-alias"))
	require.NoError(t, writer.WriteField("prompt", "a cat"))
	require.NoError(t, writer.WriteField("n", "2"))
	require.NoError(t, writer.WriteField("user", "legacy"))
	require.NoError(t, writer.WriteField("safety_identifier", "client-1"))
	require.NoError(t, writer.WriteField("safety_identifier", ""))
	part, err := writer.CreateFormFile("image", "input.png")
	require.NoError(t, err)
	_, err = io.WriteString(part, "image bytes")
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	const base = `{"model":"image-alias","prompt":"a cat","n":2,"user":"legacy"`
	for _, tc := range []struct{ name, path, contentType, body string }{
		{"generation", "/v1/images/generations", gin.MIMEJSON, base + `,"safety_identifier":"client-1"}`},
		{"edit", "/v1/images/edits", gin.MIMEJSON, base + `,"images":[{"image_url":"https://example.com/input.png"}],"safety_identifier":"client-2"}`},
		{"empty", "/v1/images/generations", gin.MIMEJSON, base + `,"safety_identifier":""}`},
		{"null", "/v1/images/generations", gin.MIMEJSON, base + `,"safety_identifier":null}`},
		{"omitted", "/v1/images/generations", gin.MIMEJSON, base + `}`},
		{"multipart edit", "/v1/images/edits", writer.FormDataContentType(), form.String()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings.PassThroughRequestEnabled = false
			upstream, received := newImageCaptureUpstream(t)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			t.Cleanup(func() { common.CleanupBodyStorage(c) })
			c.Request = httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			c.Request.Header.Set("Content-Type", tc.contentType)
			c.Set("model_mapping", `{"image-alias":"gpt-image-2"}`)
			common.SetContextKey(c, constant.ContextKeyOriginalModel, "image-alias")
			common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeOpenAI)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, upstream.URL)
			request, err := helper.GetAndValidateRequest(c, types.RelayFormatOpenAIImage)
			require.NoError(t, err)
			info := relaycommon.GenRelayInfoImage(c, request)

			// Reuse the parsed request across channels, including the original multipart boundary.
			for _, attempt := range []struct {
				name                           string
				allow, channelPass, globalPass bool
			}{
				{name: "default"},
				{name: "allowed", allow: true},
				{name: "channel passthrough", channelPass: true},
				{name: "global passthrough", globalPass: true},
			} {
				settings.PassThroughRequestEnabled = attempt.globalPass
				common.SetContextKey(c, constant.ContextKeyChannelOtherSetting, dto.ChannelOtherSettings{AllowSafetyIdentifier: attempt.allow})
				common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{PassThroughBodyEnabled: attempt.channelPass})
				apiErr := ImageHelper(c, info)
				require.NotNil(t, apiErr)
				require.Equal(t, http.StatusBadGateway, apiErr.StatusCode, "%v", apiErr)
				require.Len(t, received, 1)
				wire := <-received
				if attempt.channelPass || attempt.globalPass {
					assert.Equal(t, tc.contentType, wire.header.Get("Content-Type"), attempt.name)
					assert.Equal(t, tc.body, string(wire.body), attempt.name)
					continue
				}
				if tc.contentType != gin.MIMEJSON {
					edit := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader(wire.body))
					edit.Header = wire.header
					require.NoError(t, edit.ParseMultipartForm(32<<20))
					assert.Equal(t, "gpt-image-2", edit.PostForm.Get("model"))
					assert.Equal(t, "2", edit.PostForm.Get("n"))
					assert.Equal(t, "legacy", edit.PostForm.Get("user"))
					assert.Len(t, edit.MultipartForm.File["image"], 1)
					if attempt.allow {
						assert.Equal(t, []string{"client-1", ""}, edit.PostForm["safety_identifier"])
					} else {
						assert.NotContains(t, edit.PostForm, "safety_identifier")
					}
					continue
				}
				var want, got map[string]any
				require.NoError(t, common.UnmarshalJsonStr(tc.body, &want))
				want["model"] = "gpt-image-2"
				if !attempt.allow {
					delete(want, "safety_identifier")
				}
				require.NoError(t, common.Unmarshal(wire.body, &got))
				assert.Equal(t, want, got, attempt.name)
			}
		})
	}
}

func TestImageEditMultipartReservation(t *testing.T) {
	service.InitHttpClient()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	require.NoError(t, writer.WriteField("model", "image-alias"))
	require.NoError(t, writer.WriteField("prompt", "original"))
	require.NoError(t, writer.WriteField("n", "2"))
	require.NoError(t, writer.WriteField("tag", "first"))
	require.NoError(t, writer.WriteField("tag", "second"))
	for _, name := range []string{"image[10]", "image[2]", "mask", "markup"} {
		part, err := writer.CreateFormFile(name, name+".png")
		require.NoError(t, err)
		_, err = io.WriteString(part, name)
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	t.Cleanup(func() { common.CleanupBodyStorage(c) })
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", bytes.NewReader(body.Bytes()))
	c.Request.Header.Set("Content-Type", writer.FormDataContentType())
	c.Set("model_mapping", `{"image-alias":"gpt-image-2"}`)
	common.SetContextKey(c, constant.ContextKeyOriginalModel, "image-alias")
	common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeOpenAI)
	request, err := helper.GetAndValidateRequest(c, types.RelayFormatOpenAIImage)
	require.NoError(t, err)
	info := relaycommon.GenRelayInfoImage(c, request)
	reservation := &imageReservation{held: 40000, limit: 80000}
	info.Billing = reservation
	info.PriceData = hosttypes.PriceData{UsePrice: true, ModelPrice: 0.04, GroupRatioInfo: hosttypes.GroupRatioInfo{GroupRatio: 1}}

	// Every attempt starts from the same validated form and retains its files.
	for _, tc := range []struct {
		name, override        string
		channelType           int
		headers               map[string]any
		wantEditHeader        string
		count, status         int
		tiered, pass, deleted bool
	}{
		{name: "oversized", override: `{"n":129}`, status: 400},
		{name: "fraction", override: `{"n":1.5}`, status: 400},
		{name: "negative", override: `{"n":-1}`, status: 400},
		{name: "array", override: `{"n":[1,2]}`, status: 400},
		{name: "insufficient quota", override: `{"n":5}`, status: 403},
		{name: "rule rejection", override: `{"operations":[{"mode":"return_error","value":{"message":"blocked","status_code":429}}]}`, status: 429},
		{name: "numeric condition", override: `{"prompt":"edited","quality":"high","response_format":"url","operations":[
			{"mode":"set","path":"n","value":4,"conditions":[{"path":"n","mode":"gt","value":1}]},
			{"mode":"set_header","path":"X-Edit","value":"edited"}
		]}`, count: 4, wantEditHeader: "edited"},
		{name: "delete count", override: `{"operations":[{"mode":"delete","path":"n"}]}`, count: 1, deleted: true},
		{name: "zero defaults to one", override: `{"n":0}`, count: 1},
		{name: "wildcard headers", override: `{}`, count: 2, headers: map[string]any{"*": ""}},
		{name: "regex headers", override: `{}`, count: 2, channelType: constant.ChannelTypeNewAPI, headers: map[string]any{"re:(?i)^content-type$": ""}},
		{name: "client content type", override: `{}`, count: 2, headers: map[string]any{"Content-Type": "{client_header:Content-Type}", "X-Client-Type": "{client_header:Content-Type}"}},
		{name: "pass headers", override: `{"operations":[{"mode":"pass_headers","value":["Content-Type"]}]}`, count: 2},
		{name: "expression", override: `{"n":"3"}`, count: 3, tiered: true},
		{name: "passthrough retry", override: `{"n":4}`, count: 2, pass: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream, received := newImageCaptureUpstream(t)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, upstream.URL)
			common.SetContextKey(c, constant.ContextKeyChannelType, cmp.Or(tc.channelType, constant.ChannelTypeOpenAI))
			common.SetContextKey(c, constant.ContextKeyChannelHeaderOverride, tc.headers)
			var override map[string]any
			require.NoError(t, common.UnmarshalJsonStr(tc.override, &override))
			common.SetContextKey(c, constant.ContextKeyChannelParamOverride, override)
			common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{PassThroughBodyEnabled: tc.pass})
			if tc.tiered {
				const expr = `tier("image", fixed(0.04)) * image_count`
				info.TieredBillingSnapshot = &billingexpr.BillingSnapshot{BillingMode: "tiered_expr", ExprString: expr, ExprHash: billingexpr.ExprHashString(expr), GroupRatio: 1, QuotaPerUnit: common.QuotaPerUnit, EstimatedImageCount: common.GetPointer(2)}
				input, err := helper.ResolveImageBillingRequestInput(c, info, billingexpr.RequestInput{})
				require.NoError(t, err)
				info.BillingRequestInput = &input
				info.PriceData.UsePrice = false
			}
			apiErr := ImageHelper(c, info)
			require.NotNil(t, apiErr)
			assert.Equal(t, writer.FormDataContentType(), c.GetHeader("Content-Type"))
			assert.Equal(t, []string{"2"}, c.Request.PostForm["n"])
			if tc.status != 0 {
				assert.Equal(t, tc.status, apiErr.StatusCode, "%v", apiErr)
				assert.Empty(t, received)
				return
			}
			require.Equal(t, http.StatusBadGateway, apiErr.StatusCode, "%v", apiErr)
			require.Len(t, received, 1)
			wire := <-received
			assert.Equal(t, tc.wantEditHeader, wire.header.Get("X-Edit"))
			assert.Equal(t, tc.count, info.RequestedImageCount())
			assert.Equal(t, tc.count*20000, info.PriceData.QuotaToPreConsume)
			assert.GreaterOrEqual(t, reservation.held, info.PriceData.QuotaToPreConsume)
			if tc.tiered {
				assert.Equal(t, tc.count, *info.TieredBillingSnapshot.EstimatedImageCount)
				assert.Equal(t, 2, *info.BillingRequestInput.ImageCount)
				assert.Equal(t, int64(2), ojson.GetBytes(info.BillingRequestInput.Body, "n").Int())
			}
			if tc.pass {
				assert.Equal(t, writer.FormDataContentType(), wire.header.Get("Content-Type"))
				assert.Equal(t, body.Bytes(), wire.body)
				return
			}
			if _, ok := tc.headers["X-Client-Type"]; ok {
				assert.Equal(t, writer.FormDataContentType(), wire.header.Get("X-Client-Type"))
			}
			edit := httptest.NewRequest(http.MethodPost, c.Request.URL.Path, bytes.NewReader(wire.body))
			edit.Header = wire.header
			require.NoError(t, edit.ParseMultipartForm(1<<20))
			if tc.deleted {
				assert.NotContains(t, edit.PostForm, "n")
			} else {
				assert.Equal(t, []string{strconv.Itoa(tc.count)}, edit.PostForm["n"])
			}
			assert.Equal(t, []string{"gpt-image-2"}, edit.PostForm["model"])
			assert.Equal(t, []string{"first", "second"}, edit.PostForm["tag"])
			if override["prompt"] != nil {
				assert.Equal(t, []string{"edited"}, edit.PostForm["prompt"])
				assert.Equal(t, "high", edit.PostForm.Get("quality"))
				assert.Equal(t, "url", edit.PostForm.Get("response_format"))
			} else {
				assert.Equal(t, []string{"original"}, edit.PostForm["prompt"])
			}
			for field, expected := range map[string][]string{"image[]": {"image[2]", "image[10]"}, "mask": {"mask"}, "markup": {"markup"}} {
				files := edit.MultipartForm.File[field]
				require.Len(t, files, len(expected))
				for index, file := range files {
					reader, err := file.Open()
					require.NoError(t, err)
					data, err := io.ReadAll(reader)
					require.NoError(t, reader.Close())
					require.NoError(t, err)
					assert.Equal(t, expected[index], string(data))
				}
			}
		})
	}

	t.Run("passthrough validates the stored upload", func(t *testing.T) {
		upstream, received := newImageCaptureUpstream(t)
		common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, upstream.URL)
		common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{PassThroughBodyEnabled: true})
		changed := bytes.Replace(body.Bytes(), []byte("name=\"n\"\r\n\r\n2"), []byte("name=\"n\"\r\n\r\n129"), 1)
		storage, err := common.CreateBodyStorage(changed)
		require.NoError(t, err)
		common.CleanupBodyStorage(c)
		c.Set(common.KeyBodyStorage, storage)
		apiErr := ImageHelper(c, info)
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
		assert.True(t, types.IsSkipRetryError(apiErr))
		assert.Empty(t, received)
	})
}

func TestImageRequestReservesFinalQuantityBeforeUpstream(t *testing.T) {
	service.InitHttpClient()
	previous := common.GetDiskCacheConfig()
	common.SetDiskCacheConfig(common.DiskCacheConfig{Enabled: true, ThresholdMB: 0, MaxSizeMB: 16, Path: t.TempDir()})
	t.Cleanup(func() { common.SetDiskCacheConfig(previous) })
	for _, tc := range []struct {
		name, body, storedBody                        string
		tiered, passThrough, insufficient, retryReset bool
		// deleted makes the channel override delete the count member.
		deleted       bool
		override      any
		count, status int
		// channelType, model and member are the channel's, the model the
		// request names and the upstream member that carries the count;
		// OpenAI, gpt-image-2 and n when empty.
		channelType   int
		model, member string
	}{
		{name: "top-level count", body: `{"model":"gpt-image-2","n":2,"parameters":{}}`, count: 2},
		{name: "vendor count from the client body", body: `{"model":"flux","prompt":"cat","batch_size":4}`, count: 4,
			channelType: constant.ChannelTypeSiliconFlow, model: "flux", member: "batch_size"},
		{name: "vendor count channel override", body: `{"model":"flux","prompt":"cat","n":1}`, override: 3, count: 3,
			channelType: constant.ChannelTypeSiliconFlow, model: "flux", member: "batch_size"},
		{name: "nested vendor count channel override", body: `{"model":"imagen-4.0-generate-001","prompt":"cat","n":1}`, override: 3, count: 3,
			channelType: constant.ChannelTypeGemini, model: "imagen-4.0-generate-001", member: "parameters.sampleCount"},
		{name: "vendor default when the count member is deleted", body: `{"model":"imagen-4.0-generate-001","prompt":"cat","n":1}`, deleted: true, count: 4,
			channelType: constant.ChannelTypeGemini, model: "imagen-4.0-generate-001", member: "parameters.sampleCount"},
		{name: "vendor count in a nested client member", body: `{"model":"flux","prompt":"cat","input":{"num_outputs":3}}`, count: 3,
			channelType: constant.ChannelTypeReplicate, model: "flux", member: "input.num_outputs"},
		{name: "oversized vendor count rejected", body: `{"model":"flux","prompt":"cat","batch_size":129}`, status: http.StatusBadRequest,
			channelType: constant.ChannelTypeSiliconFlow, model: "flux", member: "batch_size"},
		{name: "legacy channel quantity override", body: `{"model":"gpt-image-2","n":1}`, override: 4, count: 4},
		{name: "expression channel quantity override", body: `{"model":"gpt-image-2","n":1}`, override: 4, count: 4, tiered: true},
		{name: "pass-through quantity", body: `{"model":"gpt-image-2","n":2,"parameters":{}}`, count: 2, passThrough: true},
		{name: "large pass-through file", body: `{"model":"gpt-image-2","image":"` + strings.Repeat("A", 1<<20) + `","n":2}`, count: 2, passThrough: true},
		{name: "pass-through duplicate quantity uses last value", body: `{"model":"gpt-image-2","n":1,"n":2}`, count: 2, passThrough: true},
		{name: "pass-through zero quantity", body: `{"model":"gpt-image-2","n":0}`, count: 1, passThrough: true},
		{name: "pass-through file quantity revalidated", body: `{"model":"gpt-image-2","n":1}`, storedBody: `{"model":"gpt-image-2","n":129}`, passThrough: true, status: http.StatusBadRequest},
		{name: "pass-through vendor count", body: `{"model":"flux","prompt":"cat","batch_size":3}`, count: 3, passThrough: true,
			channelType: constant.ChannelTypeSiliconFlow, model: "flux", member: "batch_size"},
		{name: "pass-through file vendor count revalidated", body: `{"model":"flux","prompt":"cat","batch_size":1}`, storedBody: `{"model":"flux","prompt":"cat","batch_size":129}`, passThrough: true, status: http.StatusBadRequest,
			channelType: constant.ChannelTypeSiliconFlow, model: "flux", member: "batch_size"},
		{name: "oversized override rejected", body: `{"model":"gpt-image-2","n":1}`, override: 129, status: http.StatusBadRequest},
		{name: "insufficient reservation blocks upstream", body: `{"model":"gpt-image-2","n":1}`, override: 4, count: 4, insufficient: true, status: http.StatusForbidden},
		{name: "retry drops the previous attempt's quantity", body: `{"model":"gpt-image-2","n":1}`, count: 1, retryReset: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream, received := newImageCaptureUpstream(t)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			t.Cleanup(func() { common.CleanupBodyStorage(c) })
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(tc.body))
			c.Request.Header.Set("Content-Type", "application/json")
			channelType, model, member := cmp.Or(tc.channelType, constant.ChannelTypeOpenAI), cmp.Or(tc.model, "gpt-image-2"), cmp.Or(tc.member, "n")
			common.SetContextKey(c, constant.ContextKeyChannelType, channelType)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, upstream.URL)
			common.SetContextKey(c, constant.ContextKeyChannelKey, "fixture-key")
			common.SetContextKey(c, constant.ContextKeyOriginalModel, model)
			common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{PassThroughBodyEnabled: tc.passThrough})
			if tc.override != nil {
				common.SetContextKey(c, constant.ContextKeyChannelParamOverride, map[string]any{"operations": []any{map[string]any{"path": member, "mode": "set", "value": tc.override}}})
			}
			if tc.deleted {
				common.SetContextKey(c, constant.ContextKeyChannelParamOverride, map[string]any{"operations": []any{map[string]any{"path": member, "mode": "delete"}}})
			}
			request, err := helper.GetAndValidOpenAIImageRequest(c, relayconstant.RelayModeImagesGenerations)
			require.NoError(t, err)
			if tc.storedBody != "" {
				common.CleanupBodyStorage(c)
				storage, err := common.CreateBodyStorage([]byte(tc.storedBody))
				require.NoError(t, err)
				c.Set(common.KeyBodyStorage, storage)
			}
			reservation := &imageReservation{held: 20000, limit: 500000}
			if tc.insufficient {
				reservation.limit = reservation.held
			}
			info := &relaycommon.RelayInfo{Request: request, OriginModelName: model, RelayMode: relayconstant.RelayModeImagesGenerations,
				RequestURLPath: c.Request.URL.Path, Billing: reservation,
				PriceData: hosttypes.PriceData{UsePrice: true, ModelPrice: 0.04, GroupRatioInfo: hosttypes.GroupRatioInfo{GroupRatio: 1}},
			}
			if tc.tiered {
				expr := `tier("image", fixed(0.04)) * image_count`
				info.TieredBillingSnapshot = &billingexpr.BillingSnapshot{BillingMode: "tiered_expr", ExprString: expr, ExprHash: billingexpr.ExprHashString(expr), GroupRatio: 1, QuotaPerUnit: common.QuotaPerUnit, EstimatedImageCount: common.GetPointer(1)}
				info.BillingRequestInput = &billingexpr.RequestInput{Body: []byte(tc.body), ImageCount: common.GetPointer(1)}
				info.PriceData.UsePrice = false
			}
			if tc.retryReset {
				reservation.held = 80000
				info.PriceData.AddOtherRatio("n", 4)
				info.BillingImageCount = common.GetPointer(3)
			}
			apiErr := ImageHelper(c, info)
			require.NotNil(t, apiErr)
			if tc.status != 0 {
				assert.Equal(t, tc.status, apiErr.StatusCode)
				assert.Empty(t, received, "no upstream submission before quantity validation and reservation")
				return
			}
			assert.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
			require.Len(t, received, 1)
			body := (<-received).body
			switch {
			case tc.deleted:
				assert.False(t, ojson.GetBytes(body, member).Exists(), string(body))
			case tc.passThrough:
				assert.Equal(t, tc.body, string(body))
			default:
				assert.Equal(t, int64(tc.count), ojson.GetBytes(body, member).Int())
			}
			assert.Equal(t, tc.count*20000, info.PriceData.QuotaToPreConsume)
			assert.GreaterOrEqual(t, reservation.held, info.PriceData.QuotaToPreConsume)
			assert.Nil(t, info.BillingImageCount)
			if tc.tiered {
				assert.Equal(t, tc.body, string(info.BillingRequestInput.Body))
				assert.Equal(t, 1, *info.BillingRequestInput.ImageCount)
			}
		})
	}
}

func TestOptInSafeToolLossRejectedAsBadRequestWithAdminDiagnostics(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	info := &relaycommon.RelayInfo{
		OriginModelName: "gpt-4o",
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "gpt-4o",
			ChannelOtherSettings: dto.ChannelOtherSettings{
				ToolLossPolicy: string(types.ConversionLossPolicySafe),
			},
		},
	}

	tools, err := common.Marshal([]map[string]any{{"codeExecution": map[string]any{}}})
	require.NoError(t, err)
	req := &dto.GeminiChatRequest{
		Contents: []dto.GeminiChatContent{
			{Role: "user", Parts: []dto.GeminiPart{{Text: "run this"}}},
		},
		Tools: tools,
	}

	result, convErr := service.ConvertRequest(c, info, types.RelayFormatOpenAI, req)
	require.Error(t, convErr)
	var loss *types.ConversionLossError
	require.ErrorAs(t, convErr, &loss)
	require.NotEmpty(t, loss.Diagnostics)
	require.NotNil(t, result)

	apiErr := newConvertRequestFailedError(c, info, convErr)
	require.NotNil(t, apiErr)
	assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
	assert.Equal(t, types.ErrorCodeConvertRequestFailed, apiErr.GetErrorCode())
	assert.True(t, types.IsSkipRetryError(apiErr))

	diagnostics := info.ConversionDiagnostics()
	require.NotEmpty(t, diagnostics)
	assert.True(t, hasHostDiagnosticCode(diagnostics, "unsupported_hosted_tool"))

	other := service.GenerateTextOtherInfo(c, info, 1, 1, 1, 0, 0, 0, 1)
	adminInfo, ok := other.Snapshot()["admin_info"].(map[string]any)
	require.True(t, ok)
	require.Contains(t, adminInfo, "conversion_diagnostics")
}

func TestUnknownModelModifierIsBadRequestWithoutRetry(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	info := &relaycommon.RelayInfo{
		OriginModelName: "m@thinkin:on",
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "m@thinkin:on",
		},
	}
	err := helper.ApplyReasoningModelSuffix(c, info)
	require.Error(t, err)
	require.True(t, kitreasoning.IsClientError(err))
	assert.Contains(t, err.Error(), `unsupported model modifier "thinkin"`)
	assert.Contains(t, err.Error(), "re:")

	apiErr := newConvertRequestFailedError(c, info, err)
	require.NotNil(t, apiErr)
	assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
	assert.Equal(t, types.ErrorCodeConvertRequestFailed, apiErr.GetErrorCode())
	assert.True(t, types.IsSkipRetryError(apiErr))
}

func hasHostDiagnosticCode(diagnostics []types.ConversionDiagnostic, code string) bool {
	for _, diagnostic := range diagnostics {
		if diagnostic.Code == code {
			return true
		}
	}
	return false
}

func TestGeminiThinkingControlsConvertBestEffort(t *testing.T) {
	gin.SetMode(gin.TestMode)
	settings := model_setting.GetGeminiSettings()
	originalAdapter := settings.ThinkingAdapterEnabled
	t.Cleanup(func() { settings.ThinkingAdapterEnabled = originalAdapter })

	t.Run("openai thinking_budget on gemini 3 becomes thinkingLevel", func(t *testing.T) {
		settings.ThinkingAdapterEnabled = false
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req := &dto.GeneralOpenAIRequest{
			Model:     "gemini-3.1-pro-preview-thinking",
			Messages:  []dto.Message{{Role: "user", Content: "hello"}},
			ExtraBody: []byte(`{"google":{"thinking_config":{"thinking_budget":8192}}}`),
		}
		info := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatOpenAI,
			OriginModelName: "gemini-3.1-pro-preview-thinking",
			Request:         req,
			ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gemini-3.1-pro-preview"},
		}
		require.NoError(t, helper.ApplyReasoningModelSuffix(c, info, req))

		result, err := service.ConvertRequest(c, info, types.RelayFormatGemini, req)
		require.NoError(t, err)
		converted, ok := result.Value.(*dto.GeminiChatRequest)
		require.True(t, ok)
		require.NotNil(t, converted.GenerationConfig.ThinkingConfig)
		assert.Equal(t, "medium", converted.GenerationConfig.ThinkingConfig.ThinkingLevel)
		assert.Nil(t, converted.GenerationConfig.ThinkingConfig.ThinkingBudget)
		assert.True(t, hasHostDiagnosticCode(info.ConversionDiagnostics(), "gemini_budget_to_level"))
	})

	t.Run("thinking alias with native thinking_level keeps the level", func(t *testing.T) {
		settings.ThinkingAdapterEnabled = true
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req := &dto.GeneralOpenAIRequest{
			Model:     "gemini-3.1-pro-preview-thinking",
			Messages:  []dto.Message{{Role: "user", Content: "hello"}},
			ExtraBody: []byte(`{"google":{"thinking_config":{"thinking_level":"low"}}}`),
		}
		info := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatOpenAI,
			OriginModelName: "gemini-3.1-pro-preview-thinking",
			Request:         req,
			ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gemini-3.1-pro-preview-thinking"},
		}
		require.NoError(t, helper.ApplyReasoningModelSuffix(c, info, req))
		assert.Equal(t, "gemini-3.1-pro-preview", info.UpstreamModelName)

		result, err := service.ConvertRequest(c, info, types.RelayFormatGemini, req)
		require.NoError(t, err)
		converted, ok := result.Value.(*dto.GeminiChatRequest)
		require.True(t, ok)
		require.NotNil(t, converted.GenerationConfig.ThinkingConfig)
		assert.Equal(t, "low", converted.GenerationConfig.ThinkingConfig.ThinkingLevel)
		assert.Nil(t, converted.GenerationConfig.ThinkingConfig.ThinkingBudget)
	})

	t.Run("gemini thinkingBudget converts to openai reasoning_effort", func(t *testing.T) {
		settings.ThinkingAdapterEnabled = false
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-3.1-pro-preview:generateContent", nil)
		budget := 8192
		req := &dto.GeminiChatRequest{
			Contents: []dto.GeminiChatContent{{Role: "user", Parts: []dto.GeminiPart{{Text: "hello"}}}},
			GenerationConfig: dto.GeminiChatGenerationConfig{
				ThinkingConfig: &dto.GeminiThinkingConfig{ThinkingBudget: &budget},
			},
		}
		info := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatGemini,
			OriginModelName: "gemini-3.1-pro-preview",
			Request:         req,
			ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gpt-5"},
		}

		result, err := service.ConvertRequest(c, info, types.RelayFormatOpenAI, req)
		require.NoError(t, err)
		converted, ok := result.Value.(*dto.GeneralOpenAIRequest)
		require.True(t, ok)
		assert.Equal(t, "medium", converted.ReasoningEffort)
		assert.True(t, hasHostDiagnosticCode(info.ConversionDiagnostics(), "gemini_budget_to_level"))
	})
}

// An Ali image model the alibaba task plugin does not claim is rejected by the
// adaptor with a classified 400 that skips retries. ImageHelper must surface
// that classification unchanged instead of wrapping it into a retryable
// conversion failure that other channels would then be asked to serve.
func TestImageHelperKeepsAdaptorClassifiedConvertError(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"model":"wanx-style-repaint-v1","prompt":"a cat"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeAli)
	common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, "https://dashscope.invalid")
	request, err := helper.GetAndValidOpenAIImageRequest(c, relayconstant.RelayModeImagesGenerations)
	require.NoError(t, err)
	info := &relaycommon.RelayInfo{Request: request, OriginModelName: "wanx-style-repaint-v1", RelayMode: relayconstant.RelayModeImagesGenerations,
		RequestURLPath: c.Request.URL.Path, Billing: &imageReservation{limit: 500000},
		PriceData: hosttypes.PriceData{UsePrice: true, ModelPrice: 0.04, GroupRatioInfo: hosttypes.GroupRatioInfo{GroupRatio: 1}},
	}

	apiErr := ImageHelper(c, info)

	require.NotNil(t, apiErr)
	assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
	assert.Equal(t, types.ErrorCodeInvalidRequest, apiErr.GetErrorCode())
	assert.True(t, types.IsSkipRetryError(apiErr), "other channels must not be asked to serve the same name")
	assert.Contains(t, apiErr.Error(), "not served by the alibaba task plugin")
}

// Image request failures the gateway raises before contacting the upstream are
// request errors: a conversion the adaptor rejects, and a channel override
// condition that meets a request value of another type. Neither may be retried
// on other channels nor count as a channel error that could disable the
// channel.
func TestImageHelperLocalFailuresAreRequestErrors(t *testing.T) {
	for _, tc := range []struct {
		name        string
		channelType int
		override    map[string]any
		code        types.ErrorCode
		status      int
	}{
		{name: "adaptor conversion failure", channelType: constant.ChannelTypeAnthropic, code: types.ErrorCodeConvertRequestFailed, status: http.StatusInternalServerError},
		{
			name:        "override condition meets a request value of another type",
			channelType: constant.ChannelTypeOpenAI,
			override: map[string]any{"operations": []any{map[string]any{
				"path": "size", "mode": "set", "value": "1024x1024",
				"conditions": []any{map[string]any{"path": "quality", "mode": "gt", "value": 1}},
			}}},
			code:   types.ErrorCodeInvalidRequest,
			status: http.StatusBadRequest,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"model":"gpt-image-2","prompt":"a cat","quality":"high"}`))
			c.Request.Header.Set("Content-Type", "application/json")
			common.SetContextKey(c, constant.ContextKeyChannelType, tc.channelType)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, "https://upstream.invalid")
			common.SetContextKey(c, constant.ContextKeyChannelKey, "fixture-key")
			common.SetContextKey(c, constant.ContextKeyOriginalModel, "gpt-image-2")
			if tc.override != nil {
				common.SetContextKey(c, constant.ContextKeyChannelParamOverride, tc.override)
			}
			request, err := helper.GetAndValidOpenAIImageRequest(c, relayconstant.RelayModeImagesGenerations)
			require.NoError(t, err)
			info := &relaycommon.RelayInfo{Request: request, OriginModelName: "gpt-image-2", RelayMode: relayconstant.RelayModeImagesGenerations,
				RequestURLPath: c.Request.URL.Path, Billing: &imageReservation{limit: 500000},
				PriceData: hosttypes.PriceData{UsePrice: true, ModelPrice: 0.04, GroupRatioInfo: hosttypes.GroupRatioInfo{GroupRatio: 1}},
			}

			apiErr := ImageHelper(c, info)

			require.NotNil(t, apiErr)
			assert.Equal(t, tc.code, apiErr.GetErrorCode())
			assert.Equal(t, tc.status, apiErr.StatusCode)
			assert.False(t, types.IsChannelError(apiErr))
			assert.True(t, types.IsSkipRetryError(apiErr), "the same request fails the same way on every channel")
			assert.Equal(t, "local", service.RelayErrorSource(apiErr))
		})
	}
}
