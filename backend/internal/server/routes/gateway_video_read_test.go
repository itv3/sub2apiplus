package routes

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	servermiddleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const routeVideoFrameBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGP4z8AAAAMBAQDJ/pLvAAAAAElFTkSuQmCC"

func routeTestMP4Bytes() []byte {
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
	mdat := box("mdat", bytes.Repeat([]byte{0x7E}, 256))
	return bytes.Join([][]byte{ftyp, moov, mdat}, nil)
}

type videoRouteAPIKeyRepo struct {
	service.APIKeyRepository
	mu   sync.Mutex
	keys map[string]*service.APIKey
}

func (r *videoRouteAPIKeyRepo) GetByKeyForAuth(_ context.Context, key string) (*service.APIKey, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	item, ok := r.keys[key]
	if !ok || item == nil {
		return nil, service.ErrAPIKeyNotFound
	}
	clone := *item
	if item.User != nil {
		userCopy := *item.User
		clone.User = &userCopy
	}
	if item.Group != nil {
		groupCopy := *item.Group
		clone.Group = &groupCopy
	}
	return &clone, nil
}

func (r *videoRouteAPIKeyRepo) UpdateLastUsed(context.Context, int64, time.Time) error {
	return nil
}

type videoRouteGroupRepo struct {
	service.GroupRepository
	groups map[int64]*service.Group
}

func (r *videoRouteGroupRepo) GetByID(_ context.Context, id int64) (*service.Group, error) {
	if g, ok := r.groups[id]; ok {
		return g, nil
	}
	return nil, service.ErrGroupNotFound
}

func (r *videoRouteGroupRepo) GetByIDLite(ctx context.Context, id int64) (*service.Group, error) {
	return r.GetByID(ctx, id)
}

type videoRouteRateRepo struct {
	service.UserGroupRateRepository
}

func (r *videoRouteRateRepo) GetByUserAndGroup(context.Context, int64, int64) (*float64, error) {
	return nil, nil
}

func (r *videoRouteRateRepo) GetRPMOverrideByUserAndGroup(context.Context, int64, int64) (*int, error) {
	return nil, nil
}

type videoRouteAccountRepo struct {
	service.AccountRepository
	mu                  sync.Mutex
	accounts            []service.Account
	listCandidatesCalls int
}

func (r *videoRouteAccountRepo) cloneAccounts(in []service.Account) []service.Account {
	out := make([]service.Account, 0, len(in))
	for _, acc := range in {
		cp := acc
		if acc.Credentials != nil {
			creds := make(map[string]any, len(acc.Credentials))
			for k, v := range acc.Credentials {
				creds[k] = v
			}
			cp.Credentials = creds
		}
		out = append(out, cp)
	}
	return out
}

func (r *videoRouteAccountRepo) schedulable() []service.Account {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []service.Account
	for _, acc := range r.accounts {
		if acc.IsSchedulable() {
			out = append(out, acc)
		}
	}
	return out
}

func (r *videoRouteAccountRepo) GetByID(_ context.Context, id int64) (*service.Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, acc := range r.accounts {
		if acc.ID == id {
			cp := acc
			return &cp, nil
		}
	}
	return nil, nil
}

func (r *videoRouteAccountRepo) GetByIDs(_ context.Context, ids []int64) ([]*service.Account, error) {
	out := make([]*service.Account, 0, len(ids))
	for _, id := range ids {
		if acc, _ := r.GetByID(context.Background(), id); acc != nil {
			out = append(out, acc)
		}
	}
	return out, nil
}

func (r *videoRouteAccountRepo) ListSchedulable(context.Context) ([]service.Account, error) {
	return r.cloneAccounts(r.schedulable()), nil
}

func (r *videoRouteAccountRepo) ListSchedulableByGroupID(_ context.Context, groupID int64) ([]service.Account, error) {
	var out []service.Account
	for _, acc := range r.schedulable() {
		for _, gid := range acc.GroupIDs {
			if gid == groupID {
				out = append(out, acc)
				break
			}
		}
	}
	return r.cloneAccounts(out), nil
}

func (r *videoRouteAccountRepo) ListSchedulableByPlatform(_ context.Context, platform string) ([]service.Account, error) {
	var out []service.Account
	for _, acc := range r.schedulable() {
		if acc.Platform == platform {
			out = append(out, acc)
		}
	}
	return r.cloneAccounts(out), nil
}

func (r *videoRouteAccountRepo) ListSchedulableByGroupIDAndPlatform(_ context.Context, groupID int64, platform string) ([]service.Account, error) {
	var out []service.Account
	for _, acc := range r.schedulable() {
		if acc.Platform != platform {
			continue
		}
		for _, gid := range acc.GroupIDs {
			if gid == groupID {
				out = append(out, acc)
				break
			}
		}
	}
	return r.cloneAccounts(out), nil
}

func (r *videoRouteAccountRepo) ListSchedulableUngroupedByPlatform(ctx context.Context, platform string) ([]service.Account, error) {
	return r.ListSchedulableByPlatform(ctx, platform)
}

func (r *videoRouteAccountRepo) ListSchedulableByPlatforms(_ context.Context, platforms []string) ([]service.Account, error) {
	var out []service.Account
	for _, acc := range r.schedulable() {
		for _, p := range platforms {
			if acc.Platform == p {
				out = append(out, acc)
				break
			}
		}
	}
	return r.cloneAccounts(out), nil
}

func (r *videoRouteAccountRepo) ListSchedulableByGroupIDAndPlatforms(_ context.Context, groupID int64, platforms []string) ([]service.Account, error) {
	var out []service.Account
	for _, acc := range r.schedulable() {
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
		for _, gid := range acc.GroupIDs {
			if gid == groupID {
				out = append(out, acc)
				break
			}
		}
	}
	return r.cloneAccounts(out), nil
}

