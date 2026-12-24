//go:build unit

package service

// conversation 400 响应体洁净度回归。
//
// respondOpenAIStatelessFieldError 由服务层直接写出 400 invalid_request_error，但
// 其错误消息（"conversation is not supported ..."）不在 handler 侧
// openAIForwardErrorAlreadyCommunicated 识别的两条消息前缀内：不置位
// ResponseCommitted 的话，Forward 返回错误后 handler 走 ensureForwardErrorResponse，
// 因 Writer.Written() 已为 true 而向完整 400 JSON body 尾部追加 SSE 终止帧
// （responses 入站追加 response.failed），body 变脏、JSON 不完整。
// 修复：写前 MarkResponseCommitted（同 cyber_policy / grok 与 ollama_cloud 定价
// 预检 400 的既有先例），handler 检测到响应已提交便不再追加。

import (
	"errors"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// CC / Messages 入站路径覆盖：conversation 是 Responses 协议字段，转换分支构造全新的
// Responses body 时不会透传未知键，因此不会触发 stateless field 400。
// 直调冻结 openai_gateway_forward.go Forward 的 Responses 入站 400 用例随下次 Codex 换版恢复。
func TestConversationStateless400OnlyReachableFromResponsesIngress(t *testing.T) {
	gin.SetMode(gin.TestMode)

	newForcedResponsesAccount := func() *Account {
		account := adaptiveProtocolTestAccount(PlatformDeepseek, nil)
		account.Credentials["api_protocol"] = APIProtocolResponses
		account.Credentials["base_url"] = "http://responses.example"
		return account
	}

	// CC / Messages 入站：conversation 被转换丢弃，请求照常出站。
	for _, tc := range cnProtocolIngressCases() {
		if tc.name == "responses" {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			upstream := &httpUpstreamRecorder{err: errors.New("stop after capture")}
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}

			// 向入站 body 硬塞 conversation（客户端异常/恶意形态）。
			body, err := sjson.SetBytes(tc.body, "conversation", "conv_x")
			require.NoError(t, err)

			forwardErr := tc.forward(svc, adaptiveProtocolTestContext(tc.path, body), newForcedResponsesAccount(), body)

			// 到达上游（transport 短路错误）= 未被 conversation 400 拦截。
			var statelessErr *openAIResponsesStatelessFieldError
			require.False(t, errors.As(forwardErr, &statelessErr),
				"%s 入站不得触发 conversation 400", tc.name)
			require.NotNil(t, upstream.lastReq, "%s 入站必须照常出站", tc.name)
			require.False(t, gjson.GetBytes(upstream.lastBody, "conversation").Exists(),
				"%s 入站转换出的 Responses body 不得携带 conversation 字段（即该入站永远到不了这个 400）", tc.name)
		})
	}
}
