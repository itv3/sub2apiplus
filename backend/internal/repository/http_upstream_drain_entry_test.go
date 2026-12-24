package repository

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/officialegress"
	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// drainLifecycleClient 通过生产装配入口 ProvideHTTPUpstream 构造受排空装饰器保护的客户端。
// TLS 用例替换底层 entry.client.Transport 为测试服务器可信传输，保持本机自包含且完整走过装饰器与 DoWithTLS 路径。
func drainLifecycleClient(
	t *testing.T,
	srv *httptest.Server,
	withTLS bool,
) (*httpUpstreamService, func(*http.Request) (*http.Response, error)) {
	t.Helper()
	cfg := &config.Config{}
	cfg.Security.URLAllowlist.AllowPrivateHosts = true
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true
	upstream := ProvideHTTPUpstream(cfg, officialegress.DefaultGuard())
	s, ok := unwrapHTTPUpstreamService(upstream)
	require.True(t, ok, "ProvideHTTPUpstream 必须包裹底层 *httpUpstreamService")

	profile := &tlsfingerprint.Profile{Name: "drain-entry-test"}
	var entry *upstreamClientEntry
	var err error
	if withTLS {
		entry, err = s.getClientEntryWithTLS("", 1, 1, profile, service.HTTPUpstreamProfileDefault, false, true)
	} else {
		entry, err = s.acquireClientWithProfile("", 1, 1, service.HTTPUpstreamProfileDefault)
		if err == nil {
			atomic.AddInt64(&entry.inFlight, -1)
		}
	}
	require.NoError(t, err)
	baseTransport, ok := srv.Client().Transport.(*http.Transport)
	require.True(t, ok)
	tr := baseTransport.Clone()
	tr.MaxConnsPerHost = 1
	tr.MaxIdleConnsPerHost = 1
	tr.IdleConnTimeout = 10 * time.Second
	entry.client = &http.Client{Transport: tr}
	t.Cleanup(tr.CloseIdleConnections)

	return s, func(req *http.Request) (*http.Response, error) {
		if withTLS {
			return upstream.DoWithTLS(req, "", 1, 1, profile)
		}
		return upstream.Do(req, "", 1, 1)
	}
}

func TestHTTPUpstreamDrainPublicEntrypoints(t *testing.T) {
	for _, entry := range []struct {
		name      string
		newServer func(http.Handler) *httptest.Server
		withTLS   bool
	}{
		{"Do", httptest.NewServer, false},
		// 必须用 HTTPS，否则 DoWithTLS 会回落到 Do。
		{"DoWithTLS", httptest.NewTLSServer, true},
	} {
		t.Run(entry.name, func(t *testing.T) {
			for _, scenario := range []struct {
				name       string
				continuous bool
			}{
				{"LateUsageAfterDisconnect", false},
				{"ContinuousOutputCannotExtendBudget", true},
			} {
				t.Run(scenario.name, func(t *testing.T) {
					const (
						budget = 200 * time.Millisecond
						limit  = time.Second
						usage  = "data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":7}}\n\ndata: {\"type\":\"message_stop\"}\n\n"
					)
					client, disconnect := context.WithCancel(t.Context())
					defer disconnect()
					srv := entry.newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						// 即使排空失效，服务端等待和写入也有独立上限，清理不依赖被测取消逻辑。
						ctx, stop := context.WithTimeout(r.Context(), 4*limit)
						defer stop()
						controller := http.NewResponseController(w)
						deadline, _ := ctx.Deadline()
						if err := controller.SetWriteDeadline(deadline); err != nil {
							return
						}
						w.Header().Set("Content-Type", "text/event-stream")
						if _, err := io.WriteString(w, ": ready\n\n"); err != nil || controller.Flush() != nil {
							return
						}
						// Done 通道关闭后才发送迟到数据，不用睡眠猜测断连时序。
						select {
						case <-client.Done():
						case <-ctx.Done():
							return
						}
						if !scenario.continuous {
							_, _ = io.WriteString(w, usage)
							return
						}
						ticker := time.NewTicker(10 * time.Millisecond)
						defer ticker.Stop()
						for {
							select {
							case <-ctx.Done():
								return
							case <-ticker.C:
								if _, err := io.WriteString(w, ": ping\n\n"); err != nil || controller.Flush() != nil {
									return
								}
							}
						}
					}))
					t.Cleanup(srv.Close)
					t.Cleanup(srv.CloseClientConnections)
					s, do := drainLifecycleClient(t, srv, entry.withTLS)
					detached := pkghttputil.DetachUpstreamContext(client, budget)
					req, err := http.NewRequestWithContext(detached, http.MethodGet, srv.URL, nil)
					require.NoError(t, err)

					type result struct {
						body     string
						readErr  error
						closeErr error
						readEnd  time.Time
					}
					ready := make(chan error, 1)
					finished := make(chan result, 1)
					go func() {
						resp, err := do(req)
						ready <- err
						if err == nil {
							body, readErr := io.ReadAll(resp.Body)
							readEnd := time.Now()
							finished <- result{string(body), readErr, resp.Body.Close(), readEnd}
						}
					}()
					select {
					case err := <-ready:
						require.NoError(t, err)
					case <-time.After(limit):
						t.Fatal("公开入口未及时返回响应头")
					}
					if !scenario.continuous {
						// 连接保持打开超过一个完整预算，排除从发送请求就开始计时的实现。
						select {
						case early := <-finished:
							t.Fatalf("断连前读流已结束：读错误 %v，关闭错误 %v", early.readErr, early.closeErr)
						case <-time.After(2 * budget):
						}
					}
					started := time.Now()
					disconnect()
					select {
					case got := <-finished:
						require.NoError(t, got.closeErr)
						requireNoUpstreamInFlight(t, s)
						require.NoError(t, detached.Err(), "不得取消调用方分离上下文")
						if scenario.continuous {
							require.ErrorIs(t, got.readErr, context.Canceled)
							require.Contains(t, got.body, ": ping\n\n")
							require.GreaterOrEqual(t, got.readEnd.Sub(started), budget)
							require.Less(t, got.readEnd.Sub(started), limit)
						} else {
							require.NoError(t, got.readErr)
							require.Equal(t, ": ready\n\n"+usage, got.body)
						}
					case <-time.After(limit):
						t.Fatal("断连后未在时限内完成读取并关闭响应体")
					}
				})
			}

			t.Run("EarlyCloseReleasesWithoutCancellingCaller", func(t *testing.T) {
				client, disconnect := context.WithCancel(t.Context())
				defer disconnect()
				srv := entry.newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, ": ready\n\n")
					_ = http.NewResponseController(w).Flush()
					<-r.Context().Done()
				}))
				t.Cleanup(srv.Close)
				t.Cleanup(srv.CloseClientConnections)
				s, do := drainLifecycleClient(t, srv, entry.withTLS)
				detached := pkghttputil.DetachUpstreamContext(client, 5*time.Second)
				req, err := http.NewRequestWithContext(detached, http.MethodGet, srv.URL, nil)
				require.NoError(t, err)

				resp, err := do(req)
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
				requireNoUpstreamInFlight(t, s)
				require.NoError(t, detached.Err())
			})
		})
	}
}
