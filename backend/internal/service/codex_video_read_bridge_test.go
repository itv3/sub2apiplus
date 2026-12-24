package service

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openaivideo"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func testVideoMP4Bytes() []byte {
	box := func(typ string, parts ...[]byte) []byte {
		joined := bytes.Join(parts, nil)
		out := make([]byte, 8, 8+len(joined))
		out = append(out, joined...)
		binary.BigEndian.PutUint32(out[:4], uint32(len(out)))
		copy(out[4:8], typ)
		return out
	}
	ftyp := box("ftyp", []byte("isom\x00\x00\x02\x00isommp42"))
	hdlr := box("hdlr", make([]byte, 8), []byte("vide"), make([]byte, 13))
	moov := box("moov", box("trak", box("mdia", hdlr)))
	mdat := box("mdat", bytes.Repeat([]byte{0x5A}, 256))
	return bytes.Join([][]byte{ftyp, moov, mdat}, nil)
}

type videoBridgeTestChannelRepo struct {
	ChannelRepository
	channels  []Channel
	platforms map[int64]string
	listErr   error
}

func (r *videoBridgeTestChannelRepo) ListAll(context.Context) ([]Channel, error) {
	if r.listErr != nil {
		return nil, r.listErr
	}
	return r.channels, nil
}

func (r *videoBridgeTestChannelRepo) GetGroupPlatforms(context.Context, []int64) (map[int64]string, error) {
	return r.platforms, nil
}

type videoBridgeTestAccountRepo struct {
	AccountRepository
	accounts            []Account
	setErrorCalls       int
	listCandidatesCalls int
}

func (r *videoBridgeTestAccountRepo) ListSchedulableByGroupIDAndPlatform(_ context.Context, groupID int64, platform string) ([]Account, error) {
	var out []Account
	for _, acc := range r.accounts {
		if acc.Platform != platform || !acc.IsSchedulable() {
			continue
		}
		for _, gid := range acc.GroupIDs {
			if gid == groupID {
				out = append(out, acc)
				break
			}
		}
	}
	return out, nil
}

func (r *videoBridgeTestAccountRepo) ListSchedulableUngroupedByPlatform(_ context.Context, platform string) ([]Account, error) {
	var out []Account
	for _, acc := range r.accounts {
		if acc.Platform == platform && acc.IsSchedulable() && len(acc.GroupIDs) == 0 {
			out = append(out, acc)
		}
	}
	return out, nil
}

func (r *videoBridgeTestAccountRepo) ListModelAvailabilityCandidates(_ context.Context, groupID *int64, platforms []string, includeGrouped bool) ([]Account, error) {
	r.listCandidatesCalls++
	var out []Account
	for _, acc := range r.accounts {
		if acc.Status != StatusActive || !acc.Schedulable {
			continue
		}
		if len(platforms) > 0 {
			matched := false
			for _, p := range platforms {
				if acc.Platform == p {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		if groupID == nil {
			if !includeGrouped && len(acc.GroupIDs) > 0 {
				continue
			}
			out = append(out, acc)
			continue
		}
		for _, gid := range acc.GroupIDs {
			if gid == *groupID {
				out = append(out, acc)
				break
			}
		}
	}
	return out, nil
}

func (r *videoBridgeTestAccountRepo) SetError(context.Context, int64, string) error {
	r.setErrorCalls++
	return nil
}

type capturedVideoUpstreamReq struct {
	method            string
	url               string
	host              string
	headers           http.Header
	body              []byte
	redirectsDisabled bool
	accountID         int64
}

type scriptedVideoUpstream struct {
	mu      sync.Mutex
	reqs    []capturedVideoUpstreamReq
	handler func(req *http.Request, body []byte, seq int) (*http.Response, error)
}

func (u *scriptedVideoUpstream) Do(req *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		var err error
		body, err = io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
	}
	u.mu.Lock()
	seq := len(u.reqs)
	u.reqs = append(u.reqs, capturedVideoUpstreamReq{
		method:            req.Method,
		url:               req.URL.String(),
		host:              req.Host,
		headers:           req.Header.Clone(),
		body:              body,
		redirectsDisabled: HTTPUpstreamRedirectsDisabled(req.Context()),
		accountID:         accountID,
	})
	fn := u.handler
	u.mu.Unlock()
	return fn(req, body, seq)
}

func (u *scriptedVideoUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, accountConcurrency)
}

func (u *scriptedVideoUpstream) snapshot() []capturedVideoUpstreamReq {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([]capturedVideoUpstreamReq, len(u.reqs))
	copy(out, u.reqs)
	return out
}

func TestSupportsOpenAIEndpointCapabilityCodexVideoRead(t *testing.T) {
	validBase := func() *Account {
		return &Account{
			ID:       1,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Credentials: map[string]any{
				"access_token":       "oauth-access-token",
				"chatgpt_account_id": "acct_123",
			},
		}
	}

	tests := []struct {
		name   string
		mutate func(*Account) *Account
		want   bool
	}{
		{
			name:   "direct openai oauth with chatgpt_account_id is supported",
			mutate: func(a *Account) *Account { return a },
			want:   true,
		},
		{
			name:   "nil account is unsupported",
			mutate: func(*Account) *Account { return nil },
			want:   false,
		},
		{
			name: "non-openai platform is unsupported",
			mutate: func(a *Account) *Account {
				a.Platform = PlatformAnthropic
				return a
			},
			want: false,
		},
		{
			name: "apikey account without explicit opt-in is unsupported",
			mutate: func(a *Account) *Account {
				a.Type = AccountTypeAPIKey
				a.Credentials = map[string]any{"api_key": "sk-test"}
				return a
			},
			want: false,
		},
		{
			name: "apikey account with explicit opt-in is supported",
			mutate: func(a *Account) *Account {
				a.Type = AccountTypeAPIKey
				a.Credentials = map[string]any{"api_key": "sk-test", "base_url": "https://relay.example.com"}
				a.Extra = map[string]any{"codex_video_read_bridge": true}
				return a
			},
			want: true,
		},
		{
			name: "apikey account with explicit opt-in and passthrough is supported",
			mutate: func(a *Account) *Account {
				a.Type = AccountTypeAPIKey
				a.Credentials = map[string]any{"api_key": "sk-test", "base_url": "https://relay.example.com"}
				a.Extra = map[string]any{"codex_video_read_bridge": true, "openai_passthrough": true}
				return a
			},
			want: true,
		},
		{
			name: "apikey account with explicit false is unsupported",
			mutate: func(a *Account) *Account {
				a.Type = AccountTypeAPIKey
				a.Credentials = map[string]any{"api_key": "sk-test"}
				a.Extra = map[string]any{"codex_video_read_bridge": false}
				return a
			},
			want: false,
		},
		{
			name: "apikey account with opt-in but responses disabled is unsupported",
			mutate: func(a *Account) *Account {
				a.Type = AccountTypeAPIKey
				a.Credentials = map[string]any{"api_key": "sk-test"}
				a.Extra = map[string]any{
					"codex_video_read_bridge": true,
					"openai_responses_mode":   "force_chat_completions",
				}
				return a
			},
			want: false,
		},
		{
			name: "apikey account with opt-in but embeddings-only capabilities is unsupported",
			mutate: func(a *Account) *Account {
				a.Type = AccountTypeAPIKey
				a.Credentials = map[string]any{
					"api_key":             "sk-test",
					"openai_capabilities": []string{"embeddings"},
				}
				a.Extra = map[string]any{"codex_video_read_bridge": true}
				return a
			},
			want: false,
		},
		{
			name: "non-openai apikey account with opt-in is unsupported",
			mutate: func(a *Account) *Account {
				a.Platform = PlatformAnthropic
				a.Type = AccountTypeAPIKey
				a.Credentials = map[string]any{"api_key": "sk-ant"}
				a.Extra = map[string]any{"codex_video_read_bridge": true}
				return a
			},
			want: false,
		},
		{
			name: "setup_token account is unsupported",
			mutate: func(a *Account) *Account {
				a.Type = AccountTypeSetupToken
				return a
			},
			want: false,
		},
		{
			name: "missing chatgpt_account_id is unsupported",
			mutate: func(a *Account) *Account {
				delete(a.Credentials, "chatgpt_account_id")
				return a
			},
			want: false,
		},
		{
			name: "openai pat credential is unsupported",
			mutate: func(a *Account) *Account {
				a.Credentials["auth_mode"] = OpenAIAuthModePersonalAccessToken
				return a
			},
			want: false,
		},
		{
			name: "agent identity account is unsupported",
			mutate: func(a *Account) *Account {
				a.Credentials["auth_mode"] = OpenAIAuthModeAgentIdentity
				return a
			},
			want: false,
		},
		{
			name: "passthrough account is unsupported",
			mutate: func(a *Account) *Account {
				a.Extra = map[string]any{"openai_passthrough": true}
				return a
			},
			want: false,
		},
		{
			name: "shadow account is unsupported",
			mutate: func(a *Account) *Account {
				parentID := int64(99)
				a.ParentAccountID = &parentID
				return a
			},
			want: false,
		},
		{
			name: "account extra override false disables capability",
			mutate: func(a *Account) *Account {
				a.Extra = map[string]any{"codex_video_read_bridge": false}
				return a
			},
			want: false,
		},
		{
			name: "nested openai override false disables capability",
			mutate: func(a *Account) *Account {
				a.Extra = map[string]any{
					"openai": map[string]any{"codex_video_read_bridge_enabled": false},
				}
				return a
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			acc := tt.mutate(validBase())
			require.Equal(t, tt.want, acc.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityCodexVideoRead))
		})
	}
}

