package service

import (
	"crypto/sha256"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// geminiImageOutputCounterKey 是请求级图片计数器挂在 gin.Context 上的键。
const geminiImageOutputCounterKey = "gemini_image_output_counter"

// 同一候选的图片按数据/URI 摘要去重，避免累计式中转重复计费。
// 同一 payload 内的重复图片按实际份数保留；不同候选分别计数。
type geminiImageOutputKey struct {
	candidate int64
	source    [sha256.Size]byte
}

type geminiImageOutputCounter struct {
	count int
	seen  map[geminiImageOutputKey]int
}

// beginGeminiImageOutputObservation 在每次 Forward 开头重置计数器。
// failover 会拿同一个 gin.Context 重跑转发，不重置就会把上一个账号的图数带进来。
func beginGeminiImageOutputObservation(c *gin.Context) *geminiImageOutputCounter {
	if c == nil {
		return nil
	}
	counter := &geminiImageOutputCounter{}
	c.Set(geminiImageOutputCounterKey, counter)
	return counter
}

func geminiImageOutputCounterFromContext(c *gin.Context) *geminiImageOutputCounter {
	if c == nil {
		return nil
	}
	value, ok := c.Get(geminiImageOutputCounterKey)
	if !ok {
		return nil
	}
	counter, _ := value.(*geminiImageOutputCounter)
	return counter
}

// observeGeminiImageOutputs 观测一段上游响应（整份或单个 chunk）里的图片。
// 调用点与 upstreamResponseModelObserver.ObserveGemini 一一对应——那里拿得到
// 解包后的上游响应体，这里需要的是同一份字节。
func observeGeminiImageOutputs(c *gin.Context, payload []byte) {
	counter := geminiImageOutputCounterFromContext(c)
	if counter == nil || !gjson.ValidBytes(payload) {
		return
	}
	counts := make(map[geminiImageOutputKey]int)
	gjson.GetBytes(payload, "candidates").ForEach(func(position, candidate gjson.Result) bool {
		index := position.Int()
		if explicit := candidate.Get("index"); explicit.Exists() {
			index = explicit.Int()
		}
		candidate.Get("content.parts").ForEach(func(_, part gjson.Result) bool {
			if source := geminiPartImageSource(part); source != "" {
				counts[geminiImageOutputKey{candidate: index, source: sha256.Sum256([]byte(source))}]++
			}
			return true
		})
		return true
	})
	if counter.seen == nil {
		counter.seen = make(map[geminiImageOutputKey]int)
	}
	for key, count := range counts {
		if previous := counter.seen[key]; count > previous {
			counter.count += count - previous
			counter.seen[key] = count
		}
	}
}

func observedGeminiImageOutputs(c *gin.Context) int {
	counter := geminiImageOutputCounterFromContext(c)
	if counter == nil {
		return 0
	}
	return counter.count
}

// countGeminiImageOutputs 统计一段 Gemini 响应 JSON 里的图片 part。
// 同时识别 inlineData、fileData 及 SDK/中转使用的 snake_case 字段。
func countGeminiImageOutputs(payload []byte) int {
	if len(payload) == 0 || !gjson.ValidBytes(payload) {
		return 0
	}
	count := 0
	gjson.GetBytes(payload, "candidates").ForEach(func(_, candidate gjson.Result) bool {
		candidate.Get("content.parts").ForEach(func(_, part gjson.Result) bool {
			if geminiPartImageSource(part) != "" {
				count++
			}
			return true
		})
		return true
	})
	return count
}

func geminiPartImageSource(part gjson.Result) string {
	for _, key := range []string{"inlineData", "inline_data", "fileData", "file_data"} {
		image := part.Get(key)
		mimeType := image.Get("mimeType")
		if !mimeType.Exists() {
			mimeType = image.Get("mime_type")
		}
		if !isGeminiInlineImageMIMEType(strings.ToLower(strings.TrimSpace(mimeType.String()))) {
			continue
		}
		data := image.Get("data")
		if key == "fileData" || key == "file_data" {
			data = image.Get("fileUri")
			if !data.Exists() {
				data = image.Get("file_uri")
			}
		}
		// 只认带有实际数据或 URI 的图片 part；同一个 part 最多计费一次。
		if data.Type == gjson.String && strings.TrimSpace(data.String()) != "" {
			return strings.TrimSpace(data.String())
		}
	}
	return ""
}
