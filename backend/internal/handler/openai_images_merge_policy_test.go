//go:build unit

package handler

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/officialegress"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const (
	mergeImagesOAuthID  int64 = 1
	mergeImagesAPIKeyID int64 = 2
	mergeImagesFixture        = "aW1hZ2U="
)

func mergeImagesPolicyAccounts() (service.Account, service.Account) {
	// 两个账号均不配置 model_mapping，让测试覆盖空映射而不是白名单命中。
	return service.Account{
		ID: mergeImagesOAuthID, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
		Status: service.StatusActive, Schedulable: true, Priority: 1,
		Credentials: map[string]any{"access_token": "fixture-token", "chatgpt_account_id": "fixture-account"},
	}, service.Account{
		ID: mergeImagesAPIKeyID, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
		Status: service.StatusActive, Schedulable: true, Priority: 20,
		Credentials: map[string]any{"api_key": "fixture-key", "base_url": "https://fixture.example/v1"},
	}
}

func serveMergeImagesPolicy(t *testing.T, path, body string, accounts ...service.Account) (*httptest.ResponseRecorder, []compositePoolUpstreamCall, int64) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	groupID := int64(3170)
	group := &service.Group{ID: groupID, Platform: service.PlatformComposite, AllowImageGeneration: true, RateMultiplier: 1}
	channels := service.NewChannelService(&poolAttemptFakeChannelRepo{
		channels:  []service.Channel{{ID: 1, Status: service.StatusActive, GroupIDs: []int64{groupID}}},
		platforms: map[int64]string{groupID: service.PlatformComposite},
	}, nil, nil, nil, nil)
	upstream := &compositePoolFakeUpstream{respond: func(_ compositePoolUpstreamCall, _ int) *http.Response {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"created":1710000000,"data":[{"b64_json":"` + mergeImagesFixture + `"}]}`)),
		}
	}}
	// 保留真实的调度、解析和出站守卫；传输、守卫记录和账务依赖都局限在本用例内。
	cfg := &config.Config{RunMode: config.RunModeSimple}
	guard, err := officialegress.NewGuard(officialegress.DefaultGuard().Config(),
		officialegress.DefaultSinkCatalog(), officialegress.DefaultOfficialRouteCatalog(), nil)
	require.NoError(t, err)
	runtime, err := service.BuildOfficialEgressTransitionRuntime(guard, upstream, cfg, nil)
	require.NoError(t, err)
	repo := openAIImagesSizeRoutingAccountRepo{openAIImagesFailoverAccountRepo{accounts: accounts}}
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	gateway := service.ProvideOpenAIGatewayService(
		repo, nil, nil, nil, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil), nil,
		billing, upstream, &service.DeferredService{}, nil, nil, nil, nil, channels, nil, nil, nil, runtime,
	)
	h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing,
		service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
	router := gin.New()
	var selectedID int64
	router.Use(func(c *gin.Context) {
		// 仅填充鉴权中间件的合成输出，不预先钉住目标平台、映射模型或账号。
		c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{
			ID: 99, GroupID: &groupID, Group: group, User: &service.User{ID: 100},
		})
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 100})
		c.Next()
		selectedID = c.GetInt64(opsAccountIDKey)
	})
	router.POST("/v1/images/generations", h.Images)
	router.POST("/v1/images/edits", h.Images)
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec, upstream.snapshot(), selectedID
}

func TestMergeImagesPolicyCompositeEmptyMapping(t *testing.T) {
	const path = "/v1/images/generations"
	const body = `{"model":"gpt-image-2","prompt":"fixture","frame_count":2}`
	oauth, apiKey := mergeImagesPolicyAccounts()

	t.Run("兼容账号优先于不支持字段的高优先级受管账号", func(t *testing.T) {
		rec, sends, _ := serveMergeImagesPolicy(t, path, body, oauth, apiKey)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, mergeImagesFixture, gjson.GetBytes(rec.Body.Bytes(), "data.0.b64_json").String())
		require.Len(t, sends, 1)
		require.Equal(t, mergeImagesAPIKeyID, sends[0].AccountID)
		require.Equal(t, path, sends[0].Path)
		require.Equal(t, "gpt-image-2", gjson.GetBytes(sends[0].Body, "model").String())
		require.Equal(t, int64(2), gjson.GetBytes(sends[0].Body, "frame_count").Int(), "不能丢掉字段后再发送")
	})

	t.Run("无兼容账号时返回明确错误并零发送", func(t *testing.T) {
		rec, sends, selectedID := serveMergeImagesPolicy(t, path, body, oauth)
		require.Zero(t, selectedID)
		require.Empty(t, sends)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		require.Equal(t, "api_error", gjson.GetBytes(rec.Body.Bytes(), "error.type").String())
		require.Equal(t, "No available compatible accounts", gjson.GetBytes(rec.Body.Bytes(), "error.message").String())
	})
}

func TestMergeImagesPolicyFileIDMixedPool(t *testing.T) {
	const path = "/v1/images/edits"
	const images = `[{"file_id":"file-fixture"},{"image_url":"data:image/png;base64,QUFB"}]`
	const body = `{"model":"gpt-image-2","prompt":"fixture","images":` + images + `}`
	oauth, apiKey := mergeImagesPolicyAccounts()

	t.Run("受管账号获选时仅走受管编辑端点", func(t *testing.T) {
		rec, sends, _ := serveMergeImagesPolicy(t, path, body, oauth, apiKey)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, mergeImagesFixture, gjson.GetBytes(rec.Body.Bytes(), "data.0.b64_json").String())
		require.Len(t, sends, 1)
		require.Equal(t, mergeImagesOAuthID, sends[0].AccountID)
		require.Equal(t, "/backend-api/codex/images/edits", sends[0].Path)
		require.JSONEq(t, images, gjson.GetBytes(sends[0].Body, "images").Raw)
	})

	t.Run("普通账号获选时本地拒绝且不切号", func(t *testing.T) {
		// 即便池中另有受管账号，普通账号也不能借用其授权发送会话文件引用。
		preferredAPIKey := apiKey
		preferredAPIKey.Priority = 0
		rec, sends, selectedID := serveMergeImagesPolicy(t, path, body, oauth, preferredAPIKey)
		require.Equal(t, mergeImagesAPIKeyID, selectedID)
		require.Empty(t, sends)
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Equal(t, "invalid_request_error", gjson.GetBytes(rec.Body.Bytes(), "error.type").String())
		require.Equal(t, "images[].file_id is not supported (use images[].image_url instead)", gjson.GetBytes(rec.Body.Bytes(), "error.message").String())
	})
}