func (r *videoRouteAccountRepo) ListSchedulableUngroupedByPlatforms(ctx context.Context, platforms []string) ([]service.Account, error) {
	return r.ListSchedulableByPlatforms(ctx, platforms)
}

func (r *videoRouteAccountRepo) ListModelAvailabilityCandidates(_ context.Context, groupID *int64, platforms []string, includeGrouped bool) ([]service.Account, error) {
	r.mu.Lock()
	r.listCandidatesCalls++
	snapshot := r.cloneAccounts(r.accounts)
	r.mu.Unlock()
	var out []service.Account
	for _, acc := range snapshot {
		if acc.Status != service.StatusActive || !acc.Schedulable {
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
		if groupID == nil && !includeGrouped && len(acc.GroupIDs) > 0 {
			continue
		}
		if groupID != nil {
			inGroup := false
			for _, gid := range acc.GroupIDs {
				if gid == *groupID {
					inGroup = true
					break
				}
			}
			if !inGroup {
				continue
			}
		}
		out = append(out, acc)
	}
	return r.cloneAccounts(out), nil
}

func (r *videoRouteAccountRepo) SetError(context.Context, int64, string) error { return nil }
func (r *videoRouteAccountRepo) SetRateLimited(context.Context, int64, time.Time) error {
	return nil
}
func (r *videoRouteAccountRepo) SetOverloaded(context.Context, int64, time.Time) error {
	return nil
}
func (r *videoRouteAccountRepo) SetTempUnschedulable(context.Context, int64, time.Time, string) error {
	return nil
}

type videoRouteConcurrencyCache struct {
	service.ConcurrencyCache
	mu         sync.Mutex
	userSlots  map[int64]map[string]struct{}
	onUserWait func(userID int64)
}

func (c *videoRouteConcurrencyCache) AcquireUserSlot(_ context.Context, userID int64, maxConcurrency int, requestID string) (bool, error) {
	if maxConcurrency <= 0 {
		return true, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.userSlots == nil {
		c.userSlots = make(map[int64]map[string]struct{})
	}
	slots := c.userSlots[userID]
	if len(slots) >= maxConcurrency {
		return false, nil
	}
	if slots == nil {
		slots = make(map[string]struct{})
		c.userSlots[userID] = slots
	}
	slots[requestID] = struct{}{}
	return true, nil
}
func (c *videoRouteConcurrencyCache) ReleaseUserSlot(_ context.Context, userID int64, requestID string) error {
	c.mu.Lock()
	if slots := c.userSlots[userID]; slots != nil {
		delete(slots, requestID)
	}
	c.mu.Unlock()
	return nil
}
func (c *videoRouteConcurrencyCache) IncrementWaitCount(_ context.Context, userID int64, _ int) (bool, error) {
	c.mu.Lock()
	fn := c.onUserWait
	c.mu.Unlock()
	if fn != nil {
		fn(userID)
	}
	return true, nil
}
func (c *videoRouteConcurrencyCache) DecrementWaitCount(context.Context, int64) error {
	return nil
}
func (c *videoRouteConcurrencyCache) AcquireAccountSlot(context.Context, int64, int, string) (bool, error) {
	return true, nil
}
func (c *videoRouteConcurrencyCache) ReleaseAccountSlot(context.Context, int64, string) error {
	return nil
}
func (c *videoRouteConcurrencyCache) GetAccountConcurrency(context.Context, int64) (int, error) {
	return 0, nil
}
func (c *videoRouteConcurrencyCache) GetAccountConcurrencyBatch(_ context.Context, ids []int64) (map[int64]int, error) {
	out := make(map[int64]int, len(ids))
	for _, id := range ids {
		out[id] = 0
	}
	return out, nil
}
func (c *videoRouteConcurrencyCache) IncrementAccountWaitCount(context.Context, int64, int) (bool, error) {
	return true, nil
}
func (c *videoRouteConcurrencyCache) DecrementAccountWaitCount(context.Context, int64) error {
	return nil
}
func (c *videoRouteConcurrencyCache) GetAccountWaitingCount(context.Context, int64) (int, error) {
	return 0, nil
}

type videoRouteBillingCache struct {
	service.BillingCache
	mu           sync.Mutex
	balance      float64
	hasBalance   bool
	inflight     map[int64]map[string]float64
	lastReserved float64
}

func (c *videoRouteBillingCache) GetUserBalance(context.Context, int64) (float64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hasBalance {
		return c.balance, nil
	}
	return 50.0, nil
}

func (c *videoRouteBillingCache) ReserveInflightBalance(_ context.Context, userID int64, requestID string, amount, balance float64, _ time.Duration) (bool, float64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inflight == nil {
		c.inflight = make(map[int64]map[string]float64)
	}
	userMap := c.inflight[userID]
	var sum float64
	for _, v := range userMap {
		sum += v
	}
	if sum > 0 && balance-sum < amount {
		return false, sum, nil
	}
	if userMap == nil {
		userMap = make(map[string]float64)
		c.inflight[userID] = userMap
	}
	userMap[requestID] = amount
	c.lastReserved = amount
	return true, sum, nil
}

func (c *videoRouteBillingCache) ReleaseInflightBalance(_ context.Context, userID int64, requestID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if userMap := c.inflight[userID]; userMap != nil {
		delete(userMap, requestID)
	}
	return nil
}
func (c *videoRouteBillingCache) InvalidateUserBalance(context.Context, int64) error {
	return nil
}
func (c *videoRouteBillingCache) GetUserPlatformQuotaCache(context.Context, int64, string) (*service.UserPlatformQuotaCacheEntry, bool, error) {
	return nil, false, nil
}
func (c *videoRouteBillingCache) SetUserPlatformQuotaCache(context.Context, int64, string, *service.UserPlatformQuotaCacheEntry, time.Duration) error {
	return nil
}
func (c *videoRouteBillingCache) IncrUserPlatformQuotaUsageCache(context.Context, int64, string, float64, time.Duration, bool) error {
	return nil
}

type videoRouteQuotaRepo struct {
	service.UserPlatformQuotaRepository
}

func (r *videoRouteQuotaRepo) GetByUserPlatform(context.Context, int64, string) (*service.UserPlatformQuotaRecord, error) {
	return nil, nil
}

type videoRouteUserRepo struct {
	service.UserRepository
}

func (r *videoRouteUserRepo) DeductBalance(context.Context, int64, float64) error { return nil }

type videoRouteStickyCache struct {
	service.GatewayCache
}

func (c *videoRouteStickyCache) GetSessionAccountID(context.Context, int64, string) (int64, error) {
	return 0, service.ErrStickySessionNotFound
}
func (c *videoRouteStickyCache) SetSessionAccountID(context.Context, int64, string, int64, time.Duration) error {
	return nil
}
func (c *videoRouteStickyCache) RefreshSessionTTL(context.Context, int64, string, time.Duration) error {
	return nil
}
func (c *videoRouteStickyCache) DeleteSessionAccountID(context.Context, int64, string) error {
	return nil
}
func (c *videoRouteStickyCache) SetGrokVideoPendingBilling(context.Context, string, []byte, time.Duration) error {
	return nil
}
func (c *videoRouteStickyCache) GetGrokVideoPendingBilling(context.Context, string) ([]byte, error) {
	return nil, nil
}
func (c *videoRouteStickyCache) ClaimGrokVideoBilled(context.Context, string, time.Duration) (bool, error) {
	return true, nil
}
func (c *videoRouteStickyCache) ReleaseGrokVideoBilled(context.Context, string) error {
	return nil
}
func (c *videoRouteStickyCache) SetReasoningContent(context.Context, string, string, time.Duration) error {
	return nil
}
func (c *videoRouteStickyCache) GetReasoningContent(context.Context, string) (string, error) {
	return "", nil
}

type videoRouteCapturedCall struct {
	accountID int64
	method    string
	url       string
	body      []byte
}

type videoRouteUpstream struct {
	mu          sync.Mutex
	calls       []videoRouteCapturedCall
	codexTurns  map[int64]int
	customReply func(accountID int64, req *http.Request, body []byte) *http.Response
}

func (u *videoRouteUpstream) Do(req *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
	}
	u.mu.Lock()
	if u.codexTurns == nil {
		u.codexTurns = make(map[int64]int)
	}
	u.calls = append(u.calls, videoRouteCapturedCall{
		accountID: accountID,
		method:    req.Method,
		url:       req.URL.String(),
		body:      body,
	})
	custom := u.customReply
	u.mu.Unlock()

	if custom != nil {
		if resp := custom(accountID, req, body); resp != nil {
			return resp, nil
		}
	}
	return u.defaultVideoOrResponsesReply(accountID, req, body), nil
}

func (u *videoRouteUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, accountConcurrency)
}

