package service

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type geminiCompatHTTPUpstreamStub struct {
	response *http.Response
	err      error
	calls    int
	lastReq  *http.Request
}

func (s *geminiCompatHTTPUpstreamStub) Do(req *http.Request, proxyURL string, accountID int64, accountConcurrency int) (*http.Response, error) {
	s.calls++
	s.lastReq = req
	if s.err != nil {
		return nil, s.err
	}
	if s.response == nil {
		return nil, fmt.Errorf("missing stub response")
	}
	resp := *s.response
	return &resp, nil
}

func (s *geminiCompatHTTPUpstreamStub) DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, profile *tlsfingerprint.Profile) (*http.Response, error) {
	return s.Do(req, proxyURL, accountID, accountConcurrency)
}

// TestConvertClaudeToolsToGeminiTools_CustomType 测试custom类型工具转换
func TestConvertClaudeToolsToGeminiTools_CustomType(t *testing.T) {
	tests := []struct {
		name        string
		tools       any
		expectedLen int
		description string
	}{
		{
			name: "Standard tools",
			tools: []any{
				map[string]any{
					"name":         "get_weather",
					"description":  "Get weather info",
					"input_schema": map[string]any{"type": "object"},
				},
			},
			expectedLen: 1,
			description: "标准工具格式应该正常转换",
		},
		{
			name: "Custom type tool (MCP format)",
			tools: []any{
				map[string]any{
					"type": "custom",
					"name": "mcp_tool",
					"custom": map[string]any{
						"description":  "MCP tool description",
						"input_schema": map[string]any{"type": "object"},
					},
				},
			},
			expectedLen: 1,
			description: "Custom类型工具应该从custom字段读取",
		},
		{
			name: "Mixed standard and custom tools",
			tools: []any{
				map[string]any{
					"name":         "standard_tool",
					"description":  "Standard",
					"input_schema": map[string]any{"type": "object"},
				},
				map[string]any{
					"type": "custom",
					"name": "custom_tool",
					"custom": map[string]any{
						"description":  "Custom",
						"input_schema": map[string]any{"type": "object"},
					},
				},
			},
			expectedLen: 1,
			description: "混合工具应该都能正确转换",
		},
		{
			name: "Custom tool without custom field",
			tools: []any{
				map[string]any{
					"type": "custom",
					"name": "invalid_custom",
					// 缺少 custom 字段
				},
			},
			expectedLen: 0, // 应该被跳过
			description: "缺少custom字段的custom工具应该被跳过",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := convertClaudeToolsToGeminiTools(tt.tools)

			if tt.expectedLen == 0 {
				if result != nil {
					t.Errorf("%s: expected nil result, got %v", tt.description, result)
				}
				return
			}

			if result == nil {
				t.Fatalf("%s: expected non-nil result", tt.description)
			}

			if len(result) != 1 {
				t.Errorf("%s: expected 1 tool declaration, got %d", tt.description, len(result))
				return
			}

			toolDecl, ok := result[0].(map[string]any)
			if !ok {
				t.Fatalf("%s: result[0] is not map[string]any", tt.description)
			}

			funcDecls, ok := toolDecl["functionDeclarations"].([]any)
			if !ok {
				t.Fatalf("%s: functionDeclarations is not []any", tt.description)
			}

			toolsArr, _ := tt.tools.([]any)
			expectedFuncCount := 0
			for _, tool := range toolsArr {
				toolMap, _ := tool.(map[string]any)
				if toolMap["name"] != "" {
					// 检查是否为有效的custom工具
					if toolMap["type"] == "custom" {
						if toolMap["custom"] != nil {
							expectedFuncCount++
						}
					} else {
						expectedFuncCount++
					}
				}
			}

			if len(funcDecls) != expectedFuncCount {
				t.Errorf("%s: expected %d function declarations, got %d",
					tt.description, expectedFuncCount, len(funcDecls))
			}
		})
	}
}

