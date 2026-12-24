package websearch

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
)

// 受控静态错误，用于无敏感上下文的场景。
var (
	ErrEmptyQuery            = errors.New("websearch: empty search query")
	ErrNoAvailableProvider   = errors.New("websearch: no available provider")
	ErrAllProvidersExhausted = errors.New("websearch: no available provider (all exhausted or failed)")
	ErrNoProviderReady       = errors.New("websearch: no available provider (all exhausted, expired, or proxy unavailable)")
	ErrInvalidProxyURL       = errors.New("invalid proxy URL")
	ErrProxyConfigFailed     = errors.New("proxy config error")
	ErrManagerNotInitialized = errors.New("web search: manager not initialized, save config first")
)

// ProviderError 表示已脱敏的搜索供应商错误，只保留供应商名、可选 HTTP 状态码与固定错误类别，
// 绝不包装底层传输错误、原始代理 URL 或上游响应正文。
type ProviderError struct {
	Provider   string
	StatusCode int
	Category   string
	IsProxy    bool
}

func (e *ProviderError) Error() string {
	if e == nil {
		return "websearch: search failed"
	}
	provider := strings.TrimSpace(e.Provider)
	if provider == "" {
		provider = "websearch"
	}
	category := strings.TrimSpace(e.Category)
	if category == "" {
		category = "search failed"
	}
	if e.StatusCode > 0 {
		return fmt.Sprintf("%s: status %d (%s)", provider, e.StatusCode, category)
	}
	return fmt.Sprintf("%s: %s", provider, category)
}

// AllProvidersFailedError 汇总多个供应商的脱敏失败原因，供管理端测通展示。
type AllProvidersFailedError struct {
	Failures []*ProviderError
}

func (e *AllProvidersFailedError) Error() string {
	if e == nil || len(e.Failures) == 0 {
		return ErrNoAvailableProvider.Error()
	}
	parts := make([]string, 0, len(e.Failures))
	for _, failure := range e.Failures {
		if failure == nil {
			continue
		}
		parts = append(parts, failure.Error())
	}
	if len(parts) == 0 {
		return ErrNoAvailableProvider.Error()
	}
	return "websearch: all providers failed: " + strings.Join(parts, "; ")
}

func newProviderHTTPError(provider string, statusCode int) *ProviderError {
	return &ProviderError{
		Provider:   provider,
		StatusCode: statusCode,
		Category:   classifyHTTPStatusCategory(statusCode),
	}
}

func newProviderEncodeError(provider string) *ProviderError {
	return &ProviderError{Provider: provider, Category: "encode request failed"}
}

func newProviderBuildError(provider string) *ProviderError {
	return &ProviderError{Provider: provider, Category: "build request failed"}
}

func newProviderReadError(provider string, err error) *ProviderError {
	return &ProviderError{
		Provider: provider,
		Category: "read response failed",
		IsProxy:  isRawProxyOrNetworkError(err),
	}
}

func newProviderDecodeError(provider string) *ProviderError {
	return &ProviderError{Provider: provider, Category: "decode response failed"}
}

func classifyHTTPStatusCategory(statusCode int) string {
	switch {
	case statusCode == http.StatusBadRequest:
		return "bad request"
	case statusCode == http.StatusUnauthorized:
		return "authentication failed"
	case statusCode == http.StatusPaymentRequired:
		return "quota or billing error"
	case statusCode == http.StatusForbidden:
		return "forbidden"
	case statusCode == http.StatusNotFound:
		return "not found"
	case statusCode == http.StatusTooManyRequests:
		return "rate limited"
	case statusCode >= 300 && statusCode <= 399:
		return "unexpected redirect"
	case statusCode >= 500 && statusCode <= 599:
		return "upstream server error"
	default:
		return "upstream http error"
	}
}

