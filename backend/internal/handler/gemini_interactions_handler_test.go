//go:build unit

package handler

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

type interactionsHandlerUpstream struct {
	service.HTTPUpstream
	mu         sync.Mutex
	accountIDs []int64
	respBody   string
}

func (u *interactionsHandlerUpstream) Do(req *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	if req.Body != nil {
		_, _ = io.ReadAll(req.Body)
	}
	u.mu.Lock()
	u.accountIDs = append(u.accountIDs, accountID)
	body := u.respBody
	u.mu.Unlock()
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}, nil
}

func (u *interactionsHandlerUpstream) calledAccounts() []int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]int64(nil), u.accountIDs...)
}

func TestGeminiV1BetaInteractions_SkipsCodeAssistOAuthAndBills8K(t *testing.T) {
	env := newCachedBillingEnv(t, 500, 901, 902)
	env.group.AllowImageGeneration = true
	// Account 901 has higher priority (smaller Priority value) but is Code Assist OAuth (with project_id).
	env.accounts[901].Type = service.AccountTypeOAuth
	env.accounts[901].Priority = 0
	env.accounts[901].Credentials = map[string]any{"project_id": "code-assist-proj"}

	// Account 902 is a standard Gemini API Key account.
	env.accounts[902].Type = service.AccountTypeAPIKey
	env.accounts[902].Priority = 1
	env.accounts[902].Credentials = map[string]any{
		"api_key":  "gemini-key-902",
		"base_url": "https://generativelanguage.googleapis.com",
	}

	upstream := &interactionsHandlerUpstream{
		respBody: `{
			"id": "v1_int_sticky_902",
			"object": "interaction",
			"model": "gemini-nano-banana-3",
			"status": "completed",
			"outputs": [
				{"type": "image", "mime_type": "image/svg+xml", "data": "PHN2Zz48L3N2Zz4="},
				{"type": "image", "mime_type": "image/png", "data": "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="}
			],
			"usage": {"total_input_tokens": 40, "total_output_tokens": 2500}
		}`,
	}
	env.h.geminiCompatService = service.NewGeminiMessagesCompatService(
		&cachedBillingAccountRepo{accounts: env.accounts},
		nil, nil, nil, nil, nil, upstream, nil, &config.Config{},
	)

	rec := env.serve(
		http.MethodPost,
		"/v1beta/interactions",
		`{"model":"models/gemini-nano-banana-3","input":"logo","response_format":{"type":"image","image_size":"8K"}}`,
		nil,
		env.h.GeminiV1BetaInteractions,
	)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, []int64{902}, upstream.calledAccounts(), "Code Assist OAuth account must be skipped without upstream call")

	totals := env.waitForUsage(t, 1)
	require.InDelta(t, 0.3402, totals[0], 1e-6, "SVG+PNG preview at 8K should bill 1 image at Nano Banana 3 8K default rate")
	logEntry := env.usage.first()
	require.Equal(t, 1, logEntry.ImageCount)
	require.NotNil(t, logEntry.ImageSize)
	require.Equal(t, service.ImageBillingSize8K, *logEntry.ImageSize)
}

func TestGeminiV1BetaInteractions_OnlyIncompatibleAccountsReturns400(t *testing.T) {
	env := newCachedBillingEnv(t, 500, 901)
	env.group.AllowImageGeneration = true
	env.accounts[901].Type = service.AccountTypeOAuth
	env.accounts[901].Credentials = map[string]any{"project_id": "code-assist-only"}

	upstream := &interactionsHandlerUpstream{respBody: `{}`}
	env.h.geminiCompatService = service.NewGeminiMessagesCompatService(
		&cachedBillingAccountRepo{accounts: env.accounts},
		nil, nil, nil, nil, nil, upstream, nil, &config.Config{},
	)

	rec := env.serve(
		http.MethodPost,
		"/v1beta/interactions",
		`{"model":"gemini-2.5-flash","input":"hello"}`,
		nil,
		env.h.GeminiV1BetaInteractions,
	)

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "No compatible Gemini accounts available for Interactions API")
	require.Empty(t, upstream.calledAccounts())
}

// interactionsStickyCache 是仅用于续链归属验证的内存粘性缓存桩（按 groupID + sessionKey 隔离）。
type interactionsStickyCache struct {
	service.GatewayCache
	mu       sync.Mutex
	bindings map[string]int64
}

func (c *interactionsStickyCache) compositeKey(groupID int64, key string) string {
	return fmt.Sprintf("%d:%s", groupID, key)
}

