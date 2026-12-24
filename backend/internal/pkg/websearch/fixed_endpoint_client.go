package websearch

import "net/http"

// fixedEndpointSearchClient 保留调用方配置的传输、代理和超时，只禁止
// 固定端点的供应商请求跟随重定向。不修改 Manager 缓存的共享客户端。
func fixedEndpointSearchClient(client *http.Client) *http.Client {
	if client == nil {
		client = http.DefaultClient
	}
	isolated := *client
	isolated.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &isolated
}