func TestCleanToolSchema_NormalizesGeminiUnsupportedSchemaFields(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"$defs": map[string]any{
			"unused": map[string]any{"type": "string"},
		},
		"definitions": map[string]any{
			"legacy": map[string]any{"type": "number"},
		},
		"properties": map[string]any{
			"path": map[string]any{
				"type": []any{"string", "null"},
			},
			"count": map[string]any{
				"type": []any{"null", "integer"},
			},
			"empty": map[string]any{
				"type": []any{"null"},
			},
		},
	}

	cleaned, ok := cleanToolSchema(schema).(map[string]any)
	require.True(t, ok)
	require.Equal(t, "OBJECT", cleaned["type"])
	require.NotContains(t, cleaned, "$defs")
	require.NotContains(t, cleaned, "definitions")

	properties, ok := cleaned["properties"].(map[string]any)
	require.True(t, ok)

	pathSchema, ok := properties["path"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "STRING", pathSchema["type"])

	countSchema, ok := properties["count"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "INTEGER", countSchema["type"])

	emptySchema, ok := properties["empty"].(map[string]any)
	require.True(t, ok)
	require.NotContains(t, emptySchema, "type")
}

func TestCleanToolSchema_ConvertsNestedIntegerExclusiveMinimum(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"counts": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type":             "integer",
					"exclusiveMinimum": float64(0),
				},
			},
			"strict": map[string]any{
				"type":             "integer",
				"exclusiveMinimum": 0,
				"minimum":          5,
			},
			"weak": map[string]any{
				"type":             "integer",
				"exclusiveMinimum": 2,
				"minimum":          1,
			},
		},
	}

	cleaned, ok := cleanToolSchema(schema).(map[string]any)
	require.True(t, ok)
	properties, ok := cleaned["properties"].(map[string]any)
	require.True(t, ok)
	counts, ok := properties["counts"].(map[string]any)
	require.True(t, ok)
	items, ok := counts["items"].(map[string]any)
	require.True(t, ok)
	require.NotContains(t, items, "exclusiveMinimum")
	require.Equal(t, float64(1), items["minimum"])

	strict, ok := properties["strict"].(map[string]any)
	require.True(t, ok)
	require.NotContains(t, strict, "exclusiveMinimum")
	require.Equal(t, 5, strict["minimum"])

	weak, ok := properties["weak"].(map[string]any)
	require.True(t, ok)
	require.NotContains(t, weak, "exclusiveMinimum")
	require.Equal(t, 3, weak["minimum"])
}

func TestCleanToolSchema_DropsAmbiguousExclusiveMinimumWithoutConversion(t *testing.T) {
	for name, schema := range map[string]map[string]any{
		"number schema": {
			"type":             "number",
			"exclusiveMinimum": 0,
		},
		"fractional integer bound": {
			"type":             "integer",
			"exclusiveMinimum": 0.5,
		},
	} {
		t.Run(name, func(t *testing.T) {
			cleaned, ok := cleanToolSchema(schema).(map[string]any)
			require.True(t, ok)
			require.NotContains(t, cleaned, "exclusiveMinimum")
			require.NotContains(t, cleaned, "minimum")
		})
	}
}

func TestCleanToolSchema_RemovesNestedDeprecatedAndNormalizesMixedScalarEnum(t *testing.T) {
	schema := map[string]any{
		"anyOf": []any{
			map[string]any{
				"type":       "string",
				"deprecated": true,
			},
			map[string]any{
				"enum": []any{"enabled", false, float64(1), nil},
			},
		},
	}

	cleaned, ok := cleanToolSchema(schema).(map[string]any)
	require.True(t, ok)
	anyOf, ok := cleaned["anyOf"].([]any)
	require.True(t, ok)
	require.Len(t, anyOf, 2)

	deprecatedSchema, ok := anyOf[0].(map[string]any)
	require.True(t, ok)
	require.NotContains(t, deprecatedSchema, "deprecated")

	enumSchema, ok := anyOf[1].(map[string]any)
	require.True(t, ok)
	require.Equal(t, []any{"enabled", "false", "1", "null"}, enumSchema["enum"])
}

func TestCleanToolSchema_DropsEnumWithNonScalarValue(t *testing.T) {
	schema := map[string]any{
		"enum": []any{"valid", map[string]any{"invalid": true}},
	}

	cleaned, ok := cleanToolSchema(schema).(map[string]any)
	require.True(t, ok)
	require.NotContains(t, cleaned, "enum")
}

