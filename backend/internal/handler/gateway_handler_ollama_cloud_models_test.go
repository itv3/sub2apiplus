package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// ollama_cloud 的默认模型目录 = DefaultOllamaCloudModelIDs：defaultModelIDsForPlatform
// 不得回落 Claude 列表（default 分支），/models 在账号侧清单缺失时回落该目录。
func TestDefaultModelIDsForPlatform_OllamaCloudReturnsDefaultCatalog(t *testing.T) {
	require.Equal(t, service.DefaultOllamaCloudModelIDs(), defaultModelIDsForPlatform(service.PlatformOllamaCloud))
	require.NotEmpty(t, defaultModelIDsForPlatform(service.PlatformAnthropic))
	for _, id := range defaultModelIDsForPlatform(service.PlatformOllamaCloud) {
		require.NotContains(t, id, "claude")
	}
}

func TestGatewayModels_OllamaCloudGroupListsAllowedModels(t *testing.T) {
	gin.SetMode(gin.TestMode)

	groupID := int64(9201)
	h := newGatewayModelsHandlerForTest(
		&gatewayModelsAccountRepoStub{
			byGroup: map[int64][]service.Account{
				groupID: {
					{
						ID:          1,
						Platform:    service.PlatformOllamaCloud,
						Type:        service.AccountTypeAPIKey,
						Credentials: map[string]any{},
						Extra:       map[string]any{service.OllamaCloudAllowedModelsExtraKey: []any{"gpt-oss:120b"}},
					},
				},
			},
		},
	)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{
		Group: &service.Group{ID: groupID, Platform: service.PlatformOllamaCloud},
	})

	h.Models(c)

	require.Equal(t, http.StatusOK, rec.Code)
	var got gatewayModelsResponseForTest
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.Equal(t, []string{"gpt-oss:120b"}, modelIDsForTest(got.Data))
}

// 账号侧清单缺失（deny-all）时 /models 回落 ollama 默认目录，而不是 Claude 列表。
func TestGatewayModels_OllamaCloudGroupWithoutListFallsBackToDefaultCatalog(t *testing.T) {
	gin.SetMode(gin.TestMode)

	groupID := int64(9202)
	h := newGatewayModelsHandlerForTest(
		&gatewayModelsAccountRepoStub{
			byGroup: map[int64][]service.Account{
				groupID: {
					{ID: 1, Platform: service.PlatformOllamaCloud, Type: service.AccountTypeAPIKey, Credentials: map[string]any{}},
				},
			},
		},
	)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{
		Group: &service.Group{ID: groupID, Platform: service.PlatformOllamaCloud},
	})

	h.Models(c)

	require.Equal(t, http.StatusOK, rec.Code)
	var got gatewayModelsResponseForTest
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.Equal(t, service.DefaultOllamaCloudModelIDs(), modelIDsForTest(got.Data),
		"ollama_cloud 不得回落 Claude 默认模型列表，应回落实测默认目录")
}

// 空组不应凭空生成目录；即使有可调度账号，也只列出该账号明确提供的模型。
func TestGatewayModels_CompositeListsOnlyConfiguredOllamaModels(t *testing.T) {
	gin.SetMode(gin.TestMode)
	groupID := int64(9203)
	list := func(accounts []service.Account) gatewayModelsResponseForTest {
		t.Helper()
		h := newGatewayModelsHandlerForTest(&gatewayModelsAccountRepoStub{byGroup: map[int64][]service.Account{groupID: accounts}})
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{Group: &service.Group{ID: groupID, Platform: service.PlatformComposite}})
		h.Models(c)
		require.Equal(t, http.StatusOK, rec.Code)
		var got gatewayModelsResponseForTest
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		return got
	}
	require.Empty(t, list(nil).Data)
	account := service.Account{ID: 1, Platform: service.PlatformOllamaCloud, Type: service.AccountTypeAPIKey,
		Status: service.StatusActive, Schedulable: true, Credentials: map[string]any{"api_protocol": service.APIProtocolChatCompletions}}
	require.Empty(t, list([]service.Account{account}).Data, "无映射的账号不得公开默认目录")
	account.Credentials["model_mapping"] = map[string]any{"gpt-oss:120b": "gpt-oss:120b"}
	require.Equal(t, []string{"gpt-oss:120b"}, modelIDsForTest(list([]service.Account{account}).Data))
	account.Credentials["api_protocol"] = service.APIProtocolAnthropic
	require.Empty(t, list([]service.Account{account}).Data, "不能把 Anthropic 账号列入 OpenAI 协议目录")
}
