package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestGeminiResponsesOwnerAuthorized_OwnershipMatrix(t *testing.T) {
	t.Run("无主双零记录一律拒绝", func(t *testing.T) {
		stored := geminiResponsesStoredState{UserID: 0, APIKeyID: 0}
		require.False(t, geminiResponsesOwnerAuthorized(stored, openAIHTTPResponseOwner{userID: 0, apiKeyID: 0}))
		require.False(t, geminiResponsesOwnerAuthorized(stored, openAIHTTPResponseOwner{userID: 10, apiKeyID: 20}))
		require.False(t, geminiResponsesOwnerAuthorized(stored, openAIHTTPResponseOwner{userID: 0, apiKeyID: 20}))
	})

	t.Run("按用户优先：同用户换Key允许，跨用户拒绝", func(t *testing.T) {
		stored := geminiResponsesStoredState{UserID: 100, APIKeyID: 1}
		require.True(t, geminiResponsesOwnerAuthorized(stored, openAIHTTPResponseOwner{userID: 100, apiKeyID: 1}))
		require.True(t, geminiResponsesOwnerAuthorized(stored, openAIHTTPResponseOwner{userID: 100, apiKeyID: 2}))
		require.False(t, geminiResponsesOwnerAuthorized(stored, openAIHTTPResponseOwner{userID: 200, apiKeyID: 1}))
		require.False(t, geminiResponsesOwnerAuthorized(stored, openAIHTTPResponseOwner{userID: 0, apiKeyID: 1}))
	})

	t.Run("仅Key归属兜底：同Key允许，异Key与空调用方拒绝", func(t *testing.T) {
		stored := geminiResponsesStoredState{UserID: 0, APIKeyID: 77}
		require.True(t, geminiResponsesOwnerAuthorized(stored, openAIHTTPResponseOwner{userID: 0, apiKeyID: 77}))
		require.True(t, geminiResponsesOwnerAuthorized(stored, openAIHTTPResponseOwner{userID: 99, apiKeyID: 77}))
		require.False(t, geminiResponsesOwnerAuthorized(stored, openAIHTTPResponseOwner{userID: 0, apiKeyID: 78}))
		require.False(t, geminiResponsesOwnerAuthorized(stored, openAIHTTPResponseOwner{userID: 0, apiKeyID: 0}))
	})
}

func TestLoadGeminiResponsesState_RejectsOwnerlessAndCrossUserAllowsSameUserNewKeyAndKeyOnly(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := &GeminiMessagesCompatService{}

	putState := func(id string, st geminiResponsesStoredState) {
		raw, err := json.Marshal(st)
		require.NoError(t, err)
		svc.localResponsesState.Set(id, raw, geminiResponsesStateDefaultTTL)
	}
	newCtx := func(userID, apiKeyID int64) *gin.Context {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		if userID > 0 || apiKeyID > 0 {
			c.Set(openAIHTTPResponseOwnerContextKey, openAIHTTPResponseOwner{userID: userID, apiKeyID: apiKeyID})
		}
		return c
	}

	item := []json.RawMessage{json.RawMessage(`{"type":"message","role":"user","content":"hi"}`)}
	putState("resp_ownerless", geminiResponsesStoredState{UserID: 0, APIKeyID: 0, Items: item})
	putState("resp_user_owned", geminiResponsesStoredState{UserID: 11, APIKeyID: 101, Items: item})
	putState("resp_key_only", geminiResponsesStoredState{UserID: 0, APIKeyID: 202, Items: item})

	// 无主记录：无论匿名还是已认证调用方均拒绝
	_, err := svc.loadGeminiResponsesState(context.Background(), newCtx(0, 0), "resp_ownerless")
	require.ErrorIs(t, err, ErrGeminiResponsesStateNotFound)
	_, err = svc.loadGeminiResponsesState(context.Background(), newCtx(11, 101), "resp_ownerless")
	require.ErrorIs(t, err, ErrGeminiResponsesStateNotFound)

	// 跨用户拒绝
	_, err = svc.loadGeminiResponsesState(context.Background(), newCtx(12, 101), "resp_user_owned")
	require.ErrorIs(t, err, ErrGeminiResponsesStateNotFound)

	// 同用户换 Key 允许
	got, err := svc.loadGeminiResponsesState(context.Background(), newCtx(11, 109), "resp_user_owned")
	require.NoError(t, err)
	require.Len(t, got.Items, 1)

	// 仅 Key 归属：同 Key 允许，异 Key 拒绝
	got, err = svc.loadGeminiResponsesState(context.Background(), newCtx(0, 202), "resp_key_only")
	require.NoError(t, err)
	require.Len(t, got.Items, 1)
	_, err = svc.loadGeminiResponsesState(context.Background(), newCtx(0, 203), "resp_key_only")
	require.ErrorIs(t, err, ErrGeminiResponsesStateNotFound)
}