func (u *videoRouteUpstream) snapshot() []videoRouteCapturedCall {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([]videoRouteCapturedCall, len(u.calls))
	copy(out, u.calls)
	return out
}

// 已知模型的目录刷新是异步的；只允许同一账号的一次目录读取和恰好一次正文转发。
func requireSinglePlainResponsesCall(t *testing.T, calls []videoRouteCapturedCall, id int64) {
	t.Helper()
	responses, catalogs := 0, 0
	for _, call := range calls {
		require.Equal(t, id, call.accountID)
		switch {
		case call.method == http.MethodPost && call.url == "https://chatgpt.com/backend-api/codex/responses":
			responses++
		case call.method == http.MethodGet && call.url == "https://chatgpt.com/backend-api/codex/models?client_version="+service.CodexCanonicalClientVersion():
			catalogs++
			require.Empty(t, call.body)
		default:
			t.Fatalf("普通请求出现额外出站：%s %s", call.method, call.url)
		}
	}
	require.Equal(t, 1, responses)
	require.LessOrEqual(t, catalogs, 1)
}

func (u *videoRouteUpstream) defaultVideoOrResponsesReply(accountID int64, req *http.Request, body []byte) *http.Response {
	remoteFileID := fmt.Sprintf("file_remote_%d", accountID)
	switch {
	case req.Method == http.MethodGet && req.URL.Host == "chatgpt.com" && req.URL.Path == "/backend-api/codex/models":
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"models":[{"slug":"gpt-5.4","display_name":"GPT-5.4"}]}`))}
	case req.Method == http.MethodPost && req.URL.String() == "https://chatgpt.com/backend-api/files":
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(
				`{"status":"success","file_id":"` + remoteFileID + `","upload_url":"https://upload.blob.core.windows.net/videos/clip.mp4?sig=ok"}`,
			)),
		}
	case req.Method == http.MethodPut && req.URL.Host == "upload.blob.core.windows.net":
		return &http.Response{
			StatusCode: http.StatusCreated,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader("")),
		}
	case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/uploaded"):
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"status":"success","download_url":"https://files.oaiusercontent.com/clip.mp4"}`)),
		}
	case req.URL.String() == "https://chatgpt.com/backend-api/ps/mcp":
		if req.Method == http.MethodDelete {
			return &http.Response{
				StatusCode: http.StatusNoContent,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("")),
			}
		}
		switch gjson.GetBytes(body, "method").String() {
		case "initialize":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header: http.Header{
					"Content-Type":   []string{"application/json"},
					"Mcp-Session-Id": []string{"sess-route"},
				},
				Body: io.NopCloser(strings.NewReader(`{"jsonrpc":"2.0","id":0,"result":{"protocolVersion":"2025-06-18"}}`)),
			}
		case "notifications/initialized":
			return &http.Response{
				StatusCode: http.StatusAccepted,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("")),
			}
		default:
			raw, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"result": map[string]any{
					"isError": false,
					"content": []map[string]any{
						{"type": "text", "text": "Frame at 0.00s:"},
						{"type": "image", "mimeType": "image/png", "data": routeVideoFrameBase64},
					},
				},
			})
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewReader(raw)),
			}
		}
	case req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/codex/responses"):
		// Check whether this is a video_read turn (contains function tool named video_read and input_file or function_call_output).
		hasVideoTool := false
		for _, tool := range gjson.GetBytes(body, "tools").Array() {
			if tool.Get("name").String() == "video_read" {
				hasVideoTool = true
				break
			}
		}
		isHostedVideo := hasVideoTool && strings.Contains(string(body), "Verify frames.")
		if isHostedVideo {
			u.mu.Lock()
			u.codexTurns[accountID]++
			u.mu.Unlock()
			if !bytes.Contains(body, []byte("function_call_output")) {
				sse := "event: response.completed\n" +
					`data: {"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","model":"gpt-5.4","output":[{"id":"fc_1","type":"function_call","call_id":"call_1","name":"video_read","arguments":"{\"start\":0,\"end\":1,\"fps\":1}"}],"usage":{"input_tokens":50,"output_tokens":10,"total_tokens":60}}}` + "\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}
			}
			sse := "event: response.completed\n" +
				`data: {"type":"response.completed","response":{"id":"resp_2","object":"response","status":"completed","model":"gpt-5.4","output":[{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Video verified on account ` + fmt.Sprintf("%d", accountID) + `"}]}],"usage":{"input_tokens":80,"output_tokens":15,"total_tokens":95}}}` + "\n\n"
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sse)),
			}
		}
		// Ordinary non-video Codex Responses call.
		sse := "event: response.completed\n" +
			`data: {"type":"response.completed","response":{"id":"resp_plain","object":"response","status":"completed","model":"gpt-5.4","output":[{"id":"msg_plain","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"plain response"}]}],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}` + "\n\n"
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(sse)),
		}
	default:
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"resp_api","object":"response","status":"completed","model":"gpt-5.4","output":[{"id":"msg_api","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"apikey response"}]}],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}`)),
		}
	}
}

