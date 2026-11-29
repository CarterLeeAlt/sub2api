//go:build unit

package service

import (
	"encoding/json"
	"testing"

	testassert "github.com/Wei-Shaw/sub2api/internal/testutil/assertions"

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

	config := testassert.RequireType[map[string]any](t, payload["generationConfig"])
	require.NotContains(t, config, "responseJsonSchema")
	require.Equal(t, "application/json", config["responseMimeType"])

	schema := testassert.RequireType[map[string]any](t, config["responseSchema"])
	require.NotContains(t, schema, "$schema")
	require.NotContains(t, schema, "additionalProperties")
	require.Equal(t, "object", schema["type"])
	require.ElementsMatch(t, []any{"title", "mood", "beats"}, schema["required"])

	props := testassert.RequireType[map[string]any](t, schema["properties"])
	require.Equal(t, []any{"vui", "buồn"}, testassert.RequireType[map[string]any](t, props["mood"])["enum"])
	// Antigravity 不支持的约束迁移到 description，模型仍能看到。
	require.Contains(t, testassert.RequireType[map[string]any](t, props["beats"])["description"], "minItems: 3")
	require.NotContains(t, testassert.RequireType[map[string]any](t, props["title"]), "maxLength")
}

func TestCleanGeminiRequest_SnakeCaseResponseJsonSchema(t *testing.T) {
	payload := cleanGeminiRequestMap(t, `{"generation_config": {"response_json_schema": {"type": "object", "properties": {"a": {"type": "string"}}}}}`)
	config := testassert.RequireType[map[string]any](t, payload["generation_config"])
	require.NotContains(t, config, "response_json_schema")
	require.Equal(t, "object", testassert.RequireType[map[string]any](t, config["responseSchema"])["type"])
}

func TestCleanGeminiRequest_ExistingResponseSchemaWins(t *testing.T) {
	payload := cleanGeminiRequestMap(t, `{"generationConfig": {
		"responseSchema": {"type": "STRING"},
		"responseJsonSchema": {"type": "object", "properties": {"a": {"type": "string"}}}
	}}`)
	config := testassert.RequireType[map[string]any](t, payload["generationConfig"])
	require.NotContains(t, config, "responseJsonSchema")
	require.Equal(t, map[string]any{"type": "STRING"}, config["responseSchema"])
}

func TestCleanGeminiRequest_NoSchemaLeavesBodyUntouched(t *testing.T) {
	body := `{"generationConfig": {"temperature": 0.5}}`
	out, err := cleanGeminiRequest([]byte(body))
	require.NoError(t, err)
	require.Equal(t, body, string(out))
}
