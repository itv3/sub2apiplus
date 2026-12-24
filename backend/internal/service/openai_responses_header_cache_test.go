package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 用同一份本地录制器检查受测 Forward 的真实请求，不在测试里推算缓存键。
func recordedResponsesCacheFields(t *testing.T, accountID, apiKeyID, groupID int64, header, session, extra string, passthrough bool) (string, string) {
	t.Helper()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Request.Header.Set(header, session)
	c.Set("api_key", &APIKey{ID: apiKeyID, GroupID: &groupID})
	SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
	// 固定现有 HTTP 分支，否则 HTTP 入站仍可能由受管画像选择 WS 出站。
	setOfficialCodexForceHTTPFallback(c, true)
	body := []byte(`{"model":"gpt-6.1-terra","instructions":"test","stream":true,"input":[{"role":"user","content":"hi"}]` + extra + `}`)
	upstream := &httpUpstreamRecorder{resp: newOfficialOpenAIHTTPSSECompletedResponse("resp_cache_fixture")}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream, toolCorrector: NewCodexToolCorrector()}
	// 即使误选了 WS，也只能命中测试替身，不允许真实拨号。
	noNetworkWS := changeset3UnusedWSDialer{}
	pool := svc.getOpenAIWSConnPool()
	pool.setClientDialerForTest(noNetworkWS)
	t.Cleanup(pool.Close)
	svc.openaiWSPassthroughDialer = noNetworkWS
	account := newTestOAuthAccount(accountID, map[string]any{"openai_oauth_passthrough": passthrough})
	account.Credentials = map[string]any{"access_token": "test", "chatgpt_account_id": "fixture-account"}
	_, err := svc.Forward(context.Background(), c, account, body)
	require.NoError(t, err)
	require.NotNil(t, upstream.lastReq)
	return gjson.GetBytes(upstream.lastBody, "prompt_cache_key").String(), upstream.lastReq.Header.Get("session-id")
}

func TestResponsesExplicitSessionHeaderKeepsLocalRoutingAffinity(t *testing.T) {
	// 本地粘性独立于实际请求的 prompt_cache_key，不能用这一测试替代出站合同。
	var svc OpenAIGatewayService
	hash := func(header, value, input string) string {
		t.Helper()
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		c.Request.Header.Set(header, value)
		return svc.GenerateSessionHash(c, []byte(input))
	}
	want := hash("X-Session-Id", "session-a", `{"input":"first"}`)
	require.NotEmpty(t, want)
	for _, header := range []string{"X-Session-Affinity", "X-OpenCode-Session", "X-Conversation-ID", "Session-Id", "session_id", "conversation_id"} {
		require.Equal(t, want, hash(header, "session-a", `{"input":"next"}`), header)
	}
	require.NotEqual(t, want, hash("X-Session-Id", "session-b", `{"input":"first"}`))
}

// 本轮不引入新的头部补键和别名规范；真实出站仍由既有受管身份编译器负责。
func TestResponsesOAuthHTTPCacheKeepsManagedRootContract(t *testing.T) {
	forward := func(accountID, apiKeyID, groupID int64, header, value, extra string, passthrough bool) (string, string) {
		t.Helper()
		return recordedResponsesCacheFields(t, accountID, apiKeyID, groupID, header, value, extra, passthrough)
	}
	key, session := forward(1, 7, 11, "X-Session-Id", "session-a", "", false)
	require.NotEmpty(t, key)
	require.NotEmpty(t, session)
	require.NotContains(t, key, "session-a")
	require.NotContains(t, session, "session-a")
	next, nextSession := forward(1, 7, 11, "X-Session-Id", "session-a", `,"metadata":{"turn":"2"}`, false)
	require.Equal(t, key, next)
	require.Equal(t, session, nextSession)
	otherKey, _ := forward(1, 8, 11, "X-Session-Id", "session-a", "", false)
	// 单独改变组属性不能凭空造出新的身份域；这不是访问授权测试。
	otherGroup, _ := forward(1, 7, 12, "X-Session-Id", "session-a", "", false)
	require.Equal(t, key, otherGroup)
	otherAccount, _ := forward(2, 7, 11, "X-Session-Id", "session-a", "", false)
	otherSession, _ := forward(1, 7, 11, "X-Session-Id", "session-b", "", false)
	require.NotEqual(t, key, otherKey)
	require.NotEqual(t, key, otherAccount)
	require.NotEqual(t, key, otherSession)
	// 粘性路由仍可兼容多个头名，但既有身份派生不把同值的不同头名合并。
	alias, _ := forward(1, 7, 11, "X-Session-Affinity", "session-a", "", false)
	require.NotEmpty(t, alias)
	require.NotEqual(t, key, alias)
	const explicit = `,"prompt_cache_key":"chosen"`
	withHeader, _ := forward(1, 7, 11, "X-Session-Id", "session-a", explicit, false)
	chosen, _ := forward(1, 7, 11, "X-Request-Id", "turn-a", explicit, false)
	chosenNext, _ := forward(1, 7, 11, "X-Request-Id", "turn-b", explicit, false)
	require.Equal(t, key, withHeader, "保留现有入口头优先级")
	require.NotEmpty(t, chosen)
	require.Equal(t, chosen, chosenNext)
	require.NotEqual(t, key, chosen)
	noSession, _ := forward(1, 7, 11, "X-Request-Id", "turn-a", "", false)
	empty, _ := forward(1, 7, 11, "X-Request-Id", "turn-a", `,"prompt_cache_key":""`, false)
	require.NotEmpty(t, noSession, "无会话头时保留既有编译器回退，不是新增头部补键")
	require.Equal(t, noSession, empty)
	require.NotEqual(t, chosen, noSession)
}
