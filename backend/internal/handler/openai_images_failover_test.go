//go:build unit

package handler

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/officialegress"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type openAIImagesFailoverAccountRepo struct {
	service.AccountRepository
	accounts []service.Account
}

func (r openAIImagesFailoverAccountRepo) GetByID(_ context.Context, id int64) (*service.Account, error) {
	for i := range r.accounts {
		if r.accounts[i].ID == id {
			account := r.accounts[i]
			return &account, nil
		}
	}
	return nil, service.ErrNoAvailableAccounts
}

func (r openAIImagesFailoverAccountRepo) ListSchedulableByGroupIDAndPlatform(_ context.Context, _ int64, platform string) ([]service.Account, error) {
	return r.accountsForPlatform(platform), nil
}

func (r openAIImagesFailoverAccountRepo) ListSchedulableByPlatform(_ context.Context, platform string) ([]service.Account, error) {
	return r.accountsForPlatform(platform), nil
}

func (r openAIImagesFailoverAccountRepo) ListSchedulableUngroupedByPlatform(_ context.Context, platform string) ([]service.Account, error) {
	return r.accountsForPlatform(platform), nil
}

func (r openAIImagesFailoverAccountRepo) accountsForPlatform(platform string) []service.Account {
	out := make([]service.Account, 0, len(r.accounts))
	for _, account := range r.accounts {
		if account.Platform == platform {
			out = append(out, account)
		}
	}
	return out
}

type openAIImagesFailoverHTTPUpstream struct {
	service.HTTPUpstream
	mu         sync.Mutex
	accountIDs []int64
}

func (u *openAIImagesFailoverHTTPUpstream) Do(_ *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	u.mu.Lock()
	u.accountIDs = append(u.accountIDs, accountID)
	u.mu.Unlock()
	return &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type": []string{"text/event-stream"},
			"X-Request-Id": []string{"req_img_failover"},
		},
		Body: io.NopCloser(bytes.NewBufferString(
			"data: {\"type\":\"error\",\"error\":{\"type\":\"server_error\",\"code\":\"server_error\",\"message\":\"image backend unavailable\"}}\n\n",
		)),
	}, nil
}

// DoWithTLS 保持此用例原有的固定上游行为，同时覆盖 OAuth 图片端点
// 启用版本画像后的 TLS 发送路径。
func (u *openAIImagesFailoverHTTPUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, concurrency)
}

func (u *openAIImagesFailoverHTTPUpstream) calls() []int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]int64(nil), u.accountIDs...)
}

func newOpenAIFailoverGatewayService(
	t *testing.T,
	accountRepo service.AccountRepository,
	upstream service.HTTPUpstream,
	cfg *config.Config,
	channels ...*service.ChannelService,
) *service.OpenAIGatewayService {
	t.Helper()
	baseGuard := officialegress.DefaultGuard()
	guard, err := officialegress.NewGuard(
		baseGuard.Config(),
		officialegress.DefaultSinkCatalog(),
		officialegress.DefaultOfficialRouteCatalog(),
		baseGuard.Recorder(),
	)
	require.NoError(t, err)
	runtimeState, err := service.BuildOfficialEgressTransitionRuntime(
		guard, upstream, cfg, nil,
	)
	require.NoError(t, err)
	var channelService *service.ChannelService
	if len(channels) != 0 {
		channelService = channels[0]
	}
	return service.ProvideOpenAIGatewayService(
		accountRepo,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		cfg,
		nil,
		nil,
		nil,
		nil,
		nil,
		upstream,
		nil,
		nil,
		nil,
		nil,
		nil,
		channelService,
		nil,
		nil,
		nil,
		runtimeState,
	)
}