func TestCleanToolSchema_PreservesSchemaKeywordNamedProperties(t *testing.T) {
	schema := map[string]any{
		"type":     "object",
		"examples": []any{"root example"},
		"properties": map[string]any{
			"const": map[string]any{
				"type":  "string",
				"const": "property const",
			},
			"enum": map[string]any{
				"type":  "string",
				"const": "property enum",
			},
			"examples": map[string]any{
				"type": "string",
			},
			"type": map[string]any{
				"type": "string",
			},
		},
	}

	cleaned, ok := cleanToolSchema(schema).(map[string]any)
	require.True(t, ok)
	require.NotContains(t, cleaned, "examples")

	properties, ok := cleaned["properties"].(map[string]any)
	require.True(t, ok)
	require.Contains(t, properties, "const")
	require.Contains(t, properties, "enum")
	require.Contains(t, properties, "examples")
	require.Contains(t, properties, "type")

	constSchema, ok := properties["const"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, []any{"property const"}, constSchema["enum"])

	enumPropertySchema, ok := properties["enum"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, []any{"property enum"}, enumPropertySchema["enum"])
}

func TestCleanToolSchema_NormalizesConstAndExamplesAtNestedSchemaNodes(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"values": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type":     "string",
					"examples": []any{"item example"},
					"anyOf": []any{
						map[string]any{"type": "string", "const": "a"},
						map[string]any{"type": "string", "examples": []any{"branch example"}},
					},
				},
			},
		},
	}

	cleaned, ok := cleanToolSchema(schema).(map[string]any)
	require.True(t, ok)
	properties, ok := cleaned["properties"].(map[string]any)
	require.True(t, ok)
	values, ok := properties["values"].(map[string]any)
	require.True(t, ok)
	items, ok := values["items"].(map[string]any)
	require.True(t, ok)
	require.NotContains(t, items, "examples")
	anyOf, ok := items["anyOf"].([]any)
	require.True(t, ok)
	require.Len(t, anyOf, 2)
	firstBranch, ok := anyOf[0].(map[string]any)
	require.True(t, ok)
	require.Equal(t, []any{"a"}, firstBranch["enum"])
	secondBranch, ok := anyOf[1].(map[string]any)
	require.True(t, ok)
	require.NotContains(t, secondBranch, "examples")
}

func TestCleanToolSchema_DropsNonVertexSchemaValuedKeywordsIntoDescription(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"additionalItems": map[string]any{
			"type":  "string",
			"const": "additional",
		},
		"unevaluatedItems": map[string]any{
			"type":  "string",
			"const": "unevaluated item",
		},
		"unevaluatedProperties": map[string]any{
			"type":  "string",
			"const": "unevaluated property",
		},
		"dependencies": map[string]any{
			"required dependency": []any{"first", "second"},
		},
	}

	cleaned, ok := cleanToolSchema(schema).(map[string]any)
	require.True(t, ok)
	for _, keyword := range []string{"additionalItems", "unevaluatedItems", "unevaluatedProperties", "dependencies"} {
		require.NotContains(t, cleaned, keyword)
	}
	require.Equal(t,
		`[Constraint: additionalItems: {"const":"additional","type":"string"}, `+
			`dependencies: {"required dependency":["first","second"]}, `+
			`unevaluatedItems: {"const":"unevaluated item","type":"string"}, `+
			`unevaluatedProperties: {"const":"unevaluated property","type":"string"}]`,
		cleaned["description"])
}

