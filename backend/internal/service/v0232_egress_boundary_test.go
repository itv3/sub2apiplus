package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// mergeEgressBoundaryTransport 只在内存中应答，并同时记录请求及传输层选择的账号和代理。
// 两种发送方法分开标记，避免只检查 HTTP 头而漏掉传输层串用账号或代理。
type mergeEgressBoundaryTransport func(req *http.Request, proxyURL string, accountID int64, concurrency int, withTLS bool) (*http.Response, error)

func (f mergeEgressBoundaryTransport) Do(req *http.Request, proxyURL string, accountID int64, concurrency int) (*http.Response, error) {
	return f(req, proxyURL, accountID, concurrency, false)
}

func (f mergeEgressBoundaryTransport) DoWithTLS(req *http.Request, proxyURL string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return f(req, proxyURL, accountID, concurrency, true)
}

func mergeEgressBoundaryJSON(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func mergeEgressBoundaryConfig(hosts ...string) *config.Config {
	return &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{
		Enabled: true, UpstreamHosts: hosts,
	}}}
}

func TestMergeEgressBoundaryGeminiInteractions(t *testing.T) {
	testMergeEgressBoundaryGemini(t,
		"/v1beta/interactions", "/v1beta/interactions", "input",
		`{"model":"gemini-2.5-flash","input":"synthetic prompt"}`,
		`{"id":"v1_interaction_test","object":"interaction","status":"completed","outputs":[{"type":"text","text":"synthetic answer"}]}`,
		AccountTypeOAuth, http.StatusBadRequest, "Code Assist OAuth accounts do not support Interactions API", "Missing model in request body",
		func(s *GeminiMessagesCompatService, c *gin.Context, account *Account, body []byte) (*ForwardResult, error) {
			result, _, err := s.ForwardInteractions(c.Request.Context(), c, account, gjson.GetBytes(body, "model").String(), false, body)
			return result, err
		},
	)
}

func TestMergeEgressBoundaryGeminiResponses(t *testing.T) {
	testMergeEgressBoundaryGemini(t,
		"/v1/responses", "/v1beta/models/gemini-2.5-flash:generateContent", "contents.0.parts.0.text",
		`{"model":"gemini-2.5-flash","input":"synthetic prompt","store":false}`,
		`{"candidates":[{"content":{"role":"model","parts":[{"text":"synthetic answer"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":2}}`,
		AccountTypeBedrock, http.StatusBadGateway, "unsupported account type", "model is required",
		func(s *GeminiMessagesCompatService, c *gin.Context, account *Account, body []byte) (*ForwardResult, error) {
			return s.ForwardAsResponses(c.Request.Context(), c, account, body)
		},
	)
}