type videoRouteHarness struct {
	router         *gin.Engine
	upstream       *videoRouteUpstream
	apiKeyRepo     *videoRouteAPIKeyRepo
	accountRepo    *videoRouteAccountRepo
	billingRaw     *videoRouteBillingCache
	concurrencyRaw *videoRouteConcurrencyCache
	openAIGateway  *service.OpenAIGatewayService
	cfg            *config.Config
}

type videoRouteOptions struct {
	moderationSvc *service.ContentModerationService
	channelSvc    *service.ChannelService
}

func newVideoRouteHarness(t *testing.T, bridgeEnabled bool, groupPlatform string, accounts []service.Account, opts ...videoRouteOptions) *videoRouteHarness {
	t.Helper()
	gin.SetMode(gin.TestMode)

	const groupID = int64(7100)
	group := &service.Group{
		ID:               groupID,
		Name:             "video-test-group",
		Platform:         groupPlatform,
		Status:           service.StatusActive,
		Hydrated:         true,
		SubscriptionType: service.SubscriptionTypeStandard,
		RateMultiplier:   1,
	}

	gid := group.ID
	aliceKey := &service.APIKey{
		ID:      801,
		UserID:  901,
		Key:     "sk-video-alice",
		Status:  service.StatusActive,
		GroupID: &gid,
		Group:   group,
		User:    &service.User{ID: 901, Role: service.RoleUser, Status: service.StatusActive, Balance: 50, Concurrency: 4},
	}
	bobKey := &service.APIKey{
		ID:      802,
		UserID:  902,
		Key:     "sk-video-bob",
		Status:  service.StatusActive,
		GroupID: &gid,
		Group:   group,
		User:    &service.User{ID: 902, Role: service.RoleUser, Status: service.StatusActive, Balance: 50, Concurrency: 4},
	}

	apiKeyRepo := &videoRouteAPIKeyRepo{
		keys: map[string]*service.APIKey{
			aliceKey.Key: aliceKey,
			bobKey.Key:   bobKey,
		},
	}
	groupRepo := &videoRouteGroupRepo{
		groups: map[int64]*service.Group{groupID: group},
	}
	rateRepo := &videoRouteRateRepo{}
	accountRepo := &videoRouteAccountRepo{accounts: accounts}
	upstream := &videoRouteUpstream{}

	cfg := &config.Config{RunMode: config.RunModeStandard}
	cfg.Default.RateMultiplier = 1
	cfg.Gateway.MaxBodySize = 40 * 1024 * 1024
	cfg.Gateway.TextMaxBodySize = 10 * 1024 * 1024
	cfg.Gateway.MaxAccountSwitches = 3
	cfg.Gateway.CodexVideoReadBridgeEnabled = bridgeEnabled
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true

	apiKeyService := service.NewAPIKeyService(apiKeyRepo, nil, groupRepo, nil, rateRepo, nil, cfg)
	billingService := service.NewBillingService(cfg, nil)
	var opt videoRouteOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	pricingResolver := service.NewModelPricingResolver(opt.channelSvc, billingService)
	billingRaw := &videoRouteBillingCache{}
	billingCache := service.NewBillingCacheService(billingRaw, nil, nil, nil, nil, nil, cfg, &videoRouteQuotaRepo{})
	t.Cleanup(billingCache.Stop)
	concurrencyRaw := &videoRouteConcurrencyCache{}
	concurrencyService := service.NewConcurrencyService(concurrencyRaw)
	deferred := &service.DeferredService{}
	compositeResolver := service.NewCompositeRouteResolver(nil)

	genericGateway := service.NewGatewayService(
		accountRepo, groupRepo, nil, nil, nil, nil, rateRepo, nil, cfg, nil,
		concurrencyService, billingService, nil, billingCache, nil,
		upstream, deferred, nil, nil, nil, nil, nil, nil, opt.channelSvc, pricingResolver,
		compositeResolver, nil, nil,
	)
	runtime := newRouteFixtureEgressRuntime(t, upstream, cfg)
	openAIGateway := service.ProvideOpenAIGatewayService(
		accountRepo, nil, nil, &videoRouteUserRepo{}, nil, rateRepo, &videoRouteStickyCache{},
		cfg, nil, concurrencyService, billingService, nil, billingCache, upstream, deferred,
		nil, nil, nil, pricingResolver, opt.channelSvc, nil, nil, &videoRouteQuotaRepo{}, runtime,
	)
	t.Cleanup(openAIGateway.CloseOpenAIWSPool)

	handlers := &handler.Handlers{
		Gateway: handler.NewGatewayHandler(
			genericGateway, openAIGateway, nil, nil, nil,
			concurrencyService, billingCache, nil, apiKeyService, nil, nil, opt.moderationSvc, nil,
			cfg, nil,
		),
		OpenAIGateway: handler.NewOpenAIGatewayHandler(
			openAIGateway, concurrencyService, billingCache, apiKeyService,
			nil, nil, opt.moderationSvc, nil, cfg,
		),
		AsyncImage: handler.NewAsyncImageHandler(nil, nil),
	}

	router := gin.New()
	router.Use(handler.OpsErrorLoggerMiddleware(nil))
	RegisterGatewayRoutes(
		router,
		handlers,
		servermiddleware.NewAPIKeyAuthMiddleware(apiKeyService, nil, cfg),
		apiKeyService,
		nil,
		nil,
		nil,
		compositeResolver,
		cfg,
	)

	return &videoRouteHarness{
		router:         router,
		upstream:       upstream,
		apiKeyRepo:     apiKeyRepo,
		accountRepo:    accountRepo,
		billingRaw:     billingRaw,
		concurrencyRaw: concurrencyRaw,
		openAIGateway:  openAIGateway,
		cfg:            cfg,
	}
}