func TestCleanToolSchema_IntersectsStringConstWithEnum(t *testing.T) {
	tests := []struct {
		name       string
		constValue string
		enum       []any
		expected   []any
	}{
		{name: "matching", constValue: "browser", enum: []any{"browser", "shell"}, expected: []any{"browser"}},
		{name: "contradictory", constValue: "browser", enum: []any{"shell"}, expected: []any{}},
		{name: "numeric string collision", constValue: "7", enum: []any{float64(7)}, expected: []any{}},
		{name: "empty string", constValue: "", enum: []any{"", "shell"}, expected: []any{""}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			schema := map[string]any{
				"type":  "string",
				"const": test.constValue,
				"enum":  test.enum,
			}

			cleaned, ok := cleanToolSchema(schema).(map[string]any)
			require.True(t, ok)
			require.NotContains(t, cleaned, "const")
			require.Equal(t, test.expected, cleaned["enum"])
		})
	}

	cleaned, ok := cleanToolSchema(map[string]any{"const": "browser"}).(map[string]any)
	require.True(t, ok)
	require.Equal(t, "STRING", cleaned["type"])
	require.Equal(t, []any{"browser"}, cleaned["enum"])
}

func TestCleanToolSchema_DropsNonStringConstWithoutInferringType(t *testing.T) {
	for _, constValue := range []any{true, float64(7), map[string]any{"value": "x"}} {
		cleaned, ok := cleanToolSchema(map[string]any{"const": constValue}).(map[string]any)
		require.True(t, ok)
		require.NotContains(t, cleaned, "const")
		require.NotContains(t, cleaned, "type")
		require.NotContains(t, cleaned, "enum")
	}
}

func TestCleanToolSchema_DropsNonStringConstAndRetainsExistingTypeAndEnum(t *testing.T) {
	schema := map[string]any{
		"type":  "integer",
		"const": float64(7),
		"enum":  []any{float64(8)},
	}

	cleaned, ok := cleanToolSchema(schema).(map[string]any)
	require.True(t, ok)
	require.NotContains(t, cleaned, "const")
	require.Equal(t, "INTEGER", cleaned["type"])
	require.Equal(t, []any{"8"}, cleaned["enum"])
}

func TestCleanToolSchema_MapsNestedOneOfToAnyOf(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"value": map[string]any{
				"oneOf": []any{
					map[string]any{"const": "a"},
					map[string]any{"type": "string", "const": "b"},
				},
			},
		},
	}

	cleaned, ok := cleanToolSchema(schema).(map[string]any)
	require.True(t, ok)
	properties, ok := cleaned["properties"].(map[string]any)
	require.True(t, ok)
	valueSchema, ok := properties["value"].(map[string]any)
	require.True(t, ok)
	require.NotContains(t, valueSchema, "oneOf")
	anyOf, ok := valueSchema["anyOf"].([]any)
	require.True(t, ok)
	require.Len(t, anyOf, 2)
	firstBranch, ok := anyOf[0].(map[string]any)
	require.True(t, ok)
	secondBranch, ok := anyOf[1].(map[string]any)
	require.True(t, ok)
	require.Equal(t, []any{"a"}, firstBranch["enum"])
	require.Equal(t, []any{"b"}, secondBranch["enum"])
}

func TestConvertClaudeToolsToGeminiTools_PreservesWebSearchAlongsideFunctions(t *testing.T) {
	tools := []any{
		map[string]any{
			"name":         "get_weather",
			"description":  "Get weather info",
			"input_schema": map[string]any{"type": "object"},
		},
		map[string]any{
			"type": "web_search_20250305",
			"name": "web_search",
		},
	}

	result := convertClaudeToolsToGeminiTools(tools)
	require.Len(t, result, 2)

	functionDecl, ok := result[0].(map[string]any)
	require.True(t, ok)
	funcDecls, ok := functionDecl["functionDeclarations"].([]any)
	require.True(t, ok)
	require.Len(t, funcDecls, 1)

	searchDecl, ok := result[1].(map[string]any)
	require.True(t, ok)
	googleSearch, ok := searchDecl["googleSearch"].(map[string]any)
	require.True(t, ok)
	require.Empty(t, googleSearch)
}

