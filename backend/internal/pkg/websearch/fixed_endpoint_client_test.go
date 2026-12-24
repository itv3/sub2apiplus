package websearch

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestFixedEndpointSearchProvidersDoNotFollowRedirect(t *testing.T) {
	for _, tc := range []struct {
		name, method, host, path string
		build                    func(*http.Client) Provider
	}{
		{"Exa", http.MethodPost, "api.exa.ai", "/search", func(c *http.Client) Provider { return NewExaProvider("fixture", c) }},
		{"SearchAPI", http.MethodGet, "www.searchapi.io", "/api/v1/search", func(c *http.Client) Provider { return NewSearchAPIProvider("fixture", c) }},
	} {
		for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
			t.Run(fmt.Sprintf("%s/%d", tc.name, status), func(t *testing.T) {
				calls, sharedRedirects := 0, 0
				client := &http.Client{
					Timeout: 2 * time.Second,
					CheckRedirect: func(*http.Request, []*http.Request) error {
						sharedRedirects++
						return nil
					},
					Transport: exaRoundTripFunc(func(req *http.Request) (*http.Response, error) {
						calls++
						require.Equal(t, 1, calls, "不应向固定地址之外再次发送")
						require.Equal(t, "https", req.URL.Scheme)
						require.Equal(t, tc.method, req.Method)
						require.Equal(t, tc.host, req.URL.Host)
						require.Equal(t, tc.path, req.URL.Path)
						return &http.Response{StatusCode: status,
							Header: http.Header{"Location": {"https://redirect.invalid/fixture"}},
							Body:   io.NopCloser(strings.NewReader("fixture redirect")),
						}, nil
					}),
				}
				result, err := tc.build(client).Search(t.Context(), SearchRequest{Query: "fixture"})
				require.ErrorContains(t, err, fmt.Sprintf("status %d", status))
				require.Nil(t, result)
				require.Equal(t, 1, calls)
				require.Zero(t, sharedRedirects)
				// 共享客户端及其原策略未被供应商构造器改写。
				require.NoError(t, client.CheckRedirect(nil, nil))
				require.Equal(t, 1, sharedRedirects)
				require.Equal(t, 2*time.Second, client.Timeout)
			})
		}
	}
}
