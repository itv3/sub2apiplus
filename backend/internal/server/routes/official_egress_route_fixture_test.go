package routes

import (
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/officialegress"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// 每个路由夹具独立注册执行器，且所有 HTTP 发送均交给指定的内存替身。
func newRouteFixtureEgressRuntime(t *testing.T, upstream service.HTTPUpstream, cfg *config.Config) *service.OfficialEgressTransitionRuntime {
	t.Helper()
	base := officialegress.DefaultGuard()
	// 让 Guard 按配置新建独立记录器，避免路由测试写入默认实例的统计。
	guard, err := officialegress.NewGuard(base.Config(), officialegress.DefaultSinkCatalog(), officialegress.DefaultOfficialRouteCatalog(), nil)
	require.NoError(t, err)
	runtime, err := service.BuildOfficialEgressTransitionRuntime(guard, upstream, cfg, nil)
	require.NoError(t, err)
	return runtime
}