func TestOpenAIGatewayHandlerImages_SelectsUsingChannelMappedModel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const groupID = int64(3130)
	const requested = "gpt-image-1"
	const mapped = "gpt-image-2"
	const upstreamModel = "gpt-image-2.5-flare"
	cases := []struct {
		name, source, priced, accountType string
		allow                             bool
	}{
		{"映射且未启用限制", "", "", service.AccountTypeOAuth, true},
		{"按原请求允许", service.BillingModelSourceRequested, requested, service.AccountTypeOAuth, true},
		{"按原请求拒绝", service.BillingModelSourceRequested, mapped, service.AccountTypeOAuth, false},
		{"按渠道第一跳允许", service.BillingModelSourceChannelMapped, mapped, service.AccountTypeOAuth, true},
		{"按渠道第一跳拒绝", service.BillingModelSourceChannelMapped, upstreamModel, service.AccountTypeOAuth, false},
		{"API_Key按上游允许", service.BillingModelSourceUpstream, upstreamModel, service.AccountTypeAPIKey, true},
		{"API_Key按上游拒绝", service.BillingModelSourceUpstream, mapped, service.AccountTypeAPIKey, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			channels := service.NewChannelService(&poolAttemptFakeChannelRepo{
				channels: []service.Channel{{ID: 1, Status: service.StatusActive, GroupIDs: []int64{groupID},
					RestrictModels: tc.source != "", BillingModelSource: tc.source,
					ModelPricing: []service.ChannelModelPricing{{Platform: service.PlatformOpenAI, Models: []string{tc.priced}}},
					ModelMapping: map[string]map[string]string{service.PlatformOpenAI: {requested: mapped, mapped: upstreamModel}},
				}},
				platforms: map[int64]string{groupID: service.PlatformOpenAI},
			}, nil, nil, nil, nil)
			account := service.Account{
				ID: 1, Platform: service.PlatformOpenAI, Type: tc.accountType, Status: service.StatusActive, Schedulable: true,
				Credentials: map[string]any{"access_token": "fixture-token", "chatgpt_account_id": "fixture-account", "api_key": "fixture-key",
					"model_mapping": map[string]any{mapped: upstreamModel}},
			}
			if tc.accountType == service.AccountTypeAPIKey {
				account.Extra = map[string]any{"openai_passthrough": true}
			}
			upstream := &openAIImagesFailoverHTTPUpstream{}
			cfg := &config.Config{RunMode: config.RunModeSimple}
			gateway := newOpenAIFailoverGatewayService(t, openAIImagesFailoverAccountRepo{accounts: []service.Account{account}}, upstream, cfg, channels)
			billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(billing.Stop)
			handler := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing,
				service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
			recorder, c := serveOpenAIImagesSizeRoutingRequest(handler, groupID, `{"model":"gpt-image-1","prompt":"draw"}`)
			if !tc.allow {
				require.Empty(t, upstream.calls())
				require.Empty(t, c.GetString(service.OpsUpstreamModelKey))
				require.GreaterOrEqual(t, recorder.Code, http.StatusBadRequest)
				return
			}
			// 固定上游桩返回失败；捕获证明合法账号经过了完整选号和原端点转发。
			require.Equal(t, []int64{account.ID}, upstream.calls())
			require.Equal(t, upstreamModel, c.GetString(service.OpsUpstreamModelKey))
		})
	}
}

func TestOpenAIGatewayHandlerImages_MaskUsesCompatibleAPIKey(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, withAPIKey := range []bool{false, true} {
		name := "只有受管账号"
		if withAPIKey {
			name = "混合账号池"
		}
		t.Run(name, func(t *testing.T) {
			accounts := []service.Account{{ID: 1, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Status: service.StatusActive, Schedulable: true,
				Credentials: map[string]any{"access_token": "fixture-token", "chatgpt_account_id": "fixture-account"}}}
			if withAPIKey {
				accounts = append(accounts, service.Account{ID: 2, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true, Priority: 20,
					Credentials: map[string]any{"api_key": "fixture-key"}})
			}
			var body bytes.Buffer
			writer := multipart.NewWriter(&body)
			require.NoError(t, writer.WriteField("model", "gpt-image-2"))
			require.NoError(t, writer.WriteField("prompt", "edit"))
			for _, field := range []string{"image", "mask"} {
				part, err := writer.CreateFormFile(field, "fixture.png")
				require.NoError(t, err)
				_, err = part.Write([]byte("fixture-image"))
				require.NoError(t, err)
			}
			require.NoError(t, writer.Close())
			upstream := &openAIImagesFailoverHTTPUpstream{}
			cfg := &config.Config{RunMode: config.RunModeSimple}
			gateway := newOpenAIFailoverGatewayService(t, openAIImagesSizeRoutingAccountRepo{openAIImagesFailoverAccountRepo{accounts: accounts}}, upstream, cfg)
			billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(billing.Stop)
			handler := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing,
				service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
			groupID := int64(3155)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", &body)
			c.Request.Header.Set("Content-Type", writer.FormDataContentType())
			c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{
				ID: 99, GroupID: &groupID, Group: &service.Group{ID: groupID, AllowImageGeneration: true}, User: &service.User{ID: 100},
			})
			c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 100})
			handler.Images(c)
			if !withAPIKey {
				require.Empty(t, upstream.calls())
				require.GreaterOrEqual(t, rec.Code, http.StatusBadRequest)
				return
			}
			require.Equal(t, []int64{2}, upstream.calls())
		})
	}
}

