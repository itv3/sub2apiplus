package service

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openaivideo"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 本轮未批准视频出口；即使全局与账号显式开启，也必须在上传和请求之前拒绝。
func TestVideoReadUnapprovedEgressNeverSends(t *testing.T) {
	for _, kind := range []string{AccountTypeAPIKey, AccountTypeOAuth} {
		t.Run(kind, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Gateway.CodexVideoReadBridgeEnabled = true
			upstream := &scriptedVideoUpstream{handler: func(*http.Request, []byte, int) (*http.Response, error) {
				t.Fatal("未批准的视频出口发起了请求")
				return nil, nil
			}}
			const groupID = int64(501)
			channel := NewChannelService(&videoBridgeTestChannelRepo{
				channels:  []Channel{{ID: 1, Status: StatusActive, GroupIDs: []int64{groupID}, FeaturesConfig: map[string]any{CodexVideoReadBridgeExtraKey: true}}},
				platforms: map[int64]string{groupID: PlatformOpenAI},
			}, nil, nil, nil, nil)
			account := &Account{ID: 101, Platform: PlatformOpenAI, Type: kind, Status: StatusActive, Schedulable: true, GroupIDs: []int64{groupID}, Extra: map[string]any{CodexVideoReadBridgeExtraKey: true}}
			svc := &OpenAIGatewayService{cfg: cfg, httpUpstream: upstream, channelService: channel, accountRepo: &videoBridgeTestAccountRepo{accounts: []Account{*account}}}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			key := &APIKey{ID: 11, GroupID: i64p(groupID), Group: &Group{ID: groupID, Platform: PlatformOpenAI}}
			require.False(t, svc.IsCodexVideoReadBridgeEnabled(t.Context(), account, key))
			require.False(t, svc.IsCodexVideoReadBridgeEnabledForAPIKey(t.Context(), key))
			result, err := svc.forwardOpenAICodexVideoRead(t.Context(), c, account, []byte(`{"model":"test"}`))
			require.ErrorIs(t, err, openaivideo.ErrUnsupported)
			require.Nil(t, result)
			require.Equal(t, http.StatusUnprocessableEntity, w.Code)
			// 同时覆盖内部直接调用，不能只依赖最外层的配置判断。
			for _, compress := range []bool{false, true} {
				resp, err := svc.doOpenAIVideoDirectHTTP(c.Request, "", account, compress)
				require.ErrorIs(t, err, openaivideo.ErrUnsupported)
				require.Nil(t, resp)
			}
			require.Empty(t, upstream.snapshot())
		})
	}
}