func TestConvertClaudeMessagesToGeminiGenerateContent_AddsThoughtSignatureForToolUse(t *testing.T) {
	claudeReq := map[string]any{
		"model":      "claude-haiku-4-5-20251001",
		"max_tokens": 10,
		"messages": []any{
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "text", "text": "hi"},
				},
			},
			map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "text", "text": "ok"},
					map[string]any{
						"type":  "tool_use",
						"id":    "toolu_123",
						"name":  "default_api:write_file",
						"input": map[string]any{"path": "a.txt", "content": "x"},
						// no signature on purpose
					},
				},
			},
		},
		"tools": []any{
			map[string]any{
				"name":        "default_api:write_file",
				"description": "write file",
				"input_schema": map[string]any{
					"type":       "object",
					"properties": map[string]any{"path": map[string]any{"type": "string"}},
				},
			},
		},
	}
	b, _ := json.Marshal(claudeReq)

	out, err := convertClaudeMessagesToGeminiGenerateContent(b, "gemini-2.5-flash")
	if err != nil {
		t.Fatalf("convert failed: %v", err)
	}
	s := string(out)
	if !strings.Contains(s, "\"functionCall\"") {
		t.Fatalf("expected functionCall in output, got: %s", s)
	}
	if !strings.Contains(s, "\"thoughtSignature\":\""+geminiDummyThoughtSignature+"\"") {
		t.Fatalf("expected injected thoughtSignature %q, got: %s", geminiDummyThoughtSignature, s)
	}
}

func TestConvertClaudeMessagesToGeminiGenerateContent_ExtractsToolResultImages(t *testing.T) {
	claudeReq := map[string]any{
		"messages": []any{
			map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{
						"type": "tool_use",
						"id":   "toolu_123",
						"name": "inspect",
						"input": map[string]any{
							"path": "image.png",
						},
					},
				},
			},
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{
						"type":        "tool_result",
						"tool_use_id": "toolu_123",
						"content": []any{
							map[string]any{"type": "text", "text": "found it"},
							map[string]any{
								"type": "image",
								"source": map[string]any{
									"type":       "base64",
									"media_type": "image/png",
									"data":       "aGVsbG8=",
								},
							},
						},
					},
					map[string]any{
						"type":        "tool_result",
						"tool_use_id": "toolu_123",
						"content": []any{
							map[string]any{
								"type": "image",
								"source": map[string]any{
									"type":       "base64",
									"media_type": "image/jpeg",
									"data":       "d29ybGQ=",
								},
							},
						},
					},
				},
			},
		},
	}
	body, err := json.Marshal(claudeReq)
	require.NoError(t, err)

	converted, err := convertClaudeMessagesToGeminiGenerateContent(body, "gemini-2.5-flash")
	require.NoError(t, err)

	var geminiReq map[string]any
	require.NoError(t, json.Unmarshal(converted, &geminiReq))
	contents, ok := geminiReq["contents"].([]any)
	require.True(t, ok)
	content, ok := contents[1].(map[string]any)
	require.True(t, ok)
	parts, ok := content["parts"].([]any)
	require.True(t, ok)
	// Gemini 拒绝 functionResponse 之后仍带其它 part 的轮次
	//（"Requests ending with a model turn are not supported."），
	// 工具结果图片因此被拆到紧随其后的独立 user 轮。
	require.Len(t, parts, 2)

	firstPart, ok := parts[0].(map[string]any)
	require.True(t, ok)
	firstResponse, ok := firstPart["functionResponse"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "inspect", firstResponse["name"])
	firstResponseBody, ok := firstResponse["response"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "found it", firstResponseBody["content"])

	secondPart, ok := parts[1].(map[string]any)
	require.True(t, ok)
	secondResponse, ok := secondPart["functionResponse"].(map[string]any)
	require.True(t, ok)
	secondResponseBody, ok := secondResponse["response"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "[image attached below]", secondResponseBody["content"])

	imageContent, ok := contents[2].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "user", imageContent["role"])
	imageParts, ok := imageContent["parts"].([]any)
	require.True(t, ok)
	require.Len(t, imageParts, 2)

	firstImagePart, ok := imageParts[0].(map[string]any)
	require.True(t, ok)
	firstImage, ok := firstImagePart["inlineData"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "image/png", firstImage["mimeType"])
	require.Equal(t, "aGVsbG8=", firstImage["data"])
	secondImagePart, ok := imageParts[1].(map[string]any)
	require.True(t, ok)
	secondImage, ok := secondImagePart["inlineData"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "image/jpeg", secondImage["mimeType"])
	require.Equal(t, "d29ybGQ=", secondImage["data"])
}