func TestOpenAIGatewayHandlerImages_ServerErrorFailsOverAndReturnsClearErrorWhenExhausted(t *testing.T) {
	gin.SetMode(gin.TestMode)
	groupID := int64(3130)
	accounts := []service.Account{
		{
			ID:          1,
			Name:        "image-account-1",
			Platform:    service.PlatformOpenAI,
			Type:        service.AccountTypeOAuth,
			Status:      service.StatusActive,
			Schedulable: true,
			Concurrency: 0,
			Priority:    0,
			Credentials: map[string]any{
				"access_token":       "token-1",
				"chatgpt_account_id": "chatgpt-account-1",
			},
		},
		{
			ID:          2,
			Name:        "image-account-2",
			Platform:    service.PlatformOpenAI,
			Type:        service.AccountTypeOAuth,
			Status:      service.StatusActive,
			Schedulable: true,
			Concurrency: 0,
			Priority:    1,
			Credentials: map[string]any{
				"access_token":       "token-2",
				"chatgpt_account_id": "chatgpt-account-2",
			},
		},
	}
	accountRepo := openAIImagesFailoverAccountRepo{accounts: accounts}
	upstream := &openAIImagesFailoverHTTPUpstream{}
	cfg := &config.Config{RunMode: config.RunModeSimple}
	gatewayService := newOpenAIFailoverGatewayService(t, accountRepo, upstream, cfg)
	billingService := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billingService.Stop)
	concurrencyService := service.NewConcurrencyService(nil)
	handler := NewOpenAIGatewayHandler(
		gatewayService,
		concurrencyService,
		billingService,
		service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg),
		nil,
		nil,
		nil,
		nil,
		cfg,
	)
	handler.maxAccountSwitches = 10

	body := []byte(`{"model":"gpt-image-1","prompt":"draw a cat","quality":"high","size":"1536x1024"}`)
	core, observedLogs := observer.New(zap.DebugLevel)
	requestCtx := logger.IntoContext(context.Background(), zap.New(core))
	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", bytes.NewReader(body)).WithContext(requestCtx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = req
	c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{
		ID:      99,
		GroupID: &groupID,
		Group: &service.Group{
			ID:                   groupID,
			AllowImageGeneration: true,
		},
		User: &service.User{ID: 100},
	})
	c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 100, Concurrency: 0})

	handler.Images(c)

	accountSelectingLogs := observedLogs.FilterMessage("openai.images.account_selecting").All()
	require.NotEmpty(t, accountSelectingLogs)
	loggedFields := make(map[string]string)
	for _, field := range accountSelectingLogs[0].Context {
		loggedFields[field.Key] = field.String
	}
	require.Equal(t, "high", loggedFields["img_quality"])
	require.Equal(t, "1536x1024", loggedFields["img_size"])
	require.NotContains(t, loggedFields, "prompt")

	require.Equal(t, []int64{1, 2}, upstream.calls())
	require.Equal(t, http.StatusBadGateway, rec.Code)
	require.Equal(t, "upstream_error", gjson.GetBytes(rec.Body.Bytes(), "error.type").String())
	require.Equal(t, "Upstream service temporarily unavailable", gjson.GetBytes(rec.Body.Bytes(), "error.message").String())

	rawEvents, ok := c.Get(service.OpsUpstreamErrorsKey)
	require.True(t, ok)
	events, ok := rawEvents.([]*service.OpsUpstreamErrorEvent)
	require.True(t, ok)
	require.Len(t, events, 2)
	require.Equal(t, "failover", events[0].Kind)
	require.Equal(t, "failover", events[1].Kind)
}