func newOAuthVideoTestAccount(id int64, priority int, modelMapping map[string]any) service.Account {
	creds := map[string]any{
		"access_token":       fmt.Sprintf("oauth-tok-%d", id),
		"chatgpt_account_id": fmt.Sprintf("acct_%d", id),
	}
	if modelMapping != nil {
		creds["model_mapping"] = modelMapping
	}
	return service.Account{
		ID:          id,
		Name:        fmt.Sprintf("oauth-%d", id),
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeOAuth,
		Status:      service.StatusActive,
		Schedulable: true,
		Concurrency: 4,
		Priority:    priority,
		Credentials: creds,
		GroupIDs:    []int64{7100},
		AccountGroups: []service.AccountGroup{
			{AccountID: id, GroupID: 7100, Priority: priority},
		},
	}
}

func buildMultipartMP4Request(t *testing.T, path, bearerKey string, data []byte) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	require.NoError(t, writer.WriteField("purpose", "user_data"))
	part, err := writer.CreateFormFile("file", "demo.mp4")
	require.NoError(t, err)
	_, err = part.Write(data)
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	req := httptest.NewRequest(http.MethodPost, path, &buf)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	if bearerKey != "" {
		req.Header.Set("Authorization", "Bearer "+bearerKey)
	}
	return req
}

