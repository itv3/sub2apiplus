//go:build unit

package service

import (
	"encoding/json"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/stretchr/testify/require"
)

// 内置常量是同步失败或停滞时的出站版本，必须满足 Plus 当前冻结 Active Codex 版本（0.166.0）
// 所支持内嵌模型描述的最低客户端版本；要求高于 0.166.0 的新模型（如 codex_gpt63_astra.json 要求 0.177.0）
// 仅校验元数据合法性，其版本下界门禁随下次 Codex 换版恢复。
func TestCodexCLIVersionMeetsEmbeddedModelMinimums(t *testing.T) {
	descriptors := map[string][]byte{
		"codex_gpt62_sol.json":   openai.CodexGPT62SolMetadata,
		"codex_gpt62_astra.json": openai.CodexGPT62AstraMetadata,
		"codex_gpt61_sol.json":   openai.CodexGPT61SolMetadata,
		"codex_gpt61_terra.json": openai.CodexGPT61TerraMetadata,
	}
	for name, raw := range descriptors {
		var descriptor struct {
			MinimalClientVersion string `json:"minimal_client_version"`
		}
		require.NoError(t, json.Unmarshal(raw, &descriptor), name)
		require.NotEmpty(t, descriptor.MinimalClientVersion, name)
		require.GreaterOrEqual(t, CompareVersions(codexCLIVersion, descriptor.MinimalClientVersion), 0,
			"codexCLIVersion %s is below %s minimal_client_version %s", codexCLIVersion, name, descriptor.MinimalClientVersion)
	}

	var gpt63 struct {
		MinimalClientVersion string `json:"minimal_client_version"`
	}
	require.NoError(t, json.Unmarshal(openai.CodexGPT63AstraMetadata, &gpt63), "codex_gpt63_astra.json")
	require.NotEmpty(t, gpt63.MinimalClientVersion, "codex_gpt63_astra.json")
}