func TestCodexVideoReadBridgeConfigurationCannotOpenUnapprovedEgress(t *testing.T) {
	ctx := context.Background()
	groupID := int64(501)
	openAIKey := &APIKey{ID: 11, GroupID: &groupID, Group: &Group{ID: groupID, Platform: PlatformOpenAI}}
	anthropicKey := &APIKey{ID: 12, GroupID: &groupID, Group: &Group{ID: groupID, Platform: PlatformAnthropic}}
	boolPtr := func(v bool) *bool { return &v }
	for _, tc := range []struct {
		name             string
		global           bool
		channel, account *bool
		chatOnly         bool
	}{
		{"全部默认关闭", false, nil, nil, false},
		{"仅全局开启", true, nil, nil, false},
		{"仅渠道开启", false, boolPtr(true), nil, false},
		{"渠道停用", true, boolPtr(false), nil, false},
		{"仅账号开启", false, boolPtr(false), boolPtr(true), false},
		{"账号停用", true, boolPtr(true), boolPtr(false), false},
		{"全部显式开启", true, boolPtr(true), boolPtr(true), false},
		{"仅支持_Chat", true, boolPtr(true), boolPtr(true), true},
	} {
		for _, kind := range []string{AccountTypeOAuth, AccountTypeSetupToken, AccountTypeAPIKey} {
			t.Run(tc.name+"/"+kind, func(t *testing.T) {
				cfg := &config.Config{}
				cfg.Gateway.CodexVideoReadBridgeEnabled = tc.global
				var channels *ChannelService
				if tc.channel != nil {
					channels = NewChannelService(&videoBridgeTestChannelRepo{
						channels: []Channel{{ID: 1, Status: StatusActive, GroupIDs: []int64{groupID},
							FeaturesConfig: map[string]any{CodexVideoReadBridgeExtraKey: *tc.channel},
						}},
						platforms: map[int64]string{groupID: PlatformOpenAI},
					}, nil, nil, nil, nil)
				}
				acc := Account{ID: 101, Type: kind, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: true, GroupIDs: []int64{groupID},
					Extra: map[string]any{}, Credentials: map[string]any{"access_token": "fixture-token", "chatgpt_account_id": "fixture-account", "api_key": "fixture-key"}}
				if tc.account != nil {
					acc.Extra[CodexVideoReadBridgeExtraKey] = *tc.account
				}
				if tc.chatOnly {
					acc.Extra["openai_responses_mode"] = "force_chat_completions"
				}
				svc := &OpenAIGatewayService{cfg: cfg, channelService: channels, accountRepo: &videoBridgeTestAccountRepo{accounts: []Account{acc}}}
				require.False(t, svc.IsCodexVideoReadBridgeEnabled(ctx, &acc, openAIKey))
				require.False(t, svc.IsCodexVideoReadBridgeEnabled(ctx, nil, openAIKey))
				require.False(t, svc.IsCodexVideoReadBridgeEnabledForAPIKey(ctx, openAIKey))
				require.False(t, svc.IsCodexVideoReadBridgeEnabledForAPIKey(ctx, anthropicKey))
				require.Equal(t, "video_read_bridge_disabled", openAIVideoReadAccountBridgeVetoReason(ctx, svc, &groupID, &acc))
			})
		}
	}
}

// 上游完整上传、推理、清理链的前提是授权启用视频。本版在非冻结桥接入口第一步之前拒绝，
// 不依赖修改冻结的 Forward 内部，确保不触发上传、推理、故障转移或清理出站。
func requireClosedVideoBridge(t *testing.T, account *Account, ctx context.Context, body []byte) {
	t.Helper()
	cfg := &config.Config{}
	cfg.Gateway.CodexVideoReadBridgeEnabled = true
	up := &scriptedVideoUpstream{handler: func(*http.Request, []byte, int) (*http.Response, error) {
		return nil, errors.New("视频拒绝路径不应触及传输")
	}}
	repo := &videoBridgeTestAccountRepo{}
	svc := &OpenAIGatewayService{cfg: cfg, httpUpstream: up, accountRepo: repo}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body)).WithContext(ctx)
	c.Request.Header.Set("X-Codex-Turn-State", "synthetic")
	var (
		got *OpenAIForwardResult
		err error
	)
	if account != nil && account.Type == AccountTypeAPIKey {
		got, err = svc.forwardOpenAIAPIKeyVideoRead(ctx, c, account, body, time.Now())
	} else {
		got, err = svc.forwardOpenAICodexVideoRead(ctx, c, account, body)
	}
	require.ErrorIs(t, err, openaivideo.ErrUnsupported)
	require.Nil(t, got, "未推理时不得产生计费用量")
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	require.Equal(t, "invalid_request_error", gjson.GetBytes(rec.Body.Bytes(), "error.type").String())
	require.Equal(t, openaivideo.ErrUnsupported.Error(), gjson.GetBytes(rec.Body.Bytes(), "error.message").String())
	require.Zero(t, repo.setErrorCalls)
	require.Empty(t, up.snapshot(), "不得触发上传、推理、故障转移或清理请求")
}