func TestEnsureGeminiFunctionCallThoughtSignatures_InsertsWhenMissing(t *testing.T) {
	geminiReq := map[string]any{
		"contents": []any{
			map[string]any{
				"role": "user",
				"parts": []any{
					map[string]any{
						"functionCall": map[string]any{
							"name": "default_api:write_file",
							"args": map[string]any{"path": "a.txt"},
						},
					},
				},
			},
		},
	}
	b, _ := json.Marshal(geminiReq)
	out := ensureGeminiFunctionCallThoughtSignatures(b)
	s := string(out)
	if !strings.Contains(s, "\"thoughtSignature\":\""+geminiDummyThoughtSignature+"\"") {
		t.Fatalf("expected injected thoughtSignature %q, got: %s", geminiDummyThoughtSignature, s)
	}
}

// ---------------------------------------------------------------------------
// Task 8.1 — extractGeminiUsage 测试
// ---------------------------------------------------------------------------

func TestExtractGeminiUsage(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		wantNil   bool
		wantUsage *ClaudeUsage
	}{
		{
			name:    "完整 usageMetadata",
			input:   `{"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":50,"cachedContentTokenCount":20}}`,
			wantNil: false,
			wantUsage: &ClaudeUsage{
				InputTokens:          80,
				OutputTokens:         50,
				CacheReadInputTokens: 20,
			},
		},
		{
			name:    "包含 thoughtsTokenCount",
			input:   `{"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":20,"thoughtsTokenCount":50}}`,
			wantNil: false,
			wantUsage: &ClaudeUsage{
				InputTokens:          100,
				OutputTokens:         70,
				CacheReadInputTokens: 0,
			},
		},
		{
			name:    "包含 thoughtsTokenCount 与缓存",
			input:   `{"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":20,"cachedContentTokenCount":30,"thoughtsTokenCount":50}}`,
			wantNil: false,
			wantUsage: &ClaudeUsage{
				InputTokens:          70,
				OutputTokens:         70,
				CacheReadInputTokens: 30,
			},
		},
		{
			name:    "缺失 cachedContentTokenCount",
			input:   `{"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":50}}`,
			wantNil: false,
			wantUsage: &ClaudeUsage{
				InputTokens:          100,
				OutputTokens:         50,
				CacheReadInputTokens: 0,
			},
		},
		{
			name:    "prompt 被拦截只报 cachedContentTokenCount — input 下限为 0",
			input:   `{"promptFeedback":{"blockReason":"PROHIBITED_CONTENT"},"usageMetadata":{"cachedContentTokenCount":12980}}`,
			wantNil: false,
			wantUsage: &ClaudeUsage{
				InputTokens:          0,
				OutputTokens:         0,
				CacheReadInputTokens: 12980,
			},
		},
		{
			name:    "无 usageMetadata",
			input:   `{"candidates":[]}`,
			wantNil: true,
		},
		{
			name:    "null usageMetadata",
			input:   `{"usageMetadata":null}`,
			wantNil: true,
		},
		{
			name:    "空 usageMetadata",
			input:   `{"usageMetadata":{}}`,
			wantNil: true,
		},
		{
			name:    "只有 null 字段和辅助元数据",
			input:   `{"usageMetadata":{"promptTokenCount":null,"trafficType":"ON_DEMAND","candidatesTokensDetails":[]}}`,
			wantNil: true,
		},
		{
			name:      "只有图片 Token 明细",
			input:     `{"usageMetadata":{"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":12}]}}`,
			wantUsage: &ClaudeUsage{ImageOutputTokens: 12},
		},
		{
			name:    "零值字段",
			input:   `{"usageMetadata":{"promptTokenCount":0,"candidatesTokenCount":0,"cachedContentTokenCount":0}}`,
			wantNil: false,
			wantUsage: &ClaudeUsage{
				InputTokens:          0,
				OutputTokens:         0,
				CacheReadInputTokens: 0,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := extractGeminiUsage([]byte(tt.input))
			if tt.wantNil {
				if got != nil {
					t.Fatalf("期望返回 nil，实际返回 %+v", got)
				}
				return
			}
			if got == nil {
				t.Fatalf("期望返回非 nil，实际返回 nil")
			}
			if got.InputTokens != tt.wantUsage.InputTokens {
				t.Errorf("InputTokens: 期望 %d，实际 %d", tt.wantUsage.InputTokens, got.InputTokens)
			}
			if got.OutputTokens != tt.wantUsage.OutputTokens {
				t.Errorf("OutputTokens: 期望 %d，实际 %d", tt.wantUsage.OutputTokens, got.OutputTokens)
			}
			if got.CacheReadInputTokens != tt.wantUsage.CacheReadInputTokens {
				t.Errorf("CacheReadInputTokens: 期望 %d，实际 %d", tt.wantUsage.CacheReadInputTokens, got.CacheReadInputTokens)
			}
			require.Equal(t, tt.wantUsage.ImageOutputTokens, got.ImageOutputTokens)
			// Gemini usageMetadata 只有 cachedContentTokenCount（缓存命中），没有缓存写入
			// 的 token 类别：cache_creation_input_tokens 恒为 0，计费侧不会产生缓存创建分项。
			if got.CacheCreationInputTokens != 0 {
				t.Errorf("CacheCreationInputTokens: 期望 0，实际 %d", got.CacheCreationInputTokens)
			}
		})
	}
}

