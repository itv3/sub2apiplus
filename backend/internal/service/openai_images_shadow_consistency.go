package service

import (
	"errors"
	"strings"
	"time"
)

var errOpenAIImagesShadowConsistency = errors.New("images shadow authorization and proxy consistency cannot be verified")

// 只验证已加载的授权和路由，不补代理，也不在代理配置缺失时回退直连。
func imagesShadowRouteConsistent(child, parent *Account) bool {
	if !child.IsShadow() || !child.IsOpenAIOAuth() || parent == nil || parent.ID <= 0 || parent.ID == child.ID ||
		parent.ID != *child.ParentAccountID || parent.IsShadow() || !parent.IsOpenAIOAuth() ||
		parent.IsOpenAIAgentIdentity() || parent.IsOpenAIPersonalAccessToken() || strings.TrimSpace(parent.GetChatGPTAccountID()) == "" {
		return false
	}
	if child.ProxyID == nil && parent.ProxyID == nil {
		return child.Proxy == nil && parent.Proxy == nil
	}
	if child.ProxyID == nil || parent.ProxyID == nil || *child.ProxyID <= 0 || *child.ProxyID != *parent.ProxyID {
		return false
	}
	now := time.Now()
	for _, a := range []*Account{child, parent} {
		p := a.Proxy
		if p == nil || p.ID != *a.ProxyID || !p.IsActive() || p.IsExpired(now) || strings.TrimSpace(p.Host) == "" || p.Port <= 0 || p.Port > 65535 {
			return false
		}
		switch p.Protocol {
		case "http", "https", "socks5", "socks5h":
		default:
			return false
		}
	}
	return child.Proxy.URL() == parent.Proxy.URL()
}
