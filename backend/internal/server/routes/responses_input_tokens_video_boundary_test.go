package routes

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openaivideo"
	"github.com/Wei-Shaw/sub2api/internal/securityaudit"
	servermiddleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type inputTokensAuditSpy struct {
	calls atomic.Int32
}

func (s *inputTokensAuditSpy) Check(_ context.Context, _ securityaudit.Request) (*securityaudit.LegacyDecision, error) {
	s.calls.Add(1)
	return &securityaudit.LegacyDecision{Allowed: true}, nil
}

type inputTokensCountingAccountRepo struct {
	videoRouteAccountRepo
	listCalls atomic.Int32
}

func (r *inputTokensCountingAccountRepo) ListSchedulableByGroupIDAndPlatform(ctx context.Context, groupID int64, platform string) ([]service.Account, error) {
	r.listCalls.Add(1)
	return r.videoRouteAccountRepo.ListSchedulableByGroupIDAndPlatform(ctx, groupID, platform)
}

func (r *inputTokensCountingAccountRepo) ListSchedulableByGroupIDAndPlatforms(ctx context.Context, groupID int64, platforms []string) ([]service.Account, error) {
	r.listCalls.Add(1)
	return r.videoRouteAccountRepo.ListSchedulableByGroupIDAndPlatforms(ctx, groupID, platforms)
}

func (r *inputTokensCountingAccountRepo) ListSchedulableByPlatform(ctx context.Context, platform string) ([]service.Account, error) {
	r.listCalls.Add(1)
	return r.videoRouteAccountRepo.ListSchedulableByPlatform(ctx, platform)
}