func TestForwardOpenAICodexVideoReadClosedBeforeUpload(t *testing.T) {
	const id = "file-aabbccddeeff001122334455"
	body := testHostedVideoRequestJSON("gpt-5.4", id)
	for _, tc := range []struct {
		name   string
		body   []byte
		staged bool
	}{
		{"已暂存媒体", body, true}, {"只有正文", body, false},
		{"无正文引用但有暂存文件", []byte(`{"model":"gpt-5.4","input":"hi"}`), true},
		{"只有工具", []byte(`{"tools":[{"type":"video_read"}]}`), false},
		{"只有引用", []byte(`{"input":[{"role":"user","content":[{"type":"input_video_reference"}]}]}`), false},
		{"流式请求", []byte(`{"stream":true,"tools":[{"type":"video_read"}]}`), true},
		{"不支持的模型", testHostedVideoRequestJSON("gpt-5.3-codex-spark", id), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			if tc.staged {
				ctx = openaivideo.WithFile(ctx, id, testVideoMP4Bytes())
			}
			requireClosedVideoBridge(t, newOAuthVideoAccount(1, map[string]any{CodexVideoReadBridgeExtraKey: true}), ctx, tc.body)
		})
	}
}

func TestCodexVideoReadBridgeChannelErrorAndRateLimitCannotOpenEgress(t *testing.T) {
	gid := int64(501)
	group := &Group{ID: gid, Platform: PlatformOpenAI, Status: StatusActive}
	apiKey := &APIKey{ID: 1, GroupID: &gid, Group: group}

	t.Run("channel lookup error fails closed even when global flag is true", func(t *testing.T) {
		cfg := &config.Config{}
		cfg.Gateway.CodexVideoReadBridgeEnabled = true
		chSvc := NewChannelService(&videoBridgeTestChannelRepo{listErr: errors.New("db down")}, nil, nil, nil, nil)
		svc := &OpenAIGatewayService{cfg: cfg, channelService: chSvc}

		require.False(t, svc.IsCodexVideoReadBridgeEnabled(context.Background(), nil, apiKey))
		require.False(t, svc.IsCodexVideoReadBridgeEnabledForAPIKey(context.Background(), apiKey))
	})

	t.Run("临时限流和账号开关均不能启用视频", func(t *testing.T) {
		cfg := &config.Config{}
		cfg.Gateway.CodexVideoReadBridgeEnabled = false
		resetAt := time.Now().Add(5 * time.Minute)
		repo := &videoBridgeTestAccountRepo{
			accounts: []Account{{
				ID:               88,
				Platform:         PlatformOpenAI,
				Type:             AccountTypeOAuth,
				Status:           StatusActive,
				Schedulable:      true,
				GroupIDs:         []int64{gid},
				RateLimitResetAt: &resetAt,
				Credentials:      map[string]any{"access_token": "tok", "chatgpt_account_id": "acct_88"},
				Extra:            map[string]any{"codex_video_read_bridge": true},
			}},
		}
		svc := &OpenAIGatewayService{cfg: cfg, accountRepo: repo}
		require.False(t, repo.accounts[0].IsSchedulable(), "precondition: account is transiently rate-limited")
		require.False(t, svc.IsCodexVideoReadBridgeEnabledForAPIKey(context.Background(), apiKey))
	})
}

func TestCodexVideoReadBridgePerTurnLongContextPricing(t *testing.T) {
	usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
	userRepo := &openAIRecordUsageUserRepoStub{}
	subRepo := &openAIRecordUsageSubRepoStub{}
	svc := newOpenAIRecordUsageServiceForTest(usageRepo, userRepo, subRepo, nil)
	swapInOpenAILadderCatalog(t, svc)

	apiKey := openAIRecordUsageAPIKeyWithGroup(svc, 11, true)
	user := &User{ID: 20}
	account := &Account{
		ID:       30,
		Platform: PlatformOpenAI,
		Type:     AccountTypeAPIKey,
		Extra:    map[string]any{openAILongContextBillingEnabledKey: true},
	}

	// Single turn of 150k input tokens (below 272k GPT-5.4 long-context threshold).
	require.NoError(t, svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
		Result: &OpenAIForwardResult{
			RequestID:     "resp_single_150k",
			Model:         "gpt-5.4",
			BillingModel:  "gpt-5.4",
			UpstreamModel: "gpt-5.4",
			Usage:         OpenAIUsage{InputTokens: 150000, OutputTokens: 1000},
		},
		APIKey:  apiKey,
		User:    user,
		Account: account,
	}))
	single150kLog := usageRepo.lastLog
	require.NotNil(t, single150kLog)
	require.False(t, single150kLog.LongContextBillingApplied)

	// Single turn of 300k input tokens (crosses >272k long-context tier).
	require.NoError(t, svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
		Result: &OpenAIForwardResult{
			RequestID:     "resp_single_300k",
			Model:         "gpt-5.4",
			BillingModel:  "gpt-5.4",
			UpstreamModel: "gpt-5.4",
			Usage:         OpenAIUsage{InputTokens: 300000, OutputTokens: 2000},
		},
		APIKey:  apiKey,
		User:    user,
		Account: account,
	}))
	single300kLog := usageRepo.lastLog
	require.NotNil(t, single300kLog)
	require.True(t, single300kLog.LongContextBillingApplied)
	require.Greater(t, single300kLog.TotalCost, 2*single150kLog.TotalCost)

	// Two video_read turns of 150k input tokens each: aggregate tokens are 300k,
	// but neither turn exceeded the 272k threshold so cost must equal 2 * single150k.
	require.NoError(t, svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
		Result: &OpenAIForwardResult{
			RequestID:     "resp_video_two_turns_150k",
			Model:         "gpt-5.4",
			BillingModel:  "gpt-5.4",
			UpstreamModel: "gpt-5.4",
			Usage:         OpenAIUsage{InputTokens: 300000, OutputTokens: 2000},
			TurnUsages: []OpenAIUsage{
				{InputTokens: 150000, OutputTokens: 1000},
				{InputTokens: 150000, OutputTokens: 1000},
			},
		},
		APIKey:  apiKey,
		User:    user,
		Account: account,
	}))
	multiTurnLog := usageRepo.lastLog
	require.NotNil(t, multiTurnLog)
	require.Equal(t, 300000, multiTurnLog.InputTokens)
	require.Equal(t, 2000, multiTurnLog.OutputTokens)
	require.False(t, multiTurnLog.LongContextBillingApplied)
	require.InDelta(t, 2*single150kLog.TotalCost, multiTurnLog.TotalCost, 1e-9)
}