func TestGatewayVideoReadDisabledByDefaultAndNoRegression(t *testing.T) {
	accounts := []service.Account{newOAuthVideoTestAccount(101, 1, nil)}
	h := newVideoRouteHarness(t, false, service.PlatformOpenAI, accounts)

	// Unauthenticated POST /v1/files returns 401.
	wUnauth := httptest.NewRecorder()
	h.router.ServeHTTP(wUnauth, buildMultipartMP4Request(t, "/v1/files", "", routeTestMP4Bytes()))
	require.Equal(t, http.StatusUnauthorized, wUnauth.Code)
	require.Equal(t, "API_KEY_REQUIRED", gjson.GetBytes(wUnauth.Body.Bytes(), "code").String())

	// Authenticated POST /v1/files returns 404 when disabled.
	wUpload := httptest.NewRecorder()
	h.router.ServeHTTP(wUpload, buildMultipartMP4Request(t, "/v1/files", "sk-video-alice", routeTestMP4Bytes()))
	require.Equal(t, http.StatusNotFound, wUpload.Code)

	// Authenticated DELETE /v1/files/:file_id returns 404 when disabled.
	wDel := httptest.NewRecorder()
	delReq := httptest.NewRequest(http.MethodDelete, "/v1/files/file-00112233445566778899aabb", nil)
	delReq.Header.Set("Authorization", "Bearer sk-video-alice")
	h.router.ServeHTTP(wDel, delReq)
	require.Equal(t, http.StatusNotFound, wDel.Code)
	require.Empty(t, h.upstream.snapshot())

	// Ordinary non-video /v1/responses traffic (even mentioning video_read in text) continues to work unaffected.
	wResp := httptest.NewRecorder()
	respReq := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{
		"model": "gpt-5.4",
		"input": [{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "hello video_read and input_video_reference in plain text"}]}]
	}`))
	respReq.Header.Set("Content-Type", "application/json")
	respReq.Header.Set("Authorization", "Bearer sk-video-alice")
	// 客户端已选择 HTTP，普通响应只经本用例注入的 HTTP 内存替身。
	respReq.Header.Set("User-Agent", service.CodexCanonicalUserAgent())
	h.router.ServeHTTP(wResp, respReq)
	require.Equal(t, http.StatusOK, wResp.Code, "%s", wResp.Body.String())
	require.Equal(t, "plain response", gjson.GetBytes(wResp.Body.Bytes(), "output.0.content.0.text").String())
	var sentResponses int
	for _, call := range h.upstream.snapshot() {
		require.NotContains(t, call.url, "/backend-api/files")
		if call.method == http.MethodPost && strings.Contains(call.url, "/codex/responses") {
			sentResponses++
		}
	}
	require.Equal(t, 1, sentResponses)
}

// 本版不能进入上传后的推理与回退阶段，检查所有入口在占用账号与发送前明确拒绝。
func requireVideoRouteClosed(t *testing.T, h *videoRouteHarness, key, model string) {
	t.Helper()
	const id = "file-00112233445566778899aabb"
	for _, req := range []*http.Request{
		buildMultipartMP4Request(t, "/v1/files", key, routeTestMP4Bytes()),
		httptest.NewRequest(http.MethodDelete, "/v1/files/"+id, nil),
	} {
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		h.router.ServeHTTP(w, req)
		require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
		require.Equal(t, "not_found_error", gjson.GetBytes(w.Body.Bytes(), "error.type").String())
		require.Equal(t, "Files API is not enabled", gjson.GetBytes(w.Body.Bytes(), "error.message").String())
	}
	for _, tools := range []string{`[{"type":"video_read","execution":"server"}]`, `[]`} {
		body := fmt.Sprintf(`{"model":%q,"tools":%s,"input":[{"role":"user","content":[{"type":"input_video_reference","execution":"server","file_id":%q}]}]}`, model, tools, id)
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		h.router.ServeHTTP(w, req)
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		require.Equal(t, "invalid_request_error", gjson.GetBytes(w.Body.Bytes(), "error.type").String())
		require.Equal(t, "server-side video_read is not available on this endpoint", gjson.GetBytes(w.Body.Bytes(), "error.message").String())
	}
	require.Empty(t, h.upstream.snapshot())
	require.Empty(t, h.concurrencyRaw.userSlots)
}

func TestGatewayVideoReadClosedForBothUsersAndMixedPool(t *testing.T) {
	// Account 100 has higher priority (1) than OAuth account 101 (priority 2),
	// 普通客户端函数仍使用优先级更高的 API Key。
	apiKeyAccount := service.Account{
		ID:          100,
		Name:        "apikey-primary",
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeAPIKey,
		Status:      service.StatusActive,
		Schedulable: true,
		Concurrency: 4,
		Priority:    1,
		Credentials: map[string]any{"api_key": "sk-upstream"},
		GroupIDs:    []int64{7100},
		AccountGroups: []service.AccountGroup{
			{AccountID: 100, GroupID: 7100, Priority: 1},
		},
	}
	oauthAccount := newOAuthVideoTestAccount(101, 2, nil)
	h := newVideoRouteHarness(t, true, service.PlatformOpenAI, []service.Account{apiKeyAccount, oauthAccount})
	requireVideoRouteClosed(t, h, "sk-video-alice", "gpt-5.4")
	requireVideoRouteClosed(t, h, "sk-video-bob", "gpt-5.4")
	// 3. Client-defined function tool named video_read is NOT hijacked by the hosted bridge.
	wClientFn := httptest.NewRecorder()
	clientFnReq := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{
		"model": "gpt-5.4",
		"tools": [{"type": "function", "name": "video_read", "parameters": {"type": "object"}}],
		"input": [{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "hello"}]}]
	}`))
	clientFnReq.Header.Set("Content-Type", "application/json")
	clientFnReq.Header.Set("Authorization", "Bearer sk-video-alice")
	h.router.ServeHTTP(wClientFn, clientFnReq)
	require.Equal(t, http.StatusOK, wClientFn.Code)
	// Selected higher-priority APIKey account 100 for ordinary request.
	require.Len(t, h.upstream.snapshot(), 1)
	require.Equal(t, int64(100), h.upstream.snapshot()[0].accountID)
}

func TestGatewayVideoReadClosedAcrossPoolsAndRelayModes(t *testing.T) {
	for _, platform := range []string{service.PlatformOpenAI, service.PlatformComposite} {
		for _, enabled := range []bool{true, false} {
			for _, mode := range []string{"普通账号", "显式开启", "仅静态账号", "多个备选"} {
				t.Run(fmt.Sprintf("%s/全局%t/%s", platform, enabled, mode), func(t *testing.T) {
					first := newOAuthVideoTestAccount(601, 1, nil)
					if mode != "普通账号" {
						first.Extra = map[string]any{service.CodexVideoReadBridgeExtraKey: true}
					}
					if mode == "仅静态账号" || mode == "多个备选" {
						first.Type = service.AccountTypeAPIKey
						first.Credentials = map[string]any{"api_key": "synthetic", "base_url": "https://fixture.invalid/v1"}
					}
					accounts := []service.Account{first}
					if mode == "多个备选" {
						accounts = append(accounts, newOAuthVideoTestAccount(602, 2, nil))
					}
					h := newVideoRouteHarness(t, enabled, platform, accounts)
					requireVideoRouteClosed(t, h, "sk-video-alice", "gpt-5.4")
				})
			}
		}
	}
}

type videoRouteSettingRepo struct {
	service.SettingRepository
	values map[string]string
}

