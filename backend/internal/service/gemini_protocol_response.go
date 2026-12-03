package service

import (
	"strings"

	"github.com/tidwall/gjson"
)

func estimateGeminiCountTokens(body []byte) int {
	total := 0
	gjson.GetBytes(body, "systemInstruction.parts").ForEach(func(_, part gjson.Result) bool {
		total += estimateTokensForText(part.Get("text").String())
		return true
	})
	gjson.GetBytes(body, "contents").ForEach(func(_, content gjson.Result) bool {
		content.Get("parts").ForEach(func(_, part gjson.Result) bool {
			total += estimateTokensForText(part.Get("text").String())
			return true
		})
		return true
	})
	return max(total, 0)
}

func estimateTokensForText(text string) int {
	runes := []rune(strings.TrimSpace(text))
	if len(runes) == 0 {
		return 0
	}
	ascii := 0
	for _, r := range runes {
		if r <= 0x7f {
			ascii++
		}
	}
	if float64(ascii)/float64(len(runes)) >= 0.8 {
		return (len(runes) + 3) / 4
	}
	return len(runes)
}

func pickGeminiCollectResult(last, lastWithParts map[string]any) map[string]any {
	if lastWithParts != nil {
		return lastWithParts
	}
	if last != nil {
		return last
	}
	return map[string]any{}
}

func extractGeminiUsage(data []byte) *ClaudeUsage {
	usage := gjson.GetBytes(data, "usageMetadata")
	if !usage.IsObject() {
		return nil
	}
	prompt := usage.Get("promptTokenCount")
	candidates := usage.Get("candidatesTokenCount")
	cached := usage.Get("cachedContentTokenCount")
	thoughts := usage.Get("thoughtsTokenCount")
	var imageTokens gjson.Result
	usage.Get("candidatesTokensDetails").ForEach(func(_, detail gjson.Result) bool {
		if detail.Get("modality").String() == "IMAGE" {
			imageTokens = detail.Get("tokenCount")
			return false
		}
		return true
	})
	// 没有计数的帧不覆盖流中已采集的用量；显式零值仍然有效。
	if prompt.Type == gjson.Null && candidates.Type == gjson.Null && cached.Type == gjson.Null &&
		thoughts.Type == gjson.Null && imageTokens.Type == gjson.Null {
		return nil
	}
	// Gemini promptTokenCount 包含缓存命中；Claude input_tokens 不含缓存。
	cacheReadTokens := int(cached.Int())
	return &ClaudeUsage{
		InputTokens:          max(int(prompt.Int())-cacheReadTokens, 0),
		OutputTokens:         int(candidates.Int() + thoughts.Int()),
		CacheReadInputTokens: cacheReadTokens,
		ImageOutputTokens:    int(imageTokens.Int()),
	}
}

func extractGeminiFinishReason(response map[string]any) string {
	if candidates, ok := response["candidates"].([]any); ok && len(candidates) > 0 {
		if candidate, ok := candidates[0].(map[string]any); ok {
			if reason, ok := candidate["finishReason"].(string); ok {
				return reason
			}
		}
	}
	return ""
}

func extractGeminiParts(response map[string]any) []map[string]any {
	if candidates, ok := response["candidates"].([]any); ok && len(candidates) > 0 {
		if candidate, ok := candidates[0].(map[string]any); ok {
			if content, ok := candidate["content"].(map[string]any); ok {
				if parts, ok := content["parts"].([]any); ok && len(parts) > 0 {
					out := make([]map[string]any, 0, len(parts))
					for _, part := range parts {
						if value, ok := part.(map[string]any); ok {
							out = append(out, value)
						}
					}
					return out
				}
			}
		}
	}
	return nil
}

func isGeminiInlineImageMIMEType(mimeType string) bool {
	switch mimeType {
	case "image/gif", "image/jpeg", "image/png", "image/webp":
		return true
	default:
		return false
	}
}