func TestGeminiStreamsRetainUsageAfterEmptyMetadata(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const measured = `data: {"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":13,"cachedContentTokenCount":3,"candidatesTokenCount":4,"thoughtsTokenCount":1}}` + "\n\n"
	want := ClaudeUsage{InputTokens: 10, OutputTokens: 5, CacheReadInputTokens: 3}
	svc := &AntigravityGatewayService{settingService: &SettingService{}}

	for _, trailer := range []struct{ name, payload string }{
		{"empty object", `{"usageMetadata":{}}`},
		{"null", `{"usageMetadata":null}`},
	} {
		t.Run(trailer.name, func(t *testing.T) {
			stream := measured + "data: " + trailer.payload + "\n\ndata: [DONE]\n\n"
			newResponse := func() *http.Response {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(stream))}
			}
			newContext := func(rec *httptest.ResponseRecorder) *gin.Context {
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
				return c
			}
			t.Run("Gemini streaming", func(t *testing.T) {
				rec := httptest.NewRecorder()
				result, err := svc.handleGeminiStreamingResponse(newContext(rec), newResponse(), time.Now())
				require.NoError(t, err)
				require.Equal(t, &want, result.usage)
				require.Contains(t, rec.Body.String(), "data: [DONE]")
			})
			t.Run("Gemini collected stream", func(t *testing.T) {
				result, err := svc.handleGeminiStreamToNonStreaming(newContext(httptest.NewRecorder()), newResponse(), time.Now())
				require.NoError(t, err)
				require.Equal(t, &want, result.usage)
			})
		})
	}
}

// ---------------------------------------------------------------------------
// Task 8.2 — estimateGeminiCountTokens 测试
// ---------------------------------------------------------------------------

