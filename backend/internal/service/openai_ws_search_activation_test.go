package service

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// 注：TestOpenAIWSIngressWebSearchActivation 依赖冻结的 openai_ws_forwarder_ingress.go Hunk 47，
// 已登记暂缓随下次 Codex 换版恢复；此处保留非冻结连接层 web_search 初始化单测。
func TestOpenAIWSConnWebSearchInitialization(t *testing.T) {
	const search = `{"type":"response.create","tools":[{"type":"web_search"}]}`
	for _, first := range []struct {
		name          string
		body          string
		wantReconnect bool
	}{
		{"empty prewarm", `{"type":"response.create","generate":false,"input":[]}`, true},
		{"hosted search", search, false},
		{"Lite hosted search", `{"type":"response.create","input":[{"type":"additional_tools","tools":[{"type":"web_search"}]}]}`, false},
		{"function lookalike", `{"type":"response.create","tools":[{"type":"function","name":"web_search"}]}`, true},
	} {
		for _, format := range []string{"map", "raw", "bytes"} {
			t.Run(first.name+"/"+format, func(t *testing.T) {
				conn := newOpenAIWSConn("test", 1, &openAIWSCaptureConn{}, nil)
				defer conn.close()
				lease := &openAIWSConnLease{conn: conn}
				require.False(t, lease.initializedWithoutWebSearch(), "an unused socket is compatible")
				var payload any
				switch format {
				case "map":
					require.NoError(t, json.Unmarshal([]byte(first.body), &payload))
				case "raw":
					payload = json.RawMessage(first.body)
				case "bytes":
					payload = []byte(first.body)
				}
				require.NoError(t, lease.WriteJSON(payload, time.Second))
				// Capability belongs to the socket, even after it is leased again.
				lease = &openAIWSConnLease{conn: conn}
				require.Equal(t, first.wantReconnect, lease.initializedWithoutWebSearch())
				require.NoError(t, lease.WriteJSON(json.RawMessage(search), time.Second))
				require.Equal(t, first.wantReconnect, lease.initializedWithoutWebSearch(), "later writes cannot change initial capability")
			})
		}
	}
}