func TestCodexVideoReadBridgeRound2Regressions(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("关闭状态不加载可选账号", func(t *testing.T) {
		gid := int64(610)
		apiKey := &APIKey{ID: 1, GroupID: &gid, Group: &Group{ID: gid, Platform: PlatformOpenAI, Status: StatusActive}}
		repo := &videoBridgeTestAccountRepo{
			accounts: []Account{{
				ID:          1,
				Platform:    PlatformOpenAI,
				Type:        AccountTypeOAuth,
				Status:      StatusActive,
				Schedulable: true,
				GroupIDs:    []int64{gid},
				Credentials: map[string]any{"access_token": "tok", "chatgpt_account_id": "acct_1"},
			}},
		}
		cfg := &config.Config{}
		cfg.Gateway.CodexVideoReadBridgeEnabled = false
		svc := &OpenAIGatewayService{cfg: cfg, accountRepo: repo}

		for range 5 {
			require.False(t, svc.IsCodexVideoReadBridgeEnabledForAPIKey(context.Background(), apiKey))
		}
		require.Zero(t, repo.listCandidatesCalls)

		repo.accounts[0].Extra = map[string]any{"codex_video_read_bridge": true}
		svc.InvalidateVideoOptInCache()
		require.False(t, svc.IsCodexVideoReadBridgeEnabledForAPIKey(context.Background(), apiKey))
		require.Zero(t, repo.listCandidatesCalls)
	})

	t.Run("composite pool channel mapping resolves Spark before candidate filtering", func(t *testing.T) {
		gid := int64(620)
		chRepo := &videoBridgeTestChannelRepo{
			channels: []Channel{{
				ID:       1,
				Name:     "pool-ch",
				Status:   StatusActive,
				GroupIDs: []int64{gid},
				ModelMapping: map[string]map[string]string{
					PlatformOpenAI: {
						"pool-public-video": "gpt-5.3-codex-spark",
						"gpt-5.4":           "gpt-5.3-codex-spark",
					},
				},
			}},
			platforms: map[int64]string{gid: PlatformComposite},
		}
		chSvc := NewChannelService(chRepo, nil, nil, nil, nil)
		accSparkViaChannelAlias := Account{
			ID:          21,
			Platform:    PlatformOpenAI,
			Type:        AccountTypeOAuth,
			Status:      StatusActive,
			Schedulable: true,
			GroupIDs:    []int64{gid},
			Credentials: map[string]any{
				"access_token":       "tok",
				"chatgpt_account_id": "acct_21",
				"model_mapping":      map[string]any{"pool-public-video": "gpt-5.4"},
			},
		}
		accSparkViaChannelNative := Account{
			ID:          22,
			Platform:    PlatformOpenAI,
			Type:        AccountTypeOAuth,
			Status:      StatusActive,
			Schedulable: true,
			GroupIDs:    []int64{gid},
			Credentials: map[string]any{
				"access_token":       "tok2",
				"chatgpt_account_id": "acct_22",
			},
		}
		cfg := &config.Config{}
		cfg.Gateway.CodexVideoReadBridgeEnabled = true
		svc := &OpenAIGatewayService{
			cfg:            cfg,
			channelService: chSvc,
			accountRepo:    &videoBridgeTestAccountRepo{accounts: []Account{accSparkViaChannelAlias, accSparkViaChannelNative}},
		}

		poolCtx := WithCompositeCandidatePlatforms(context.Background(), []string{PlatformOpenAI, PlatformAnthropic})
		poolCtx = svc.withOpenAIVideoSchedulingChannelContext(poolCtx, &gid)

		// 1. 独立验证通道映射解析 Spark 模型的识别结果（含非 Spark 正对照）。
		require.True(t, isOpenAIVideoReadModelUnsupportedForAccount(poolCtx, nil, nil, &accSparkViaChannelAlias, "pool-public-video"))
		require.True(t, isOpenAIVideoReadModelUnsupportedForAccount(poolCtx, nil, nil, &accSparkViaChannelNative, "gpt-5.4"))
		require.False(t, isOpenAIVideoReadModelUnsupportedForAccount(poolCtx, nil, nil, &accSparkViaChannelNative, "gpt-5.1"))

		// 2. 独立验证视频硬关闭优先于 Spark 模型过滤，不因通道配置放行视频调度。
		reason := openAICompatibleAccountEligibilityFailureReasonBeforeProfit(
			poolCtx, &accSparkViaChannelAlias, PlatformOpenAI, "pool-public-video", false, OpenAIEndpointCapabilityCodexVideoRead,
		)
		require.Equal(t, "video_read_bridge_disabled", reason)
		require.Equal(t, "video_read_bridge_disabled", openAIVideoReadAccountBridgeVetoReason(poolCtx, svc, &gid, &accSparkViaChannelNative))
		directCtx := svc.withOpenAIVideoSchedulingChannelContext(context.Background(), &gid)
		nativeReason := openAICompatibleAccountEligibilityFailureReasonBeforeProfit(
			directCtx, &accSparkViaChannelNative, PlatformOpenAI, "gpt-5.4", false, OpenAIEndpointCapabilityCodexVideoRead,
		)
		require.Equal(t, "video_read_bridge_disabled", nativeReason)

		apiKey := &APIKey{ID: 2, GroupID: &gid, Group: &Group{ID: gid, Platform: PlatformComposite}}
		sparkModel, unsupported := svc.OpenAIVideoReadSparkModelUnsupported(poolCtx, apiKey, "pool-public-video")
		require.False(t, unsupported)
		require.Empty(t, sparkModel)

		nativeSparkModel, nativeUnsupported := svc.OpenAIVideoReadSparkModelUnsupported(poolCtx, apiKey, "gpt-5.4")
		require.False(t, nativeUnsupported)
		require.Empty(t, nativeSparkModel)
	})

	t.Run("per-turn service_tier resolution prices priority turn 1 and flex turn 2 individually", func(t *testing.T) {
		usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
		userRepo := &openAIRecordUsageUserRepoStub{}
		subRepo := &openAIRecordUsageSubRepoStub{}
		svc := newOpenAIRecordUsageServiceForTest(usageRepo, userRepo, subRepo, nil)
		swapInOpenAILadderCatalog(t, svc)

		gid := int64(630)
		chRepo := &videoBridgeTestChannelRepo{
			channels:  []Channel{{ID: 1, Status: StatusActive, GroupIDs: []int64{gid}}},
			platforms: map[int64]string{gid: PlatformOpenAI},
		}
		svc.channelService = NewChannelService(chRepo, nil, nil, nil, nil)

		apiKey := &APIKey{ID: 10, GroupID: &gid, Group: &Group{ID: gid, Platform: PlatformOpenAI, RateMultiplier: 1.0}}
		user := &User{ID: 20}
		// APIKey credential trusts upstream observed tier downgrades (priority -> flex).
		account := &Account{ID: 30, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}

		tierPriority := "priority"
		tierFlex := "flex"

		// Reference single-turn priority cost:
		require.NoError(t, svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
			Result:  &OpenAIForwardResult{RequestID: "r_prio", Model: "gpt-5.4", BillingModel: "gpt-5.4", UpstreamModel: "gpt-5.4", ServiceTier: &tierPriority, Usage: OpenAIUsage{InputTokens: 1000, OutputTokens: 500}},
			APIKey:  apiKey,
			User:    user,
			Account: account,
		}))
		prioCost := usageRepo.lastLog.TotalCost
		require.NotNil(t, usageRepo.lastLog.AccountStatsCost)
		prioStats := *usageRepo.lastLog.AccountStatsCost

		// Reference single-turn flex cost:
		require.NoError(t, svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
			Result:  &OpenAIForwardResult{RequestID: "r_flex", Model: "gpt-5.4", BillingModel: "gpt-5.4", UpstreamModel: "gpt-5.4", ServiceTier: &tierFlex, Usage: OpenAIUsage{InputTokens: 1000, OutputTokens: 500}},
			APIKey:  apiKey,
			User:    user,
			Account: account,
		}))
		flexCost := usageRepo.lastLog.TotalCost
		require.NotNil(t, usageRepo.lastLog.AccountStatsCost)
		flexStats := *usageRepo.lastLog.AccountStatsCost
		require.Greater(t, prioCost, flexCost)

		// Mixed 2-turn request: Turn 1 served at priority, Turn 2 downgraded to flex.
		require.NoError(t, svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
			Result: &OpenAIForwardResult{
				RequestID:                   "r_mixed_tiers",
				Model:                       "gpt-5.4",
				BillingModel:                "gpt-5.4",
				UpstreamModel:               "gpt-5.4",
				ServiceTier:                 &tierPriority,
				UpstreamResponseServiceTier: "flex",
				Usage:                       OpenAIUsage{InputTokens: 2000, OutputTokens: 1000},
				TurnUsages: []OpenAIUsage{
					{InputTokens: 1000, OutputTokens: 500, RequestedServiceTier: "priority", ObservedServiceTier: "priority"},
					{InputTokens: 1000, OutputTokens: 500, RequestedServiceTier: "priority", ObservedServiceTier: "flex"},
				},
			},
			APIKey:  apiKey,
			User:    user,
			Account: account,
		}))
		mixedLog := usageRepo.lastLog
		require.InDelta(t, prioCost+flexCost, mixedLog.TotalCost, 1e-9)
		require.NotNil(t, mixedLog.AccountStatsCost)
		require.InDelta(t, prioStats+flexStats, *mixedLog.AccountStatsCost, 1e-9)

		// Reference single-turn standard cost:
		require.NoError(t, svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
			Result:  &OpenAIForwardResult{RequestID: "r_std", Model: "gpt-5.4", BillingModel: "gpt-5.4", UpstreamModel: "gpt-5.4", Usage: OpenAIUsage{InputTokens: 1000, OutputTokens: 500}},
			APIKey:  apiKey,
			User:    user,
			Account: account,
		}))
		stdCost := usageRepo.lastLog.TotalCost
		require.Less(t, stdCost, prioCost)

		// Turn 1 priority + Turn 2 standard (empty Requested/Observed with HasTurnServiceTier=true)
		// must NOT inherit result.ServiceTier ("priority") on Turn 2.
		require.NoError(t, svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
			Result: &OpenAIForwardResult{
				RequestID:     "r_prio_then_std",
				Model:         "gpt-5.4",
				BillingModel:  "gpt-5.4",
				UpstreamModel: "gpt-5.4",
				ServiceTier:   &tierPriority,
				Usage:         OpenAIUsage{InputTokens: 2000, OutputTokens: 1000},
				TurnUsages: []OpenAIUsage{
					{InputTokens: 1000, OutputTokens: 500, RequestedServiceTier: "priority", ObservedServiceTier: "priority", HasTurnServiceTier: true},
					{InputTokens: 1000, OutputTokens: 500, HasTurnServiceTier: true},
				},
			},
			APIKey:  apiKey,
			User:    user,
			Account: account,
		}))
		require.InDelta(t, prioCost+stdCost, usageRepo.lastLog.TotalCost, 1e-9)
	})
}

