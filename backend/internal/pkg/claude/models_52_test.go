package claude

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestClaude52ModelCapabilities(t *testing.T) {
	for _, family := range []string{"fable", "mythos"} {
		id := "claude-" + family + "-5-2"
		t.Run(id, func(t *testing.T) {
			for _, variant := range []string{id, "anthropic/" + id, "global.anthropic." + id, id + "-thinking", id + "-20261109"} {
				require.Equal(t, []string{"low", "medium", "high", "xhigh", "max"}, EffortLevelsForModel(variant))
				require.Equal(t, family == "fable", IsFable52(variant))
				require.Equal(t, family == "mythos", IsMythos52(variant))
			}
		})
	}
	for _, model := range []string{"claude-fable-5-1", "claude-fable-5-20", "claude-fable-5-2-preview", "claude-mythos-5-20", "claude-mythos-5-2-preview"} {
		require.False(t, IsFable52(model))
		require.False(t, IsMythos52(model))
	}
}

func TestDefaultCatalogDoesNotAdvertiseClaude52BelowMinimumVersion(t *testing.T) {
	// 上游新模型要求更高客户端版本。本轮保留旧基线，不把无法使用的模型加入默认目录。
	if compareSemver(t, CLICurrentVersion, "2.1.321") >= 0 {
		return
	}
	for _, model := range DefaultModels {
		require.False(t, IsFable52(model.ID) || IsMythos52(model.ID), "默认目录包含当前版本不支持的模型：%s", model.ID)
	}
}