func (r *videoRouteSettingRepo) GetValue(_ context.Context, key string) (string, error) {
	if v, ok := r.values[key]; ok {
		return v, nil
	}
	return "", service.ErrSettingNotFound
}

func (r *videoRouteSettingRepo) GetMultiple(_ context.Context, keys []string) (map[string]string, error) {
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		if v, ok := r.values[k]; ok {
			out[k] = v
		}
	}
	return out, nil
}

type videoRouteModerationRepo struct {
	service.ContentModerationRepository
}

func (r *videoRouteModerationRepo) CreateLog(context.Context, *service.ContentModerationLog) error {
	return nil
}

func (r *videoRouteModerationRepo) CountFlaggedByUserSince(context.Context, int64, time.Time, bool) (int, error) {
	return 0, nil
}

func (r *videoRouteModerationRepo) CleanupExpiredLogs(context.Context, time.Time, time.Time) (*service.ContentModerationCleanupResult, error) {
	return &service.ContentModerationCleanupResult{}, nil
}

func (r *videoRouteModerationRepo) UpdateLogEmailSent(context.Context, int64, bool) error {
	return nil
}

func (r *videoRouteModerationRepo) ListModerationAccountsByIDs(context.Context, []int64) ([]service.ContentModerationExcludedAccount, error) {
	return nil, nil
}

type videoRouteChannelRepo struct {
	service.ChannelRepository
	channels  []service.Channel
	platforms map[int64]string
}

func (r *videoRouteChannelRepo) ListAll(context.Context) ([]service.Channel, error) {
	return r.channels, nil
}

func (r *videoRouteChannelRepo) GetGroupPlatforms(context.Context, []int64) (map[int64]string, error) {
	return r.platforms, nil
}