func testHostedVideoRequestJSON(model, fileID string) []byte {
	return []byte(`{
		"model": "` + model + `",
		"tools": [{"type": "video_read", "execution": "server"}],
		"input": [{"type": "message", "role": "user", "content": [
			{"type": "input_text", "text": "inspect"},
			{"type": "input_video_reference", "execution": "server", "file_id": "` + fileID + `"}
		]}]
	}`)
}

func newOAuthVideoAccount(id int64, extra map[string]any) *Account {
	return &Account{
		ID:          id,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Extra:       extra,
		Credentials: map[string]any{
			"access_token":       "tok",
			"chatgpt_account_id": "acct_video",
		},
	}
}

func TestCodexVideoReadBridgeRound3Regressions(t *testing.T) {
	t.Run("multi-turn and frame budget inflight estimate exceeds single-turn estimate", func(t *testing.T) {
		usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
		userRepo := &openAIRecordUsageUserRepoStub{}
		subRepo := &openAIRecordUsageSubRepoStub{}
		svc := newOpenAIRecordUsageServiceForTest(usageRepo, userRepo, subRepo, nil)
		swapInOpenAILadderCatalog(t, svc)
		svc.cfg.Billing.InflightReservation.Enabled = true
		svc.cfg.Billing.InflightReservation.DefaultMaxTokens = 8192
		svc.cfg.Billing.InflightReservation.MaxInputTokens = 200000
		svc.cfg.Billing.InflightReservation.MaxOutputTokens = 128000

		gid := int64(710)
		apiKey := &APIKey{
			ID:      1,
			GroupID: &gid,
			Group:   &Group{ID: gid, Platform: PlatformOpenAI, RateMultiplier: 1.0},
			User:    &User{ID: 2, Balance: 50},
		}

		singleEst, ok := svc.EstimateInflightReservation(context.Background(), apiKey, InflightEstimateRequest{
			Model:     "gpt-5.4",
			BodyBytes: 1024,
			Kind:      InflightEstimateToken,
		})
		require.True(t, ok)

		videoEst, ok := svc.EstimateInflightReservation(context.Background(), apiKey, InflightEstimateRequest{
			Model:              "gpt-5.4",
			BodyBytes:          1024,
			Kind:               InflightEstimateToken,
			Turns:              openaivideo.MaxInferenceTurns,
			ExtraTurnBodyBytes: openaivideo.DefaultMaxTurnFrameBytes,
		})
		require.True(t, ok)
		require.Greater(t, videoEst, singleEst*5, "multi-turn + frame budget reservation must account for 5 turns and extracted frames")

		// Uncapped MaxInputTokens==0 / MaxOutputTokens==0 must neither inflate 16 MiB base64 into 16.86M tokens
		// nor overflow signed int when a huge MaxTokens value is supplied.
		svc.cfg.Billing.InflightReservation.MaxInputTokens = 0
		svc.cfg.Billing.InflightReservation.MaxOutputTokens = 0
		uncappedEst, ok := svc.EstimateInflightReservation(context.Background(), apiKey, InflightEstimateRequest{
			Model:              "gpt-5.4",
			BodyBytes:          1024,
			Kind:               InflightEstimateToken,
			Turns:              openaivideo.MaxInferenceTurns,
			ExtraTurnBodyBytes: openaivideo.DefaultMaxTurnFrameBytes,
		})
		require.True(t, ok)
		require.InDelta(t, videoEst, uncappedEst, 1e-9, "MaxInputTokens==0 must cap synthesized follow-up frame turns to default multi-turn input cap")

		overflowEst, ok := svc.EstimateInflightReservation(context.Background(), apiKey, InflightEstimateRequest{
			Model:              "gpt-5.4",
			BodyBytes:          1024,
			MaxTokens:          1 << 61,
			Kind:               InflightEstimateToken,
			Turns:              openaivideo.MaxInferenceTurns,
			ExtraTurnBodyBytes: openaivideo.DefaultMaxTurnFrameBytes,
		})
		require.True(t, ok)
		require.Greater(t, overflowEst, uncappedEst, "huge MaxTokens must saturate rather than overflowing turnBody negative")
	})

	t.Run("scheduler eligibility filters unconfigured OAuth accounts before slot acquisition when global switch is off", func(t *testing.T) {
		gid := int64(720)
		accUnconfigured := *newOAuthVideoAccount(1, nil)
		accUnconfigured.Priority = 1
		accUnconfigured.GroupIDs = []int64{gid}

		accDisabled := *newOAuthVideoAccount(2, nil)
		accDisabled.Priority = 2
		accDisabled.GroupIDs = []int64{gid}
		accDisabled.Extra = map[string]any{"codex_video_read_bridge": false}

		accOptIn := *newOAuthVideoAccount(3, nil)
		accOptIn.Priority = 3
		accOptIn.GroupIDs = []int64{gid}
		accOptIn.Extra = map[string]any{"codex_video_read_bridge": true}

		cfg := &config.Config{}
		cfg.Gateway.CodexVideoReadBridgeEnabled = false // global off
		svc := &OpenAIGatewayService{
			cfg:         cfg,
			accountRepo: &videoBridgeTestAccountRepo{accounts: []Account{accUnconfigured, accDisabled, accOptIn}},
		}
		schedCtx := svc.withOpenAIVideoSchedulingChannelContext(context.Background(), &gid)

		require.Equal(t, "video_read_bridge_disabled", openAICompatibleAccountEligibilityFailureReasonBeforeProfit(
			schedCtx, &accUnconfigured, PlatformOpenAI, "gpt-5.4", false, OpenAIEndpointCapabilityCodexVideoRead,
		))
		require.Equal(t, "capability_mismatch", openAICompatibleAccountEligibilityFailureReasonBeforeProfit(
			schedCtx, &accDisabled, PlatformOpenAI, "gpt-5.4", false, OpenAIEndpointCapabilityCodexVideoRead,
		))
		require.Equal(t, "video_read_bridge_disabled", openAICompatibleAccountEligibilityFailureReasonBeforeProfit(
			schedCtx, &accOptIn, PlatformOpenAI, "gpt-5.4", false, OpenAIEndpointCapabilityCodexVideoRead,
		))

		sched := &defaultOpenAIAccountScheduler{service: svc}
		req := OpenAIAccountScheduleRequest{
			GroupID:            &gid,
			Platform:           PlatformOpenAI,
			RequestedModel:     "gpt-5.4",
			RequiredCapability: OpenAIEndpointCapabilityCodexVideoRead,
		}
		ok1, reason1 := sched.isAccountRequestCompatibleReason(context.Background(), &accUnconfigured, req)
		require.False(t, ok1)
		require.Equal(t, "video_read_bridge_disabled", reason1)

		ok3, reason3 := sched.isAccountRequestCompatibleReason(context.Background(), &accOptIn, req)
		require.False(t, ok3)
		require.Equal(t, "video_read_bridge_disabled", reason3)
	})

	t.Run("single billable turn followed by usage-less failure prices at first turn tier", func(t *testing.T) {
		usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
		userRepo := &openAIRecordUsageUserRepoStub{}
		subRepo := &openAIRecordUsageSubRepoStub{}
		svc := newOpenAIRecordUsageServiceForTest(usageRepo, userRepo, subRepo, nil)
		swapInOpenAILadderCatalog(t, svc)

		gid := int64(740)
		chRepo := &videoBridgeTestChannelRepo{
			channels:  []Channel{{ID: 1, Status: StatusActive, GroupIDs: []int64{gid}}},
			platforms: map[int64]string{gid: PlatformOpenAI},
		}
		svc.channelService = NewChannelService(chRepo, nil, nil, nil, nil)

		apiKey := &APIKey{ID: 10, GroupID: &gid, Group: &Group{ID: gid, Platform: PlatformOpenAI, RateMultiplier: 1.0}}
		user := &User{ID: 20}
		account := &Account{ID: 30, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}

		tierPriority := "priority"
		tierFlex := "flex"

		// Reference single-turn priority cost:
		require.NoError(t, svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
			Result:  &OpenAIForwardResult{RequestID: "r_ref_prio", Model: "gpt-5.4", BillingModel: "gpt-5.4", UpstreamModel: "gpt-5.4", ServiceTier: &tierPriority, Usage: OpenAIUsage{InputTokens: 1000, OutputTokens: 500}},
			APIKey:  apiKey,
			User:    user,
			Account: account,
		}))
		prioCost := usageRepo.lastLog.TotalCost
		prioStats := *usageRepo.lastLog.AccountStatsCost

		// Turn 1 succeeded at priority, Turn 2 failed at flex with NO usage (so len(TurnUsages) == 1 while request-level tier says flex).
		require.NoError(t, svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
			Result: &OpenAIForwardResult{
				RequestID:                   "r_one_turn_then_flex_fail",
				Model:                       "gpt-5.4",
				BillingModel:                "gpt-5.4",
				UpstreamModel:               "gpt-5.4",
				ServiceTier:                 &tierFlex,
				UpstreamResponseServiceTier: "flex",
				Usage:                       OpenAIUsage{InputTokens: 1000, OutputTokens: 500},
				TurnUsages: []OpenAIUsage{
					{InputTokens: 1000, OutputTokens: 500, RequestedServiceTier: "priority", ObservedServiceTier: "priority", HasTurnServiceTier: true},
				},
			},
			APIKey:  apiKey,
			User:    user,
			Account: account,
		}))
		require.InDelta(t, prioCost, usageRepo.lastLog.TotalCost, 1e-9, "sole billable turn must keep its own priority tier")
		require.NotNil(t, usageRepo.lastLog.AccountStatsCost)
		require.InDelta(t, prioStats, *usageRepo.lastLog.AccountStatsCost, 1e-9)
		require.NotNil(t, usageRepo.lastLog.ServiceTier)
		require.Equal(t, "priority", *usageRepo.lastLog.ServiceTier, "usageLog.ServiceTier must reflect the sole billable turn rather than a usage-less failed turn")

		// Free Fast path with sole billable priority turn followed by usage-less flex failure:
		// TotalCost stays priority while ActualCost is capped at standard (not flex).
		require.NoError(t, svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
			Result:  &OpenAIForwardResult{RequestID: "r_ref_std", Model: "gpt-5.4", BillingModel: "gpt-5.4", UpstreamModel: "gpt-5.4", Usage: OpenAIUsage{InputTokens: 1000, OutputTokens: 500}},
			APIKey:  apiKey,
			User:    user,
			Account: account,
		}))
		stdActualCost := usageRepo.lastLog.ActualCost

		freeFastKey := &APIKey{ID: 11, GroupID: &gid, Group: &Group{ID: gid, Platform: PlatformOpenAI, RateMultiplier: 1.0, FreeOpenAIFast: true}}
		require.NoError(t, svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
			Result: &OpenAIForwardResult{
				RequestID:                   "r_freefast_one_turn_then_flex_fail",
				Model:                       "gpt-5.4",
				BillingModel:                "gpt-5.4",
				UpstreamModel:               "gpt-5.4",
				ServiceTier:                 &tierFlex,
				UpstreamResponseServiceTier: "flex",
				Usage:                       OpenAIUsage{InputTokens: 1000, OutputTokens: 500},
				TurnUsages: []OpenAIUsage{
					{InputTokens: 1000, OutputTokens: 500, RequestedServiceTier: "priority", ObservedServiceTier: "priority", HasTurnServiceTier: true},
				},
			},
			APIKey:  freeFastKey,
			User:    user,
			Account: account,
		}))
		require.InDelta(t, prioCost, usageRepo.lastLog.TotalCost, 1e-9)
		require.InDelta(t, stdActualCost, usageRepo.lastLog.ActualCost, 1e-9)
	})
}

