package repository

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/officialegress"
	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func newDrainTestConfig() *config.Config {
	cfg := &config.Config{}
	cfg.Security.URLAllowlist.AllowPrivateHosts = true
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true
	return cfg
}

func cleanupDrainTestUpstream(t *testing.T, upstream service.HTTPUpstream) {
	t.Helper()
	t.Cleanup(func() {
		s, ok := unwrapHTTPUpstreamService(upstream)
		if !ok {
			return
		}
		s.mu.RLock()
		defer s.mu.RUnlock()
		for _, entry := range s.clients {
			entry.client.CloseIdleConnections()
		}
	})
}

func TestHTTPUpstreamDrainContinuousPingsCannotExtendBudget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_ = http.NewResponseController(w).Flush()
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
				_, _ = io.WriteString(w, ": ping\n\n")
				_ = http.NewResponseController(w).Flush()
			}
		}
	}))
	defer srv.Close()
	defer srv.CloseClientConnections()

	upstream := ProvideHTTPUpstream(newDrainTestConfig(), officialegress.DefaultGuard())
	cleanupDrainTestUpstream(t, upstream)

	client, cancelClient := context.WithCancel(context.Background())
	defer cancelClient()
	detached := pkghttputil.DetachUpstreamContext(client, 40*time.Millisecond)
	req, err := http.NewRequestWithContext(detached, http.MethodGet, srv.URL, nil)
	require.NoError(t, err)

	resp, err := upstream.Do(req, "", 1, 1)
	require.NoError(t, err)
	cancelClient()

	started := time.Now()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	require.Error(t, err)
	require.Contains(t, string(body), ": ping")
	require.Less(t, time.Since(started), time.Second)
	require.NoError(t, detached.Err(), "排空超时只能取消单次尝试，不得取消调用方分离上下文")

	s, ok := unwrapHTTPUpstreamService(upstream)
	require.True(t, ok)
	requireNoUpstreamInFlight(t, s)
}

func TestHTTPUpstreamDrainPreservesLateTerminalUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_ = http.NewResponseController(w).Flush()
		time.Sleep(20 * time.Millisecond)
		_, _ = io.WriteString(w, "data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":7}}\n\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()
	defer srv.CloseClientConnections()

	upstream := ProvideHTTPUpstream(newDrainTestConfig(), officialegress.DefaultGuard())
	cleanupDrainTestUpstream(t, upstream)

	client, cancelClient := context.WithCancel(context.Background())
	defer cancelClient()
	req, err := http.NewRequestWithContext(pkghttputil.DetachUpstreamContext(client, 200*time.Millisecond), http.MethodGet, srv.URL, nil)
	require.NoError(t, err)

	resp, err := upstream.Do(req, "", 1, 1)
	require.NoError(t, err)
	cancelClient()

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	require.NoError(t, err)
	require.True(t, strings.Contains(string(body), "output_tokens\":7") && strings.Contains(string(body), "message_stop"))

	s, ok := unwrapHTTPUpstreamService(upstream)
	require.True(t, ok)
	requireNoUpstreamInFlight(t, s)
}

func TestHTTPUpstreamDrainReleasesAttemptOnErrorAndClose(t *testing.T) {
	t.Run("发送失败立即释放外层尝试并保留调用方上下文", func(t *testing.T) {
		// 监听并立即关闭端口，构造必然失败的本地连接。
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		addr := ln.Addr().String()
		require.NoError(t, ln.Close())

		var seenCtx atomic.Pointer[context.Context]
		spy := &drainSpyUpstream{
			doFunc: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
				ctx := req.Context()
				seenCtx.Store(&ctx)
				return nil, net.ErrClosed
			},
		}
		decorator := newHTTPUpstreamDrainDecorator(spy, newDrainTestConfig())
		client, cancelClient := context.WithCancel(context.Background())
		defer cancelClient()
		detached := pkghttputil.DetachUpstreamContext(client, 5*time.Second)
		req, err := http.NewRequestWithContext(detached, http.MethodGet, "http://"+addr, nil)
		require.NoError(t, err)

		resp, err := decorator.Do(req, "", 1, 1)
		require.ErrorIs(t, err, net.ErrClosed)
		require.Nil(t, resp)
		gotCtx := seenCtx.Load()
		require.NotNil(t, gotCtx)
		require.ErrorIs(t, (*gotCtx).Err(), context.Canceled, "发送失败必须立即释放外层排空上下文与计时器")
		require.NoError(t, detached.Err(), "不得取消调用方上下文")
	})

	t.Run("关闭响应体立即释放外层排空上下文", func(t *testing.T) {
		var seenCtx atomic.Pointer[context.Context]
		spy := &drainSpyUpstream{
			doFunc: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
				ctx := req.Context()
				seenCtx.Store(&ctx)
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader("ok")),
				}, nil
			},
		}
		decorator := newHTTPUpstreamDrainDecorator(spy, newDrainTestConfig())
		client, cancelClient := context.WithCancel(context.Background())
		defer cancelClient()
		detached := pkghttputil.DetachUpstreamContext(client, 5*time.Second)
		req, err := http.NewRequestWithContext(detached, http.MethodGet, "http://127.0.0.1/ok", nil)
		require.NoError(t, err)

		resp, err := decorator.Do(req, "", 1, 1)
		require.NoError(t, err)
		gotCtx := seenCtx.Load()
		require.NotNil(t, gotCtx)
		require.NoError(t, (*gotCtx).Err(), "关闭响应体前外层排空上下文应保持活跃")
		require.NoError(t, resp.Body.Close())
		require.ErrorIs(t, (*gotCtx).Err(), context.Canceled, "关闭响应体后必须立即释放外层排空上下文与计时器")
		require.NoError(t, detached.Err(), "不得取消调用方上下文")
	})
}

type drainSpyUpstream struct {
	service.HTTPUpstream
	doFunc func(req *http.Request, proxyURL string, accountID int64, accountConcurrency int) (*http.Response, error)
}

func (s *drainSpyUpstream) Do(req *http.Request, proxyURL string, accountID int64, accountConcurrency int) (*http.Response, error) {
	return s.doFunc(req, proxyURL, accountID, accountConcurrency)
}
