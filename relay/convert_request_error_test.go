package relay

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	kitreasoning "github.com/QuantumNous/new-api/relaykit/relayconvert/reasoning"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	hosttypes "github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type imageReservation struct {
	held, limit int
}

func TestSelectedGroupRepricesSameRatioAndPreservesFrozenPrice(t *testing.T) {
	database := setupRelayChannelDB(t)
	require.NoError(t, database.AutoMigrate(&model.UserModelPrice{}))
	oldConfig := config.GlobalConfig.ExportAllConfigs()[billing_setting.GroupModelPricingOption]
	if oldConfig == "" {
		oldConfig = "{}"
	}
	oldPrices, oldGroups := ratio_setting.ModelPrice2JSONString(), ratio_setting.GroupRatio2JSONString()
	t.Cleanup(func() {
		config.UpdateConfigFromMap(config.GlobalConfig.Get("billing_setting"), map[string]string{"group_model_pricing": oldConfig})
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(oldPrices))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(oldGroups))
	})
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"retry-group-fixture":0.02}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"first":1,"second":1,"fallback":1}`))
	initial := `{"first":{"retry-group-fixture":{"unit":"request","expression":"tier(\"group_model\",fixed(0.01))","enabled":true}},"second":{"retry-group-fixture":{"unit":"request","expression":"tier(\"group_model\",fixed(0.03))","enabled":true}}}`
	setRules := func(raw string) {
		config.UpdateConfigFromMap(config.GlobalConfig.Get("billing_setting"), map[string]string{"group_model_pricing": raw})
	}
	setRules(initial)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	info := &relaycommon.RelayInfo{UserId: 1, UserGroup: "default", UsingGroup: "first", OriginModelName: "retry-group-fixture", Request: &dto.GeneralOpenAIRequest{Model: "retry-group-fixture"}}
	price, err := helper.ModelPriceHelper(c, info, 100, &types.TokenCountMeta{})
	require.NoError(t, err)
	c.Set("billing_pricing_group", info.UsingGroup)
	reservation := &imageReservation{held: price.QuotaToPreConsume, limit: 1_000_000}
	info.Billing = reservation
	c.Set("auto_group", "second")
	require.Nil(t, PrepareRequestBillingForSelectedGroup(c, info))
	require.NotNil(t, info.TieredBillingSnapshot)
	assert.Contains(t, info.TieredBillingSnapshot.ExprString, "0.03")
	want, err := billingexpr.QuotaRoundStrict(0.03 * common.QuotaPerUnit)
	require.NoError(t, err)
	assert.Equal(t, want, reservation.held, "top up before sending to the more expensive group")

	setRules(strings.ReplaceAll(initial, "0.03", "0.07"))
	require.Nil(t, PrepareRequestBillingForSelectedGroup(c, info))
	ok, quota, result := service.TryTieredSettle(info, billingexpr.TokenParams{})
	require.True(t, ok)
	require.NotNil(t, result)
	assert.Equal(t, want, quota, "an in-flight request retains its selected group's price")

	c.Set("auto_group", "fallback")
	require.Nil(t, PrepareRequestBillingForSelectedGroup(c, info))
	assert.Nil(t, info.TieredBillingSnapshot, "a group without an override must return to global pricing")
	assert.InDelta(t, 0.02, info.PriceData.ModelPrice, 1e-12)
	assert.False(t, c.GetBool("group_model_pricing_applied"))

	// A failed reservation blocks the new attempt instead of serving it at the old price.
	setRules(initial)
	reservation.limit = reservation.held
	setRules(strings.ReplaceAll(initial, "0.03", "0.09"))
	c.Set("auto_group", "second")
	apiErr := PrepareRequestBillingForSelectedGroup(c, info)
	require.NotNil(t, apiErr)
	assert.True(t, types.IsSkipRetryError(apiErr))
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

func TestImageRequestReservesFinalQuantityBeforeUpstream(t *testing.T) {
	service.InitHttpClient()
	for _, tc := range []struct {
		name, body                                    string
		tiered, passThrough, insufficient, retryReset bool
		override                                      any
		count, status                                 int
	}{
		{name: "top-level count", body: `{"model":"gpt-image-2","n":2,"parameters":{}}`, count: 2},
		{name: "legacy channel quantity override", body: `{"model":"gpt-image-2","n":1}`, override: 4, count: 4},
		{name: "expression channel quantity override", body: `{"model":"gpt-image-2","n":1}`, override: 4, count: 4, tiered: true},
		{name: "pass-through quantity", body: `{"model":"gpt-image-2","n":2,"parameters":{}}`, count: 2, passThrough: true},
		{name: "oversized override rejected", body: `{"model":"gpt-image-2","n":1}`, override: 129, status: http.StatusBadRequest},
		{name: "insufficient reservation blocks upstream", body: `{"model":"gpt-image-2","n":1}`, override: 4, count: 4, insufficient: true, status: http.StatusForbidden},
		{name: "retry drops the previous attempt's quantity", body: `{"model":"gpt-image-2","n":1}`, count: 1, retryReset: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			received := make(chan []byte, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err == nil {
					received <- body
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadGateway)
				_, _ = io.WriteString(w, `{"error":{"message":"fixture upstream failure","type":"upstream_error"}}`)
			}))
			t.Cleanup(upstream.Close)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(tc.body))
			c.Request.Header.Set("Content-Type", "application/json")
			common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeOpenAI)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, upstream.URL)
			common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{PassThroughBodyEnabled: tc.passThrough})
			if tc.override != nil {
				common.SetContextKey(c, constant.ContextKeyChannelParamOverride, map[string]any{"operations": []any{map[string]any{"path": "n", "mode": "set", "value": tc.override}}})
			}
			request, err := helper.GetAndValidOpenAIImageRequest(c, relayconstant.RelayModeImagesGenerations)
			require.NoError(t, err)
			reservation := &imageReservation{held: 20000, limit: 500000}
			if tc.insufficient {
				reservation.limit = reservation.held
			}
			info := &relaycommon.RelayInfo{Request: request, OriginModelName: "gpt-image-2", RelayMode: relayconstant.RelayModeImagesGenerations,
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
			body := <-received
			assert.Equal(t, int64(tc.count), gjson.GetBytes(body, "n").Int())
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

// Pass-through must retain provider extensions and file bytes while applying
// the selected channel's model mapping, including a retry on another channel.
func TestImageMultipartPassThroughModelMapping(t *testing.T) {
	service.InitHttpClient()
	settings := model_setting.GetGlobalSettings()
	oldGlobal, oldDisk := settings.PassThroughRequestEnabled, common.GetDiskCacheConfig()
	t.Cleanup(func() {
		settings.PassThroughRequestEnabled = oldGlobal
		common.SetDiskCacheConfig(oldDisk)
	})
	type partData struct {
		header textproto.MIMEHeader
		body   []byte
	}
	parts := []partData{
		{header: textproto.MIMEHeader{"Content-Disposition": {`form-data; name="model"`}, "Content-Transfer-Encoding": {"quoted-printable"}, "Content-Length": {"15"}}, body: []byte("gpt-image-1k-th")},
		{header: textproto.MIMEHeader{"Content-Disposition": {`form-data; name="prompt"`}}, body: []byte("edit the supplied reference")},
		{header: textproto.MIMEHeader{"Content-Disposition": {`form-data; name="model"`}}, body: []byte("second-client-alias")},
		{header: textproto.MIMEHeader{"Content-Disposition": {`form-data; name="model"; filename=""`}}, body: []byte("empty-filename-client-alias")},
		{header: textproto.MIMEHeader{"Content-Disposition": {`form-data; name="n"`}}, body: []byte("1")},
		{header: textproto.MIMEHeader{"Content-Disposition": {`form-data; name="output_format"`}}, body: []byte("gif")},
		{header: textproto.MIMEHeader{"Content-Disposition": {`form-data; name="frame_count"`}}, body: []byte("4")},
		{header: textproto.MIMEHeader{"Content-Disposition": {`form-data; name="frame_duration_ms"`}}, body: []byte("120")},
		{header: textproto.MIMEHeader{"Content-Disposition": {`form-data; name="metadata"`}}, body: []byte(`{"enabled":false,"amount":0}`)},
		{header: textproto.MIMEHeader{"Content-Disposition": {`form-data; name="tag"`}}, body: []byte("first")},
		{header: textproto.MIMEHeader{"Content-Disposition": {`form-data; name="tag"`}}, body: []byte("second")},
		{header: textproto.MIMEHeader{"Content-Disposition": {`form-data; name="image[]"; filename="one.png"`}, "Content-Type": {"image/png"}, "X-File-Metadata": {"first"}}, body: []byte{0x89, 'P', 'N', 'G', 0, 0xff, '\r', '\n'}},
		{header: textproto.MIMEHeader{"Content-Disposition": {`form-data; name="image[]"; filename="two.png"`}, "Content-Type": {"image/png"}, "Content-Transfer-Encoding": {"quoted-printable"}}, body: []byte("raw=3Dbytes=0A")},
		{header: textproto.MIMEHeader{"Content-Disposition": {`form-data; name="model"; filename="reference.bin"`}, "Content-Type": {"application/octet-stream"}}, body: []byte("this model-named file must not change")},
	}
	var input bytes.Buffer
	writer := multipart.NewWriter(&input)
	require.NoError(t, writer.SetBoundary("image-mapping-test-boundary"))
	for _, part := range parts {
		out, err := writer.CreatePart(part.header)
		require.NoError(t, err)
		_, err = out.Write(part.body)
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	original := bytes.Clone(input.Bytes())
	contentType := writer.FormDataContentType()

	for _, tc := range []struct {
		name         string
		disk, global bool
	}{
		{name: "channel pass-through in memory"},
		{name: "global pass-through with disk spool", disk: true, global: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cacheDir := t.TempDir()
			common.SetDiskCacheConfig(common.DiskCacheConfig{Enabled: tc.disk, ThresholdMB: 0, MaxSizeMB: 64, Path: cacheDir})
			settings.PassThroughRequestEnabled = tc.global
			type submission struct {
				body        []byte
				contentType string
				length      int64
			}
			received := make(chan submission, 3)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err == nil {
					received <- submission{body: body, contentType: r.Header.Get("Content-Type"), length: r.ContentLength}
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadGateway)
				_, _ = io.WriteString(w, `{"error":{"message":"retry fixture","type":"upstream_error"}}`)
			}))
			t.Cleanup(upstream.Close)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", bytes.NewReader(original))
			c.Request.Header.Set("Content-Type", contentType)
			common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeOpenAI)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, upstream.URL)
			common.SetContextKey(c, constant.ContextKeyOriginalModel, "gpt-image-1k-th")
			common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{PassThroughBodyEnabled: !tc.global})
			request, err := helper.GetAndValidOpenAIImageRequest(c, relayconstant.RelayModeImagesEdits)
			require.NoError(t, err)
			t.Cleanup(func() {
				common.CleanupBodyStorage(c)
				if c.Request.MultipartForm != nil {
					require.NoError(t, c.Request.MultipartForm.RemoveAll())
				}
			})
			info := &relaycommon.RelayInfo{Request: request, OriginModelName: "gpt-image-1k-th", RelayMode: relayconstant.RelayModeImagesEdits,
				RequestURLPath: c.Request.URL.Path,
				PriceData:      hosttypes.PriceData{UsePrice: true, ModelPrice: 0.04, GroupRatioInfo: hosttypes.GroupRatioInfo{GroupRatio: 1}},
			}
			for attempt, mapped := range []string{"gpt-image-2", "gpt-image-2.6", ""} {
				if mapped == "" {
					c.Set("model_mapping", "{}")
				} else {
					c.Set("model_mapping", fmt.Sprintf(`{"gpt-image-1k-th":%q}`, mapped))
				}
				// A non-pass-through channel rebuilds the form before a retry.
				c.Request.Header.Set("Content-Type", "multipart/form-data; boundary=previous-channel-boundary")
				if attempt == 1 {
					c.Request.Header.Set("Content-Type", "application/json")
				}
				info.Billing = &imageReservation{held: 20000, limit: 500000}
				apiErr := ImageHelper(c, info)
				require.NotNil(t, apiErr)
				require.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
				require.Len(t, received, 1)
				got := <-received
				assert.Equal(t, contentType, got.contentType, "the boundary remains valid for retries")
				assert.EqualValues(t, len(got.body), got.length)
				if mapped == "" {
					assert.Equal(t, original, got.body, "unmapped pass-through is byte-for-byte unchanged")
				}
				_, params, err := mime.ParseMediaType(got.contentType)
				require.NoError(t, err)
				reader := multipart.NewReader(bytes.NewReader(got.body), params["boundary"])
				for _, expected := range parts {
					part, err := reader.NextRawPart()
					require.NoError(t, err)
					data, err := io.ReadAll(part)
					require.NoError(t, err)
					wantHeader := expected.header
					if mapped != "" && part.FormName() == "model" && part.FileName() == "" {
						assert.Equal(t, mapped, string(data))
						wantHeader = textproto.MIMEHeader(http.Header(wantHeader).Clone())
						wantHeader.Del("Content-Length")
						wantHeader.Del("Content-Transfer-Encoding")
					} else {
						assert.Equal(t, expected.body, data, "file and extension payloads must not change")
					}
					assert.Equal(t, wantHeader, part.Header)
				}
				_, err = reader.NextRawPart()
				require.ErrorIs(t, err, io.EOF)
				storage, err := common.GetBodyStorage(c)
				require.NoError(t, err)
				raw, err := storage.Bytes()
				require.NoError(t, err)
				assert.Equal(t, original, raw, "a retry must read the original client body")
			}
			common.CleanupBodyStorage(c)
			if tc.disk {
				entries, err := os.ReadDir(common.GetDiskCacheDir())
				require.NoError(t, err)
				assert.Empty(t, entries, "all rebuilt outbound spools must be closed")
			}
		})
	}
}

func TestImageMultipartMappingRejectsInvalidBodyBeforeSubmission(t *testing.T) {
	service.InitHttpClient()
	for _, tc := range []struct {
		name, contentType, body string
		n                       uint
	}{
		{name: "missing boundary", contentType: "multipart/form-data", body: "not a multipart form", n: 1},
		{name: "truncated file", contentType: "multipart/form-data; boundary=fixture", body: "--fixture\r\nContent-Disposition: form-data; name=\"image\"; filename=\"input.png\"\r\n\r\ntruncated", n: 1},
		{name: "oversized count", contentType: "multipart/form-data; boundary=fixture", body: "--fixture--\r\n", n: dto.MaxImageN + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			submitted := false
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				submitted = true
				w.WriteHeader(http.StatusBadGateway)
			}))
			t.Cleanup(upstream.Close)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", strings.NewReader(tc.body))
			c.Request.Header.Set("Content-Type", tc.contentType)
			common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeOpenAI)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, upstream.URL)
			common.SetContextKey(c, constant.ContextKeyOriginalModel, "gpt-image-1k-th")
			common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{PassThroughBodyEnabled: true})
			c.Set("model_mapping", `{"gpt-image-1k-th":"gpt-image-2"}`)
			request := &dto.ImageRequest{Model: "gpt-image-1k-th", N: common.GetPointer(tc.n)}
			info := &relaycommon.RelayInfo{Request: request, OriginModelName: request.Model, RelayMode: relayconstant.RelayModeImagesEdits,
				RequestURLPath: c.Request.URL.Path, Billing: &imageReservation{held: 20000, limit: 500000},
				PriceData: hosttypes.PriceData{UsePrice: true, ModelPrice: 0.04, GroupRatioInfo: hosttypes.GroupRatioInfo{GroupRatio: 1}},
			}
			t.Cleanup(func() { common.CleanupBodyStorage(c) })
			apiErr := ImageHelper(c, info)
			require.NotNil(t, apiErr)
			assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
			assert.True(t, types.IsSkipRetryError(apiErr))
			assert.False(t, submitted)
		})
	}
}