func TestCodexVideoReadBridgeRound5Regressions(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const stagedFileID = "file-001122334455667788995501"
	videoBytes := testVideoMP4Bytes()

	t.Run("honors configured zero stream_data_interval_timeout to disable idle timeout", func(t *testing.T) {
		require.Equal(t, openaivideo.DefaultIdleReadTimeout, resolveOpenAIVideoStreamIdleTimeout(nil))
		cfgZero := &config.Config{}
		cfgZero.Gateway.StreamDataIntervalTimeout = 0
		require.Zero(t, resolveOpenAIVideoStreamIdleTimeout(cfgZero))
		cfgCustom := &config.Config{}
		cfgCustom.Gateway.StreamDataIntervalTimeout = 45
		require.Equal(t, 45*time.Second, resolveOpenAIVideoStreamIdleTimeout(cfgCustom))
	})

	t.Run("multi-turn reservation accounts for priority tier, long-context ladder, and small single-turn MaxInputTokens", func(t *testing.T) {
		usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
		userRepo := &openAIRecordUsageUserRepoStub{}
		subRepo := &openAIRecordUsageSubRepoStub{}
		svc := newOpenAIRecordUsageServiceForTest(usageRepo, userRepo, subRepo, nil)
		swapInOpenAILadderCatalog(t, svc)
		svc.cfg.Billing.InflightReservation.Enabled = true
		svc.cfg.Billing.InflightReservation.DefaultMaxTokens = 8192
		svc.cfg.Billing.InflightReservation.MaxInputTokens = 16000
		svc.cfg.Billing.InflightReservation.MaxOutputTokens = 128000

		gid := int64(755)
		apiKey := &APIKey{
			ID:      1,
			GroupID: &gid,
			Group:   &Group{ID: gid, Platform: PlatformOpenAI, RateMultiplier: 1.0},
			User:    &User{ID: 2, Balance: 100},
		}

		stdEst, ok := svc.EstimateInflightReservation(context.Background(), apiKey, InflightEstimateRequest{
			Model:              "gpt-5.4",
			BodyBytes:          1024,
			Kind:               InflightEstimateToken,
			Turns:              openaivideo.MaxInferenceTurns,
			ExtraTurnBodyBytes: openaivideo.DefaultMaxTurnFrameBytes,
		})
		require.True(t, ok)
		require.Greater(t, stdEst, 2.0, "small single-turn MaxInputTokens must not crush multi-turn 16 MiB frame budget")

		prioEst, ok := svc.EstimateInflightReservation(context.Background(), apiKey, InflightEstimateRequest{
			Model:              "gpt-5.4",
			BodyBytes:          1024,
			Kind:               InflightEstimateToken,
			Turns:              openaivideo.MaxInferenceTurns,
			ExtraTurnBodyBytes: openaivideo.DefaultMaxTurnFrameBytes,
			ServiceTier:        "priority",
		})
		require.True(t, ok)
		require.InDelta(t, stdEst*2, prioEst, 1e-6, "priority video_read reservation must include 2x priority tier pricing")

		forcedFastKey := &APIKey{
			ID:      2,
			GroupID: &gid,
			Group:   &Group{ID: gid, Platform: PlatformOpenAI, RateMultiplier: 1.0, ForceOpenAIFast: true, LongContextPricingEnabled: true},
			User:    &User{ID: 2, Balance: 100},
		}
		forcedFastEst, ok := svc.EstimateInflightReservation(context.Background(), forcedFastKey, InflightEstimateRequest{
			Model:              "gpt-5.4",
			BodyBytes:          1024,
			Kind:               InflightEstimateToken,
			Turns:              openaivideo.MaxInferenceTurns,
			ExtraTurnBodyBytes: openaivideo.DefaultMaxTurnFrameBytes,
		})
		require.True(t, ok)
		require.InDelta(t, prioEst, forcedFastEst, 1e-6, "group ForceOpenAIFast must reserve 2x priority tier")

		// Large 100k-token prompt (MaxInputTokens raised to 200k) + 200k frame budget crosses >272k long-context ladder.
		svc.cfg.Billing.InflightReservation.MaxInputTokens = 200000
		longCtxEst, ok := svc.EstimateInflightReservation(context.Background(), forcedFastKey, InflightEstimateRequest{
			Model:              "gpt-5.4",
			BodyBytes:          400000, // 100,000 base input tokens + 200,000 frame budget > 272,000
			Kind:               InflightEstimateToken,
			Turns:              openaivideo.MaxInferenceTurns,
			ExtraTurnBodyBytes: openaivideo.DefaultMaxTurnFrameBytes,
		})
		require.True(t, ok)
		require.Greater(t, longCtxEst, forcedFastEst*2, "crossing 272k tokens on follow-up turns must trigger long-context reservation ladder")
	})

	t.Run("legacy selectAccountForModelWithExclusions attaches video scheduling context and skips ineligible accounts", func(t *testing.T) {
		gid := int64(756)
		accUnconfigured := *newOAuthVideoAccount(1, nil)
		accUnconfigured.Priority = 1
		accUnconfigured.GroupIDs = []int64{gid}

		accSpark := *newOAuthVideoAccount(2, map[string]any{"codex_video_read_bridge": true})
		accSpark.Priority = 2
		accSpark.GroupIDs = []int64{gid}
		accSpark.Credentials["model_mapping"] = map[string]any{"gpt-5.4": "gpt-5.3-codex-spark"}

		accOptIn := *newOAuthVideoAccount(3, map[string]any{"codex_video_read_bridge": true})
		accOptIn.Priority = 3
		accOptIn.GroupIDs = []int64{gid}

		cfg := &config.Config{}
		cfg.Gateway.CodexVideoReadBridgeEnabled = false
		svc := &OpenAIGatewayService{
			cfg:         cfg,
			accountRepo: &videoBridgeTestAccountRepo{accounts: []Account{accUnconfigured, accSpark, accOptIn}},
		}
		selected, err := svc.selectAccountForModelWithExclusions(
			context.Background(), &gid, PlatformOpenAI, "", "gpt-5.4", nil, false, 0, OpenAIEndpointCapabilityCodexVideoRead, false,
		)
		require.Error(t, err)
		require.Nil(t, selected)
	})
	t.Run("round 6: time-pricing PricingAt reservation, 关闭状态租约隔离, coalesced opt-in cache, and zero-copy/leased SSE reader", func(t *testing.T) {
		// 1. Multi-turn estimate honors frozen PricingAt for channel time-pricing multipliers.
		gid := int64(766)
		inPrice := 2.5e-6
		outPrice := 15e-6
		chRepo := &videoBridgeTestChannelRepo{
			channels: []Channel{{
				ID:       1,
				Status:   StatusActive,
				GroupIDs: []int64{gid},
				ModelPricing: []ChannelModelPricing{{
					Platform:    PlatformOpenAI,
					Models:      []string{"gpt-5.4"},
					BillingMode: BillingModeToken,
					InputPrice:  &inPrice,
					OutputPrice: &outPrice,
					TimePricing: &ChannelTimePricing{
						Timezone: "UTC",
						Periods: []ChannelTimePricingPeriod{{
							StartTime:  "10:00",
							EndTime:    "12:00",
							Multiplier: 2.5,
						}},
					},
				}},
			}},
			platforms: map[int64]string{gid: PlatformOpenAI},
		}
		usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
		svc := newOpenAIRecordUsageServiceForTest(usageRepo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
		svc.channelService = NewChannelService(chRepo, nil, nil, nil, nil)
		svc.resolver = NewModelPricingResolver(svc.channelService, svc.billingService)
		svc.cfg.Billing.InflightReservation.Enabled = true
		svc.cfg.Billing.InflightReservation.DefaultMaxTokens = 8192

		apiKey := &APIKey{
			ID:      1,
			GroupID: &gid,
			Group:   &Group{ID: gid, Platform: PlatformOpenAI, RateMultiplier: 1.0},
			User:    &User{ID: 2, Balance: 100},
		}
		estReq := InflightEstimateRequest{
			Model:              "gpt-5.4",
			BodyBytes:          1024,
			Kind:               InflightEstimateToken,
			Turns:              openaivideo.MaxInferenceTurns,
			ExtraTurnBodyBytes: openaivideo.DefaultMaxTurnFrameBytes,
		}
		offPeakCtx := context.WithValue(context.Background(), openAIPricingAtCtxKey{}, time.Date(2026, 8, 17, 8, 0, 0, 0, time.UTC))
		peakCtx := context.WithValue(context.Background(), openAIPricingAtCtxKey{}, time.Date(2026, 8, 17, 11, 0, 0, 0, time.UTC))

		offPeakEst, ok := svc.EstimateInflightReservation(offPeakCtx, apiKey, estReq)
		require.True(t, ok)
		peakEst, ok := svc.EstimateInflightReservation(peakCtx, apiKey, estReq)
		require.True(t, ok)
		require.InDelta(t, offPeakEst*2.5, peakEst, 1e-6, "multi-turn reservation must apply channel TimePricing at frozen PricingAt")

		// Single-turn requests must also honor channel TimePricing at frozen PricingAt.
		singleReq := InflightEstimateRequest{Model: "gpt-5.4", BodyBytes: 1024, Kind: InflightEstimateToken}
		singleOff, ok := svc.EstimateInflightReservation(offPeakCtx, apiKey, singleReq)
		require.True(t, ok)
		singlePeak, ok := svc.EstimateInflightReservation(peakCtx, apiKey, singleReq)
		require.True(t, ok)
		require.InDelta(t, singleOff*2.5, singlePeak, 1e-6, "single-turn reservation must also apply channel TimePricing at frozen PricingAt")

		// 2. openAIVideoGroupOptInCache coalesces concurrent misses for the same key.
		var cache openAIVideoGroupOptInCache
		var loaderCalls atomic.Int32
		startGate := make(chan struct{})
		releaseLoader := make(chan struct{})
		var loaderEntered sync.Once
		key := openAIVideoOptInCacheKey{groupID: gid, hasGroup: true}

		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startGate
				got := cache.getOrLoad(key, func() (bool, bool) {
					loaderCalls.Add(1)
					loaderEntered.Do(func() {})
					<-releaseLoader
					return true, true
				})
				require.True(t, got)
			}()
		}
		close(startGate)
		time.Sleep(20 * time.Millisecond)
		close(releaseLoader)
		wg.Wait()
		require.Equal(t, int32(1), loaderCalls.Load(), "concurrent cache misses must share one loader execution")

		// 3. Multi-line SSE terminal event reserves join buffer against WorkingLease and O(N) newline scan completes cleanly.
		store := openaivideo.NewStore()
		lease := store.NewWorkingLease()
		defer lease.ReleaseAll()
		multiLineSSE := "event: response.completed\n" +
			"data: {\n" +
			`data: "type":"response.completed","response":{"id":"r_ml","status":"completed"}` + "\n" +
			"data: }\n\n"
		rawRead, errRead := readOpenAIVideoTurnResponseBody(strings.NewReader(multiLineSSE), true, 1<<20, lease)
		require.NoError(t, errRead)
		require.Equal(t, multiLineSSE, string(rawRead))

		// 拒绝不依赖推理端返回数据或释放回调，持有本地租约也不能启用视频，且退出后租约可干净释放。
		ctx := openaivideo.WithWorkingLease(openaivideo.WithFile(context.Background(), stagedFileID, videoBytes), lease)
		requireClosedVideoBridge(t, newOAuthVideoAccount(1, nil), ctx, testHostedVideoRequestJSON("gpt-5.4", stagedFileID))

		// 4. 纯本地 SSE 用量解析：早帧携带 cache_write_tokens / TTL / reasoning_tokens 且终态帧无 usage 时，
		// 仍须保留完整细节；流中断后已收到的部分 SSE 用量仍可提取，不依赖视频出站。
		sseSvc := &OpenAIGatewayService{}
		earlyFrameSSE := "event: response.in_progress\n" +
			`data: {"type":"response.in_progress","response":{"usage":{"input_tokens":300,"input_tokens_details":{"cached_tokens":50,"cache_write_tokens":120,"cache_write_tokens_details":{"ttl_30m_tokens":80,"ttl_12h_tokens":40}},"output_tokens":20,"output_tokens_details":{"reasoning_tokens":8},"total_tokens":320}}}` + "\n\n" +
			"event: response.completed\n" +
			`data: {"type":"response.completed","response":{"id":"resp_t1","object":"response","status":"completed","model":"gpt-5.4","output":[]}}` + "\n\n"
		mergedRaw, parsedUsage, okUsage := sseSvc.extractAuthoritativeOpenAIVideoSSEUsage(earlyFrameSSE)
		require.True(t, okUsage)
		require.Equal(t, 300, parsedUsage.InputTokens)
		require.Equal(t, 20, parsedUsage.OutputTokens)
		require.Equal(t, 50, parsedUsage.CacheReadInputTokens)
		require.Equal(t, 120, parsedUsage.CacheCreationInputTokens)
		require.Equal(t, 80, parsedUsage.CacheCreation30mInputTokens)
		require.Equal(t, 40, parsedUsage.CacheCreation12hInputTokens)
		require.Equal(t, int64(120), gjson.GetBytes(mergedRaw, "input_tokens_details.cache_write_tokens").Int())
		require.Equal(t, int64(80), gjson.GetBytes(mergedRaw, "input_tokens_details.cache_write_tokens_details.ttl_30m_tokens").Int())
		require.Equal(t, int64(8), gjson.GetBytes(mergedRaw, "output_tokens_details.reasoning_tokens").Int())

		interruptedSSE := []byte("event: response.in_progress\n" +
			`data: {"type":"response.in_progress","response":{"service_tier":"priority","usage":{"input_tokens":180,"output_tokens":22,"total_tokens":202}}}` + "\n\n")
		partialUsage, observedTier, okPartial := sseSvc.extractPartialOpenAIVideoTurnUsage(nil, interruptedSSE, false)
		require.True(t, okPartial)
		require.Equal(t, 180, partialUsage.InputTokens)
		require.Equal(t, 22, partialUsage.OutputTokens)
		require.Empty(t, observedTier, "非终态 SSE 帧不得提前锁定 observed service_tier")
	})
}
func TestCodexVideoReadBridgeExplicitNilAndAdminCacheInvalidation(t *testing.T) {
	t.Run("explicit top-level nil does not fall through to nested legacy openai override", func(t *testing.T) {
		acc := &Account{
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Extra: map[string]any{
				CodexVideoReadBridgeExtraKey: nil,
				PlatformOpenAI: map[string]any{
					CodexVideoReadBridgeExtraKey: true,
				},
			},
		}
		require.Nil(t, acc.CodexVideoReadBridgeOverride())
	})

	t.Run("adminServiceImpl invalidates OpenAIGatewayService video opt-in cache via runtimeBlocker", func(t *testing.T) {
		ctx := context.Background()
		groupID := int64(909)
		apiKey := &APIKey{
			ID:      1,
			GroupID: &groupID,
			Group:   &Group{ID: groupID, Platform: PlatformOpenAI},
		}
		repo := &videoBridgeTestAccountRepo{
			accounts: []Account{{
				ID:          1,
				Platform:    PlatformOpenAI,
				Type:        AccountTypeOAuth,
				Status:      StatusActive,
				Schedulable: true,
				GroupIDs:    []int64{groupID},
				Credentials: map[string]any{"access_token": "tok", "chatgpt_account_id": "acct_1"},
			}},
		}
		gwSvc := &OpenAIGatewayService{
			cfg:         &config.Config{},
			accountRepo: repo,
		}
		require.False(t, gwSvc.IsCodexVideoReadBridgeEnabledForAPIKey(ctx, apiKey))

		// Simulate account toggle enabled in DB while 5s negative cache entry is still fresh.
		repo.accounts[0].Extra = map[string]any{CodexVideoReadBridgeExtraKey: true}
		require.False(t, gwSvc.IsCodexVideoReadBridgeEnabledForAPIKey(ctx, apiKey), "cached negative result before invalidation")

		adminSvc := &adminServiceImpl{runtimeBlocker: gwSvc}
		adminSvc.invalidateOpenAIVideoOptInCache()

		require.False(t, gwSvc.IsCodexVideoReadBridgeEnabledForAPIKey(ctx, apiKey), "缓存失效不能改变视频关闭策略")
		require.Zero(t, repo.listCandidatesCalls)
	})
}
