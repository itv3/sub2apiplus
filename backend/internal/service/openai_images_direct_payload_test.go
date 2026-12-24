package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 上游使用单一构造器；Plus 将正文和端点分开解析。测试直接使用当前版本的生产实现，
// 不复制上游构造器，也不在测试里补写原实现没有输出的字段。
func activeImageEndpointForTest(t *testing.T, endpoint string) string {
	t.Helper()
	target, err := buildCodexEndpointURLForMode(officialClientProfileModeActive, endpoint, officialCodexEndpointURLInput{})
	require.NoError(t, err)
	return target.String()
}

func TestCodexDirectImagesMultipartEdit(t *testing.T) {
	for _, unsupported := range []string{"", "mask", "input_fidelity", "blank_prompt"} {
		t.Run("multipart_"+unsupported, func(t *testing.T) {
			var body bytes.Buffer
			w := multipart.NewWriter(&body)
			prompt := "  编辑  "
			if unsupported == "blank_prompt" {
				prompt = "  "
			}
			for key, value := range map[string]string{"model": "gpt-image-2.5-sunburst", "prompt": prompt, "quality": "xhigh", "n": "2", "output_format": "webp", "output_compression": "75", "partial_images": "2"} {
				require.NoError(t, w.WriteField(key, value))
			}
			if unsupported == "input_fidelity" {
				require.NoError(t, w.WriteField("input_fidelity", "high"))
			}
			parts := []string{"image[]", "image[]"}
			if unsupported == "mask" {
				parts = append(parts, "mask")
			}
			for idx, field := range parts {
				header := textproto.MIMEHeader{}
				header.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename="image.png"`, field))
				header.Set("Content-Type", "image/png")
				part, err := w.CreatePart(header)
				require.NoError(t, err)
				_, err = part.Write([]byte{byte(idx + 1)})
				require.NoError(t, err)
			}
			require.NoError(t, w.Close())
			c, rec := newOpenAIImagesTestContext(t, body.Bytes())
			c.Request.URL.Path = "/v1/images/edits"
			c.Request.Header.Set("Content-Type", w.FormDataContentType())
			upstream := &httpUpstreamRecorder{resp: openAIImagesJSONResponse()}
			svc := newOpenAIImagesTestService(upstream)
			parsed, err := svc.ParseOpenAIImagesRequest(c, body.Bytes())
			if unsupported == "blank_prompt" && err != nil {
				require.ErrorContains(t, err, "prompt is required")
				require.Empty(t, upstream.requests)
				return
			}
			require.NoError(t, err)
			result, err := svc.ForwardImages(WithOpenAIImagesEndpoint(context.Background()), c, directImagesTestAccount(), body.Bytes(), parsed, "")
			if unsupported != "" {
				require.Error(t, err)
				require.Nil(t, result)
				require.Empty(t, upstream.requests)
				if unsupported == "blank_prompt" {
					require.ErrorContains(t, err, "prompt is required")
				} else {
					require.Equal(t, http.StatusBadRequest, rec.Code)
					require.Equal(t, unsupported, gjson.GetBytes(rec.Body.Bytes(), "error.param").String())
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, 1, result.ImageCount)
			require.Len(t, upstream.requests, 1)
			require.Equal(t, "https://chatgpt.com/backend-api/codex/images/edits", upstream.lastReq.URL.String())
			require.Equal(t, prompt, gjson.GetBytes(upstream.lastBody, "prompt").String())
			require.Equal(t, "xhigh", gjson.GetBytes(upstream.lastBody, "quality").String())
			images := gjson.GetBytes(upstream.lastBody, "images").Array()
			require.Len(t, images, 2)
			require.Equal(t, "data:image/png;base64,AQ==", images[0].Get("image_url").String())
			require.Equal(t, "data:image/png;base64,Ag==", images[1].Get("image_url").String())
			for _, field := range []string{"mask", "input_fidelity", "n", "output_format", "output_compression", "partial_images", "tools"} {
				require.False(t, gjson.GetBytes(upstream.lastBody, field).Exists(), field)
			}
		})
	}
}

func TestCodexDirectImagesPricingAndUsage(t *testing.T) {
	prices := &PricingService{pricingData: map[string]*LiteLLMModelPricing{"gpt-image-2": {InputCostPerToken: 1}}}
	for _, model := range []string{"gpt-image-2.5-flare", "gpt-image-2.5-sunburst", "gpt-image-2.5-flare-2026-09-08", "gpt-image-2.5-sunburst-2026-09-08", "gpt-image-2.6-flare", "gpt-image-2.6-sunburst"} {
		price := prices.matchOpenAIModel(model)
		require.Equal(t, 5e-6, price.InputCostPerToken)
		require.Equal(t, 8e-6, price.InputCostPerImageToken)
		require.Equal(t, 30e-6, price.OutputCostPerImageToken)
		require.Equal(t, 2e-6, price.CacheReadInputImageTokenCost)
	}
	body, err := os.ReadFile("../../resources/model-pricing/model_prices_and_context_window.json")
	require.NoError(t, err)
	var catalog map[string]LiteLLMModelPricing
	require.NoError(t, json.Unmarshal(body, &catalog))
	require.Equal(t, 2e-6, catalog["gpt-image-2.5-flare"].CacheReadInputImageTokenCost)
	usage, ok := codexDirectImagesUsage([]byte(`{"usage":{"input_tokens":100,"input_tokens_details":{"text_tokens":20,"image_tokens":80,"cached_tokens":50,"cached_tokens_details":{"text_tokens":10,"image_tokens":40}},"output_tokens":200}}`))
	require.True(t, ok)
	require.Equal(t, 40, usage.ImageCacheReadTokens)
	require.Equal(t, 200, usage.ImageOutputTokens)
	tokens := UsageTokens{InputTokens: usage.InputTokens - usage.CacheReadInputTokens, ImageInputTokens: usage.ImageInputTokens - usage.ImageCacheReadTokens, CacheReadTokens: usage.CacheReadInputTokens, ImageCacheReadTokens: usage.ImageCacheReadTokens, OutputTokens: usage.OutputTokens, ImageOutputTokens: usage.ImageOutputTokens}
	price := &ModelPricing{InputPricePerToken: 5e-6, ImageInputPricePerToken: 8e-6, CacheReadPricePerToken: 1.25e-6, ImageCacheReadPricePerToken: 2e-6, ImageOutputPricePerToken: 30e-6}
	cost := (&BillingService{}).computeTokenBreakdown(price, tokens, 1, "", false)
	require.InDelta(t, 10*5e-6, cost.InputCost, 1e-12)
	require.InDelta(t, 40*8e-6, cost.ImageInputCost, 1e-12)
	require.InDelta(t, 10*1.25e-6+40*2e-6, cost.CacheReadCost, 1e-12)
	require.InDelta(t, 200*30e-6, cost.ImageOutputCost, 1e-12)
	unknown, _ := codexDirectImagesUsage([]byte(`{"usage":{"input_tokens":100,"input_tokens_details":{"image_tokens":80,"cached_tokens":50},"output_tokens":200}}`))
	require.Zero(t, unknown.ImageCacheReadTokens, "不能根据总缓存量推测图片缓存占比")
}

// 不依赖只在 unit 构建下存在的限流夹具，默认构建也检查模型与账号级冷却。
type imagesCooldownCall struct {
	accountID int64
	scope     string
}
type imagesCooldownRecorder struct {
	AccountRepository
	tempCalls           int
	modelRateLimitCalls []imagesCooldownCall
}

func (r *imagesCooldownRecorder) SetTempUnschedulable(context.Context, int64, time.Time, string) error {
	r.tempCalls++
	return nil
}
func (r *imagesCooldownRecorder) SetModelRateLimit(_ context.Context, id int64, scope string, _ time.Time, _ ...string) error {
	r.modelRateLimitCalls = append(r.modelRateLimitCalls, imagesCooldownCall{id, scope})
	return nil
}

func TestCodexImagesLunaErrorDoesNotCoolImageAccount(t *testing.T) {
	const imageModel = "gpt-image-1"
	for _, tc := range []struct {
		name, driver, rejected string
		cooldown               bool
	}{
		{"主控拒绝", "gpt-5.6-luna", "gpt-5.6-luna", false},
		{"实际图片模型拒绝", "gpt-5.6-luna", imageModel, true},
		{"主控与图片模型同名", imageModel, imageModel, true},
		{"主控配置为另一个图片模型", "gpt-image-2", "gpt-image-2", false},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%t", tc.name, stream), func(t *testing.T) {
				t.Setenv("SUB2API_IMAGES_MAIN_MODEL", tc.driver)
				body := []byte(fmt.Sprintf(`{"model":%q,"prompt":"draw","stream":%t}`, imageModel, stream))
				c, rec := newOpenAIImagesTestContext(t, body)
				var calls int
				upstream := &codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
					calls++
					require.Equal(t, "/backend-api/codex/images/generations", req.URL.Path)
					msg := fmt.Sprintf("The '%s' model is not supported when using Codex with a ChatGPT account.", tc.rejected)
					payload := fmt.Sprintf(`{"error":{"type":"invalid_request_error","message":%q}}`, msg)
					return &http.Response{StatusCode: 400, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(payload))}, nil
				}}
				repo := &imagesCooldownRecorder{}
				svc := newOpenAIImagesTestService(upstream)
				svc.accountRepo = repo
				svc.rateLimitService = &RateLimitService{accountRepo: repo}
				parsed, err := svc.ParseOpenAIImagesRequest(c, body)
				require.NoError(t, err)
				account := directImagesTestAccount()
				result, err := svc.ForwardImages(WithOpenAIImagesEndpoint(context.Background()), c, account, body, parsed, "")
				require.Nil(t, result)
				require.Equal(t, 1, calls)
				require.Zero(t, repo.tempCalls)
				var failover *UpstreamFailoverError
				if tc.cooldown {
					require.ErrorAs(t, err, &failover)
					require.Len(t, repo.modelRateLimitCalls, 1)
					require.Equal(t, account.ID, repo.modelRateLimitCalls[0].accountID)
					require.Equal(t, imageModel, repo.modelRateLimitCalls[0].scope)
					return
				}
				var upstreamErr *OpenAIImagesUpstreamError
				require.ErrorAs(t, err, &upstreamErr)
				require.Equal(t, http.StatusBadRequest, rec.Code)
				require.Contains(t, rec.Body.String(), tc.rejected)
				require.NotErrorAs(t, err, &failover)
				require.Empty(t, repo.modelRateLimitCalls)
			})
		}
	}
}

func TestCodexDirectImagesShadowCredentials(t *testing.T) {
	parent := directImagesTestAccount()
	parent.Status = StatusActive
	shadow := &Account{ID: 99, ParentAccountID: &parent.ID, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	body := []byte(`{"model":"gpt-image-2","prompt":"draw"}`)
	c, _ := newOpenAIImagesTestContext(t, body)
	upstream := &httpUpstreamRecorder{resp: openAIImagesJSONResponse()}
	svc := newOpenAIImagesTestService(upstream)
	svc.accountRepo = newStubCredRepo(parent)
	parsed, err := svc.ParseOpenAIImagesRequest(c, body)
	require.NoError(t, err)
	_, err = svc.ForwardImages(context.Background(), c, shadow, body, parsed, "")
	require.NoError(t, err)
	require.Equal(t, "Bearer test-token", upstream.lastReq.Header.Get("Authorization"))
	require.Equal(t, "test-account", upstream.lastReq.Header.Get("Chatgpt-Account-Id"))
	require.Equal(t, "/backend-api/codex/images/generations", upstream.lastReq.URL.Path)
}
