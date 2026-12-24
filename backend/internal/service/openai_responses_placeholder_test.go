package service

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOpenAIPlaceholderToolsPreserveOtherDeclarations(t *testing.T) {
	const preserved = `{"type":"future_tool","id":9007199254740993,"parameters":{"type":"None"}},{"name":"legacy"}`
	original := []byte(`{"tools":[` + preserved + `],"input":[{"tools":[{"type":"None"}]}]}`)
	out, changed, err := dropOpenAIPlaceholderTools(original)
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, original, out)
	dirty := []byte(`{"tools":[null,{"type":"\u004eone"},` + preserved + `],"input":[{"tools":[{"type":"None"}]}]}`)
	out, changed, err = dropOpenAIPlaceholderTools(dirty)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, original, out)
	req := map[string]any{"tools": []any{nil, map[string]any{"type": "None"}, map[string]any{"type": nil}, map[string]any{"name": "legacy"}, map[string]any{"type": "future_tool"}}}
	require.True(t, normalizeCodexTools(req))
	require.Equal(t, []any{map[string]any{"name": "legacy"}, map[string]any{"type": "future_tool"}}, req["tools"])
	require.False(t, normalizeCodexTools(req))
}

func TestOpenAIPlaceholderToolsOnly(t *testing.T) {
	raw := []byte(`{"tools":[{"type":"None"}],"parallel_tool_calls":true,"tool_choice":"none"}`)
	out, changed, err := normalizeOpenAIResponsesWebSocketCompatibilityBody(raw, structuredInputRetryTestAccount(), false)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, "[]", gjson.GetBytes(out, "tools").Raw)
	require.False(t, gjson.GetBytes(out, "parallel_tool_calls").Exists())
	require.Equal(t, "none", gjson.GetBytes(out, "tool_choice").Str)
	out, changed, err = normalizeOpenAIResponsesWebSocketCompatibilityBody(raw, &Account{Platform: PlatformGrok, Type: AccountTypeAPIKey}, false)
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, raw, out)
}

func TestOpenAIPlaceholderTools(t *testing.T) {
	const input = `{"model":"gpt-5.4","instructions":"test","input":"hello","stream":true,"tool_choice":"none","tools":[
 {"type":"None"},{"type":"function","name":"valid","parameters":{"type":"object","properties":{"type":{"type":"string","default":"None"}}}},
 {"type":null},{"type":"  "},{"type":" NULL "},{"type":"web_search"},{"type":"nOnE"}
 ]}`
	for _, account := range []*Account{structuredInputRetryTestAccount(), newCodexMaxOutputTokensTestOAuthAccount()} {
		check := func(t *testing.T, body []byte) {
			t.Helper()
			require.Equal(t, `["function","web_search"]`, gjson.GetBytes(body, "tools.#.type").Raw)
			require.Equal(t, "None", gjson.GetBytes(body, "tools.0.parameters.properties.type.default").Str)
			require.Equal(t, "none", gjson.GetBytes(body, "tool_choice").Str)
		}
		t.Run("WebSocket/"+account.Type, func(t *testing.T) {
			out, _, err := normalizeOpenAIResponsesWebSocketCompatibilityBody([]byte(input), account, false)
			require.NoError(t, err)
			check(t, out)
		})
	}
}
