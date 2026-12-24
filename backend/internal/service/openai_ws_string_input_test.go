package service

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestNormalizeOpenAIWSCodexStringInput(t *testing.T) {
	t.Run("non-empty string becomes a single user message", func(t *testing.T) {
		in := []byte(`{"type":"response.create","model":"gpt-5.6-terra","input":"Say OK.","generate":false}`)
		out, changed, err := normalizeOpenAIWSCodexStringInput(in)
		require.NoError(t, err)
		require.True(t, changed)
		input := gjson.GetBytes(out, "input")
		require.True(t, input.IsArray())
		require.Len(t, input.Array(), 1)
		require.Equal(t, "message", input.Get("0.type").String())
		require.Equal(t, "user", input.Get("0.role").String())
		require.Equal(t, "Say OK.", input.Get("0.content").String())
		// 其他字段原样保留
		require.Equal(t, "gpt-5.6-terra", gjson.GetBytes(out, "model").String())
		require.False(t, gjson.GetBytes(out, "generate").Bool())
		require.True(t, gjson.GetBytes(out, "generate").Exists())
	})

	t.Run("blank string becomes empty list", func(t *testing.T) {
		out, changed, err := normalizeOpenAIWSCodexStringInput([]byte(`{"type":"response.create","input":"  "}`))
		require.NoError(t, err)
		require.True(t, changed)
		require.Equal(t, "[]", gjson.GetBytes(out, "input").Raw)
	})

	t.Run("special characters survive", func(t *testing.T) {
		out, changed, err := normalizeOpenAIWSCodexStringInput([]byte(`{"input":"引号\"与\\反斜杠\n换行"}`))
		require.NoError(t, err)
		require.True(t, changed)
		require.Equal(t, "引号\"与\\反斜杠\n换行", gjson.GetBytes(out, "input.0.content").String())
	})

	t.Run("list input untouched", func(t *testing.T) {
		in := []byte(`{"input":[{"type":"message","role":"user","content":"hi"}]}`)
		out, changed, err := normalizeOpenAIWSCodexStringInput(in)
		require.NoError(t, err)
		require.False(t, changed)
		require.Equal(t, string(in), string(out))
	})

	t.Run("missing input untouched", func(t *testing.T) {
		in := []byte(`{"type":"response.create","previous_response_id":"resp_1"}`)
		out, changed, err := normalizeOpenAIWSCodexStringInput(in)
		require.NoError(t, err)
		require.False(t, changed)
		require.Equal(t, string(in), string(out))
	})
}

// 与 HTTP 路径 applyCodexOAuthTransform 的转换结果保持一致，避免两条传输的上游请求分叉。
func TestNormalizeOpenAIWSCodexStringInputMatchesHTTPTransform(t *testing.T) {
	for _, text := range []string{"Say OK.", "   ", "多行\n输入"} {
		reqBody := map[string]any{"model": "gpt-5.6-terra", "input": text}
		applyCodexOAuthTransform(reqBody, false, false)
		httpInput, ok := reqBody["input"].([]any)
		require.True(t, ok)

		out, _, err := normalizeOpenAIWSCodexStringInput([]byte(`{"model":"gpt-5.6-terra","input":` + wsTestJSONString(t, text) + `}`))
		require.NoError(t, err)
		wsInput := gjson.GetBytes(out, "input").Array()
		require.Len(t, wsInput, len(httpInput))
		for i, item := range httpInput {
			m, ok := item.(map[string]any)
			require.True(t, ok)
			require.Equal(t, m["type"], wsInput[i].Get("type").String())
			require.Equal(t, m["role"], wsInput[i].Get("role").String())
			require.Equal(t, m["content"], wsInput[i].Get("content").String())
		}
	}
}

func wsTestJSONString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	require.NoError(t, err)
	return string(b)
}

// 注：TestWSIngress_OAuthStringInputConvertedBeforeUpstream 依赖冻结的
// openai_ws_forwarder_ingress.go Hunk 26，已登记暂缓随下次 Codex 换版恢复；
// 此处保留上述 2 个非冻结 helper 单测。
