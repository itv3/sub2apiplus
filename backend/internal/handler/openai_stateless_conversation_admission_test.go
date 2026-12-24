//go:build unit

package handler

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestResponsesStatelessConversationRejectedBeforeUpstream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream := &openAIPassthroughKeepaliveUpstream{}
	account := service.Account{
		ID: 68, Platform: service.PlatformDeepseek, Type: service.AccountTypeAPIKey,
		Status: service.StatusActive, Schedulable: true, Concurrency: 1,
		Credentials: map[string]any{
			"api_key": "fixture-key", "api_protocol": "responses", "base_url": "https://api.deepseek.com",
			"model_mapping": map[string]any{"deepseek-v4-flash": "deepseek-v4-flash"},
		},
	}
	require.True(t, account.UsesNativeCNResponses(), "测试账号必须走原生无状态 Responses")
	h, _ := newSolToolsFailoverHandler(t, []service.Account{account}, upstream)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	body := []byte(`{"model":"deepseek-v4-flash","input":"hello","conversation":"conv_fixture","stream":false}`)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	groupID := int64(72)
	c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{
		ID: 99, GroupID: &groupID, User: &service.User{ID: 100},
		Group: &service.Group{ID: groupID, Platform: service.PlatformDeepseek},
	})
	c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 100})

	h.Responses(c)

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "conversation is not supported")
	require.Empty(t, upstream.callIDs(), "拒绝请求时不能访问上游")
}