func (c *interactionsStickyCache) GetSessionAccountID(_ context.Context, groupID int64, key string) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if id, ok := c.bindings[c.compositeKey(groupID, key)]; ok && id > 0 {
		return id, nil
	}
	return 0, service.ErrStickySessionNotFound
}

func (c *interactionsStickyCache) SetSessionAccountID(_ context.Context, groupID int64, key string, accountID int64, _ time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.bindings == nil {
		c.bindings = make(map[string]int64)
	}
	c.bindings[c.compositeKey(groupID, key)] = accountID
	return nil
}

func (c *interactionsStickyCache) RefreshSessionTTL(_ context.Context, _ int64, _ string, _ time.Duration) error {
	return nil
}

func (c *interactionsStickyCache) DeleteSessionAccountID(_ context.Context, groupID int64, key string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.bindings, c.compositeKey(groupID, key))
	return nil
}

// interactionsDynamicUpstream 允许每个用例自定义上游响应与错误，同时记录所有发送账号及请求体。
type interactionsDynamicUpstream struct {
	service.HTTPUpstream
	mu         sync.Mutex
	accountIDs []int64
	bodies     []string
	handler    func(req *http.Request, accountID int64, callIndex int) (*http.Response, error)
}

func (u *interactionsDynamicUpstream) Do(req *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	var bodyBytes []byte
	if req.Body != nil {
		bodyBytes, _ = io.ReadAll(req.Body)
	}
	u.mu.Lock()
	u.accountIDs = append(u.accountIDs, accountID)
	u.bodies = append(u.bodies, string(bodyBytes))
	callIdx := len(u.accountIDs)
	fn := u.handler
	u.mu.Unlock()
	return fn(req, accountID, callIdx)
}

func (u *interactionsDynamicUpstream) calledAccounts() []int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]int64(nil), u.accountIDs...)
}

func newInteractionsChainTestEnv(t *testing.T, accountIDs ...int64) (*cachedBillingEnv, *interactionsStickyCache, *interactionsDynamicUpstream) {
	t.Helper()
	env := newCachedBillingEnv(t, 500, accountIDs...)
	env.group.AllowImageGeneration = true
	stickyCache := &interactionsStickyCache{bindings: make(map[string]int64)}

	scheduled := make([]*service.Account, 0, len(accountIDs))
	for i, id := range accountIDs {
		acc := env.accounts[id]
		acc.Priority = i
		acc.Credentials = map[string]any{
			"api_key":  fmt.Sprintf("gemini-key-%d", id),
			"base_url": "https://generativelanguage.googleapis.com",
		}
		scheduled = append(scheduled, acc)
	}

	cfg := &config.Config{}
	cfg.Default.RateMultiplier = 1
	cfg.Gateway.MaxAccountSwitchesGemini = 3

	snapshot := service.NewSchedulerSnapshotService(&fakeSchedulerCache{accounts: scheduled}, nil, nil, nil, nil)
	gw := service.NewGatewayService(
		&cachedBillingAccountRepo{accounts: env.accounts},
		&fakeGroupRepo{group: env.group},
		env.usage,
		nil,
		&cachedBillingUserRepo{balance: 500},
		nil,
		nil,
		stickyCache,
		cfg,
		snapshot,
		nil,
		nil,
		nil,
		&service.BillingCacheService{},
		nil,
		nil,
		&service.DeferredService{},
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
	)
	upstream := &interactionsDynamicUpstream{
		handler: func(_ *http.Request, accountID int64, callIdx int) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body: io.NopCloser(strings.NewReader(fmt.Sprintf(
					`{"id":"v1_int_%d_%d","object":"interaction","model":"gemini-2.5-flash","status":"completed","usage":{"total_input_tokens":10,"total_output_tokens":5}}`,
					accountID, callIdx,
				))),
			}, nil
		},
	}
	env.h.gatewayService = gw
	env.h.maxAccountSwitchesGemini = 3
	env.h.geminiCompatService = service.NewGeminiMessagesCompatService(
		&cachedBillingAccountRepo{accounts: env.accounts},
		nil, nil, nil, nil, nil, upstream, nil, cfg,
	)
	return env, stickyCache, upstream
}

