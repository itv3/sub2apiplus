//go:build unit

package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/websearch"
	"github.com/Wei-Shaw/sub2api/internal/service"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type webSearchSettingRepoStub struct {
	service.SettingRepository
	values map[string]string
}

func (r *webSearchSettingRepoStub) GetValue(_ context.Context, key string) (string, error) {
	if v, ok := r.values[key]; ok {
		return v, nil
	}
	return "", service.ErrSettingNotFound
}

func (r *webSearchSettingRepoStub) Set(_ context.Context, key, value string) error {
	if r.values == nil {
		r.values = make(map[string]string)
	}
	r.values[key] = value
	return nil
}

func TestTestWebSearchEmulationReturnsFailureCause(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service.SetWebSearchManager(nil)
	t.Cleanup(func() { service.SetWebSearchManager(nil) })

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/admin/settings/web-search-emulation/test", bytes.NewBufferString(`{"query":"golang"}`))
	c.Request.Header.Set("Content-Type", "application/json")

	(&SettingHandler{}).TestWebSearchEmulation(c)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	var body struct {
		Message string `json:"message"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Contains(t, body.Message, "Web search test failed")
	require.Contains(t, body.Message, "save config first", "the admin must see why the test failed, not a generic internal error")
}

func TestWebSearchEmulationConfig_MinimalSecretProtection(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service.SetWebSearchManager(nil)
	t.Cleanup(func() { service.SetWebSearchManager(nil) })

	repo := &webSearchSettingRepoStub{values: map[string]string{}}
	settingSvc := service.NewSettingService(repo, &config.Config{})
	h := NewSettingHandler(settingSvc, nil, nil, nil, nil, nil, nil)

	putConfig := func(payload string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPut, "/api/v1/admin/settings/web-search-emulation", bytes.NewBufferString(payload))
		c.Request.Header.Set("Content-Type", "application/json")
		h.UpdateWebSearchEmulationConfig(c)
		return rec
	}
	getConfig := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/admin/settings/web-search-emulation", nil)
		h.GetWebSearchEmulationConfig(c)
		return rec
	}

	const (
		keyV1 = "SYNTH_EXA_SECRET_V1_8841"
		keyV2 = "SYNTH_EXA_SECRET_V2_8842"
	)

	// 1. 新增配置：PUT/GET 响应均不得回显明文密钥，仅返回 api_key_configured=true
	rec := putConfig(`{"enabled":true,"providers":[{"type":"exa","api_key":"` + keyV1 + `","quota_limit":500}]}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), keyV1)

	var putResp struct {
		Data service.WebSearchEmulationConfig `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &putResp))
	require.True(t, putResp.Data.Enabled)
	require.Len(t, putResp.Data.Providers, 1)
	require.Equal(t, websearch.ProviderTypeExa, putResp.Data.Providers[0].Type)
	require.Empty(t, putResp.Data.Providers[0].APIKey)
	require.True(t, putResp.Data.Providers[0].APIKeyConfigured)

	getRec := getConfig()
	require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
	require.NotContains(t, getRec.Body.String(), keyV1)
	var getResp struct {
		Data service.WebSearchEmulationConfig `json:"data"`
	}
	require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &getResp))
	require.Len(t, getResp.Data.Providers, 1)
	require.Empty(t, getResp.Data.Providers[0].APIKey)
	require.True(t, getResp.Data.Providers[0].APIKeyConfigured)

	// 2. 同类型留空保留旧密钥：更新 quota_limit 且 api_key 留空时，持久化层保留 keyV1 且响应不含密钥
	rec = putConfig(`{"enabled":true,"providers":[{"type":"exa","api_key":"","quota_limit":800}]}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), keyV1)
	require.Contains(t, repo.values[service.SettingKeyWebSearchEmulationConfig], keyV1)

	// 3. 替换密钥：传入新合成密钥后持久化更新为 keyV2，PUT/GET 均不含 keyV1 或 keyV2
	rec = putConfig(`{"enabled":true,"providers":[{"type":"exa","api_key":"` + keyV2 + `","quota_limit":800}]}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), keyV1)
	require.NotContains(t, rec.Body.String(), keyV2)
	require.Contains(t, repo.values[service.SettingKeyWebSearchEmulationConfig], keyV2)
	require.NotContains(t, repo.values[service.SettingKeyWebSearchEmulationConfig], keyV1)

	getRec = getConfig()
	require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
	require.NotContains(t, getRec.Body.String(), keyV2)

	// 4. 切换供应商类型留空时不得串用旧供应商密钥，启用态直接拒收
	rec = putConfig(`{"enabled":true,"providers":[{"type":"searchapi","api_key":"","quota_limit":800}]}`)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), keyV2)
	require.Contains(t, repo.values[service.SettingKeyWebSearchEmulationConfig], keyV2)
}

func TestTestWebSearchEmulationSanitizesProviderAndProxySecrets(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const (
		secretProxyCred = "SYNTH_ADMIN_PROXY_CRED_771"
		secretAPIKey    = "SYNTH_ADMIN_API_KEY_772"
	)
	mgr := websearch.NewManager([]websearch.ProviderConfig{
		{
			Type:     websearch.ProviderTypeExa,
			APIKey:   secretAPIKey,
			ProxyURL: "http://user:" + secretProxyCred + "@proxy.example:8080\x7f/bad",
		},
		{
			Type:     websearch.ProviderTypeSearchAPI,
			APIKey:   secretAPIKey,
			ProxyURL: "ftp://user:" + secretProxyCred + "@proxy.example:21",
		},
	}, nil)
	service.SetWebSearchManager(mgr)
	t.Cleanup(func() { service.SetWebSearchManager(nil) })

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/admin/settings/web-search-emulation/test", bytes.NewBufferString(`{"query":"golang"}`))
	c.Request.Header.Set("Content-Type", "application/json")

	(&SettingHandler{}).TestWebSearchEmulation(c)

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	bodyText := rec.Body.String()
	require.Contains(t, bodyText, "exa: invalid proxy URL")
	require.Contains(t, bodyText, "searchapi: proxy config error")
	require.NotContains(t, bodyText, secretProxyCred)
	require.NotContains(t, bodyText, secretAPIKey)
}