func testMergeEgressBoundaryGemini(
	t *testing.T, inboundPath, upstreamPath, inputPath, requestBody, replyBody, unsupportedType string,
	rejectStatus int, rejectMessage, missingModelMessage string,
	forward func(*GeminiMessagesCompatService, *gin.Context, *Account, []byte) (*ForwardResult, error),
) {
	t.Helper()
	proxy := &Proxy{ID: 91, Protocol: "http", Host: "gemini-proxy.example", Port: 8080}
	first := &Account{ID: 101, Platform: PlatformGemini, Type: AccountTypeAPIKey, Concurrency: 2,
		ProxyID: &proxy.ID, Proxy: proxy,
		Credentials: map[string]any{"base_url": "https://gemini-a.example", "api_key": "synthetic-gemini-a"}}
	second := &Account{ID: 202, Platform: PlatformGemini, Type: AccountTypeAPIKey, Concurrency: 5,
		Credentials: map[string]any{"base_url": "https://gemini-b.example", "api_key": "synthetic-gemini-b"}}
	unsupported := &Account{ID: 303, Platform: PlatformGemini, Type: unsupportedType,
		Credentials: map[string]any{"base_url": "https://gemini-a.example", "project_id": "synthetic-code-assist", "api_key": "synthetic-rejected-account"}}

	// 同一个服务实例交替使用 A 和 B，中间插入缺少模型及账号不支持的请求；拒绝时不得发送，
	// 并且回到 A 时不能保留 B 的密钥、目标、账号 ID、并发配额或代理。
	steps := []struct {
		account            *Account
		url, key, proxyURL string
		body, message      string
		status             int
	}{
		{first, "https://gemini-a.example" + upstreamPath, "synthetic-gemini-a", "http://gemini-proxy.example:8080", requestBody, "", http.StatusOK},
		{first, "", "", "", `{"input":"synthetic prompt"}`, missingModelMessage, http.StatusBadRequest},
		{unsupported, "", "", "", requestBody, rejectMessage, rejectStatus},
		{second, "https://gemini-b.example" + upstreamPath, "synthetic-gemini-b", "", requestBody, "", http.StatusOK},
		{first, "https://gemini-a.example" + upstreamPath, "synthetic-gemini-a", "http://gemini-proxy.example:8080", requestBody, "", http.StatusOK},
	}
	cache := &geminiResponsesStateMemoryCache{}
	var step, sends int
	upstream := mergeEgressBoundaryTransport(func(req *http.Request, proxyURL string, accountID int64, concurrency int, withTLS bool) (*http.Response, error) {
		sends++
		want := steps[step]
		require.NotEmpty(t, want.url, "不支持的账号不得发送请求")
		require.False(t, withTLS)
		require.Equal(t, want.account.ID, accountID)
		require.Equal(t, want.account.Concurrency, concurrency)
		require.Equal(t, want.proxyURL, proxyURL)
		require.Equal(t, http.MethodPost, req.Method)
		require.Equal(t, want.url, req.URL.String())
		require.Equal(t, http.Header{"Content-Type": {"application/json"}, "X-Goog-Api-Key": {want.key}}, req.Header)
		require.NotNil(t, req.Body)
		defer func() { _ = req.Body.Close() }()
		body, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		require.Equal(t, "synthetic prompt", gjson.GetBytes(body, inputPath).String())
		return mergeEgressBoundaryJSON(replyBody), nil
	})
	svc := NewGeminiMessagesCompatService(nil, nil, cache, nil, nil, nil, upstream, nil,
		mergeEgressBoundaryConfig("gemini-a.example", "gemini-b.example"))

	for i, want := range steps {
		step = i
		before := sends
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, inboundPath, strings.NewReader(want.body))
		c.Request.Header.Set("Authorization", "Bearer synthetic-gateway-bearer")
		c.Request.Header.Set("X-Goog-Api-Key", "synthetic-gateway-key")
		c.Request.Header.Set("Cookie", "session=synthetic-gateway-cookie")
		SetOpenAIHTTPResponseOwner(c, 11, 12)
		result, err := forward(svc, c, want.account, []byte(want.body))
		if want.message != "" {
			require.ErrorContains(t, err, want.message)
			require.Equal(t, want.status, rec.Code)
			require.Contains(t, rec.Body.String(), want.message)
			require.Nil(t, result)
			require.Equal(t, before, sends)
			continue
		}
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, want.status, rec.Code)
		require.Equal(t, before+1, sends)
	}
	require.Zero(t, cache.setCalls, "拒绝请求和 store:false 请求都不应写入 Responses 对话状态")
}

// 即使误写同一指针，写入探针也不能被最终值相同所掩盖。
type previewAccountRepository struct {
	*upstreamBillingProbeAccountRepo
	writes atomic.Int32
}

func (r *previewAccountRepository) Update(ctx context.Context, account *Account) error {
	r.writes.Add(1)
	return r.upstreamBillingProbeAccountRepo.Update(ctx, account)
}

func (r *previewAccountRepository) Create(ctx context.Context, account *Account) error {
	r.writes.Add(1)
	return r.upstreamBillingProbeAccountRepo.Create(ctx, account)
}

