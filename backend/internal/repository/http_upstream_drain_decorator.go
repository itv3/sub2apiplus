package repository

import (
	"context"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// httpUpstreamDrainTarget 是 repository 包内排空装饰器的底层委托接口。
// 生产装配始终传入同包具体实现 *httpUpstreamService，单元测试可注入轻量内存桩；
// 不经由 service.HTTPUpstream facade 递归自调用，避免被发送面扫描器误计为重复业务发送点。
type httpUpstreamDrainTarget interface {
	Do(req *http.Request, proxyURL string, accountID int64, accountConcurrency int) (*http.Response, error)
	DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, profile *tlsfingerprint.Profile) (*http.Response, error)
}

// httpUpstreamDrainDecorator 是挂载在 ProvideHTTPUpstream 装配点的排空装饰器。
// 仅对已通过 pkghttputil.DetachUpstreamContext 分离的请求生效：客户端断连后才启动总排空预算，
// 期间心跳数据不续期，发送失败或关闭响应体时释放外层计时器，且不改动底层 Guard、TLS 与连接池。
type httpUpstreamDrainDecorator struct {
	next httpUpstreamDrainTarget
	cfg  *config.Config
}

func newHTTPUpstreamDrainDecorator(next httpUpstreamDrainTarget, cfg *config.Config) service.HTTPUpstream {
	if next == nil {
		return nil
	}
	return &httpUpstreamDrainDecorator{
		next: next,
		cfg:  cfg,
	}
}

func (d *httpUpstreamDrainDecorator) drainTimeout() time.Duration {
	if d.cfg != nil && d.cfg.Gateway.StreamDataIntervalTimeout > 0 {
		return time.Duration(d.cfg.Gateway.StreamDataIntervalTimeout) * time.Second
	}
	return pkghttputil.DefaultUpstreamDrainTimeout
}

func (d *httpUpstreamDrainDecorator) Do(
	req *http.Request,
	proxyURL string,
	accountID int64,
	accountConcurrency int,
) (*http.Response, error) {
	if req == nil {
		return d.next.Do(req, proxyURL, accountID, accountConcurrency)
	}
	ctx, release := pkghttputil.NewUpstreamAttemptContext(req.Context(), d.drainTimeout())
	resp, err := d.next.Do(req.WithContext(ctx), proxyURL, accountID, accountConcurrency)
	if err != nil || resp == nil {
		release()
		return resp, err
	}
	if resp.Body == nil {
		release()
		return resp, nil
	}
	resp.Body = &upstreamDrainReleaseBody{
		ReadCloser: resp.Body,
		release:    release,
	}
	return resp, nil
}

func (d *httpUpstreamDrainDecorator) DoWithTLS(
	req *http.Request,
	proxyURL string,
	accountID int64,
	accountConcurrency int,
	profile *tlsfingerprint.Profile,
) (*http.Response, error) {
	if req == nil {
		return d.next.DoWithTLS(req, proxyURL, accountID, accountConcurrency, profile)
	}
	ctx, release := pkghttputil.NewUpstreamAttemptContext(req.Context(), d.drainTimeout())
	resp, err := d.next.DoWithTLS(req.WithContext(ctx), proxyURL, accountID, accountConcurrency, profile)
	if err != nil || resp == nil {
		release()
		return resp, err
	}
	if resp.Body == nil {
		release()
		return resp, nil
	}
	resp.Body = &upstreamDrainReleaseBody{
		ReadCloser: resp.Body,
		release:    release,
	}
	return resp, nil
}

// upstreamDrainReleaseBody 在响应体关闭后幂等释放外层排空监听与计时器。
// 先关闭内层响应体（归还连接池并释放 inFlight），再释放外层排空上下文，避免破坏 keep-alive 复用。
type upstreamDrainReleaseBody struct {
	io.ReadCloser
	release context.CancelFunc
	once    sync.Once
	err     error
}

func (b *upstreamDrainReleaseBody) Close() error {
	b.once.Do(func() {
		if b.ReadCloser != nil {
			b.err = b.ReadCloser.Close()
		}
		if b.release != nil {
			b.release()
		}
	})
	return b.err
}

// unwrapHTTPUpstreamService 返回被装饰器包装的底层 *httpUpstreamService，供包内生命周期测试检查 inFlight 等状态。
func unwrapHTTPUpstreamService(upstream service.HTTPUpstream) (*httpUpstreamService, bool) {
	var current any = upstream
	for current != nil {
		switch typed := current.(type) {
		case *httpUpstreamService:
			return typed, true
		case *httpUpstreamDrainDecorator:
			current = typed.next
		default:
			return nil, false
		}
	}
	return nil, false
}
