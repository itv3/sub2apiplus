package routes

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	servermiddleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type responsesMissingKeyBody struct {
	io.ReadCloser
	reads int
}

func (b *responsesMissingKeyBody) Read(p []byte) (int, error) {
	b.reads++
	return b.ReadCloser.Read(p)
}

// 复用纯内存夹具的返回值，只为 Responses 链增加观测点。
type responsesMissingKeyBillingCache struct {
	videoRouteBillingCache
	reads int
}

func (c *responsesMissingKeyBillingCache) GetUserBalance(ctx context.Context, userID int64) (float64, error) {
	c.reads++
	return c.videoRouteBillingCache.GetUserBalance(ctx, userID)
}

// responsesMissingKeyStickyCache 支持按需写回并命中会话粘性，用于同时验证冷态与热态边界。
type responsesMissingKeyStickyCache struct {
	videoRouteStickyCache
	mu       sync.Mutex
	writable bool
	sessions map[string]int64
	reads    int
	hits     int
	writes   int
}

func (c *responsesMissingKeyStickyCache) key(groupID int64, sessionHash string) string {
	return fmt.Sprintf("%d:%s", groupID, sessionHash)
}

func (c *responsesMissingKeyStickyCache) GetSessionAccountID(ctx context.Context, groupID int64, sessionHash string) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reads++
	if c.writable && c.sessions != nil {
		if id, ok := c.sessions[c.key(groupID, sessionHash)]; ok {
			c.hits++
			return id, nil
		}
	}
	return c.videoRouteStickyCache.GetSessionAccountID(ctx, groupID, sessionHash)
}

func (c *responsesMissingKeyStickyCache) SetSessionAccountID(ctx context.Context, groupID int64, sessionHash string, accountID int64, ttl time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writes++
	if c.writable {
		if c.sessions == nil {
			c.sessions = make(map[string]int64)
		}
		c.sessions[c.key(groupID, sessionHash)] = accountID
		return nil
	}
	return c.videoRouteStickyCache.SetSessionAccountID(ctx, groupID, sessionHash, accountID, ttl)
}

type responsesMissingKeyAccountRepo struct {
	videoRouteAccountRepo
	lists int
}

func (r *responsesMissingKeyAccountRepo) ListSchedulableByGroupIDAndPlatform(ctx context.Context, groupID int64, platform string) ([]service.Account, error) {
	r.lists++
	return r.videoRouteAccountRepo.ListSchedulableByGroupIDAndPlatform(ctx, groupID, platform)
}

type responsesCountingAPIKeyRepo struct {
	*videoRouteAPIKeyRepo
	authCalls atomic.Int32
}

func (r *responsesCountingAPIKeyRepo) GetByKeyForAuth(ctx context.Context, key string) (*service.APIKey, error) {
	r.authCalls.Add(1)
	return r.videoRouteAPIKeyRepo.GetByKeyForAuth(ctx, key)
}

