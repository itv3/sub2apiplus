package service

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openaivideo"
	"github.com/stretchr/testify/require"
)

func TestOpenAIAPIKeyVideoReadURLHelpers(t *testing.T) {
	urlCases := []struct {
		base string
		want string
	}{
		{"https://api.openai.com", "https://api.openai.com/v1/files"},
		{"https://api.openai.com/v1", "https://api.openai.com/v1/files"},
		{"https://api.openai.com/v1/", "https://api.openai.com/v1/files"},
		{"https://relay.example.com/openai/v1", "https://relay.example.com/openai/v1/files"},
		{"https://relay.example.com/v1/responses", "https://relay.example.com/v1/files"},
		{"https://relay.example.com/openai/v1/responses", "https://relay.example.com/openai/v1/files"},
		{"https://relay.example.com/responses", "https://relay.example.com/v1/files"},
		{"https://relay.example.com/v4", "https://relay.example.com/v4/files"},
		{"https://relay.example.com/v1?api-version=2026", "https://relay.example.com/v1/files?api-version=2026"},
	}
	for _, tc := range urlCases {
		require.Equal(t, tc.want, buildOpenAIFilesURL(tc.base), "base=%s", tc.base)
	}

	delURL, err := appendOpenAIFilesIDURL("https://relay.example.com/v1/files?api-version=2026", "file-abc_123")
	require.NoError(t, err)
	require.Equal(t, "https://relay.example.com/v1/files/file-abc_123?api-version=2026", delURL)

	require.True(t, isValidUpstreamVideoFileID("file-0123456789abcdef"))
	require.True(t, isValidUpstreamVideoFileID("file_abc123"))
	for _, bad := range []string{"", ".", "..", "file/../x", "file/1", `file\1`, "file?a=1", "file#x", "file%2f1", "file 1", "file\r\n1", strings.Repeat("a", 257)} {
		require.False(t, isValidUpstreamVideoFileID(bad), "expected invalid id: %q", bad)
	}

	require.Equal(t, "clip.mp4", sanitizeMultipartHeaderFilename(`/tmp/dir/clip.mp4`))
	require.Equal(t, "clip.mp4", sanitizeMultipartHeaderFilename(`C:\dir\clip.mp4`))
	require.Equal(t, "demo.mp4", sanitizeMultipartHeaderFilename("de\"mo\r\n.mp4"))
	require.Equal(t, "video.mp4", sanitizeMultipartHeaderFilename(".."))
}

func TestForwardOpenAIAPIKeyVideoReadClosedBeforeRelay(t *testing.T) {
	const id = "file-11223344556677889900aabb"
	for _, tc := range []struct {
		name, model             string
		passthrough, disconnect bool
	}{
		{"普通转发", "public-video-model", false, false},
		{"透传", "gpt-5.4", true, false},
		{"不支持的模型", "gpt-5.3-codex-spark", false, false},
		{"调用方已取消", "gpt-5.4", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := &Account{ID: 710, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true,
				Credentials: map[string]any{"api_key": "synthetic", "base_url": "https://relay.example.invalid", "model_mapping": map[string]any{"public-video-model": "gpt-5.4"}},
				Extra:       map[string]any{CodexVideoReadBridgeExtraKey: true, "openai_apikey_passthrough": tc.passthrough}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.disconnect {
				cancel()
			}
			requireClosedVideoBridge(t, account, openaivideo.WithFile(ctx, id, testVideoMP4Bytes()), testHostedVideoRequestJSON(tc.model, id))
		})
	}
}

// 保留仍适用的上传后不重试与断线清理本地边界断言，不触发未批准视频出站。
func TestOpenAIAPIKeyVideoReadPostUploadAndDisconnectCleanupBoundaries(t *testing.T) {
	t.Run("上传后错误不换号且审核错误保持账号中立", func(t *testing.T) {
		preUpload429 := openaivideo.NewPreUploadStatusError(http.StatusTooManyRequests, nil, nil)
		require.True(t, preUpload429.BeforeUpload())
		require.False(t, preUpload429.IsRequestStop())

		postUpload429 := openaivideo.NewPostUploadStatusError(http.StatusTooManyRequests)
		require.False(t, postUpload429.BeforeUpload())
		require.True(t, postUpload429.IsRequestScoped())
		require.True(t, postUpload429.IsRequestStop())
		var failoverErr *UpstreamFailoverError
		require.False(t, errors.As(postUpload429, &failoverErr), "上传后 429 不得触发换号重试")

		modErr := openaivideo.NewModerationError(http.StatusForbidden, "blocked frame")
		require.True(t, openaivideo.IsAccountNeutralError(modErr), "内容审核 403 必须保持账号中立")
		require.True(t, modErr.IsRequestStop(), "上传后内容审核拒绝不得触发换号重试")
	})

	t.Run("断线取消下关闭态清理不触及上游传输", func(t *testing.T) {
		up := &scriptedVideoUpstream{handler: func(*http.Request, []byte, int) (*http.Response, error) {
			t.Fatal("关闭态视频清理不得发起上游请求")
			return nil, nil
		}}
		svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: up}
		account := &Account{
			ID:          711,
			Platform:    PlatformOpenAI,
			Type:        AccountTypeAPIKey,
			Credentials: map[string]any{"api_key": "synthetic", "base_url": "https://relay.example.invalid/v1"},
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		const (
			filesURL       = "https://relay.example.invalid/v1/files"
			upstreamFileID = "file-remote-cleanup"
			token          = "synthetic"
		)

		// 确认到达 doOpenAIVideoDirectHTTP 前的 URL 拼接、剥离取消上下文与请求头构建均无早退路径。
		deleteURL, err := appendOpenAIFilesIDURL(filesURL, upstreamFileID)
		require.NoError(t, err)
		require.Equal(t, "https://relay.example.invalid/v1/files/file-remote-cleanup", deleteURL)

		deleteCtx := context.WithoutCancel(ctx)
		require.NoError(t, deleteCtx.Err())
		req, err := http.NewRequestWithContext(deleteCtx, http.MethodDelete, deleteURL, nil)
		require.NoError(t, err)
		require.NoError(t, svc.applyOpenAIAPIKeyVideoFileHeaders(deleteCtx, req, account, token, ""))

		// 按真实签名顺序 (ctx, account, filesURL, upstreamFileID, token, proxyURL) 调用，直达硬关闭阻断。
		svc.deleteOpenAIAPIKeyVideoFile(ctx, account, filesURL, upstreamFileID, token, "")

		// 配对断言底层直连发送器返回 openaivideo.ErrUnsupported 且上游传输零调用。
		resp, err := svc.doOpenAIVideoDirectHTTP(req, "", account, false)
		require.Nil(t, resp)
		require.ErrorIs(t, err, openaivideo.ErrUnsupported)
		require.Empty(t, up.snapshot())
	})
}
