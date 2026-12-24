//go:build unit

package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type rotatedClaudeTokenRepo struct {
	AccountRepository
	account       *Account
	err           error
	reads         int
	cooldownCalls int
	errorCalls    int
}

func (r *rotatedClaudeTokenRepo) GetByID(_ context.Context, id int64) (*Account, error) {
	r.reads++
	return r.account, r.err
}

func (r *rotatedClaudeTokenRepo) SetTempUnschedulable(context.Context, int64, time.Time, string) error {
	r.cooldownCalls++
	return nil
}

func (r *rotatedClaudeTokenRepo) SetError(context.Context, int64, string) error {
	r.errorCalls++
	return nil
}

type rotatedClaudeTokenBody struct {
	io.Reader
	closed bool
}

func (b *rotatedClaudeTokenBody) Close() error {
	b.closed = true
	return nil
}

func TestGatewayService_RotatedClaudeToken(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// 1. 单元测试 rotatedClaudeAccessToken 的全部恢复与拒退条件（覆盖 DB reload、缓存失效、状态门禁与非 OAuth 过滤）。
	t.Run("rotatedClaudeAccessToken_policy", func(t *testing.T) {
		for _, tc := range []struct {
			name           string
			snapshotToken  string
			storedToken    string
			lookupErr      error
			accountType    string
			inactive       bool
			unschedulable  bool
			cacheDeleteErr error
			wantToken      string
		}{
			{name: "rotated", storedToken: "new-token", wantToken: "new-token"},
			{name: "cached_token_differs_from_snapshot", snapshotToken: "new-token", storedToken: "new-token", wantToken: "new-token"},
			{name: "unchanged", storedToken: "old-token", wantToken: ""},
			{name: "missing", wantToken: ""},
			{name: "lookup_failed", lookupErr: errors.New("database unavailable"), wantToken: ""},
			{name: "disabled_account", storedToken: "new-token", inactive: true, wantToken: ""},
			{name: "unschedulable_account", storedToken: "new-token", unschedulable: true, wantToken: ""},
			{name: "cache_delete_failed", storedToken: "new-token", cacheDeleteErr: errors.New("cache unavailable"), wantToken: "new-token"},
			{name: "setup_token", accountType: AccountTypeSetupToken, storedToken: "new-token", wantToken: ""},
			{name: "api_key", accountType: AccountTypeAPIKey, storedToken: "new-token", wantToken: ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				snapshotToken := tc.snapshotToken
				if snapshotToken == "" {
					snapshotToken = "old-token"
				}
				account := &Account{
					ID: 71, Platform: PlatformAnthropic, Type: AccountTypeOAuth,
					Status: StatusActive, Schedulable: true, Concurrency: 1,
					Credentials: map[string]any{"access_token": snapshotToken, "refresh_token": "refresh-token", "api_key": "old-token"},
				}
				if tc.accountType != "" {
					account.Type = tc.accountType
				}
				latest := *account
				latest.Credentials = map[string]any{"access_token": tc.storedToken, "refresh_token": "new-refresh-token"}
				if tc.inactive {
					latest.Status = StatusError
				}
				if tc.unschedulable {
					latest.Schedulable = false
				}
				repo := &rotatedClaudeTokenRepo{account: &latest, err: tc.lookupErr}
				cache := newClaudeTokenCacheStub()
				cache.deleteErr = tc.cacheDeleteErr
				require.NoError(t, cache.SetAccessToken(context.Background(), ClaudeTokenCacheKey(account), "old-token", time.Hour))
				svc := &GatewayService{
					accountRepo:         repo,
					claudeTokenProvider: NewClaudeTokenProvider(repo, cache, nil),
				}

				got := svc.rotatedClaudeAccessToken(context.Background(), account, "old-token")
				require.Equal(t, tc.wantToken, got)
				require.Equal(t, snapshotToken, account.GetCredential("access_token"), "do not mutate the shared account snapshot")
				require.Equal(t, "new-refresh-token", latest.GetCredential("refresh_token"), "do not overwrite rotated credentials")
				if tc.wantToken != "" && tc.cacheDeleteErr == nil {
					cached, cacheErr := cache.GetAccessToken(context.Background(), ClaudeTokenCacheKey(account))
					require.NoError(t, cacheErr)
					require.NotEqual(t, "old-token", cached)
				}
			})
		}
	})

	// 2. 端到端验证：Claude OAuth 在本地严格出站门禁下不进入旧构造链；
	// SetupToken 与 APIKey 在三条协议路径遇 401 时保持原 failover 与错误标记策略。
	for _, path := range []string{"messages", "chat/completions", "responses"} {
		for _, stream := range []bool{false, true} {
			for _, tc := range []struct {
				name        string
				accountType string
				wantCalls   int
				wantError   int
			}{
				{name: "oauth_strict_guard", accountType: AccountTypeOAuth, wantCalls: 0},
				{name: "setup_token", accountType: AccountTypeSetupToken, wantCalls: 1, wantError: 1},
				{name: "api_key", accountType: AccountTypeAPIKey, wantCalls: 1, wantError: 1},
			} {
				t.Run(fmt.Sprintf("%s/stream=%t/%s", path, stream, tc.name), func(t *testing.T) {
					account := &Account{
						ID: 71, Platform: PlatformAnthropic, Type: tc.accountType,
						Status: StatusActive, Schedulable: true, Concurrency: 1,
						Credentials: map[string]any{"access_token": "old-token", "refresh_token": "refresh-token", "api_key": "old-token"},
						Extra:       map[string]any{"account_uuid": "550e8400-e29b-41d4-a716-446655440000"},
					}
					repo := &rotatedClaudeTokenRepo{account: account}
					cache := newClaudeTokenCacheStub()
					require.NoError(t, cache.SetAccessToken(context.Background(), ClaudeTokenCacheKey(account), "old-token", time.Hour))
					cfg := &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}}
					calls := 0
					var rejectedBodies []*rotatedClaudeTokenBody
					upstream := &systemOneHTTPUpstream{do: func(req *http.Request) (*http.Response, error) {
						calls++
						if account.Type == AccountTypeAPIKey {
							require.Equal(t, "old-token", getHeaderRaw(req.Header, "x-api-key"))
						} else {
							require.Equal(t, "Bearer old-token", getHeaderRaw(req.Header, "authorization"))
						}
						body := &rotatedClaudeTokenBody{Reader: strings.NewReader(`{"type":"error","error":{"type":"authentication_error","message":"OAuth access token has been revoked"}}`)}
						rejectedBodies = append(rejectedBodies, body)
						return &http.Response{StatusCode: http.StatusUnauthorized, Header: make(http.Header), Body: body}, nil
					}}
					svc := &GatewayService{
						cfg: cfg, accountRepo: repo, httpUpstream: upstream,
						claudeTokenProvider: NewClaudeTokenProvider(repo, cache, nil),
						rateLimitService:    &RateLimitService{cfg: cfg, accountRepo: repo},
						deferredService:     &DeferredService{},
					}
					rec := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(rec)
					c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+path, nil)
					body := []byte(fmt.Sprintf(`{"model":"claude-sonnet-4-6","stream":%t,"max_tokens":32,"messages":[{"role":"user","content":"hello"}]}`, stream))
					var err error
					switch path {
					case "messages":
						var parsed *ParsedRequest
						parsed, err = ParseGatewayRequest(NewRequestBodyRef(body), PlatformAnthropic)
						require.NoError(t, err)
						_, err = svc.Forward(context.Background(), c, account, parsed)
					case "chat/completions":
						_, err = svc.ForwardAsChatCompletions(context.Background(), c, account, body, nil)
					case "responses":
						body = []byte(fmt.Sprintf(`{"model":"claude-sonnet-4-6","stream":%t,"input":"hello"}`, stream))
						_, err = svc.ForwardAsResponses(context.Background(), c, account, body, nil)
					}
					if account.Type == AccountTypeOAuth {
						if path == "messages" {
							require.ErrorContains(t, err, "Claude strict messages route 已开启但 runtime 未注入")
						} else {
							require.ErrorContains(t, err, "Claude OAuth Persona 不接受第三方 OpenAI 协议入口")
						}
						require.Zero(t, calls)
						return
					}
					var failover *UpstreamFailoverError
					require.ErrorAs(t, err, &failover)
					require.Equal(t, http.StatusUnauthorized, failover.StatusCode)
					require.False(t, c.Writer.Written(), "leave the response available for account failover")
					require.Equal(t, tc.wantCalls, calls)
					require.Equal(t, tc.wantError, repo.errorCalls)
					for _, body := range rejectedBodies {
						require.True(t, body.closed)
					}
				})
			}
		}
	}
}