func TestMergeResponsesMissingKeyStopsBeforeGatewayWork(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const validKey = "responses-missing-key-fixture-only"
	for _, path := range []string{"/v1/responses", "/responses", "/backend-api/codex/responses"} {
		for _, affinity := range []struct {
			name    string
			session string
			body    string
		}{
			{
				name:    "session_header",
				session: "fixture-session-header",
				body:    `{"model":"gpt-5.4","stream":false,"input":"hello"}`,
			},
			{
				name: "body_cache_key",
				body: `{"model":"gpt-5.4","stream":false,"input":"hello","prompt_cache_key":"fixture-body-cache-key"}`,
			},
		} {
			t.Run(strings.TrimPrefix(path, "/")+"/"+affinity.name, func(t *testing.T) {
				account := newOAuthVideoTestAccount(801, 1, nil)
				group := &service.Group{
					ID: account.GroupIDs[0], Platform: service.PlatformOpenAI, Hydrated: true,
					Status: service.StatusActive, SubscriptionType: service.SubscriptionTypeStandard, RateMultiplier: 1,
				}
				user := &service.User{ID: 901, Role: service.RoleUser, Status: service.StatusActive, Balance: 50, Concurrency: 4}
				key := &service.APIKey{
					ID: 100, UserID: user.ID, Key: validKey, Status: service.StatusActive,
					GroupID: &group.ID, Group: group, User: user,
				}
				cfg := &config.Config{RunMode: config.RunModeStandard}
				cfg.Default.RateMultiplier = 1
				cfg.Gateway.MaxBodySize = 64 << 10
				cfg.Gateway.TextMaxBodySize = cfg.Gateway.MaxBodySize
				cfg.Gateway.OpenAIWS.ForceHTTP = true
				accountRepo := &responsesMissingKeyAccountRepo{videoRouteAccountRepo: videoRouteAccountRepo{accounts: []service.Account{account}}}
				billingRaw := &responsesMissingKeyBillingCache{}
				sticky := &responsesMissingKeyStickyCache{}
				// HTTP 发送完全由内存替身接管；即使回归导致前两次请求进入转发，也不会连网。
				upstream := &videoRouteUpstream{}
				rateRepo := &videoRouteRateRepo{}
				quotaRepo := &videoRouteQuotaRepo{}
				keyRepo := &videoRouteAPIKeyRepo{keys: map[string]*service.APIKey{validKey: key}}
				groupRepo := &videoRouteGroupRepo{groups: map[int64]*service.Group{group.ID: group}}
				apiKeys := service.NewAPIKeyService(keyRepo, nil, groupRepo, nil, rateRepo, nil, cfg)
				billing := service.NewBillingService(cfg, nil)
				billingCache := service.NewBillingCacheService(billingRaw, nil, nil, nil, nil, nil, cfg, quotaRepo)
				t.Cleanup(billingCache.Stop)
				concurrency := service.NewConcurrencyService(&videoRouteConcurrencyCache{})
				gateway := service.ProvideOpenAIGatewayService(
					accountRepo, nil, nil, &videoRouteUserRepo{}, nil, rateRepo, sticky, cfg,
					nil, concurrency, billing, nil, billingCache, upstream, &service.DeferredService{},
					nil, nil, nil, service.NewModelPricingResolver(nil, billing), nil, nil, nil, quotaRepo,
					newRouteFixtureEgressRuntime(t, upstream, cfg),
				)
				t.Cleanup(gateway.CloseOpenAIWSPool)
				router := gin.New()
				RegisterGatewayRoutes(router, &handler.Handlers{
					Gateway:       &handler.GatewayHandler{},
					OpenAIGateway: handler.NewOpenAIGatewayHandler(gateway, concurrency, billingCache, apiKeys, nil, nil, nil, nil, cfg),
				}, servermiddleware.NewAPIKeyAuthMiddleware(apiKeys, nil, cfg), apiKeys, nil, nil, nil, nil, cfg)

				send := func(keyHeader, keyValue string) (*httptest.ResponseRecorder, int) {
					req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(affinity.body))
					body := &responsesMissingKeyBody{ReadCloser: req.Body}
					req.Body = body
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("User-Agent", service.CodexCanonicalUserAgent())
					if affinity.session != "" {
						req.Header.Set("session_id", affinity.session)
					}
					if keyHeader != "" {
						req.Header.Set(keyHeader, keyValue)
					}
					w := httptest.NewRecorder()
					router.ServeHTTP(w, req)
					return w, body.reads
				}

				for _, denied := range []struct{ header, value, code string }{
					{code: "API_KEY_REQUIRED"},
					{header: "x-api-key", value: "unknown-fixture-key", code: "INVALID_API_KEY"},
				} {
					w, reads := send(denied.header, denied.value)
					require.Equal(t, http.StatusUnauthorized, w.Code, "%s: %s", denied.code, w.Body.String())
					require.Equal(t, denied.code, gjson.GetBytes(w.Body.Bytes(), "code").String())
					require.Zero(t, reads, "拒绝前不能读取正文")
					require.Zero(t, billingRaw.reads, "拒绝前不能查询计费余额缓存")
					require.Zero(t, sticky.reads, "拒绝前不能读取会话粘性缓存")
					require.Zero(t, sticky.writes, "拒绝前不能写入会话粘性缓存")
					require.Zero(t, accountRepo.lists, "拒绝前不能加载候选账号")
					require.Empty(t, upstream.snapshot(), "拒绝前不能调用出站传输")
				}

				// 同一路由、请求和下游夹具，仅更换网关凭据，证明零调用不是夹具没接通。
				w, reads := send("x-api-key", validKey)
				require.Equal(t, http.StatusOK, w.Code, "%s", w.Body.String())
				require.Positive(t, reads)
				require.Positive(t, billingRaw.reads)
				require.Positive(t, sticky.reads)
				require.Positive(t, sticky.writes)
				require.Positive(t, accountRepo.lists)
				requireSinglePlainResponsesCall(t, upstream.snapshot(), account.ID)
				require.Equal(t, "plain response", gjson.GetBytes(w.Body.Bytes(), "output.0.content.0.text").String())
			})
		}
	}
}