func TestGeminiV1BetaInteractions_ChainAuthorization_PositiveAndNegativeMatrix(t *testing.T) {
	t.Run("正例：原归属账号经授权续接成功", func(t *testing.T) {
		env, _, upstream := newInteractionsChainTestEnv(t, 901, 902)

		// 首轮建立粘性归属（优先选中 901）
		rec1 := env.serve(http.MethodPost, "/v1beta/interactions",
			`{"model":"gemini-2.5-flash","input":"turn 1"}`, nil, env.h.GeminiV1BetaInteractions)
		require.Equal(t, http.StatusOK, rec1.Code, rec1.Body.String())
		require.Equal(t, []int64{901}, upstream.calledAccounts())

		// 二轮携首轮返回的 interaction_id 续链，必须继续路由并授权给原账号 901
		rec2 := env.serve(http.MethodPost, "/v1beta/interactions",
			`{"model":"gemini-2.5-flash","previous_interaction_id":"v1_int_901_1","input":"turn 2"}`, nil, env.h.GeminiV1BetaInteractions)
		require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
		require.Equal(t, []int64{901, 901}, upstream.calledAccounts())
	})

	t.Run("反例：粘性命中账号变为不支持类型而重选其他账号时阻断转发", func(t *testing.T) {
		env, stickyCache, upstream := newInteractionsChainTestEnv(t, 901, 902)
		const prevID = "v1_int_bound_901"
		require.NoError(t, stickyCache.SetSessionAccountID(
			context.Background(), env.group.ID, geminiInteractionStickyKey(env.apiKey.ID, prevID), 901, time.Hour,
		))
		// 901 变为不支持 Interactions 的 Code Assist OAuth，调度重选将落到 902
		env.accounts[901].Type = service.AccountTypeOAuth
		env.accounts[901].Credentials = map[string]any{"project_id": "code-assist-proj"}

		rec := env.serve(http.MethodPost, "/v1beta/interactions",
			`{"model":"gemini-2.5-flash","previous_interaction_id":"`+prevID+`","input":"turn 2"}`, nil, env.h.GeminiV1BetaInteractions)
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "unsupported")
		require.Empty(t, upstream.calledAccounts(), "原归属账号不支持时不得携 previous_interaction_id 转发到重选账号 902")
	})

	t.Run("反例：原归属账号故障触发FailoverContinue换号时阻断转发到新账号", func(t *testing.T) {
		env, stickyCache, upstream := newInteractionsChainTestEnv(t, 901, 902)
		const prevID = "v1_int_failover_901"
		require.NoError(t, stickyCache.SetSessionAccountID(
			context.Background(), env.group.ID, geminiInteractionStickyKey(env.apiKey.ID, prevID), 901, time.Hour,
		))
		// 901 返回 503 触发 UpstreamFailoverError -> FailoverContinue，循环下一轮将选到 902
		upstream.handler = func(_ *http.Request, accountID int64, _ int) (*http.Response, error) {
			if accountID == 901 {
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"overloaded"}}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"id":"v1_int_902_should_not_run","status":"completed"}`)),
			}, nil
		}

		rec := env.serve(http.MethodPost, "/v1beta/interactions",
			`{"model":"gemini-2.5-flash","previous_interaction_id":"`+prevID+`","input":"turn 2"}`, nil, env.h.GeminiV1BetaInteractions)
		require.NotEqual(t, http.StatusOK, rec.Code, rec.Body.String())
		for _, called := range upstream.calledAccounts() {
			require.Equal(t, int64(901), called, "故障切换绝不得携 previous_interaction_id 转发到其他账号 902")
		}
		require.NotEmpty(t, upstream.calledAccounts())
	})

	t.Run("正例：原归属账号同号重试仍被放行并成功完成", func(t *testing.T) {
		env, stickyCache, upstream := newInteractionsChainTestEnv(t, 901, 902)
		const prevID = "v1_int_same_retry_901"
		require.NoError(t, stickyCache.SetSessionAccountID(
			context.Background(), env.group.ID, geminiInteractionStickyKey(env.apiKey.ID, prevID), 901, time.Hour,
		))
		// 901 首次返回 503 触发同号重试，二次恢复 200（同时测试服务内同号重试与仅单账号退避重试）
		cfg := &config.Config{}
		cfg.Default.RateMultiplier = 1
		cfg.Gateway.MaxAccountSwitchesGemini = 3
		cfg.Gateway.MaxSameAccountRetriesGemini = 1
		env.h.geminiCompatService = service.NewGeminiMessagesCompatService(
			&cachedBillingAccountRepo{accounts: env.accounts},
			nil, nil, nil, nil, nil, upstream, nil, cfg,
		)
		attemptsOn901 := 0
		upstream.handler = func(_ *http.Request, accountID int64, _ int) (*http.Response, error) {
			require.Equal(t, int64(901), accountID)
			attemptsOn901++
			if attemptsOn901 == 1 {
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"transient"}}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"id":"v1_int_901_retried","status":"completed","usage":{"total_input_tokens":8,"total_output_tokens":4}}`)),
			}, nil
		}

		rec := env.serve(http.MethodPost, "/v1beta/interactions",
			`{"model":"gemini-2.5-flash","previous_interaction_id":"`+prevID+`","input":"turn 2"}`, nil, env.h.GeminiV1BetaInteractions)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, []int64{901, 901}, upstream.calledAccounts())
	})

	t.Run("正例：handler层单账号503退避重选原归属账号仍被放行并成功", func(t *testing.T) {
		env, stickyCache, upstream := newInteractionsChainTestEnv(t, 901)
		const prevID = "v1_int_backoff_same_901"
		require.NoError(t, stickyCache.SetSessionAccountID(
			context.Background(), env.group.ID, geminiInteractionStickyKey(env.apiKey.ID, prevID), 901, time.Hour,
		))
		attempts := 0
		upstream.handler = func(_ *http.Request, accountID int64, _ int) (*http.Response, error) {
			require.Equal(t, int64(901), accountID)
			attempts++
			if attempts == 1 {
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"overloaded"}}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"id":"v1_int_901_after_backoff","status":"completed","usage":{"total_input_tokens":8,"total_output_tokens":4}}`)),
			}, nil
		}

		rec := env.serve(http.MethodPost, "/v1beta/interactions",
			`{"model":"gemini-2.5-flash","previous_interaction_id":"`+prevID+`","input":"turn 2"}`, nil, env.h.GeminiV1BetaInteractions)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, []int64{901, 901}, upstream.calledAccounts())
	})

	t.Run("反例：换Key、换组或缓存未命中均拒绝转发", func(t *testing.T) {
		env, stickyCache, upstream := newInteractionsChainTestEnv(t, 901, 902)
		const prevID = "v1_int_owned_by_key7_group42"
		require.NoError(t, stickyCache.SetSessionAccountID(
			context.Background(), env.group.ID, geminiInteractionStickyKey(env.apiKey.ID, prevID), 901, time.Hour,
		))

		// 1. 缓存未命中（未知 previous_interaction_id）
		recMiss := env.serve(http.MethodPost, "/v1beta/interactions",
			`{"model":"gemini-2.5-flash","previous_interaction_id":"v1_int_unknown","input":"turn 2"}`, nil, env.h.GeminiV1BetaInteractions)
		require.Equal(t, http.StatusBadRequest, recMiss.Code, recMiss.Body.String())
		require.Empty(t, upstream.calledAccounts())

		// 2. 换 Key（同一分组，但 apiKey.ID 改为 8）
		origKeyID := env.apiKey.ID
		env.apiKey.ID = 8
		recOtherKey := env.serve(http.MethodPost, "/v1beta/interactions",
			`{"model":"gemini-2.5-flash","previous_interaction_id":"`+prevID+`","input":"turn 2"}`, nil, env.h.GeminiV1BetaInteractions)
		require.Equal(t, http.StatusBadRequest, recOtherKey.Code, recOtherKey.Body.String())
		require.Empty(t, upstream.calledAccounts())
		env.apiKey.ID = origKeyID

		// 3. 换组（同一 Key，但 GroupID 改为 99）
		otherGroupID := int64(99)
		origGroup := env.group
		otherGroup := &service.Group{ID: otherGroupID, Hydrated: true, Platform: service.PlatformGemini, Status: service.StatusActive, RateMultiplier: 1}
		env.group = otherGroup
		env.apiKey.GroupID = &otherGroupID
		env.apiKey.Group = otherGroup
		recOtherGroup := env.serve(http.MethodPost, "/v1beta/interactions",
			`{"model":"gemini-2.5-flash","previous_interaction_id":"`+prevID+`","input":"turn 2"}`, nil, env.h.GeminiV1BetaInteractions)
		require.Equal(t, http.StatusBadRequest, recOtherGroup.Code, recOtherGroup.Body.String())
		require.Empty(t, upstream.calledAccounts())
		env.group = origGroup
		env.apiKey.GroupID = &origGroup.ID
		env.apiKey.Group = origGroup
	})
}
