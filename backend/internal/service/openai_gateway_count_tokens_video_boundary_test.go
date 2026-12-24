package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openaivideo"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestForwardResponsesInputTokensVideoHardCloseAndControls(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const (
		plainBody       = `{"model":"gpt-5.4","input":"hello token count"}`
		hostedToolBody  = `{"model":"gpt-5.4","tools":[{"type":"video_read","execution":"server"}],"input":[{"role":"user","content":[{"type":"input_text","text":"inspect"},{"type":"input_video_reference","execution":"server","file_id":"file_count_fixture"}]}]}`
		hostedRefOnly   = `{"model":"gpt-5.4","input":[{"role":"user","content":[{"type":"input_video_reference","execution":"server","file_id":"file_count_fixture"}]}]}`
		upstreamSuccess = `{"object":"response.input_tokens","input_tokens":42}`
	)

	t.Run("服务层直调兜底覆盖托管引用与暂存上下文及已提交响应", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			body      string
			staged    bool
			committed bool
			account   *Account
		}{
			{
				name: "托管工具与视频引用",
				body: hostedToolBody,
				account: &Account{
					ID: 10, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
					Credentials: map[string]any{"api_key": "sk-synthetic"},
				},
			},
			{
				name: "仅视频引用",
				body: hostedRefOnly,
				account: &Account{
					ID: 11, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
					Credentials: map[string]any{"access_token": "oauth-synthetic", "chatgpt_account_id": "acct-11"},
				},
			},
			{
				name:   "仅上下文暂存视频文件",
				body:   plainBody,
				staged: true,
				account: &Account{
					ID: 12, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
					Credentials: map[string]any{"api_key": "sk-synthetic"},
				},
			},
			{
				name:    "空账号仍先以视频硬关闭拒绝",
				body:    hostedToolBody,
				account: nil,
			},
			{
				name:      "已提交响应不重复写回422",
				body:      hostedToolBody,
				committed: true,
				account: &Account{
					ID: 13, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
					Credentials: map[string]any{"api_key": "sk-synthetic"},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				upstream := &httpUpstreamRecorder{
					resp: &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(upstreamSuccess)),
					},
				}
				svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				ctx := context.Background()
				if tc.staged {
					ctx = openaivideo.WithFile(ctx, "file_count_fixture", testVideoMP4Bytes())
				}
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/input_tokens", strings.NewReader(tc.body)).WithContext(ctx)
				if tc.committed {
					c.String(http.StatusAccepted, "already-committed")
				}

				err := svc.ForwardResponsesInputTokens(ctx, c, tc.account, []byte(tc.body))
				require.ErrorIs(t, err, openaivideo.ErrUnsupported)
				require.Nil(t, upstream.lastReq, "服务层视频硬关闭兜底不得发起任何上游发送")
				if tc.committed {
					require.Equal(t, http.StatusAccepted, rec.Code)
					require.Equal(t, "already-committed", rec.Body.String())
				} else {
					require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
					require.Equal(t, "invalid_request_error", gjson.GetBytes(rec.Body.Bytes(), "error.type").String())
					require.Equal(t, openaivideo.ErrUnsupported.Error(), gjson.GetBytes(rec.Body.Bytes(), "error.message").String())
				}
			})
		}
	})

	t.Run("OAuth本地估算正反对照", func(t *testing.T) {
		account := &Account{
			ID: 20, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
			Credentials: map[string]any{"access_token": "oauth-synthetic", "chatgpt_account_id": "acct-20"},
		}
		upstream := &httpUpstreamRecorder{
			resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(upstreamSuccess)),
			},
		}
		svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}

		// 正对照：普通文本走本地估算，返回 200 且零上游发送。
		recPlain := httptest.NewRecorder()
		cPlain, _ := gin.CreateTestContext(recPlain)
		cPlain.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/input_tokens", strings.NewReader(plainBody))
		require.NoError(t, svc.ForwardResponsesInputTokens(context.Background(), cPlain, account, []byte(plainBody)))
		require.Equal(t, http.StatusOK, recPlain.Code)
		require.Greater(t, gjson.GetBytes(recPlain.Body.Bytes(), "input_tokens").Int(), int64(0))
		require.Nil(t, upstream.lastReq, "OAuth 计数应走本地估算，不发上游")

		// 反对照：托管视频引用返回 422 且不走本地估算、零上游发送。
		recVideo := httptest.NewRecorder()
		cVideo, _ := gin.CreateTestContext(recVideo)
		cVideo.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/input_tokens", strings.NewReader(hostedToolBody))
		err := svc.ForwardResponsesInputTokens(context.Background(), cVideo, account, []byte(hostedToolBody))
		require.ErrorIs(t, err, openaivideo.ErrUnsupported)
		require.Equal(t, http.StatusUnprocessableEntity, recVideo.Code)
		require.Equal(t, openaivideo.ErrUnsupported.Error(), gjson.GetBytes(recVideo.Body.Bytes(), "error.message").String())
		require.Nil(t, upstream.lastReq)
	})

	t.Run("普通OpenAI_APIKey配合本地替身正反对照", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			baseURL string
		}{
			{name: "空base_url", baseURL: ""},
			{name: "官方api.openai.com", baseURL: "https://api.openai.com"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				creds := map[string]any{"api_key": "sk-synthetic"}
				if tc.baseURL != "" {
					creds["base_url"] = tc.baseURL
				}
				account := &Account{
					ID: 30, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
					Credentials: creds,
				}

				// 正对照：普通文本命中本地替身并指向官方 /v1/responses/input_tokens。
				upstreamPlain := &httpUpstreamRecorder{
					resp: &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(bytes.NewBufferString(upstreamSuccess)),
					},
				}
				svcPlain := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstreamPlain}
				recPlain := httptest.NewRecorder()
				cPlain, _ := gin.CreateTestContext(recPlain)
				cPlain.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/input_tokens", strings.NewReader(plainBody))
				require.NoError(t, svcPlain.ForwardResponsesInputTokens(context.Background(), cPlain, account, []byte(plainBody)))
				require.Equal(t, http.StatusOK, recPlain.Code)
				require.Equal(t, int64(42), gjson.GetBytes(recPlain.Body.Bytes(), "input_tokens").Int())
				require.NotNil(t, upstreamPlain.lastReq, "普通 OpenAI API Key 正对照必须走到本地替身")
				require.Equal(t, "https://api.openai.com/v1/responses/input_tokens", upstreamPlain.lastReq.URL.String())

				// 反对照：托管视频引用在发往本地替身前硬关闭返回 422 且替身零调用。
				upstreamVideo := &httpUpstreamRecorder{
					resp: &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(bytes.NewBufferString(upstreamSuccess)),
					},
				}
				svcVideo := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstreamVideo}
				recVideo := httptest.NewRecorder()
				cVideo, _ := gin.CreateTestContext(recVideo)
				cVideo.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/input_tokens", strings.NewReader(hostedToolBody))
				err := svcVideo.ForwardResponsesInputTokens(context.Background(), cVideo, account, []byte(hostedToolBody))
				require.ErrorIs(t, err, openaivideo.ErrUnsupported)
				require.Equal(t, http.StatusUnprocessableEntity, recVideo.Code)
				require.Equal(t, openaivideo.ErrUnsupported.Error(), gjson.GetBytes(recVideo.Body.Bytes(), "error.message").String())
				require.Nil(t, upstreamVideo.lastReq, "托管视频引用必须零发送")
			})
		}
	})
}