// classifyTransportError 在剥离底层错误前先归类，避免暴露 URL、代理凭据或上游原文。
func classifyTransportError(provider string, err error) *ProviderError {
	if err == nil {
		return &ProviderError{Provider: provider, Category: "transport error"}
	}
	if errors.Is(err, context.Canceled) {
		return &ProviderError{Provider: provider, Category: "request canceled", IsProxy: false}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &ProviderError{Provider: provider, Category: "request timeout", IsProxy: true}
	}

	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return &ProviderError{Provider: provider, Category: "request timeout", IsProxy: true}
	}

	var tlsHeaderErr *tls.RecordHeaderError
	var unknownAuthErr x509.UnknownAuthorityError
	var certInvalidErr x509.CertificateInvalidError
	var hostInvalidErr x509.HostnameError
	if errors.As(err, &tlsHeaderErr) ||
		errors.As(err, &unknownAuthErr) ||
		errors.As(err, &certInvalidErr) ||
		errors.As(err, &hostInvalidErr) {
		return &ProviderError{Provider: provider, Category: "tls error", IsProxy: true}
	}

	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return &ProviderError{Provider: provider, Category: "dns error", IsProxy: true}
	}

	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "proxy") || strings.Contains(msg, "socks"):
		return &ProviderError{Provider: provider, Category: "proxy error", IsProxy: true}
	case strings.Contains(msg, "tls") || strings.Contains(msg, "certificate"):
		return &ProviderError{Provider: provider, Category: "tls error", IsProxy: true}
	case strings.Contains(msg, "no such host"):
		return &ProviderError{Provider: provider, Category: "dns error", IsProxy: true}
	case strings.Contains(msg, "timeout"):
		return &ProviderError{Provider: provider, Category: "request timeout", IsProxy: true}
	}

	var opErr *net.OpError
	if errors.As(err, &opErr) || errors.As(err, &netErr) || strings.Contains(msg, "connection refused") {
		return &ProviderError{Provider: provider, Category: "transport error", IsProxy: true}
	}

	return &ProviderError{Provider: provider, Category: "transport error", IsProxy: false}
}

// classifySearchAPIError 将 SearchAPI HTTP 200 的 error 字段归类为固定静态类别，不回显上游原文。
func classifySearchAPIError(rawErr string) *ProviderError {
	msg := strings.ToLower(strings.TrimSpace(rawErr))
	category := "upstream api error"
	switch {
	case strings.Contains(msg, "api key") || strings.Contains(msg, "unauthorized") || strings.Contains(msg, "authentication") || strings.Contains(msg, "invalid key"):
		category = "authentication failed"
	case strings.Contains(msg, "credit") || strings.Contains(msg, "quota") || strings.Contains(msg, "plan") || strings.Contains(msg, "exceeded"):
		category = "quota or billing error"
	case strings.Contains(msg, "rate") || strings.Contains(msg, "too many"):
		category = "rate limited"
	case strings.Contains(msg, "invalid") || strings.Contains(msg, "missing") || strings.Contains(msg, "required"):
		category = "invalid request"
	}
	return &ProviderError{
		Provider:   searchAPIProviderName,
		StatusCode: http.StatusOK,
		Category:   category,
	}
}

func isRawProxyOrNetworkError(err error) bool {
	if err == nil {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	var tlsErr *tls.RecordHeaderError
	if errors.As(err, &tlsErr) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "proxy") ||
		strings.Contains(msg, "socks") ||
		strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "no such host") ||
		strings.Contains(msg, "i/o timeout") ||
		strings.Contains(msg, "tls handshake") ||
		strings.Contains(msg, "certificate")
}

// SanitizeError 将任意搜索链路错误收敛为可安全记录日志与返回调用方的静态摘要，
// 确保不泄露含秘密的 URL、代理凭据或上游响应原文。
func SanitizeError(err error) string {
	if err == nil {
		return ""
	}
	var allErr *AllProvidersFailedError
	if errors.As(err, &allErr) {
		return allErr.Error()
	}
	var pe *ProviderError
	if errors.As(err, &pe) {
		if errors.Is(err, ErrProxyUnavailable) {
			return fmt.Sprintf("%s: %s", ErrProxyUnavailable.Error(), pe.Error())
		}
		return pe.Error()
	}
	switch {
	case errors.Is(err, ErrProxyUnavailable):
		return ErrProxyUnavailable.Error()
	case errors.Is(err, ErrManagerNotInitialized):
		return ErrManagerNotInitialized.Error()
	case errors.Is(err, ErrEmptyQuery):
		return ErrEmptyQuery.Error()
	case errors.Is(err, ErrNoAvailableProvider):
		return ErrNoAvailableProvider.Error()
	case errors.Is(err, ErrAllProvidersExhausted):
		return ErrAllProvidersExhausted.Error()
	case errors.Is(err, ErrNoProviderReady):
		return ErrNoProviderReady.Error()
	case errors.Is(err, ErrInvalidProxyURL):
		return "websearch: " + ErrInvalidProxyURL.Error()
	case errors.Is(err, ErrProxyConfigFailed):
		return "websearch: " + ErrProxyConfigFailed.Error()
	default:
		return "websearch: search failed"
	}
}