func TestEstimateGeminiCountTokens(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		wantGt0   bool // 期望结果 > 0
		wantExact *int // 如果非 nil，期望精确匹配
	}{
		{
			name: "含 systemInstruction 和 contents",
			input: `{
				"systemInstruction":{"parts":[{"text":"You are a helpful assistant."}]},
				"contents":[{"parts":[{"text":"Hello, how are you?"}]}]
			}`,
			wantGt0: true,
		},
		{
			name: "仅 contents，无 systemInstruction",
			input: `{
				"contents":[{"parts":[{"text":"Hello, how are you?"}]}]
			}`,
			wantGt0: true,
		},
		{
			name:      "空 parts",
			input:     `{"contents":[{"parts":[]}]}`,
			wantGt0:   false,
			wantExact: intPtr(0),
		},
		{
			name:      "非文本 parts（inlineData）",
			input:     `{"contents":[{"parts":[{"inlineData":{"mimeType":"image/png"}}]}]}`,
			wantGt0:   false,
			wantExact: intPtr(0),
		},
		{
			name:      "空白文本",
			input:     `{"contents":[{"parts":[{"text":"   "}]}]}`,
			wantGt0:   false,
			wantExact: intPtr(0),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := estimateGeminiCountTokens([]byte(tt.input))
			if tt.wantExact != nil {
				if got != *tt.wantExact {
					t.Errorf("期望精确值 %d，实际 %d", *tt.wantExact, got)
				}
				return
			}
			if tt.wantGt0 && got <= 0 {
				t.Errorf("期望返回 > 0，实际 %d", got)
			}
			if !tt.wantGt0 && got != 0 {
				t.Errorf("期望返回 0，实际 %d", got)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Task 8.3 — ParseGeminiRateLimitResetTime 测试
// ---------------------------------------------------------------------------

func TestParseGeminiRateLimitResetTime(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		wantNil     bool
		approxDelta int64 // 预期的 (返回值 - now) 大约是多少秒
	}{
		{
			name:        "正常 quotaResetDelay",
			input:       `{"error":{"details":[{"metadata":{"quotaResetDelay":"12.345s"}}]}}`,
			wantNil:     false,
			approxDelta: 13, // 向上取整 12.345 -> 13
		},
		{
			name:        "daily quota",
			input:       `{"error":{"message":"quota per day exceeded"}}`,
			wantNil:     false,
			approxDelta: -1, // 不检查精确 delta，仅检查非 nil
		},
		{
			name:    "无 details 且无 regex 匹配",
			input:   `{"error":{"message":"rate limit"}}`,
			wantNil: true,
		},
		{
			name:        "regex 回退匹配",
			input:       `Please retry in 30s`,
			wantNil:     false,
			approxDelta: 30,
		},
		{
			name:    "完全无匹配",
			input:   `{"error":{"code":429}}`,
			wantNil: true,
		},
		{
			name:        "非法 JSON 但 regex 回退仍工作",
			input:       `not json but Please retry in 10s`,
			wantNil:     false,
			approxDelta: 10,
		},
		{
			name:        "Vertex RetryInfo retryDelay",
			input:       `{"error":{"code":429,"message":"Resource exhausted. Please try again later.","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"39s"}]}}`,
			wantNil:     false,
			approxDelta: 39,
		},
		{
			name:        "Vertex RetryInfo 小数秒向上取整",
			input:       `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"1.5s"}]}}`,
			wantNil:     false,
			approxDelta: 2,
		},
		{
			name:        "Vertex RetryInfo 超过上限被截断到 15 分钟",
			input:       `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"3600s"}]}}`,
			wantNil:     false,
			approxDelta: 900,
		},
		{
			name:    "retryDelay 存在但 @type 不是 RetryInfo 则忽略",
			input:   `{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","retryDelay":"39s"}]}}`,
			wantNil: true,
		},
		{
			name:    "RetryInfo retryDelay 非法值忽略",
			input:   `{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"soon"}]}}`,
			wantNil: true,
		},
		{
			name:        "quotaResetDelay 与 RetryInfo 并存时先到者优先",
			input:       `{"error":{"code":429,"details":[{"metadata":{"quotaResetDelay":"120s"}},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"39s"}]}}`,
			wantNil:     false,
			approxDelta: 120,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Now().Unix()
			got := ParseGeminiRateLimitResetTime([]byte(tt.input))

			if tt.wantNil {
				if got != nil {
					t.Fatalf("期望返回 nil，实际返回 %d", *got)
				}
				return
			}

			if got == nil {
				t.Fatalf("期望返回非 nil，实际返回 nil")
			}

			// approxDelta == -1 表示只检查非 nil，不检查具体值（如 daily quota 场景）
			if tt.approxDelta == -1 {
				// 仅验证返回的时间戳在合理范围内（未来的某个时间）
				if *got < now {
					t.Errorf("期望返回的时间戳 >= now(%d)，实际 %d", now, *got)
				}
				return
			}

			// 使用 +/-2 秒容差进行范围检查
			delta := *got - now
			if delta < tt.approxDelta-2 || delta > tt.approxDelta+2 {
				t.Errorf("期望 delta 约为 %d 秒（+/-2），实际 delta = %d 秒（返回值=%d, now=%d）",
					tt.approxDelta, delta, *got, now)
			}
		})
	}
}