// 热态认证边界验证：
// 1. 缺 Key：先用有效 Key 预热可写回内存粘性桩并证明同会话粘性命中，再撤 Key 断言 401 且粘性/选号/发送增量为 0；
// 2. 未知 Key：启用认证负缓存，用同一合成未知 Key 请求，证明进入负缓存热命中后仍为 401 且零发送。
func TestMergeResponsesWarmAuthMissingAndNegativeCacheGuard(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const (
		validKey   = "responses-warm-auth-valid-key"
		unknownKey = "sk-synthetic-warm-unknown-key-401"
		sessionID  = "fixture-warm-sticky-session"
		plainBody  = `{"model":"gpt-5.4","stream":false,"input":"hello warm guard"}`
	)

	newWarmHarness := func(t *testing.T, enableNegativeCache bool) (
		*gin.Engine,
		*responsesMissingKeyStickyCache,
		*responsesMissingKeyAccountRepo,
		*responsesCountingAPIKeyRepo,
		*videoRouteUpstream,
	) {
		t.Helper()
		account := newOAuthVideoTestAccount(802, 1, nil)
		group := &service.Group{
			ID: account.GroupIDs[0], Platform: service.PlatformOpenAI, Hydrated: true,
			Status: service.StatusActive, SubscriptionType: service.SubscriptionTypeStandard, RateMultiplier: 1,
		}
		user := &service.User{ID: 902, Role: service.RoleUser, Status: service.StatusActive, Balance: 50, Concurrency: 4}
		key := &service.APIKey{
			ID: 102, UserID: user.ID, Key: validKey, Status: service.StatusActive,
			GroupID: &group.ID, Group: group, User: user,
		}
		cfg := &config.Config{RunMode: config.RunModeStandard}
		cfg.Default.RateMultiplier = 1
		cfg.Gateway.MaxBodySize = 64 << 10
		cfg.Gateway.TextMaxBodySize = cfg.Gateway.MaxBodySize
		cfg.Gateway.OpenAIWS.ForceHTTP = true
		if enableNegativeCache {
			cfg.APIKeyAuth = config.APIKeyAuthCacheConfig{
				L1Size:             100,
				L1TTLSeconds:       60,
				NegativeTTLSeconds: 30,
			}
		}

		accountRepo := &responsesMissingKeyAccountRepo{videoRouteAccountRepo: videoRouteAccountRepo{accounts: []service.Account{account}}}
		billingRaw := &responsesMissingKeyBillingCache{}
		sticky := &responsesMissingKeyStickyCache{writable: true}
		upstream := &videoRouteUpstream{}
		rateRepo := &videoRouteRateRepo{}
		quotaRepo := &videoRouteQuotaRepo{}
		keyRepo := &responsesCountingAPIKeyRepo{
			videoRouteAPIKeyRepo: &videoRouteAPIKeyRepo{keys: map[string]*service.APIKey{validKey: key}},
		}
		groupRepo := &videoRouteGroupRepo{groups: map[int64]*service.Group{group.ID: group}}
		apiKeys := service.NewAPIKeyService(keyRepo, nil, groupRepo, nil, rateRepo, nil, cfg)
		billing := service.NewBillingService(cfg, nil)
		billingCache := service.NewBillingCacheService(billingRaw, nil, nil, nil, nil, nil, cfg, quotaRepo)
		t.Cleanup(billingCache.Stop)
		concurrency := service.NewConcurrencyService(&videoRouteConcurrencyCache{})
		gateway := service.ProvideOpenAIGatewayService(
			accountRepo, nil, nil, &videoRouteUserRepo{}, nil, rateRepo, sticky, cfg,
			nil, concurrency, billing, nil, billingCache, upstream, &service.DeferredService{},
			nil, nil, nil, service.NewModelPricingResolver(nil, billing), nil, nil, nil, quotaRepo,
			newRouteFixtureEgressRuntime(t, upstream, cfg),
		)
		t.Cleanup(gateway.CloseOpenAIWSPool)
		router := gin.New()
		RegisterGatewayRoutes(router, &handler.Handlers{
			Gateway:       &handler.GatewayHandler{},
			OpenAIGateway: handler.NewOpenAIGatewayHandler(gateway, concurrency, billingCache, apiKeys, nil, nil, nil, nil, cfg),
		}, servermiddleware.NewAPIKeyAuthMiddleware(apiKeys, nil, cfg), apiKeys, nil, nil, nil, nil, cfg)
		return router, sticky, accountRepo, keyRepo, upstream
	}

	send := func(router *gin.Engine, path, keyHeader, keyValue string) (*httptest.ResponseRecorder, int) {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(plainBody))
		body := &responsesMissingKeyBody{ReadCloser: req.Body}
		req.Body = body
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", service.CodexCanonicalUserAgent())
		req.Header.Set("session_id", sessionID)
		if keyHeader != "" {
			req.Header.Set(keyHeader, keyValue)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w, body.reads
	}

	t.Run("缺Key_热态粘性命中后撤Key增量全为零", func(t *testing.T) {
		for _, path := range []string{"/v1/responses", "/responses", "/backend-api/codex/responses"} {
			t.Run(strings.TrimPrefix(path, "/"), func(t *testing.T) {
				router, sticky, accountRepo, _, upstream := newWarmHarness(t, false)

				// 1. 首次使用有效 Key 预热并写入同会话粘性。
				w1, _ := send(router, path, "x-api-key", validKey)
				require.Equal(t, http.StatusOK, w1.Code, w1.Body.String())
				require.Positive(t, sticky.writes, "首次请求必须写入会话粘性")

				// 2. 第二次使用同一有效 Key 与同一会话，证明热态同会话粘性命中。
				w2, _ := send(router, path, "x-api-key", validKey)
				require.Equal(t, http.StatusOK, w2.Code, w2.Body.String())
				require.Positive(t, sticky.hits, "同会话二次请求必须命中已预热的粘性映射")

				// 记录热态基线，撤掉 Key 再次发起同会话请求。
				stickyReadsBefore := sticky.reads
				stickyWritesBefore := sticky.writes
				listsBefore := accountRepo.lists
				upstreamCallsBefore := len(upstream.snapshot())

				wMissing, missingReads := send(router, path, "", "")
				require.Equal(t, http.StatusUnauthorized, wMissing.Code, wMissing.Body.String())
				require.Equal(t, "API_KEY_REQUIRED", gjson.GetBytes(wMissing.Body.Bytes(), "code").String())
				require.Zero(t, missingReads, "撤 Key 后拒绝前不得读取正文")
				require.Equal(t, stickyReadsBefore, sticky.reads, "撤 Key 后粘性读取增量必须为 0")
				require.Equal(t, stickyWritesBefore, sticky.writes, "撤 Key 后粘性写入增量必须为 0")
				require.Equal(t, listsBefore, accountRepo.lists, "撤 Key 后选号增量必须为 0")
				require.Equal(t, upstreamCallsBefore, len(upstream.snapshot()), "撤 Key 后发送增量必须为 0")
			})
		}
	})

	t.Run("未知Key_启用认证负缓存二次负命中仍为401且零发送", func(t *testing.T) {
		for _, path := range []string{"/v1/responses", "/responses", "/backend-api/codex/responses"} {
			t.Run(strings.TrimPrefix(path, "/"), func(t *testing.T) {
				router, sticky, accountRepo, keyRepo, upstream := newWarmHarness(t, true)

				// 首次请求未知 Key：回源仓库一次并返回 401，同时写入 L1 负缓存。
				w1, reads1 := send(router, path, "x-api-key", unknownKey)
				require.Equal(t, http.StatusUnauthorized, w1.Code, w1.Body.String())
				require.Equal(t, "INVALID_API_KEY", gjson.GetBytes(w1.Body.Bytes(), "code").String())
				require.Zero(t, reads1)
				require.Equal(t, int32(1), keyRepo.authCalls.Load(), "首次未知 Key 应查询一次仓库以建立负缓存")

				// 等待异步 Ristretto 负缓存落盘后，确认后续请求命中负缓存（仓库查询增量为 0）。
				require.Eventually(t, func() bool {
					before := keyRepo.authCalls.Load()
					wProbe, probeReads := send(router, path, "x-api-key", unknownKey)
					return wProbe.Code == http.StatusUnauthorized &&
						gjson.GetBytes(wProbe.Body.Bytes(), "code").String() == "INVALID_API_KEY" &&
						probeReads == 0 &&
						keyRepo.authCalls.Load() == before
				}, time.Second, 5*time.Millisecond, "同一未知 Key 必须命中认证负缓存")

				// 在已确认负缓存热态后，再发起正式第二次验证，断言仍返回 401 且仓库/粘性/选号/发送增量全为 0。
				repoBefore := keyRepo.authCalls.Load()
				w2, reads2 := send(router, path, "x-api-key", unknownKey)
				require.Equal(t, http.StatusUnauthorized, w2.Code, w2.Body.String())
				require.Equal(t, "INVALID_API_KEY", gjson.GetBytes(w2.Body.Bytes(), "code").String())
				require.Zero(t, reads2)
				require.Equal(t, repoBefore, keyRepo.authCalls.Load(), "负缓存命中后不得再回源仓库")
				require.Zero(t, sticky.reads)
				require.Zero(t, sticky.writes)
				require.Zero(t, accountRepo.lists)
				require.Empty(t, upstream.snapshot())
			})
		}
	})
}
