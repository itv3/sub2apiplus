package service

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func newCodexMaxOutputTokensTestOAuthAccount() *Account {
	return &Account{
		ID:          6101,
		Name:        "openai-codex-oauth",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Concurrency: 1,
		Credentials: map[string]any{
			"access_token":       "oauth-token",
			"chatgpt_account_id": "chatgpt-acc",
		},
		Status:      StatusActive,
		Schedulable: true,
	}
}

// 注：本文件中经由 Forward/ForwardAsChatCompletions/ForwardAsAnthropic 断言 Codex OAuth 保留
// max_output_tokens 及 legacy compact 语义的 6 个用例均依赖冻结的 official_egress_openai_http.go
// 与 openai_gateway_forward.go，已登记暂缓随下次 Codex 换版恢复；此处保留非冻结 transform 单测
// 及跨文件引用的 newCodexMaxOutputTokensTestOAuthAccount 辅助函数。
func TestApplyCodexOAuthTransform_PreservesMaxOutputTokensAndStripsCompactOrNull(t *testing.T) {
	t.Run("preserves positive max_output_tokens while stripping unsupported fields", func(t *testing.T) {
		reqBody := map[string]any{
			"model":                 "gpt-5.6-sol",
			"max_output_tokens":     json.Number("32"),
			"max_completion_tokens": json.Number("64"),
			"temperature":           0.7,
			"top_p":                 0.9,
			"input": []any{
				map[string]any{"role": "user", "content": "hi"},
			},
		}

		res := applyCodexOAuthTransform(reqBody, false, false)
		require.NoError(t, res.Error)
		require.Equal(t, json.Number("32"), reqBody["max_output_tokens"])
		require.NotContains(t, reqBody, "max_completion_tokens")
		require.NotContains(t, reqBody, "temperature")
		require.NotContains(t, reqBody, "top_p")
	})

	t.Run("strips explicit null max_output_tokens", func(t *testing.T) {
		reqBody := map[string]any{
			"model":             "gpt-5.6-sol",
			"max_output_tokens": nil,
			"input": []any{
				map[string]any{"role": "user", "content": "hi"},
			},
		}

		res := applyCodexOAuthTransform(reqBody, false, false)
		require.NoError(t, res.Error)
		require.True(t, res.Modified)
		require.NotContains(t, reqBody, "max_output_tokens")
	})

	t.Run("strips max_output_tokens for compact requests", func(t *testing.T) {
		reqBody := map[string]any{
			"model":             "gpt-5.6-sol",
			"max_output_tokens": 32,
			"store":             false,
			"stream":            true,
			"input": []any{
				map[string]any{"role": "user", "content": "hi"},
			},
		}

		res := applyCodexOAuthTransform(reqBody, true, true)
		require.NoError(t, res.Error)
		require.True(t, res.Modified)
		require.NotContains(t, reqBody, "max_output_tokens")
		require.NotContains(t, reqBody, "store")
		require.NotContains(t, reqBody, "stream")
	})
}