type geminiForwardOpenAIRecorder struct {
	HTTPUpstream
	lastReq       *http.Request
	lastAccountID int64
	body          string
}

func (u *geminiForwardOpenAIRecorder) Do(req *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	if req.Body != nil {
		_, _ = io.ReadAll(req.Body)
	}
	u.lastReq = req
	u.lastAccountID = accountID
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(u.body)),
	}, nil
}

type geminiStaticTokenCache struct {
	token string
}

func (c geminiStaticTokenCache) GetAccessToken(context.Context, string) (string, error) {
	return c.token, nil
}

func (c geminiStaticTokenCache) SetAccessToken(context.Context, string, string, time.Duration) error {
	return nil
}

func (c geminiStaticTokenCache) DeleteAccessToken(context.Context, string) error {
	return nil
}

func (c geminiStaticTokenCache) AcquireRefreshLock(context.Context, string, time.Duration) (bool, error) {
	return true, nil
}

func (c geminiStaticTokenCache) ReleaseRefreshLock(context.Context, string) error {
	return nil
}

func TestForwardClaudeBodyAsOpenAI_ProtocolConversionAndOutboundAttribution(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("APIKey账号走AIStudioGenerateContent并转为Responses响应", func(t *testing.T) {
		upstream := &geminiForwardOpenAIRecorder{
			body: `{"candidates":[{"content":{"role":"model","parts":[{"text":"hello from generateContent"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":6}}`,
		}
		svc := NewGeminiMessagesCompatService(nil, nil, nil, nil, nil, nil, upstream, nil, &config.Config{})
		account := &Account{
			ID:       701,
			Platform: PlatformGemini,
			Type:     AccountTypeAPIKey,
			Credentials: map[string]any{
				"api_key":  "synth-gemini-apikey",
				"base_url": "https://generativelanguage.googleapis.com",
			},
		}

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		c.Set(openAIHTTPResponseOwnerContextKey, openAIHTTPResponseOwner{userID: 5, apiKeyID: 55})

		res, err := svc.ForwardAsResponses(context.Background(), c, account, []byte(`{"model":"gemini-2.5-flash","input":"hi","stream":false}`))
		require.NoError(t, err)
		require.NotNil(t, res)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, int64(701), upstream.lastAccountID)
		require.NotNil(t, upstream.lastReq)
		require.Contains(t, upstream.lastReq.URL.String(), "/v1beta/models/gemini-2.5-flash:generateContent")
		require.Equal(t, "synth-gemini-apikey", upstream.lastReq.Header.Get("x-goog-api-key"))
		require.Contains(t, rec.Body.String(), "hello from generateContent")
	})

	t.Run("CodeAssistOAuth账号走CodeAssist出站并转为ChatCompletions响应", func(t *testing.T) {
		upstream := &geminiForwardOpenAIRecorder{
			body: "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"hello from code assist\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":9,\"candidatesTokenCount\":4}}}\n\n",
		}
		svc := NewGeminiMessagesCompatService(nil, nil, nil, nil, nil, nil, upstream, nil, &config.Config{})
		svc.tokenProvider = NewGeminiTokenProvider(nil, geminiStaticTokenCache{token: "synth-code-assist-token"}, nil)
		account := &Account{
			ID:       702,
			Platform: PlatformGemini,
			Type:     AccountTypeOAuth,
			Credentials: map[string]any{
				"project_id": "proj-code-assist-702",
			},
		}

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

		res, err := svc.ForwardAsChatCompletions(context.Background(), c, account, []byte(`{"model":"gemini-2.5-flash","messages":[{"role":"user","content":"hi"}],"stream":false}`))
		require.NoError(t, err)
		require.NotNil(t, res)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, int64(702), upstream.lastAccountID)
		require.NotNil(t, upstream.lastReq)
		require.Contains(t, upstream.lastReq.URL.String(), "streamGenerateContent")
		require.Equal(t, "Bearer synth-code-assist-token", upstream.lastReq.Header.Get("Authorization"))
		require.Contains(t, rec.Body.String(), "hello from code assist")
	})
}
