package websearch

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMergeEgressBoundarySearchProviderFallback(t *testing.T) {
	const (
		query        = "海风 & air + tide?"
		exaKey       = "synthetic-exa-only"
		searchAPIKey = "synthetic-searchapi-only"
	)

	// 用带合成认证的入站请求模拟调用方上下文；这些值不属于搜索参数，不能出现在供应商请求里。
	inbound := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	inbound.Header.Set("Authorization", "Bearer synthetic-gateway-bearer")
	inbound.Header.Set("X-Api-Key", "synthetic-gateway-key")
	inbound.Header.Set("Cookie", "session=synthetic-gateway-cookie")
	type inboundHeadersKey struct{}
	ctx := context.WithValue(inbound.Context(), inboundHeadersKey{}, inbound.Header)
	const proxyURL = "http://search-proxy.example:8080"
	manager := NewManager([]ProviderConfig{
		{Type: ProviderTypeExa, APIKey: exaKey},
		{Type: ProviderTypeSearchAPI, APIKey: searchAPIKey},
	}, nil)

	// 两个供应商复用同一个代理客户端。让 Exa 返回业务失败，实际走一遍 Manager 的回退，
	// 用完整的请求头、参数和请求体断言确保回退时没有沿用前一家的认证或请求字段。
	var hosts []string
	// 直接连接也使用内存桩；如果账户代理被漏传，应报错而不是发出实际请求。
	manager.clientCache[""] = &http.Client{Transport: exaRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("搜索请求未使用已选择的账户代理")
	})}
	manager.clientCache[proxyURL] = &http.Client{Transport: exaRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		hosts = append(hosts, req.URL.Host)
		require.Equal(t, req.URL.Host, req.Host)
		require.Equal(t, inbound.Header, req.Context().Value(inboundHeadersKey{}))
		switch req.URL.Host {
		case "api.exa.ai":
			require.Equal(t, http.MethodPost, req.Method)
			require.Equal(t, "https://api.exa.ai/search", req.URL.String())
			require.Equal(t, http.Header{"Content-Type": {"application/json"}, "X-Api-Key": {exaKey}}, req.Header)
			require.NotNil(t, req.Body)
			defer func() { _ = req.Body.Close() }()
			body, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.JSONEq(t, `{"query":"海风 & air + tide?","numResults":3,"contents":{"highlights":true}}`, string(body))
			return &http.Response{StatusCode: http.StatusPaymentRequired, Body: io.NopCloser(strings.NewReader(`{"error":"credits exhausted"}`))}, nil
		case "www.searchapi.io":
			require.Equal(t, http.MethodGet, req.Method)
			require.Equal(t, "https", req.URL.Scheme)
			require.Equal(t, "/api/v1/search", req.URL.Path)
			require.Nil(t, req.URL.User)
			require.Equal(t, url.Values{"engine": {"google"}, "q": {query}}, req.URL.Query())
			require.Equal(t, http.Header{"Accept": {"application/json"}, "Authorization": {"Bearer " + searchAPIKey}}, req.Header)
			require.Nil(t, req.Body)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"organic_results":[{"title":"Synthetic tide","link":"https://result.example/tide"}]}`))}, nil
		default:
			t.Fatalf("出现未预期的搜索目标：%s", req.URL.Host)
			return nil, nil
		}
	})}

	out, provider, err := manager.SearchWithBestProvider(ctx, SearchRequest{Query: query, MaxResults: 3, ProxyURL: proxyURL})
	require.NoError(t, err)
	require.Equal(t, []string{"api.exa.ai", "www.searchapi.io"}, hosts)
	require.Equal(t, ProviderTypeSearchAPI, provider)
	require.Equal(t, query, out.Query)
	require.Len(t, out.Results, 1)
}
