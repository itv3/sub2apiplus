//go:build unit

package service

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func cleanGeminiRequestMap(t *testing.T, body string) map[string]any {
	t.Helper()
	out, err := cleanGeminiRequest([]byte(body))
	require.NoError(t, err)
	var payload map[string]any
	require.NoError(t, json.Unmarshal(out, &payload))
	return payload
}

func TestCleanGeminiRequest_ResponseJsonSchemaBecomesResponseSchema(t *testing.T) {
	payload := cleanGeminiRequestMap(t, `{
		"contents": [{"role": "user", "parts": [{"text": "hi"}]}],
		"generationConfig": {
			"responseMimeType": "application/json",
			"responseJsonSchema": {
				"$schema": "https://json-schema.org/draft/2020-12/schema",
				"type": "object",
				"additionalProperties": false,
				"properties": {
					"title": {"type": "string", "maxLength": 40},
					"mood": {"type": "string", "enum": ["vui", "buồn"]},
					"beats": {"type": "array", "minItems": 3, "items": {"type": "string"}}
				},
				"required": ["title", "mood", "beats"]
			}
		}
	}`)

	config, ok := payload["generationConfig"].(map[string]any)
	require.True(t, ok)
	require.NotContains(t, config, "responseJsonSchema")
	require.Equal(t, "application/json", config["responseMimeType"])

	schema, ok := config["responseSchema"].(map[string]any)
	require.True(t, ok)
	require.NotContains(t, schema, "$schema")
	require.NotContains(t, schema, "additionalProperties")
	require.Equal(t, "object", schema["type"])
	require.ElementsMatch(t, []any{"title", "mood", "beats"}, schema["required"])

	props, ok := schema["properties"].(map[string]any)
	require.True(t, ok)
	moodProp, ok := props["mood"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, []any{"vui", "buồn"}, moodProp["enum"])
	// Antigravity 不支持的约束迁移到 description，模型仍能看到。
	beatsProp, ok := props["beats"].(map[string]any)
	require.True(t, ok)
	require.Contains(t, beatsProp["description"], "minItems: 3")
	titleProp, ok := props["title"].(map[string]any)
	require.True(t, ok)
	require.NotContains(t, titleProp, "maxLength")
}

func TestCleanGeminiRequest_SnakeCaseResponseJsonSchema(t *testing.T) {
	payload := cleanGeminiRequestMap(t, `{"generation_config": {"response_json_schema": {"type": "object", "properties": {"a": {"type": "string"}}}}}`)
	config, ok := payload["generation_config"].(map[string]any)
	require.True(t, ok)
	require.NotContains(t, config, "response_json_schema")
	respSchema, ok := config["responseSchema"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "object", respSchema["type"])
}

func TestCleanGeminiRequest_ExistingResponseSchemaWins(t *testing.T) {
	payload := cleanGeminiRequestMap(t, `{"generationConfig": {
		"responseSchema": {"type": "STRING"},
		"responseJsonSchema": {"type": "object", "properties": {"a": {"type": "string"}}}
	}}`)
	config, ok := payload["generationConfig"].(map[string]any)
	require.True(t, ok)
	require.NotContains(t, config, "responseJsonSchema")
	require.Equal(t, map[string]any{"type": "STRING"}, config["responseSchema"])
}

func TestCleanGeminiRequest_NoSchemaLeavesBodyUntouched(t *testing.T) {
	body := `{"generationConfig": {"temperature": 0.5}}`
	out, err := cleanGeminiRequest([]byte(body))
	require.NoError(t, err)
	require.Equal(t, body, string(out))
}
