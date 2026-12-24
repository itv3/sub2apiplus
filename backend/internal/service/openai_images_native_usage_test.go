package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOpenAIGatewayServiceForwardImages_APIKeyStreamImageUsageSnapshots(t *testing.T) {
	const first = `"usage":{"input_tokens":10,"output_tokens":8,"output_tokens_details":{"image_tokens":6},"cache_read_tokens":5,"input_tokens_details":{"image_tokens":4,"cached_tokens_details":{"image_tokens":3,"text_tokens":2}}}`
	const onlyDetails = `"usage":{"input_tokens":10,"input_tokens_details":{"image_tokens":4,"cached_tokens_details":{"image_tokens":3,"text_tokens":2}}}`
	const initialLimitsLater = `"usage":{"input_tokens_details":{"cached_tokens_details":{"image_tokens":3,"text_tokens":2}}}`
	for _, tc := range []struct {
		name, initial, final string
		want                 OpenAIUsage
	}{
		{"重复快照不累加", first, first, OpenAIUsage{InputTokens: 10, OutputTokens: 8, ImageInputTokens: 4, ImageOutputTokens: 6, CacheReadInputTokens: 5, ImageCacheReadTokens: 3}},
		{"缺失和无效值保留已报告字段", first, `"usage":{"input_tokens_details":{"image_tokens":null,"cached_tokens_details":{"image_tokens":-1}},"output_tokens_details":{"image_tokens":null}}`, OpenAIUsage{InputTokens: 10, OutputTokens: 8, ImageInputTokens: 4, ImageOutputTokens: 6, CacheReadInputTokens: 5, ImageCacheReadTokens: 3}},
		{"总缓存及图片输出的明确零覆盖前值", first, `"usage":{"output_tokens_details":{"image_tokens":-0},"cache_read_tokens":0}`, OpenAIUsage{InputTokens: 10, OutputTokens: 8, ImageInputTokens: 4}},
		{"图片缓存归零不清空最近已报告的总缓存", first, `"usage":{"input_tokens_details":{"cached_tokens_details":{"image_tokens":0}}}`, OpenAIUsage{InputTokens: 10, OutputTokens: 8, ImageInputTokens: 4, ImageOutputTokens: 6, CacheReadInputTokens: 5}},
		{"没有汇总时保留另一类缓存明细", onlyDetails, `"usage":{"input_tokens_details":{"cached_tokens_details":{"image_tokens":0}}}`, OpenAIUsage{InputTokens: 10, ImageInputTokens: 4, CacheReadInputTokens: 2}},
		{"缓存明细先于上限到达", initialLimitsLater, `"usage":{"input_tokens":10,"input_tokens_details":{"image_tokens":4}}`, OpenAIUsage{InputTokens: 10, ImageInputTokens: 4, CacheReadInputTokens: 5, ImageCacheReadTokens: 3}},
		{"图片输入明确零不被工具覆盖", first, `"usage":{"input_tokens_details":{"image_tokens":0}},"tool_usage":{"image_gen":{"input_tokens_details":{"image_tokens":9}}}`, OpenAIUsage{InputTokens: 10, OutputTokens: 8, ImageOutputTokens: 6, CacheReadInputTokens: 5}},
		{"以新总缓存限制上帧图片缓存", first, `"usage":{"cache_read_tokens":2}`, OpenAIUsage{InputTokens: 10, OutputTokens: 8, ImageInputTokens: 4, ImageOutputTokens: 6, CacheReadInputTokens: 2, ImageCacheReadTokens: 2}},
		{"以新输入总量重算上限", first, `"usage":{"input_tokens":1}`, OpenAIUsage{InputTokens: 1, OutputTokens: 8, ImageInputTokens: 1, ImageOutputTokens: 6, CacheReadInputTokens: 1, ImageCacheReadTokens: 1}},
		{"普通输出不冒充图片输出", `"usage":{"prompt_tokens":10,"completion_tokens":7}`, `"usage":{"output_tokens":12}`, OpenAIUsage{InputTokens: 10, OutputTokens: 12}},
		{"包装独立推理用量不计为图片", `"usage":{"input_tokens":10}`, `"response":{"usage":{"input_tokens":10,"output_tokens":0,"total_tokens":15,"output_tokens_details":{"reasoning_tokens":5}}}`, OpenAIUsage{InputTokens: 10, OutputTokens: 5}},
		{"包装已包含推理用量时不重复加", `"usage":{"input_tokens":10}`, `"response":{"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15,"output_tokens_details":{"reasoning_tokens":5}}}`, OpenAIUsage{InputTokens: 10, OutputTokens: 5}},
		{"包装推理缺少总量证明时不补记", `"usage":{"input_tokens":10}`, `"response":{"usage":{"input_tokens":10,"output_tokens":0,"output_tokens_details":{"reasoning_tokens":5}}}`, OpenAIUsage{InputTokens: 10}},
		{"缺同帧输入不能推断推理独立", `"usage":{"input_tokens":10}`, `"response":{"usage":{"output_tokens":5,"total_tokens":15,"output_tokens_details":{"reasoning_tokens":5}}}`, OpenAIUsage{InputTokens: 10, OutputTokens: 5}},
		{"缺同帧输出不能用推理覆盖旧值", `"usage":{"input_tokens":10,"output_tokens":7}`, `"response":{"usage":{"input_tokens":10,"total_tokens":15,"output_tokens_details":{"reasoning_tokens":5}}}`, OpenAIUsage{InputTokens: 10, OutputTokens: 7}},
		{"无效输入不可冒充零", `"usage":{"input_tokens":10}`, `"response":{"usage":{"input_tokens":null,"output_tokens":5,"total_tokens":15,"output_tokens_details":{"reasoning_tokens":5}}}`, OpenAIUsage{InputTokens: 10, OutputTokens: 5}},
		{"旧式明确零和总量共同证明独立推理", `"usage":{}`, `"response":{"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":5,"completion_tokens_details":{"reasoning_tokens":5}}}`, OpenAIUsage{OutputTokens: 5}},
		{"无效推理数字不能参与补记", `"usage":{}`, `"response":{"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":20,"output_tokens_details":{"reasoning_tokens":"5"}}}`, OpenAIUsage{InputTokens: 10, OutputTokens: 5}},
		{"旧式字段优先于工具补值", `"usage":{"input_tokens":10}`, `"usage":{"prompt_tokens_details":{"image_tokens":3},"completion_tokens_details":{"image_tokens":4}},"tool_usage":{"image_gen":{"input_tokens_details":{"image_tokens":7},"output_tokens_details":{"image_tokens":8}}}`, OpenAIUsage{InputTokens: 10, ImageInputTokens: 3, ImageOutputTokens: 4}},
		{"同帧现代总量为零时保留有效旧式别名", first, `"usage":{"input_tokens":0,"prompt_tokens":10,"output_tokens":0,"completion_tokens":7}`, OpenAIUsage{InputTokens: 10, OutputTokens: 7, ImageInputTokens: 4, ImageOutputTokens: 6, CacheReadInputTokens: 5, ImageCacheReadTokens: 3}},
		{"总量明确为零且没有正别名仍清零", first, `"usage":{"input_tokens":0,"prompt_tokens":null,"output_tokens":0,"completion_tokens":0,"output_tokens_details":{"image_tokens":0}}`, OpenAIUsage{}},
		{"空帧之后无 usage 的工具补齐图片明细", `"usage":{"input_tokens":10}`, `"tool_usage":{"image_gen":{"input_tokens_details":{"image_tokens":3},"output_tokens_details":{"image_tokens":4}}}`, OpenAIUsage{InputTokens: 10, ImageInputTokens: 3, ImageOutputTokens: 4}},
		{"后帧工具不覆盖先前独立报告的零", `"usage":{"input_tokens":10,"input_tokens_details":{"image_tokens":0},"output_tokens_details":{"image_tokens":0}}`, `"usage":{},"tool_usage":{"image_gen":{"input_tokens_details":{"image_tokens":3},"output_tokens_details":{"image_tokens":4}}}`, OpenAIUsage{InputTokens: 10}},
		{"后帧明确图片明细可覆盖先前工具值", `"usage":{"input_tokens":10},"tool_usage":{"image_gen":{"input_tokens_details":{"image_tokens":3},"output_tokens_details":{"image_tokens":4}}}`, `"usage":{"input_tokens_details":{"image_tokens":0},"output_tokens_details":{"image_tokens":2}}`, OpenAIUsage{InputTokens: 10, ImageOutputTokens: 2}},
		{"已选用量对象不借用另一包装的工具值", `"usage":{"input_tokens":10}`, `"usage":{},"response":{"tool_usage":{"image_gen":{"input_tokens_details":{"image_tokens":3},"output_tokens_details":{"image_tokens":4}}}}`, OpenAIUsage{InputTokens: 10}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"gpt-image-2","prompt":"draw","stream":true}`)
			c, rec := newOpenAIImagesTestContext(t, body)
			wire := ": heartbeat\r\n" +
				"data: {\"type\":\"image_generation.partial_image\"," + tc.initial + "}\r\n\r\n" +
				"data: {\"type\":\"image_generation.partial_image\"}\r\n\r\n" +
				"event: image_generation.completed\r\nid: opaque\r\n" +
				"data: {\"type\":\"image_generation.completed\",\"b64_json\":\"AA==\"," + tc.final + "}\r\n\r\n" +
				"data: [DONE]\r\n\r\n"
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(wire)),
			}}
			svc := newOpenAIImagesTestService(upstream)
			parsed, err := svc.ParseOpenAIImagesRequest(c, body)
			require.NoError(t, err)
			result, err := svc.ForwardImages(context.Background(), c, newOpenAIImagesAPIKeyAccount(), body, parsed, "")
			require.NoError(t, err)
			require.Len(t, upstream.requests, 1)
			require.Equal(t, "/v1/images/generations", upstream.requests[0].URL.Path)
			require.Equal(t, wire, rec.Body.String(), "计量不得改写透传字节")
			require.True(t, result.Stream)
			require.Equal(t, 1, result.ImageCount)
			require.Equal(t, tc.want, result.Usage)
		})
	}
}

func TestOpenAIGatewayServiceForwardImages_ManagedAppliesChannelThenAccountModel(t *testing.T) {
	for _, accountType := range []string{AccountTypeOAuth, AccountTypeSetupToken} {
		for _, tc := range []struct {
			name, channel, match, wantModel string
		}{
			{"账号映射", "", "gpt-image-2", "gpt-image-2"},
			{"渠道之后应用账号映射", "gpt-image-2.5-flare", "gpt-image-2.5-flare", "gpt-image-2.5-flare"},
		} {
			t.Run(accountType+"/"+tc.name, func(t *testing.T) {
				body := []byte(`{"model":"gpt-image-2","prompt":"draw","stream":true}`)
				c, rec := newOpenAIImagesTestContext(t, body)
				upstream := &httpUpstreamRecorder{resp: openAIImagesJSONResponse()}
				svc := newOpenAIImagesTestService(upstream)
				account := directImagesTestAccount()
				account.Type = accountType
				account.Credentials["model_mapping"] = map[string]any{tc.match: "gpt-image-2.6-flare"}
				parsed, err := svc.ParseOpenAIImagesRequest(c, body)
				require.NoError(t, err)
				result, err := svc.ForwardImages(context.Background(), c, account, body, parsed, tc.channel)
				require.NoError(t, err)
				require.Equal(t, tc.wantModel, result.Model)
				require.Equal(t, "gpt-image-2.6-flare", result.UpstreamModel)
				require.Equal(t, result.UpstreamModel, result.BillingModel)
				require.Len(t, upstream.requests, 1)
				require.Equal(t, "/backend-api/codex/images/generations", upstream.lastReq.URL.Path)
				require.Equal(t, "gpt-image-2.6-flare", gjson.GetBytes(upstream.lastBody, "model").String())
				require.False(t, gjson.GetBytes(upstream.lastBody, "stream").Exists())
				require.Contains(t, rec.Body.String(), "event: image_generation.completed")
			})
		}
	}
}

// openaiImagesNativeUsageChannelRepo 为单渠道限制用例提供最小渠道仓库桩，
// 避免在默认构建标签下依赖 //go:build unit 中的测试辅助函数。
type openaiImagesNativeUsageChannelRepo struct {
	ChannelRepository
	channels       []Channel
	groupPlatforms map[int64]string
}

func (r *openaiImagesNativeUsageChannelRepo) ListAll(context.Context) ([]Channel, error) {
	return r.channels, nil
}

func (r *openaiImagesNativeUsageChannelRepo) GetGroupPlatforms(context.Context, []int64) (map[int64]string, error) {
	return r.groupPlatforms, nil
}

func TestOpenAIGatewayServiceForwardImages_ManagedRejectsRestrictedMappedImageModel(t *testing.T) {
	body := []byte(`{"model":"gpt-image-2","prompt":"draw"}`)
	c, _ := newOpenAIImagesTestContext(t, body)
	groupID := int64(10)
	c.Set("api_key", &APIKey{ID: 1, GroupID: &groupID})
	upstream := &httpUpstreamRecorder{resp: openAIImagesJSONResponse()}
	svc := newOpenAIImagesTestService(upstream)
	svc.channelService = NewChannelService(&openaiImagesNativeUsageChannelRepo{
		channels: []Channel{{
			ID: 1, Status: StatusActive, GroupIDs: []int64{groupID}, RestrictModels: true,
			BillingModelSource: BillingModelSourceUpstream,
			ModelPricing:       []ChannelModelPricing{{Platform: PlatformOpenAI, Models: []string{"gpt-image-2"}}},
		}},
		groupPlatforms: map[int64]string{groupID: PlatformOpenAI},
	}, nil, nil, nil, nil)
	account := directImagesTestAccount()
	account.Credentials["model_mapping"] = map[string]any{"gpt-image-2": "gpt-image-2.5-flare"}
	parsed, err := svc.ParseOpenAIImagesRequest(c, body)
	require.NoError(t, err)
	result, err := svc.ForwardImages(context.Background(), c, account, body, parsed, "")
	require.ErrorContains(t, err, "is restricted by the channel")
	require.Nil(t, result)
	require.Empty(t, upstream.requests)
}

func TestOpenAIGatewayServiceForwardImages_ShadowKeepsRouteAndResolvesCredentials(t *testing.T) {
	for _, name := range []string{"有效母账号", "缺少仓库", "母账号不存在", "母账号类型错误", "二级影子", "母账号已停用"} {
		t.Run(name, func(t *testing.T) {
			body := []byte(`{"model":"gpt-image-2","prompt":"draw"}`)
			c, _ := newOpenAIImagesTestContext(t, body)
			parent := directImagesTestAccount()
			parent.Status = StatusActive
			parent.Concurrency = 17
			parentID := parent.ID
			shadow := &Account{ID: 99, ParentAccountID: &parentID, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 4,
				Credentials: map[string]any{"model_mapping": map[string]any{"gpt-image-2": "gpt-image-2.5-flare"}}}
			repo := newStubCredRepo(parent)
			switch name {
			case "缺少仓库":
				repo = nil
			case "母账号不存在":
				repo = newStubCredRepo(nil)
			case "母账号类型错误":
				parent.Type = AccountTypeAPIKey
			case "二级影子":
				ancestor := int64(123)
				parent.ParentAccountID = &ancestor
			case "母账号已停用":
				parent.Status = StatusDisabled
			}
			calls := 0
			upstream := &codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, accountID int64, concurrency int) (*http.Response, error) {
				calls++
				require.Equal(t, "有效母账号", name, "无效授权不可触发发送")
				require.Equal(t, shadow.ID, accountID)
				require.Equal(t, shadow.Concurrency, concurrency)
				require.Equal(t, "/backend-api/codex/images/generations", req.URL.Path)
				require.Equal(t, "Bearer test-token", req.Header.Get("Authorization"))
				require.Equal(t, "test-account", req.Header.Get("Chatgpt-Account-Id"))
				return openAIImagesJSONResponse(), nil
			}}
			svc := newOpenAIImagesTestService(upstream)
			svc.accountRepo = repo
			parsed, err := svc.ParseOpenAIImagesRequest(c, body)
			require.NoError(t, err)
			result, err := svc.ForwardImages(context.Background(), c, shadow, body, parsed, "")
			if name == "有效母账号" {
				require.NoError(t, err)
				require.Equal(t, "gpt-image-2.5-flare", result.UpstreamModel)
				require.Equal(t, 1, calls)
			} else {
				require.Error(t, err)
				require.Nil(t, result)
				require.Zero(t, calls)
			}
			require.Empty(t, shadow.GetChatGPTAccountID(), "不得写回影子账号")
		})
	}
}

func TestOpenAIGatewayServiceForwardImages_ManagedJSONToolOnlyUsage(t *testing.T) {
	for _, accountType := range []string{AccountTypeOAuth, AccountTypeSetupToken} {
		for _, tc := range []struct {
			name, request string
			stream        bool
		}{
			{"流式下游", `{"model":"gpt-image-2","prompt":"draw","stream":true}`, true},
			{"同步下游", `{"model":"gpt-image-2","prompt":"draw"}`, false},
		} {
			t.Run(accountType+"/"+tc.name, func(t *testing.T) {
				body := []byte(tc.request)
				c, rec := newOpenAIImagesTestContext(t, body)
				upstream := &httpUpstreamRecorder{resp: &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(strings.NewReader(`{"created":1710000000,"data":[{"b64_json":"AA=="}],` +
						`"tool_usage":{"image_gen":{"input_tokens_details":{"image_tokens":3},"output_tokens_details":{"image_tokens":2}}}}`)),
				}}
				svc := newOpenAIImagesTestService(upstream)
				account := directImagesTestAccount()
				account.Type = accountType
				parsed, err := svc.ParseOpenAIImagesRequest(c, body)
				require.NoError(t, err)
				result, err := svc.ForwardImages(context.Background(), c, account, body, parsed, "")
				require.NoError(t, err)
				require.Len(t, upstream.requests, 1)
				require.Equal(t, "/backend-api/codex/images/generations", upstream.requests[0].URL.Path)
				require.NotContains(t, string(upstream.lastBody), `"stream"`, "受管上游仍只收完整 JSON")
				require.Equal(t, tc.stream, result.Stream)
				require.Equal(t, 1, result.ImageCount)
				if tc.stream {
					const event = "event: image_generation.completed\ndata: "
					require.True(t, strings.HasPrefix(rec.Body.String(), event), rec.Body.String())
					require.Contains(t, rec.Body.String(), `"b64_json":"AA=="`)
					require.NotContains(t, rec.Body.String(), `"usage"`, "不合成未报告的下游用量对象")
				} else {
					require.Contains(t, rec.Body.String(), `"b64_json":"AA=="`)
				}
				require.Equal(t, OpenAIUsage{ImageInputTokens: 3, ImageOutputTokens: 2}, result.Usage)
			})
		}
	}
}

func TestCodexDirectImagesStreamPreservesWrappedUsageClassification(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
		imageOutput  int
	}{
		{"顶层原生图片可推定", `"usage":{"output_tokens":7}`, 7},
		{"包装普通输出不可推定", `"response":{"usage":{"output_tokens":7}}`, 0},
		{"包装明确报告图片输出", `"data":{"response":{"usage":{"output_tokens":7,"output_tokens_details":{"image_tokens":2}}}}`, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newOpenAIImagesTestContext(t, nil)
			wire := "data: {\"type\":\"image_generation.completed\",\"b64_json\":\"AA==\"," + tc.fields + "}\n\n"
			resp := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(wire))}
			svc := newOpenAIImagesTestService(nil)
			usage, count, _, _, err := svc.handleOpenAIImagesStreamingResponse(resp, c, time.Now(), &OpenAIImagesRequest{Model: "gpt-image-2"})
			require.NoError(t, err)
			require.Equal(t, 1, count)
			require.Equal(t, 7, usage.OutputTokens)
			require.Equal(t, tc.imageOutput, usage.ImageOutputTokens)
		})
	}
}

func TestCodexDirectImagesStreamJSONFallbackAccountsForOriginalUsage(t *testing.T) {
	for _, tc := range []struct {
		name, fields, eventUsage string
		want                     OpenAIUsage
	}{
		{"包装分类保留", `"response":{"usage":{"output_tokens":7,"output_tokens_details":{"image_tokens":2}}}`, "", OpenAIUsage{OutputTokens: 7, ImageOutputTokens: 2}},
		{"包装普通输出不算图片", `"response":{"usage":{"output_tokens":7}}`, "", OpenAIUsage{OutputTokens: 7}},
		{"顶层工具分类优先于总量", `"usage":{"output_tokens":7},"tool_usage":{"image_gen":{"output_tokens_details":{"image_tokens":2}}}`, `,"usage":{"output_tokens":7}`, OpenAIUsage{OutputTokens: 7, ImageOutputTokens: 2}},
		{"工具单独报告图片输出", `"tool_usage":{"image_gen":{"output_tokens_details":{"image_tokens":2}}}`, "", OpenAIUsage{ImageOutputTokens: 2}},
		{"顶层无分类按原生图片计量", `"usage":{"output_tokens":7}`, `,"usage":{"output_tokens":7}`, OpenAIUsage{OutputTokens: 7, ImageOutputTokens: 7}},
		{"顶层显式零不被工具覆盖", `"usage":{"output_tokens":7,"output_tokens_details":{"image_tokens":0}},"tool_usage":{"image_gen":{"output_tokens_details":{"image_tokens":2}}}`, `,"usage":{"output_tokens":7,"output_tokens_details":{"image_tokens":0}}`, OpenAIUsage{OutputTokens: 7}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := newOpenAIImagesTestContext(t, nil)
			body := `{"created":1710000000,"data":[{"b64_json":"AA=="},{"b64_json":"AQ=="}],` + tc.fields + `}`
			resp := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}
			svc := newOpenAIImagesTestService(nil)
			usage, count, _, _, err := svc.handleOpenAIImagesStreamingResponse(resp, c, time.Now(), &OpenAIImagesRequest{Model: "gpt-image-2"})
			require.NoError(t, err)
			require.Equal(t, 2, count)
			const event = "event: image_generation.completed\ndata: "
			require.Equal(t, event+`{"type":"image_generation.completed","created_at":1710000000,"b64_json":"AA==","model":"gpt-image-2"}`+"\n\n"+
				event+`{"type":"image_generation.completed","created_at":1710000000,"b64_json":"AQ=="`+tc.eventUsage+`,"model":"gpt-image-2"}`+"\n\n", rec.Body.String(), "计量不得改动既有事件字节")
			require.Equal(t, tc.want, usage)
		})
	}
}

func TestCodexDirectImagesNativeZeroOutputClearsEarlierImageOutput(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
	}{
		{"先前仅从总量推定", `"usage":{"output_tokens":8}`},
		{"先前报告工具明细", `"usage":{"output_tokens":8},"tool_usage":{"image_gen":{"output_tokens_details":{"image_tokens":8}}}`},
		{"先前报告图片明细", `"usage":{"output_tokens":8,"output_tokens_details":{"image_tokens":8}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newOpenAIImagesTestContext(t, nil)
			wire := "data: {\"type\":\"image_generation.partial_image\"," + tc.fields + "}\n\n" +
				"data: {\"type\":\"image_generation.completed\",\"b64_json\":\"AA==\",\"usage\":{\"output_tokens\":0}}\n\n"
			resp := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(wire))}
			svc := newOpenAIImagesTestService(nil)
			usage, count, _, _, err := svc.handleOpenAIImagesStreamingResponse(resp, c, time.Now(), &OpenAIImagesRequest{Model: "gpt-image-2"})
			require.NoError(t, err)
			require.Equal(t, 1, count)
			require.Zero(t, usage.OutputTokens)
			require.Zero(t, usage.ImageOutputTokens)
		})
	}
}

