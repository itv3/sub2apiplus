package service

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// 分两次返回取令牌前后的独立仓储快照，不触达真实授权服务。
type mergeShadowConsistencyRepo struct {
	AccountRepository
	first, latest *Account
	calls         int
}

func (r *mergeShadowConsistencyRepo) GetByID(_ context.Context, _ int64) (*Account, error) {
	r.calls++
	if r.calls == 1 {
		return r.first, nil
	}
	return r.latest, nil
}

type imagesShadowCache struct {
	OpenAITokenCache
	key, value string
	reads      int
}

func (c *imagesShadowCache) GetAccessToken(_ context.Context, key string) (string, error) {
	c.reads++
	c.key = key
	return c.value, nil
}

func TestMergeShadowConsistency(t *testing.T) {
	for _, tc := range []struct {
		name           string
		mutate         func(child, parent, latest *Account)
		cached         string
		lookups, sends int
	}{
		{"同一代理和主体", nil, "synthetic-initial", 2, 1},
		{"仓储和缓存同一主体同步更新", func(_, _, latest *Account) { latest.Credentials["access_token"] = "synthetic-new" }, "synthetic-new", 2, 1},
		{"父子代理不同", func(child, _, _ *Account) { id := int64(12); child.ProxyID = &id }, "synthetic-initial", 1, 0},
		{"相同代理编号不同地址", func(child, _, _ *Account) { p := *child.Proxy; p.Host = "proxy-b.invalid"; child.Proxy = &p }, "synthetic-initial", 1, 0},
		{"代理对象缺失", func(child, _, _ *Account) { child.Proxy = nil }, "synthetic-initial", 1, 0},
		{"未加载主体", func(_, parent, _ *Account) { delete(parent.Credentials, "chatgpt_account_id") }, "synthetic-initial", 1, 0},
		{"查回错误账号", func(_, _, latest *Account) { latest.ID++ }, "synthetic-initial", 2, 0},
		{"后续主体变化", func(_, _, latest *Account) { latest.Credentials["chatgpt_account_id"] = "other" }, "synthetic-initial", 2, 0},
		{"后续合规标识变化", func(_, _, latest *Account) { latest.Credentials["chatgpt_account_is_fedramp"] = true }, "synthetic-initial", 2, 0},
		{"后续账号停用", func(_, _, latest *Account) { latest.Status = StatusDisabled }, "synthetic-initial", 2, 0},
		{"后续代理缺失", func(_, _, latest *Account) { latest.Proxy = nil }, "synthetic-initial", 2, 0},
		{"缓存与仓储不符", nil, "synthetic-unbound", 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &Proxy{ID: 11, Protocol: "http", Host: "proxy-a.invalid", Port: 8080, Status: StatusActive}
			parent := &Account{ID: 21, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, ProxyID: &p.ID, Proxy: p,
				Credentials: map[string]any{"chatgpt_account_id": "synthetic-subject", "access_token": "synthetic-initial"}}
			pid := parent.ID
			child := &Account{ID: 22, ParentAccountID: &pid, Platform: PlatformOpenAI, Type: AccountTypeOAuth, ProxyID: &p.ID, Proxy: p, Concurrency: 4}
			latest := *parent
			latest.Credentials = map[string]any{"chatgpt_account_id": "synthetic-subject", "access_token": "synthetic-initial"}
			if tc.mutate != nil {
				tc.mutate(child, parent, &latest)
			}
			repo := &mergeShadowConsistencyRepo{first: parent, latest: &latest}
			cache := &imagesShadowCache{value: tc.cached}
			calls := 0
			up := &codexModelsHTTPUpstreamStub{do: func(req *http.Request, proxy string, id int64, slots int) (*http.Response, error) {
				calls++
				require.Equal(t, child.ID, id)
				require.Equal(t, child.Concurrency, slots)
				require.Equal(t, "http://proxy-a.invalid:8080", proxy)
				require.Equal(t, "synthetic-subject", req.Header.Get("Chatgpt-Account-Id"))
				require.Equal(t, "Bearer "+tc.cached, req.Header.Get("Authorization"))
				return openAIImagesJSONResponse(), nil
			}}
			svc := newOpenAIImagesTestService(up)
			svc.accountRepo = repo
			svc.openAITokenProvider = NewOpenAITokenProvider(repo, cache, nil)
			body := []byte(`{"model":"gpt-image-2","prompt":"draw"}`)
			c, _ := newOpenAIImagesTestContext(t, body)
			parsed, err := svc.ParseOpenAIImagesRequest(c, body)
			require.NoError(t, err)
			result, err := svc.ForwardImages(context.Background(), c, child, body, parsed, "")
			require.Equal(t, tc.lookups, repo.calls)
			require.Equal(t, tc.lookups-1, cache.reads)
			if cache.reads > 0 {
				require.Equal(t, OpenAITokenCacheKey(parent), cache.key)
			}
			require.Equal(t, tc.sends, calls)
			if tc.sends == 0 {
				require.ErrorIs(t, err, errOpenAIImagesShadowConsistency)
				require.Nil(t, result)
			} else {
				require.NoError(t, err)
				require.NotNil(t, result)
			}
			require.Empty(t, child.Credentials)
		})
	}
}

func TestMergeShadowConsistencyKeepsNonShadowRoute(t *testing.T) {
	for _, accountType := range []string{AccountTypeOAuth, AccountTypeSetupToken} {
		t.Run(accountType, func(t *testing.T) {
			account := directImagesTestAccount()
			account.Type = accountType
			body := []byte(`{"model":"gpt-image-2","prompt":"draw"}`)
			c, _ := newOpenAIImagesTestContext(t, body)
			upstream := &httpUpstreamRecorder{resp: openAIImagesJSONResponse()}
			svc := newOpenAIImagesTestService(upstream)
			parsed, err := svc.ParseOpenAIImagesRequest(c, body)
			require.NoError(t, err)

			result, err := svc.ForwardImages(context.Background(), c, account, body, parsed, "")
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Len(t, upstream.requests, 1)
			require.Equal(t, "/backend-api/codex/images/generations", upstream.lastReq.URL.Path)
			require.Empty(t, upstream.lastProxyURL, "普通账号原有无代理路径保持不变")
		})
	}
}
