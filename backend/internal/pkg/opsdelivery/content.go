package opsdelivery

import (
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/tidwall/gjson"
)

type contentEvent struct {
	kind, event     string
	kinds           ContentKinds
	imageGeneration bool
}

func isImageGenerationItem(value gjson.Result) bool {
	switch value.Get("type").String() {
	case "image_generation_call":
		return true
	case "function_call", "custom_tool_call":
		return openai.IsImageGenFunctionReference(value.Get("namespace").String(), value.Get("name").String())
	}
	return false
}

func imageGenerationEvent(root gjson.Result, typ string) bool {
	image := strings.HasPrefix(typ, "response.image_generation_call.") || strings.HasPrefix(typ, "image_generation.") || strings.HasPrefix(typ, "image_edit.") || isImageGenerationItem(root.Get("item"))
	for _, path := range []string{"response.output", "output"} {
		root.Get(path).ForEach(func(_, value gjson.Result) bool {
			image = image || isImageGenerationItem(value)
			return !image
		})
	}
	return image
}

// Classify usable payload, never structural progress, heartbeats, signatures,
// encrypted reasoning, billing usage or errors. Shared by both stream directions.
func classifyContent(root gjson.Result, typ string) contentEvent {
	e := contentEvent{event: typ, imageGeneration: imageGenerationEvent(root, typ)}
	mark := func(kind string) {
		switch kind {
		case "text":
			e.kinds.Text = true
		case "refusal":
			e.kinds.Refusal = true
		case "reasoning":
			e.kinds.Reasoning = true
		case "tool":
			e.kinds.Tool = true
		case "media":
			e.kinds.Media = true
		}
		if e.kind == "" || (e.kind == "media" && kind != "media") {
			e.kind = kind
		}
	}
	text := func(value gjson.Result, kind string) {
		if value.Type == gjson.String && value.Str != "" {
			mark(kind)
		}
	}
	part := func(value gjson.Result) {
		switch value.Get("type").String() {
		case "output_text", "text":
			text(value.Get("text"), "text")
		case "refusal":
			text(value.Get("refusal"), "refusal")
		case "summary_text":
			text(value.Get("text"), "reasoning")
		case "thinking":
			text(value.Get("thinking"), "reasoning")
		case "tool_use":
			if value.Get("input").IsObject() && len(value.Get("input").Map()) > 0 {
				mark("tool")
			}
		}
	}
	item := func(value gjson.Result) {
		switch value.Get("type").String() {
		case "message":
			value.Get("content").ForEach(func(_, v gjson.Result) bool { part(v); return true })
		case "reasoning":
			value.Get("summary").ForEach(func(_, v gjson.Result) bool { part(v); return true })
			value.Get("content").ForEach(func(_, v gjson.Result) bool { text(v.Get("text"), "reasoning"); return true })
		case "function_call":
			text(value.Get("arguments"), "tool")
		case "custom_tool_call":
			text(value.Get("input"), "tool")
		case "image_generation_call":
			text(value.Get("result"), "media")
		}
	}
	if root.Get("error").Type != gjson.Null {
		return e
	}
	switch root.Get("response.status").String() {
	case "failed", "incomplete", "cancelled", "canceled":
		return e
	}
	switch typ {
	case "response.output_text.delta":
		text(root.Get("delta"), "text")
	case "response.output_text.done":
		text(root.Get("text"), "text")
	case "response.refusal.delta":
		text(root.Get("delta"), "refusal")
	case "response.refusal.done":
		text(root.Get("refusal"), "refusal")
	case "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
		text(root.Get("delta"), "reasoning")
	case "response.reasoning_text.done", "response.reasoning_summary_text.done":
		text(root.Get("text"), "reasoning")
	case "response.function_call_arguments.delta", "response.custom_tool_call_input.delta":
		text(root.Get("delta"), "tool")
	case "response.function_call_arguments.done":
		text(root.Get("arguments"), "tool")
	case "response.custom_tool_call_input.done":
		text(root.Get("input"), "tool")
	case "response.content_part.added", "response.content_part.done", "response.reasoning_summary_part.added", "response.reasoning_summary_part.done":
		part(root.Get("part"))
	case "response.output_item.added", "response.output_item.done":
		item(root.Get("item"))
	case "response.completed", "response.done":
		root.Get("response.output").ForEach(func(_, v gjson.Result) bool { item(v); return true })
	case "response.image_generation_call.partial_image":
		text(root.Get("partial_image_b64"), "media")
	case "response.audio.delta", "response.output_audio.delta":
		text(root.Get("delta"), "media")
	case "content_block_start":
		part(root.Get("content_block"))
	case "content_block_delta":
		switch root.Get("delta.type").String() {
		case "text_delta":
			text(root.Get("delta.text"), "text")
		case "thinking_delta":
			text(root.Get("delta.thinking"), "reasoning")
		case "input_json_delta":
			text(root.Get("delta.partial_json"), "tool")
		}
	default:
		// Ordinary JSON responses and Chat Completions / Gemini stream payloads.
		if typ != "" && typ != "message" && typ != "response" && typ != "chat.completion" && typ != "chat.completion.chunk" {
			return e
		}
		root.Get("output").ForEach(func(_, v gjson.Result) bool { item(v); return true })
		root.Get("content").ForEach(func(_, v gjson.Result) bool { part(v); return true })
		root.Get("choices").ForEach(func(_, v gjson.Result) bool {
			for _, key := range []string{"delta", "message"} {
				value := v.Get(key)
				text(value.Get("content"), "text")
				text(value.Get("refusal"), "refusal")
				text(value.Get("reasoning_content"), "reasoning")
				text(value.Get("reasoning"), "reasoning")
				text(value.Get("function_call.arguments"), "tool")
				value.Get("tool_calls").ForEach(func(_, call gjson.Result) bool { text(call.Get("function.arguments"), "tool"); return true })
				text(value.Get("audio.data"), "media")
				if len(value.Get("images").Array()) > 0 {
					e.imageGeneration = true
					mark("media")
				}
			}
			text(v.Get("text"), "text")
			return true
		})
		root.Get("candidates").ForEach(func(_, v gjson.Result) bool {
			v.Get("content.parts").ForEach(func(_, p gjson.Result) bool {
				kind := "text"
				if p.Get("thought").Bool() {
					kind = "reasoning"
				}
				text(p.Get("text"), kind)
				if p.Get("functionCall.args").IsObject() {
					mark("tool")
				}
				text(p.Get("inlineData.data"), "media")
				if strings.HasPrefix(p.Get("inlineData.mimeType").String(), "image/") || strings.HasPrefix(p.Get("inline_data.mime_type").String(), "image/") {
					e.imageGeneration = true
				}
				return true
			})
			return true
		})
		root.Get("data").ForEach(func(_, v gjson.Result) bool {
			if v.Get("b64_json").String() != "" || v.Get("url").String() != "" {
				e.imageGeneration = true
			}
			text(v.Get("b64_json"), "media")
			text(v.Get("url"), "media")
			return true
		})
	}
	if e.event == "" {
		e.event = "json"
	} else {
		e.event = strings.Clone(e.event)
	}
	return e
}