func TestCodexDirectImagesNativeJSONPreservesExplicitImageInputZero(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		wantImage   int
	}{
		{"明确零不被旧式字段或工具补值覆盖", `"image_tokens":0,`, 0},
		{"字段缺失时保留旧式图片输入", "", 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"data":[{"b64_json":"AA=="}],"usage":{"input_tokens":10,"input_tokens_details":{` + tc.input + `"cached_tokens":5,"cached_tokens_details":{"image_tokens":3}},"prompt_tokens_details":{"image_tokens":4}},"tool_usage":{"image_gen":{"input_tokens_details":{"image_tokens":5}}}}`)
			_, _, _, _, usage, err := collectOpenAICodexImagesResponse(body, "gpt-image-2")
			require.NoError(t, err)
			require.Equal(t, tc.wantImage, usage.ImageInputTokens)
			require.Equal(t, min(tc.wantImage, 3), usage.ImageCacheReadTokens)
			require.Equal(t, 5, usage.CacheReadInputTokens)
		})
	}
}

func TestCodexDirectImagesStreamRetainsExplicitZeroAfterPositiveUsage(t *testing.T) {
	var usage OpenAIUsage
	var stream codexImagesStreamUsage
	stream.merge(&usage, []byte(`{"usage":{"input_tokens":10,"output_tokens":8,"output_tokens_details":{"image_tokens":6},"cache_read_tokens":5,"input_tokens_details":{"image_tokens":4,"cached_tokens_details":{"image_tokens":3}}}}`), true)
	require.Equal(t, 6, usage.ImageOutputTokens)
	require.Equal(t, 5, usage.CacheReadInputTokens)
	require.Equal(t, 3, usage.ImageCacheReadTokens)
	stream.merge(&usage, []byte(`{"usage":{"input_tokens":10}}`), true)
	require.Equal(t, 6, usage.ImageOutputTokens)
	require.Equal(t, 5, usage.CacheReadInputTokens)
	stream.merge(&usage, []byte(`{"usage":{"input_tokens":10,"output_tokens":8,"output_tokens_details":{"image_tokens":-0},"cache_read_tokens":0}}`), true)
	require.Zero(t, usage.ImageOutputTokens)
	require.Zero(t, usage.CacheReadInputTokens)
	require.Zero(t, usage.ImageCacheReadTokens)
	require.Equal(t, 10, usage.InputTokens)
	require.Equal(t, 8, usage.OutputTokens)
}

func TestCollectOpenAICodexImagesResponseAccountsForNativeImageUsage(t *testing.T) {
	for _, tc := range []struct {
		name                                 string
		fragment                             string
		wantImage, wantCache, wantImageCache int
	}{
		{"总输出属于原生图片", `"usage":{"input_tokens":10,"output_tokens":20}`, 20, 0, 0},
		{"保留明确分类和已有缓存汇总", `"usage":{"input_tokens":10,"output_tokens":20,"output_tokens_details":{"image_tokens":3},"input_tokens_details":{"image_tokens":5,"cached_tokens":6,"cached_tokens_details":{"image_tokens":9,"text_tokens":2}}}`, 3, 6, 5},
		{"合并明确缓存明细但不超过输入量", `"usage":{"input_tokens":10,"output_tokens":20,"input_tokens_details":{"image_tokens":5,"cached_tokens_details":{"image_tokens":15,"text_tokens":10}}}`, 20, 10, 5},
		{"局部明细不得覆盖顶层缓存汇总", `"usage":{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":8,"input_tokens_details":{"image_tokens":5,"cached_tokens_details":{"image_tokens":3}}}`, 20, 8, 3},
		{"局部明细不得覆盖旧式缓存汇总", `"usage":{"input_tokens":10,"output_tokens":20,"prompt_tokens_details":{"cached_tokens":7},"input_tokens_details":{"image_tokens":5,"cached_tokens_details":{"image_tokens":3}}}`, 20, 7, 3},
		{"顶层明确零缓存不能从明细推定", `"usage":{"input_tokens":10,"output_tokens":20,"cache_read_tokens":0,"input_tokens_details":{"image_tokens":5,"cached_tokens_details":{"image_tokens":3}}}`, 20, 0, 0},
		{"内嵌 null 不遮蔽顶层汇总", `"usage":{"input_tokens":10,"output_tokens":20,"cache_read_tokens":8,"prompt_tokens_details":{"cached_tokens":null},"input_tokens_details":{"image_tokens":5,"cached_tokens_details":{"image_tokens":3,"text_tokens":2}}}`, 20, 8, 3},
		{"内嵌 null 无有效汇总时用明细", `"usage":{"input_tokens":10,"output_tokens":20,"prompt_tokens_details":{"cached_tokens":null},"input_tokens_details":{"image_tokens":5,"cached_tokens_details":{"image_tokens":3,"text_tokens":2}}}`, 20, 5, 3},
		{"内嵌明确零优先于顶层和明细", `"usage":{"input_tokens":10,"output_tokens":20,"cache_read_tokens":8,"input_tokens_details":{"image_tokens":5,"cached_tokens":0,"cached_tokens_details":{"image_tokens":3,"text_tokens":2}}}`, 20, 0, 0},
		{"图片缓存不超过明确总量", `"usage":{"input_tokens":10,"output_tokens":20,"cached_tokens":2,"input_tokens_details":{"image_tokens":5,"cached_tokens_details":{"image_tokens":3}}}`, 20, 2, 2},
		{"从工具补齐图片输入后再限制图片缓存", `"usage":{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":4,"input_tokens_details":{"cached_tokens_details":{"image_tokens":3}}},"tool_usage":{"image_gen":{"input_tokens_details":{"image_tokens":5}}}`, 20, 4, 3},
		{"已有工具明细优先于总输出推定", `"usage":{"input_tokens":10,"output_tokens":20},"tool_usage":{"image_gen":{"output_tokens_details":{"image_tokens":6}}}`, 6, 0, 0},
		{"工具明细明确为零也不得计作总输出", `"usage":{"input_tokens":10,"output_tokens":20},"tool_usage":{"image_gen":{"output_tokens_details":{"image_tokens":0}}}`, 0, 0, 0},
		{"明确为零不被总输出或工具明细覆盖", `"usage":{"input_tokens":10,"output_tokens":20,"output_tokens_details":{"image_tokens":0}},"tool_usage":{"image_gen":{"output_tokens_details":{"image_tokens":6}}}`, 0, 0, 0},
		{"保留旧式输出明细", `"usage":{"input_tokens":10,"output_tokens":20,"completion_tokens_details":{"image_tokens":7}}`, 7, 0, 0},
		{"三个来源并存时以现代字段为准", `"usage":{"input_tokens":10,"output_tokens":20,"output_tokens_details":{"image_tokens":0},"completion_tokens_details":{"image_tokens":7}},"tool_usage":{"image_gen":{"output_tokens_details":{"image_tokens":6}}}`, 0, 0, 0},
		{"没有有效现代字段时旧式零优先于工具", `"usage":{"input_tokens":10,"output_tokens":20,"output_tokens_details":{"image_tokens":null},"completion_tokens_details":{"image_tokens":0}},"tool_usage":{"image_gen":{"output_tokens_details":{"image_tokens":6}}}`, 0, 0, 0},
		{"明确负零仍优先", `"usage":{"input_tokens":10,"output_tokens":20,"output_tokens_details":{"image_tokens":-0},"completion_tokens_details":{"image_tokens":7}},"tool_usage":{"image_gen":{"output_tokens_details":{"image_tokens":6}}}`, 0, 0, 0},
		{"带指数的工具负零不得被总量替代", `"usage":{"input_tokens":10,"output_tokens":20},"tool_usage":{"image_gen":{"output_tokens_details":{"image_tokens":-0.00e-101}}}`, 0, 0, 0},
		{"非零负数不能通过浮点下溢冒充零", `"usage":{"input_tokens":10,"output_tokens":20,"output_tokens_details":{"image_tokens":-1e-1000},"completion_tokens_details":{"image_tokens":7}}`, 7, 0, 0},
		{"输出明细溢出不覆盖有效别名", `"usage":{"input_tokens":10,"output_tokens":20,"output_tokens_details":{"image_tokens":1e101},"completion_tokens_details":{"image_tokens":7}}`, 7, 0, 0},
		{"保留已有包装格式回退", `"response":{"usage":{"input_tokens":10,"output_tokens":20,"output_tokens_details":{"image_tokens":4}}}`, 4, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"data":[{"b64_json":"AA=="}],` + tc.fragment + `}`)
			results, _, _, _, usage, err := collectOpenAICodexImagesResponse(body, "gpt-image-2")
			require.NoError(t, err)
			require.Len(t, results, 1)
			require.Equal(t, 10, usage.InputTokens)
			require.Equal(t, 20, usage.OutputTokens)
			require.Equal(t, tc.wantImage, usage.ImageOutputTokens)
			require.Equal(t, tc.wantCache, usage.CacheReadInputTokens)
			require.Equal(t, tc.wantImageCache, usage.ImageCacheReadTokens)
			direct, ok := codexDirectImagesUsage(body)
			if tc.name == "保留已有包装格式回退" {
				require.False(t, ok, "直接解析不消费包装格式")
				return
			}
			require.True(t, ok)
			require.Equal(t, usage, direct, "两个原生入口不得得出不同计量")
		})
	}
}