func TestResponsesInputTokensVideoBoundaryAllRoutePrefixes(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const (
		validKey       = "input-tokens-video-boundary-key"
		hostedToolBody = `{"model":"gpt-5.4","tools":[{"type":"video_read","execution":"server"}],"input":[{"role":"user","content":[{"type":"input_text","text":"describe"},{"type":"input_video_reference","execution":"server","file_id":"file_route_fixture"}]}]}`
		hostedRefBody  = `{"model":"gpt-5.4","input":[{"role":"user","content":[{"type":"input_video_reference","execution":"server","file_id":"file_route_fixture"}]}]}`
		plainBody      = `{"model":"gpt-5.4","input":"hello input tokens"}`
	)

	prefixes := []string{
		"/v1/responses/input_tokens",
		"/responses/input_tokens",
		"/backend-api/codex/responses/input_tokens",
	}

	buildRouter := func(t *testing.T, accounts []service.Account, upstreamReply func(int64, *http.Request, []byte) *http.Response) (
		*gin.Engine,
		*inputTokensAuditSpy,
		*inputTokensCountingAccountRepo,
		*videoRouteUpstream,
	) {
		t.Helper()
		groupID := accounts[0].GroupIDs[0]
		group := &service.Group{
			ID: groupID, Platform: service.PlatformOpenAI, Hydrated: true,
			Status: service.StatusActive, SubscriptionType: service.SubscriptionTypeStandard, RateMultiplier: 1,
		}
		user := &service.User{ID: 910, Role: service.RoleUser, Status: service.StatusActive, Balance: 50, Concurrency: 4}
		key := &service.APIKey{
			ID: 110, UserID: user.ID, Key: validKey, Status: service.StatusActive,
			GroupID: &group.ID, Group: group, User: user,
		}
		cfg := &config.Config{RunMode: config.RunModeStandard}
		cfg.Default.RateMultiplier = 1
		cfg.Gateway.MaxBodySize = 64 << 10
		cfg.Gateway.TextMaxBodySize = cfg.Gateway.MaxBodySize

		accountRepo := &inputTokensCountingAccountRepo{
			videoRouteAccountRepo: videoRouteAccountRepo{accounts: accounts},
		}
		upstream := &videoRouteUpstream{customReply: upstreamReply}
		auditSpy := &inputTokensAuditSpy{}
		coordinator := securityaudit.NewCoordinator(auditSpy, nil)
		rateRepo := &videoRouteRateRepo{}
		quotaRepo := &videoRouteQuotaRepo{}
		keyRepo := &videoRouteAPIKeyRepo{keys: map[string]*service.APIKey{validKey: key}}
		groupRepo := &videoRouteGroupRepo{groups: map[int64]*service.Group{group.ID: group}}
		apiKeys := service.NewAPIKeyService(keyRepo, nil, groupRepo, nil, rateRepo, nil, cfg)
		billing := service.NewBillingService(cfg, nil)
		billingCache := service.NewBillingCacheService(&videoRouteBillingCache{}, nil, nil, nil, nil, nil, cfg, quotaRepo)
		t.Cleanup(billingCache.Stop)
		concurrency := service.NewConcurrencyService(&videoRouteConcurrencyCache{})
		gateway := service.ProvideOpenAIGatewayService(
			accountRepo, nil, nil, &videoRouteUserRepo{}, nil, rateRepo, &videoRouteStickyCache{}, cfg,
			nil, concurrency, billing, nil, billingCache, upstream, &service.DeferredService{},
			nil, nil, nil, service.NewModelPricingResolver(nil, billing), nil, nil, nil, quotaRepo,
			newRouteFixtureEgressRuntime(t, upstream, cfg),
		)
		t.Cleanup(gateway.CloseOpenAIWSPool)
		openAIHandler := handler.ProvideOpenAIGatewayHandler(
			gateway, nil, concurrency, billingCache, apiKeys, nil, nil, nil, nil, nil, cfg, coordinator, nil, nil,
		)
		router := gin.New()
		RegisterGatewayRoutes(router, &handler.Handlers{
			Gateway:       &handler.GatewayHandler{},
			OpenAIGateway: openAIHandler,
		}, servermiddleware.NewAPIKeyAuthMiddleware(apiKeys, nil, cfg), apiKeys, nil, nil, nil, nil, cfg)
		return router, auditSpy, accountRepo, upstream
	}

	post := func(router *gin.Engine, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-api-key", validKey)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	for _, path := range prefixes {
		t.Run("OAuth本地估算_"+strings.TrimPrefix(path, "/"), func(t *testing.T) {
			oauthAccount := newOAuthVideoTestAccount(811, 1, nil)
			router, auditSpy, accountRepo, upstream := buildRouter(t, []service.Account{oauthAccount}, nil)

			// 1. 托管视频请求在审核和 SelectAccountForTokenCount 之前返回 422，零发送。
			for _, videoBody := range []string{hostedToolBody, hostedRefBody} {
				w := post(router, path, videoBody)
				require.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())
				require.Equal(t, "invalid_request_error", gjson.GetBytes(w.Body.Bytes(), "error.type").String())
				require.Equal(t, openaivideo.ErrUnsupported.Error(), gjson.GetBytes(w.Body.Bytes(), "error.message").String())
				require.Zero(t, auditSpy.calls.Load(), "托管视频拒绝必须早于审核桩")
				require.Zero(t, accountRepo.listCalls.Load(), "托管视频拒绝必须早于 SelectAccountForTokenCount")
				require.Empty(t, upstream.snapshot(), "托管视频拒绝必须零发送")
			}

			// 2. 普通文本正对照：审核桩和选号均被调用，OAuth 走本地估算返回 200 且零上游发送。
			wPlain := post(router, path, plainBody)
			require.Equal(t, http.StatusOK, wPlain.Code, wPlain.Body.String())
			require.Greater(t, gjson.GetBytes(wPlain.Body.Bytes(), "input_tokens").Int(), int64(0))
			require.Equal(t, int32(1), auditSpy.calls.Load(), "普通文本正对照必须经过审核桩")
			require.Positive(t, accountRepo.listCalls.Load(), "普通文本正对照必须经过 SelectAccountForTokenCount")
			require.Empty(t, upstream.snapshot(), "OAuth 本地估算不应发上游")
		})

		for _, apiKeyCase := range []struct {
			name    string
			baseURL string
		}{
			{name: "APIKey空base_url", baseURL: ""},
			{name: "APIKey官方api.openai.com", baseURL: "https://api.openai.com"},
		} {
			t.Run(apiKeyCase.name+"_"+strings.TrimPrefix(path, "/"), func(t *testing.T) {
				creds := map[string]any{"api_key": "sk-upstream-synthetic"}
				if apiKeyCase.baseURL != "" {
					creds["base_url"] = apiKeyCase.baseURL
				}
				apiKeyAccount := service.Account{
					ID:          821,
					Name:        "openai-apikey-count-tokens",
					Platform:    service.PlatformOpenAI,
					Type:        service.AccountTypeAPIKey,
					Status:      service.StatusActive,
					Schedulable: true,
					Concurrency: 4,
					Priority:    1,
					Credentials: creds,
					GroupIDs:    []int64{7100},
					AccountGroups: []service.AccountGroup{
						{AccountID: 821, GroupID: 7100, Priority: 1},
					},
				}
				router, auditSpy, accountRepo, upstream := buildRouter(t, []service.Account{apiKeyAccount}, func(_ int64, req *http.Request, _ []byte) *http.Response {
					if req.Method == http.MethodPost && req.URL.String() == "https://api.openai.com/v1/responses/input_tokens" {
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"object":"response.input_tokens","input_tokens":77}`)),
						}
					}
					return nil
				})

				// 反对照：托管视频请求返回 422，审核桩、选号、上游发送均为 0。
				wVideo := post(router, path, hostedToolBody)
				require.Equal(t, http.StatusUnprocessableEntity, wVideo.Code, wVideo.Body.String())
				require.Equal(t, openaivideo.ErrUnsupported.Error(), gjson.GetBytes(wVideo.Body.Bytes(), "error.message").String())
				require.Zero(t, auditSpy.calls.Load())
				require.Zero(t, accountRepo.listCalls.Load())
				require.Empty(t, upstream.snapshot())

				// 正对照：普通文本命中本地替身的官方 /v1/responses/input_tokens，返回 200。
				wPlain := post(router, path, plainBody)
				require.Equal(t, http.StatusOK, wPlain.Code, wPlain.Body.String())
				require.Equal(t, int64(77), gjson.GetBytes(wPlain.Body.Bytes(), "input_tokens").Int())
				require.Equal(t, int32(1), auditSpy.calls.Load())
				require.Positive(t, accountRepo.listCalls.Load())
				calls := upstream.snapshot()
				require.Len(t, calls, 1)
				require.Equal(t, http.MethodPost, calls[0].method)
				require.Equal(t, "https://api.openai.com/v1/responses/input_tokens", calls[0].url)

				// 再次发送托管视频请求，验证审核桩、选号、发送增量均为 0。
				auditBefore := auditSpy.calls.Load()
				listBefore := accountRepo.listCalls.Load()
				callsBefore := len(upstream.snapshot())
				wVideoAgain := post(router, path, hostedRefBody)
				require.Equal(t, http.StatusUnprocessableEntity, wVideoAgain.Code, wVideoAgain.Body.String())
				require.Equal(t, auditBefore, auditSpy.calls.Load())
				require.Equal(t, listBefore, accountRepo.listCalls.Load())
				require.Equal(t, callsBefore, len(upstream.snapshot()))
			})
		}
	}
}
