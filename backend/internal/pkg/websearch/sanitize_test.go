package websearch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWebSearchErrorSanitization_ZeroSecretLeakAcrossProvidersAndManager(t *testing.T) {
	const (
		secretProxyUser = "SYNTH_PROXY_USER_A1"
		secretProxyPass = "SYNTH_PROXY_PASS_B2"
		secretAPIKey    = "SYNTH_API_KEY_C3"
		secretUpstream  = "SYNTH_UPSTREAM_BODY_D4"
		secretURLToken  = "SYNTH_URL_TOKEN_E5"
	)
	secrets := []string{secretProxyUser, secretProxyPass, secretAPIKey, secretUpstream, secretURLToken}
	assertNoSecrets := func(t *testing.T, text string) {
		t.Helper()
		for _, mark := range secrets {
			require.NotContains(t, text, mark, "输出不得回显合成秘密标记")
		}
	}

	t.Run("代理解析失败不回显代理凭据", func(t *testing.T) {
		badProxyURL := fmt.Sprintf("http://%s:%s@proxy.example:8080\x7f/bad", secretProxyUser, secretProxyPass)
		m := NewManager([]ProviderConfig{
			{Type: ProviderTypeExa, APIKey: secretAPIKey, ProxyURL: badProxyURL},
		}, nil)

		var logBuf bytes.Buffer
		oldLogger := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
		t.Cleanup(func() { slog.SetDefault(oldLogger) })

		_, _, err := m.TestSearch(context.Background(), SearchRequest{Query: "golang"})
		require.Error(t, err)
		require.Contains(t, err.Error(), "exa: invalid proxy URL")
		assertNoSecrets(t, err.Error())

		_, _, err = m.SearchWithBestProvider(context.Background(), SearchRequest{Query: "golang", ProxyURL: badProxyURL})
		require.ErrorIs(t, err, ErrProxyUnavailable)
		require.Contains(t, err.Error(), "exa: invalid proxy URL")
		assertNoSecrets(t, err.Error())
		assertNoSecrets(t, logBuf.String())
	})

	t.Run("不支持的代理协议配置失败不回显代理凭据", func(t *testing.T) {
		unsupportedProxy := fmt.Sprintf("ftp://%s:%s@proxy.example:21", secretProxyUser, secretProxyPass)
		m := NewManager([]ProviderConfig{
			{Type: ProviderTypeSearchAPI, APIKey: secretAPIKey, ProxyURL: unsupportedProxy},
		}, nil)

		_, _, err := m.TestSearch(context.Background(), SearchRequest{Query: "golang"})
		require.Error(t, err)
		require.Contains(t, err.Error(), "searchapi: proxy config error")
		assertNoSecrets(t, err.Error())
	})

	t.Run("传输错误含秘密URL与代理凭据均脱敏且保留代理分类", func(t *testing.T) {
		transportErr := &url.Error{
			Op:  "Post",
			URL: "https://api.exa.ai/search?token=" + secretURLToken,
			Err: fmt.Errorf("proxyconnect tcp: dial proxy http://%s:%s@proxy.example:8080: connection refused", secretProxyUser, secretProxyPass),
		}
		m := NewManager([]ProviderConfig{
			{Type: ProviderTypeExa, APIKey: secretAPIKey},
		}, nil)
		proxyKey := fmt.Sprintf("http://%s:%s@proxy.example:8080", secretProxyUser, secretProxyPass)
		m.clientCache[proxyKey] = &http.Client{Transport: exaRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, transportErr
		})}

		var logBuf bytes.Buffer
		oldLogger := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
		t.Cleanup(func() { slog.SetDefault(oldLogger) })

		_, _, err := m.SearchWithBestProvider(context.Background(), SearchRequest{Query: "golang", ProxyURL: proxyKey})
		require.ErrorIs(t, err, ErrProxyUnavailable)
		require.Contains(t, err.Error(), "exa: proxy error")
		assertNoSecrets(t, err.Error())
		assertNoSecrets(t, logBuf.String())
		require.Contains(t, logBuf.String(), "exa: proxy error")
	})

	t.Run("非200正文与SearchAPI200错误字段在TestSearch与业务日志中均零回显", func(t *testing.T) {
		m := NewManager([]ProviderConfig{
			{Type: ProviderTypeExa, APIKey: secretAPIKey},
			{Type: ProviderTypeSearchAPI, APIKey: secretAPIKey},
			{Type: ProviderTypeBrave, APIKey: secretAPIKey},
			{Type: ProviderTypeTavily, APIKey: secretAPIKey},
		}, nil)
		m.clientCache[""] = &http.Client{Transport: exaRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Host {
			case "api.exa.ai":
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Body:       io.NopCloser(strings.NewReader(`{"error":"bad key ` + secretAPIKey + ` ` + secretUpstream + `"}`)),
					Header:     make(http.Header),
				}, nil
			case "www.searchapi.io":
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"error":"Invalid API key ` + secretAPIKey + ` ` + secretUpstream + `"}`)),
					Header:     make(http.Header),
				}, nil
			case "api.search.brave.com":
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Body:       io.NopCloser(strings.NewReader(`{"detail":"rate limited ` + secretUpstream + `"}`)),
					Header:     make(http.Header),
				}, nil
			case "api.tavily.com":
				return &http.Response{
					StatusCode: http.StatusBadGateway,
					Body:       io.NopCloser(strings.NewReader(`upstream raw ` + secretUpstream)),
					Header:     make(http.Header),
				}, nil
			default:
				return nil, errors.New("unexpected host")
			}
		})}

		var logBuf bytes.Buffer
		oldLogger := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
		t.Cleanup(func() { slog.SetDefault(oldLogger) })

		_, _, testErr := m.TestSearch(context.Background(), SearchRequest{Query: "golang"})
		require.Error(t, testErr)
		require.Contains(t, testErr.Error(), "exa: status 401 (authentication failed)")
		require.Contains(t, testErr.Error(), "searchapi: status 200 (authentication failed)")
		require.Contains(t, testErr.Error(), "brave: status 429 (rate limited)")
		require.Contains(t, testErr.Error(), "tavily: status 502 (upstream server error)")
		assertNoSecrets(t, testErr.Error())

		_, _, searchErr := m.SearchWithBestProvider(context.Background(), SearchRequest{Query: "golang"})
		require.ErrorIs(t, searchErr, ErrAllProvidersExhausted)
		assertNoSecrets(t, searchErr.Error())
		assertNoSecrets(t, logBuf.String())
		require.Contains(t, logBuf.String(), "exa: status 401 (authentication failed)")
		require.Contains(t, logBuf.String(), "searchapi: status 200 (authentication failed)")
	})

	t.Run("未知未受控错误经SanitizeError收敛不透出原始文本", func(t *testing.T) {
		raw := fmt.Errorf("dial http://%s:%s@proxy.example:8080 with key=%s", secretProxyUser, secretProxyPass, secretAPIKey)
		safe := SanitizeError(raw)
		require.Equal(t, "websearch: search failed", safe)
		assertNoSecrets(t, safe)
	})
}
