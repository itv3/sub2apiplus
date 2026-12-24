//go:build unit

package handler

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const hostedVideoReadFixture = `"tools":[{"type":"video_read","execution":"server"}],"input":[{"role":"user","content":[{"type":"input_text","text":"describe"},{"type":"input_video_reference","execution":"server","file_id":"file_fixture"}]}]`
const invalidVideoReferenceFixture = `"input":[{"role":"user","content":[{"type":"input_video_reference","execution":"server"}]}]`

func TestOpenAIResponsesHostedVideoAdmission(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fields string
		block  bool
	}{
		{"托管视频", hostedVideoReadFixture, true},
		{"不完整视频引用", invalidVideoReferenceFixture, true},
		{"普通文本", `"input":"please describe video_read"`, false},
		{"客户端同名函数", `"input":"describe","tools":[{"type":"function","name":"video_read","parameters":{"type":"object"}}]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := newAstraProCapturedUpstream(&http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(solToolsTestResponse)),
			})
			h, repo := newSolToolsFailoverHandler(t, solToolsTestAccounts(true), upstream)
			body := `{"model":"public-alias","stream":false,` + tc.fields + `}`
			c, rec := newAstraProFailoverContext(t, body)

			h.Responses(c)

			urls, _, sent := upstream.snapshot()
			if tc.block {
				require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
				require.Equal(t, videoReadUnavailableMessage, gjson.GetBytes(rec.Body.Bytes(), "error.message").String())
				require.Zero(t, repo.selectorCalls())
				require.Empty(t, urls)
				return
			}
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Equal(t, []string{"https://upstream.example/v1/responses"}, urls)
			require.Len(t, sent, 1)
			if tools := gjson.Get(body, "tools"); tools.Exists() {
				require.JSONEq(t, tools.Raw, gjson.GetBytes(sent[0], "tools").Raw)
			}
		})
	}
}

func TestOpenAIResponsesWebSocketHostedVideoAdmission(t *testing.T) {
	const normal = `{"type":"response.create","model":"gpt-5.4","input":"video_read","stream":false}`
	const hosted = `{"type":"response.create","model":"gpt-5.4","stream":false,` + hostedVideoReadFixture + `}`
	const custom = `{"type":"response.create","model":"gpt-5.4","input":"describe","stream":false,"tools":[{"type":"function","name":"video_read","parameters":{"type":"object"}}]}`
	for _, mode := range []string{service.OpenAIWSIngressModePassthrough, service.OpenAIWSIngressModeDedicated} {
		t.Run(mode, func(t *testing.T) {
			t.Run("首帧", func(t *testing.T) {
				runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
					ingressMode: mode, firstPayload: hosted, firstFrameCloseExpected: true, closeReason: videoReadUnavailableMessage,
				})
			})
			t.Run("后续帧", func(t *testing.T) {
				runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
					ingressMode: mode, firstPayload: normal, secondPayload: hosted, secondTurnCloseExpected: true, closeReason: videoReadUnavailableMessage,
				})
			})
			t.Run("同名函数", func(t *testing.T) {
				got := runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
					ingressMode: mode, firstPayload: normal, secondPayload: custom,
				})
				require.Len(t, got.upstreamPayloads, 2)
				require.Equal(t, "video_read", gjson.GetBytes(got.upstreamPayloads[1], "tools.0.name").String())
			})
		})
	}
}
