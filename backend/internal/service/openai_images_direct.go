package service

import (
	"fmt"
	"math"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/xai"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// 本分支 OAuth 生图固定走 Codex 原生 /images/generations 并接入官方出站（见
// forwardOpenAIImagesOAuth），本次上游合并新增的 direct 与 responses 双模式实现未采纳；
// 本文件只保留仍被共用路径使用的三个函数：两条错误处理路径的主控模型错误判断，
// 以及 API Key 生图流式处理用到的图片 URL 回填与用量解析。

func isGPTImage26Model(model string) bool {
	normalized := strings.ToLower(strings.TrimSpace(model))
	return normalized == "gpt-image-2.6" || strings.HasPrefix(normalized, "gpt-image-2.6-")
}

// isOpenAIImagesMainModelError 判断上游错误是否只是 responses 主控模型不可用（套餐门控）。
// 这种错误不代表图片模型配额耗尽，调用方应直接透传，避免误冷却整个图片账号池。
func isOpenAIImagesMainModelError(status int, body []byte, upstreamModel string) bool {
	if !isOpenAICodexPlanGatedModelError(status, body) {
		return false
	}
	message := extractUpstreamErrorMessage(body)
	model := openAIImagesResponsesMainModelValue()
	// 明确是同一个实际发送模型时，保留正常的图片模型冷却。
	if strings.EqualFold(model, strings.TrimSpace(upstreamModel)) {
		return false
	}
	return strings.Contains(message, "'"+model+"'") ||
		strings.Contains(message, `"`+model+`"`)
}

func codexDirectImageURL(body []byte, path, outputFormat string) []byte {
	if result := gjson.GetBytes(body, path+"b64_json").String(); result != "" {
		body, _ = sjson.SetBytes(body, path+"url", "data:"+openAIImageOutputMIMEType(outputFormat)+";base64,"+result)
		body, _ = sjson.DeleteBytes(body, path+"b64_json")
	}
	return body
}

// Images 端点只输出图片；未提供输出分类时，output_tokens 全部是图片 token。
// 缓存图片数量只采信明确明细，不根据总缓存量猜测图文占比。
func codexDirectImagesUsage(body []byte) (OpenAIUsage, bool) {
	value, imageGen, topLevel, found := codexImagesUsageReport(gjson.ParseBytes(body))
	if !found || (value.IsObject() && !topLevel) {
		return OpenAIUsage{}, false
	}
	// 有原生汇总时沿用既有总量和兼容别名；工具独立报告只补实际给出的图片分量。
	usage, _ := openAIUsageFromGJSON(value)
	usage.ImageInputTokens, _ = codexImagesFirstReportedToken(
		value.Get("input_tokens_details.image_tokens"),
		value.Get("prompt_tokens_details.image_tokens"),
		imageGen.Get("input_tokens_details.image_tokens"),
	)
	if output, reported := codexImagesReportedOutput(value, imageGen); reported {
		usage.ImageOutputTokens = output
	} else if visible, reported := codexImagesReportedTotal(value.Get("output_tokens"), value.Get("completion_tokens")); reported {
		usage.ImageOutputTokens = visible
	}
	cached := value.Get("input_tokens_details.cached_tokens_details")
	cacheRead, reported := codexImagesReportedCacheReadTotal(value)
	usage.CacheReadInputTokens = cacheRead
	if !reported && cached.IsObject() {
		imageTokens, _ := boundedJSONNonNegativeInt(cached.Get("image_tokens"))
		textTokens, _ := boundedJSONNonNegativeInt(cached.Get("text_tokens"))
		usage.CacheReadInputTokens = min(imageTokens, max(usage.InputTokens, 0))
		usage.CacheReadInputTokens += min(textTokens, max(usage.InputTokens-usage.CacheReadInputTokens, 0))
	}
	imageCached, _ := boundedJSONNonNegativeInt(cached.Get("image_tokens"))
	usage.ImageCacheReadTokens = min(imageCached, max(usage.ImageInputTokens, 0), max(usage.CacheReadInputTokens, 0))
	return usage, true
}

func codexImagesReportedCacheReadTotal(value gjson.Result) (int, bool) {
	for _, path := range []string{"input_tokens_details.cached_tokens", "prompt_tokens_details.cached_tokens"} {
		if n, ok := codexImagesReportedTokenCount(value.Get(path)); ok {
			return n, true
		}
	}
	// 顶层别名保留原有的首个正值优先规则；仅在无正值时接受明确的零。
	var reportedZero bool
	for _, path := range []string{"cache_read_input_tokens", "cache_read_tokens", "cached_tokens", "prompt_cache_hit_tokens"} {
		if n, ok := codexImagesReportedTokenCount(value.Get(path)); ok {
			if n > 0 {
				return n, true
			}
			reportedZero = true
		}
	}
	return 0, reportedZero
}

// codexImagesStreamUsage 保留各帧最后一次报告的原始分量，不能把钳制后的值当成上游报告值。
// 缓存明细、图片输入以及总量可分帧到达；每帧更新后按当前已知上限计算计费值。
type codexImagesStreamUsage struct {
	hasInput, hasCacheTotal, hasImageOutput    bool
	hasExplicitImageInput, hasExplicitImageOut bool
	imageInput, cacheTotal                     int
	imageCached, textCached                    int
}

func codexImagesFirstReportedToken(values ...gjson.Result) (int, bool) {
	for _, field := range values {
		if n, ok := codexImagesReportedTokenCount(field); ok {
			return n, true
		}
	}
	return 0, false
}

// codexImagesReportedTotal 保留同帧现代总量与旧式别名的正值优先级；没有正值时仍区分零与缺失。
func codexImagesReportedTotal(modern, legacy gjson.Result) (int, bool) {
	modernCount, modernOK := codexImagesReportedTokenCount(modern)
	if modernOK && modernCount > 0 {
		return modernCount, true
	}
	if legacyCount, legacyOK := codexImagesReportedTokenCount(legacy); legacyOK {
		return legacyCount, true
	}
	return modernCount, modernOK
}

// codexImagesUsageReport 优先沿用原有的用量包装顺序，只在整帧没有用量对象时消费工具独立帧。
// 不把一个包装的用量与另一个包装的工具明细拼接。
func codexImagesUsageReport(root gjson.Result) (usage, imageGen gjson.Result, topLevel, found bool) {
	var toolOnly gjson.Result
	for _, prefix := range [...]string{"", "response.", "data.", "data.response."} {
		value := root.Get(prefix + "usage")
		tool := root.Get(prefix + "tool_usage.image_gen")
		if value.IsObject() {
			return value, tool, prefix == "", true
		}
		if !toolOnly.Exists() && tool.IsObject() {
			toolOnly = tool
		}
	}
	return gjson.Result{}, toolOnly, false, toolOnly.Exists()
}

func (s *codexImagesStreamUsage) merge(dst *OpenAIUsage, body []byte, nativeImageOutput bool) {
	if !gjson.ValidBytes(body) {
		return
	}
	value, imageGen, topLevel, found := codexImagesUsageReport(gjson.ParseBytes(body))
	if !found {
		return
	}
	input, inputReported := codexImagesReportedTotal(value.Get("input_tokens"), value.Get("prompt_tokens"))
	if inputReported {
		dst.InputTokens, s.hasInput = input, true
	}
	output, outputReported := codexImagesReportedTotal(value.Get("output_tokens"), value.Get("completion_tokens"))
	if outputReported {
		dst.OutputTokens = output
		// 同一帧的输入、输出、总量必须齐全，缺项不能当成零或借用上一帧证明推理独立。
		if total, ok := codexImagesReportedTokenCount(value.Get("total_tokens")); inputReported && ok && total > input && total-input > output {
			reasoning, _ := codexImagesReportedTotal(value.Get("completion_tokens_details.reasoning_tokens"), value.Get("output_tokens_details.reasoning_tokens"))
			dst.OutputTokens = int(xai.IncludeIndependentReasoningTokens(int64(input), int64(output), int64(total), int64(reasoning)))
		}
	}
	if n, ok := codexImagesFirstReportedToken(value.Get("input_tokens_details.image_tokens"), value.Get("prompt_tokens_details.image_tokens")); ok {
		s.imageInput, s.hasExplicitImageInput = n, true
	} else if n, ok := codexImagesReportedTokenCount(imageGen.Get("input_tokens_details.image_tokens")); ok && !s.hasExplicitImageInput {
		s.imageInput = n
	}
	if n, ok := codexImagesReportedOutput(value, gjson.Result{}); ok {
		dst.ImageOutputTokens, s.hasImageOutput, s.hasExplicitImageOut = n, true, true
	} else if n, ok := codexImagesReportedTokenCount(imageGen.Get("output_tokens_details.image_tokens")); ok && !s.hasExplicitImageOut {
		dst.ImageOutputTokens, s.hasImageOutput = n, true
	} else if nativeImageOutput && topLevel && outputReported && (output == 0 || !s.hasImageOutput) {
		// 只有顶层原生可见输出可推定图片；兼容补记的独立推理用量不属于图片。
		dst.ImageOutputTokens = output
	}
	if n, ok := codexImagesReportedCacheReadTotal(value); ok {
		s.cacheTotal, s.hasCacheTotal = n, true
	}
	if n, ok := codexImagesFirstReportedToken(value.Get("input_tokens_details.cached_tokens_details.image_tokens"), value.Get("prompt_tokens_details.cached_tokens_details.image_tokens")); ok {
		s.imageCached = n
	}
	if n, ok := codexImagesFirstReportedToken(value.Get("input_tokens_details.cached_tokens_details.text_tokens"), value.Get("prompt_tokens_details.cached_tokens_details.text_tokens")); ok {
		s.textCached = n
	}
	if nativeImageOutput && topLevel {
		if creation := openAICacheCreationTokensFromUsage(value); creation > 0 {
			dst.CacheCreationInputTokens = creation
			dst.CacheCreation30mInputTokens, dst.CacheCreation12hInputTokens = openAICacheCreationTTLTokensFromUsage(value, creation)
		}
	}

	inputLimit := math.MaxInt
	if s.hasInput {
		inputLimit = dst.InputTokens
	}
	dst.ImageInputTokens = min(s.imageInput, inputLimit)
	if s.hasCacheTotal {
		dst.CacheReadInputTokens = min(s.cacheTotal, inputLimit)
	} else {
		imageCached := min(s.imageCached, inputLimit)
		dst.CacheReadInputTokens = imageCached + min(s.textCached, inputLimit-imageCached)
	}
	dst.ImageCacheReadTokens = min(s.imageCached, dst.ImageInputTokens, dst.CacheReadInputTokens)
}

func codexImagesReportedOutput(usage, imageGen gjson.Result) (int, bool) {
	for _, value := range []gjson.Result{
		usage.Get("output_tokens_details.image_tokens"),
		usage.Get("completion_tokens_details.image_tokens"),
		imageGen.Get("output_tokens_details.image_tokens"),
	} {
		if n, ok := codexImagesReportedTokenCount(value); ok {
			return n, true
		}
	}
	return 0, false
}

func parseCodexDirectImagesResponse(body []byte) ([]openAIResponsesImageResult, error) {
	if !gjson.ValidBytes(body) {
		return nil, fmt.Errorf("invalid Images API JSON response")
	}
	if upstreamErr := openAIImagesUpstreamErrorFromSSEPayload(body); upstreamErr != nil {
		return nil, upstreamErr
	}
	root := gjson.ParseBytes(body)
	if upstreamErr := openAIImagesUpstreamErrorFromGJSON(root.Get("error"), ""); upstreamErr != nil {
		return nil, upstreamErr
	}
	var results []openAIResponsesImageResult
	for _, item := range root.Get("data").Array() {
		result := strings.TrimSpace(item.Get("b64_json").String())
		if result == "" {
			continue
		}
		meta := func(key string) string {
			if value := item.Get(key).String(); value != "" {
				return value
			}
			return root.Get(key).String()
		}
		results = append(results, openAIResponsesImageResult{
			Result: result, RevisedPrompt: item.Get("revised_prompt").String(),
			OutputFormat: meta("output_format"), Size: meta("size"),
			Quality: meta("quality"), Background: meta("background"), Model: meta("model"),
		})
	}
	if len(results) == 0 {
		return nil, &OpenAIImagesUpstreamError{StatusCode: 502, ErrorType: "upstream_error", Message: "Images API returned no image output"}
	}
	reconcileOpenAIResponsesImageResultSizes(results, nil)
	return results, nil
}
