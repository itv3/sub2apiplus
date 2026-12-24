//go:build unit

package routes

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	servermiddleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 使用生产路由注册；只注入鉴权结果，不替中间件写入路由平台或模型。
func TestMergeImagesPolicyRouteEmptyMapping(t *testing.T) {
	for _, endpoint := range []string{"generations", "edits"} {
		for _, pool := range []string{"混合池", "仅受管账号"} {
			t.Run(endpoint+"/"+pool, func(t *testing.T) {
				const model = "gpt-image-2"
				gid := int64(3170)
				group := &service.Group{ID: gid, Platform: service.PlatformComposite, Status: service.StatusActive, Hydrated: true, AllowImageGeneration: true, RateMultiplier: 1}
				accounts := []service.Account{{ID: 1, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Status: service.StatusActive, Schedulable: true, Priority: 1, Credentials: map[string]any{"access_token": "synthetic-unused", "chatgpt_account_id": "fixture"}}}
				if pool == "混合池" {
					accounts = append(accounts, service.Account{ID: 2, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true, Priority: 20, Credentials: map[string]any{"api_key": "synthetic", "base_url": "https://compatible.example/v1"}})
				}
				cfg := &config.Config{RunMode: config.RunModeSimple}
				cfg.Gateway.MaxBodySize = 1 << 20
				cfg.Gateway.TextMaxBodySize = 1 << 20
				up, usage := &compatibleImagesUpstream{}, &compatibleImagesUsage{}
				cache := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
				t.Cleanup(cache.Stop)
				svc := service.ProvideOpenAIGatewayService(compatibleImagesAccounts{accounts: accounts}, usage, nil, nil, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil), nil, cache, up, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil, nil, newRouteFixtureEgressRuntime(t, up, cfg))
				t.Cleanup(svc.CloseOpenAIWSPool)
				keys := service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg)
				h := handler.NewOpenAIGatewayHandler(svc, service.NewConcurrencyService(nil), cache, keys, nil, nil, nil, nil, cfg)
				router := gin.New()
				RegisterGatewayRoutes(router, &handler.Handlers{Gateway: &handler.GatewayHandler{}, OpenAIGateway: h}, func(c *gin.Context) {
					c.Set(string(servermiddleware.ContextKeyAPIKey), &service.APIKey{ID: 99, GroupID: &gid, Group: group, User: &service.User{ID: 100}})
					c.Set(string(servermiddleware.ContextKeyUser), servermiddleware.AuthSubject{UserID: 100})
					c.Next()
				}, keys, nil, nil, nil, service.NewCompositeRouteResolver(nil), cfg)
				body := `{"model":"gpt-image-2","prompt":"fixture","frame_count":2}`
				if endpoint == "edits" {
					body = `{"model":"gpt-image-2","prompt":"fixture","frame_count":2,"images":[{"image_url":"data:image/png;base64,QUFB"}]}`
				}
				req := httptest.NewRequest(http.MethodPost, "/v1/images/"+endpoint, strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				router.ServeHTTP(w, req)
				if pool == "混合池" {
					require.Equal(t, http.StatusOK, w.Code, w.Body.String())
					require.Equal(t, []int64{2}, up.accountIDs)
					require.Equal(t, model, gjson.GetBytes(up.body, "model").String())
					require.Equal(t, int64(2), gjson.GetBytes(up.body, "frame_count").Int())
					require.Equal(t, "aW1hZ2U=", gjson.GetBytes(w.Body.Bytes(), "data.0.b64_json").String())
				} else {
					require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
					require.Empty(t, up.accountIDs)
					require.Equal(t, "api_error", gjson.GetBytes(w.Body.Bytes(), "error.type").String())
					require.Equal(t, "No available compatible accounts", gjson.GetBytes(w.Body.Bytes(), "error.message").String())
				}
			})
		}
	}
}