func TestMergeEgressBoundaryBillingGroupPreview(t *testing.T) {
	proxy := &Proxy{ID: 92, Protocol: "http", Host: "billing-proxy.example", Port: 8081}
	const storedName = "synthetic stored name"
	stored := &Account{ID: 401, Name: storedName, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Concurrency: 3,
		ProxyID: &proxy.ID, Proxy: proxy,
		Credentials: map[string]any{
			"base_url": "https://saved-relay.example/v1", "api_key": "synthetic-saved-key",
			credKeyHeaderOverrideEnabled: true,
			credKeyHeaderOverrides:       map[string]string{"X-Relay-Tag": "synthetic-saved-tag", "Authorization": "Bearer synthetic-forbidden-override"},
		},
		Extra: map[string]any{"synthetic_marker": "keep"},
	}
	draft := &Account{Platform: PlatformGemini, Type: AccountTypeAPIKey,
		Credentials: map[string]any{"base_url": "https://draft-relay.example", "api_key": "synthetic-draft-key"}}

	// 同一服务先预览保存账号，再预览草稿，最后再次预览保存账号。
	// 除了区分返回的组名，还要在实际发送点核查 URL、认证头、账号 ID 和代理是否成套使用。
	cases := []struct {
		account                  *Account
		url, key, proxyURL, name string
		savedTag                 string
	}{
		{stored, "https://saved-relay.example/v1/sub2api/billing?include=group", "synthetic-saved-key", "http://billing-proxy.example:8081", "Saved relay group", "synthetic-saved-tag"},
		{draft, "https://draft-relay.example/v1/sub2api/billing?include=group", "synthetic-draft-key", "", "Draft relay group", ""},
	}
	var index, sends int
	upstream := mergeEgressBoundaryTransport(func(req *http.Request, proxyURL string, accountID int64, concurrency int, withTLS bool) (*http.Response, error) {
		sends++
		want := cases[index]
		require.True(t, withTLS)
		require.True(t, HTTPUpstreamRedirectsDisabled(req.Context()))
		require.Equal(t, want.account.ID, accountID)
		require.Equal(t, want.account.Concurrency, concurrency)
		require.Equal(t, want.proxyURL, proxyURL)
		require.Equal(t, http.MethodGet, req.Method)
		require.Equal(t, want.url, req.URL.String())
		require.Nil(t, req.Body)
		headers := http.Header{"Accept": {"application/json"}, "Authorization": {"Bearer " + want.key}}
		if want.savedTag != "" {
			// 静态覆写写入原始小写键，不经过 net/http 的头名称规范化。
			headers["x-relay-tag"] = []string{want.savedTag}
		}
		require.Equal(t, headers, req.Header)
		return mergeEgressBoundaryJSON(`{"object":"sub2api.key_billing","schema_version":1,"billing_scope":"token","group_name":"` + want.name + `","group_rate_multiplier":0.8,"resolved_rate_multiplier":0.8,"effective_rate_multiplier":0.8}`), nil
	})

	// 注入具备真实写入路径对应方法的内存仓储，避免因没有仓储而漏掉预览误调用写入的问题。
	repo := &previewAccountRepository{upstreamBillingProbeAccountRepo: &upstreamBillingProbeAccountRepo{accounts: map[int64]*Account{stored.ID: stored}}}
	snapshot := func() []byte {
		t.Helper()
		raw, err := json.Marshal([]any{repo.accounts, stored.Credentials, stored.Extra, draft, draft.Credentials, draft.Extra})
		require.NoError(t, err)
		return raw
	}
	initial := snapshot()
	settings := &upstreamBillingProbeSettingRepo{}
	cfg := mergeEgressBoundaryConfig("saved-relay.example", "draft-relay.example")
	svc := NewUpstreamBillingProbeService(repo, &AccountTestService{accountRepo: repo, httpUpstream: upstream, cfg: cfg}, NewSettingService(settings, cfg))
	t.Cleanup(svc.Stop)

	for _, i := range []int{0, 1, 0} {
		index = i
		want := cases[i]
		before := sends
		got, err := svc.PreviewGroup(context.Background(), want.account)
		require.NoError(t, err)
		require.Equal(t, &BillingGroupInfo{Name: want.name}, got)
		require.Equal(t, before+1, sends)
		require.Zero(t, repo.writes.Load())
		require.Empty(t, repo.updates)
		require.Empty(t, repo.bulkUpdates)
		require.Equal(t, initial, snapshot())
	}
	require.Empty(t, repo.updates)
	require.Empty(t, repo.bulkUpdates)
	require.Empty(t, settings.values)
	require.Equal(t, storedName, stored.Name)
	require.Nil(t, stored.RateMultiplier)
	require.Equal(t, map[string]any{"synthetic_marker": "keep"}, stored.Extra)
	require.Zero(t, draft.ID)
	require.Empty(t, draft.Extra)
}