func TestGatewayVideoReadClosedDespiteSparkAndChannelAlias(t *testing.T) {
	// High-priority account 501 maps gpt-5.4 -> gpt-5.3-codex-spark (unsupported for video_read);
	// lower-priority account 502 maps gpt-5.4 -> gpt-5.4.
	accSpark := newOAuthVideoTestAccount(501, 1, map[string]any{"gpt-5.4": "gpt-5.3-codex-spark", "gpt-5.3-codex-spark": "gpt-5.3-codex-spark"})
	accVideo := newOAuthVideoTestAccount(502, 2, map[string]any{"gpt-5.4": "gpt-5.4"})

	chRepo := &videoRouteChannelRepo{
		channels: []service.Channel{{
			ID:       1,
			Name:     "video-ch",
			Status:   service.StatusActive,
			GroupIDs: []int64{7100},
			ModelMapping: map[string]map[string]string{
				service.PlatformOpenAI: {"video-public-alias": "gpt-5.4"},
			},
		}},
		platforms: map[int64]string{7100: service.PlatformOpenAI},
	}
	chSvc := service.NewChannelService(chRepo, nil, nil, nil, nil)
	h := newVideoRouteHarness(t, true, service.PlatformOpenAI, []service.Account{accSpark, accVideo}, videoRouteOptions{channelSvc: chSvc})
	requireVideoRouteClosed(t, h, "sk-video-alice", "video-public-alias")
}
func TestGatewayVideoReadClosedDespiteCompositeAccountOptIn(t *testing.T) {
	// Global bridgeEnabled is FALSE; opt-in comes solely from OpenAI OAuth account Extra.
	accOAuth := newOAuthVideoTestAccount(601, 1, map[string]any{"gpt-5.4": "gpt-5.4"})
	accOAuth.Extra = map[string]any{"codex_video_read_bridge": true}
	accClaude := service.Account{
		ID:          602,
		Name:        "claude-acc",
		Platform:    service.PlatformAnthropic,
		Type:        service.AccountTypeAPIKey,
		Status:      service.StatusActive,
		Schedulable: true,
		Concurrency: 4,
		GroupIDs:    []int64{7100},
		Credentials: map[string]any{
			"api_key":       "sk-ant",
			"model_mapping": map[string]any{"claude-sonnet-4-5": "claude-sonnet-4-5"},
		},
	}

	h := newVideoRouteHarness(t, false, service.PlatformComposite, []service.Account{accOAuth, accClaude})
	requireVideoRouteClosed(t, h, "sk-video-alice", "gpt-5.4")
}
func TestGatewayVideoReadClosedBeforeFrameModeration(t *testing.T) {
	var modImagesSeen int
	var mu sync.Mutex
	moderationServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if bytes.Contains(body, []byte("data:image/")) {
			mu.Lock()
			modImagesSeen++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"results":[{"category_scores":{"sexual":0.95}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"results":[{"category_scores":{"sexual":0.0}}]}`))
	}))
	defer moderationServer.Close()

	modCfg := &service.ContentModerationConfig{
		Enabled:      true,
		Mode:         service.ContentModerationModePreBlock,
		BaseURL:      moderationServer.URL,
		Model:        "omni-moderation-latest",
		APIKeys:      []string{"sk-mod-test"},
		SampleRate:   100,
		AllGroups:    true,
		BlockMessage: "提取视频帧命中图像审核阻断",
	}
	rawModCfg, err := json.Marshal(modCfg)
	require.NoError(t, err)
	modSvc := service.NewContentModerationService(
		&videoRouteSettingRepo{values: map[string]string{
			service.SettingKeyRiskControlEnabled:      "true",
			service.SettingKeyContentModerationConfig: string(rawModCfg),
		}},
		&videoRouteModerationRepo{},
		nil, nil, nil, nil, nil, nil,
	)
	t.Cleanup(modSvc.Stop)

	acc := newOAuthVideoTestAccount(701, 1, nil)
	h := newVideoRouteHarness(t, true, service.PlatformOpenAI, []service.Account{acc}, videoRouteOptions{moderationSvc: modSvc})
	requireVideoRouteClosed(t, h, "sk-video-alice", "gpt-5.4")
	mu.Lock()
	defer mu.Unlock()
	require.Zero(t, modImagesSeen)
}

type unreadVideoUpload struct{ reads int }

func (b *unreadVideoUpload) Read([]byte) (int, error) { b.reads++; return 0, io.ErrUnexpectedEOF }
func TestGatewayVideoReadDisabledUploadNeverWaitsForBody(t *testing.T) {
	h := newVideoRouteHarness(t, true, service.PlatformOpenAI, []service.Account{newOAuthVideoTestAccount(801, 1, nil)})
	b := &unreadVideoUpload{}
	req := httptest.NewRequest(http.MethodPost, "/v1/files", b)
	req.Header.Set("Content-Type", "multipart/form-data; boundary=test")
	req.Header.Set("Authorization", "Bearer sk-video-alice")
	w := httptest.NewRecorder()
	h.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
	require.Zero(t, b.reads)
	require.Empty(t, h.upstream.snapshot())
}
func TestGatewayVideoReadCompositeDeletePreservesCustomVoices(t *testing.T) {
	t.Run("composite DELETE /v1/custom-voices/:voice_id still resolves model platform while DELETE /v1/files/:file_id bypasses", func(t *testing.T) {
		gid := int64(7100)
		apiKey := &service.APIKey{
			ID:      801,
			UserID:  901,
			Key:     "sk-video-alice",
			Status:  service.StatusActive,
			GroupID: &gid,
			Group:   &service.Group{ID: gid, Platform: service.PlatformComposite, Status: service.StatusActive},
		}
		injectKey := func(c *gin.Context) {
			c.Set(string(servermiddleware.ContextKeyAPIKey), apiKey)
			c.Next()
		}
		mw := compositeTargetPlatformMiddleware(service.NewCompositeRouteResolver(nil))

		var resolvedVoicePlatform string
		var resolvedVoiceOK bool
		var voiceBodyAfter []byte
		r := gin.New()
		r.Use(injectKey, mw)
		r.DELETE("/v1/custom-voices/:voice_id", func(c *gin.Context) {
			resolvedVoicePlatform, resolvedVoiceOK = service.ResolvedTargetPlatformFromContext(c.Request.Context())
			voiceBodyAfter, _ = io.ReadAll(c.Request.Body)
			c.Status(http.StatusNoContent)
		})
		r.DELETE("/v1/files/:file_id", func(c *gin.Context) {
			_, resolved := service.ResolvedTargetPlatformFromContext(c.Request.Context())
			require.False(t, resolved, "staged file DELETE must bypass composite model resolution")
			c.Status(http.StatusOK)
		})

		wVoice := httptest.NewRecorder()
		reqVoice := httptest.NewRequest(http.MethodDelete, "/v1/custom-voices/voice-123", strings.NewReader(`{"model":"grok-3"}`))
		reqVoice.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(wVoice, reqVoice)
		require.Equal(t, http.StatusNoContent, wVoice.Code)
		require.True(t, resolvedVoiceOK)
		require.Equal(t, service.PlatformGrok, resolvedVoicePlatform)
		require.JSONEq(t, `{"model":"grok-3"}`, string(voiceBodyAfter))

		wFile := httptest.NewRecorder()
		r.ServeHTTP(wFile, httptest.NewRequest(http.MethodDelete, "/v1/files/file-fixture", nil))
		require.Equal(t, http.StatusOK, wFile.Code)
		h := newVideoRouteHarness(t, true, service.PlatformComposite, []service.Account{newOAuthVideoTestAccount(902, 1, nil)})
		requireVideoRouteClosed(t, h, "sk-video-alice", "gpt-5.4")
	})
}
func TestGatewayVideoReadClosedBeforePlanProbesAndAfterInvalidation(t *testing.T) {
	newPlanAccount := func(id int64, priority int, planType string) service.Account {
		acc := newOAuthVideoTestAccount(id, priority, map[string]any{"gpt-5.4": "gpt-5.4"})
		acc.Credentials["plan_type"] = planType
		acc.Extra = map[string]any{service.CodexVideoReadBridgeExtraKey: true}
		return acc
	}

	t.Run("关闭视频不得触发套餐探测或影响普通文本", func(t *testing.T) {
		accTeam := newPlanAccount(9101, 1, "self_serve_business_prolite")
		accPlus := newPlanAccount(9102, 2, "plus")
		h := newVideoRouteHarness(t, true, service.PlatformOpenAI, []service.Account{accTeam, accPlus})
		requireVideoRouteClosed(t, h, "sk-video-alice", "gpt-5.4")
		h.openAIGateway.InvalidateVideoOptInCache()
		requireVideoRouteClosed(t, h, "sk-video-alice", "gpt-5.4")
		// Ordinary non-video Responses request must still route to higher-priority Team account 9101.
		wPlain := httptest.NewRecorder()
		reqPlain := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5.4","stream":false,"input":"hello"}`))
		reqPlain.Header.Set("Content-Type", "application/json")
		reqPlain.Header.Set("Authorization", "Bearer sk-video-alice")
		reqPlain.Header.Set("User-Agent", service.CodexCanonicalUserAgent())
		h.router.ServeHTTP(wPlain, reqPlain)
		require.Equal(t, http.StatusOK, wPlain.Code, "%s", wPlain.Body.String())
		requireSinglePlainResponsesCall(t, h.upstream.snapshot(), 9101)
		require.Equal(t, "plain response", gjson.GetBytes(wPlain.Body.Bytes(), "output.0.content.0.text").String())
	})
}
