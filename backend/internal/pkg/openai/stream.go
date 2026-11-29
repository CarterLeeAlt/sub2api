package openai

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
)

const MaxConcatenatedJSONBytes = 16 * 1024 * 1024

// IsImageGenFunctionReference identifies the Codex image generation function.
func IsImageGenFunctionReference(namespace, name string) bool {
	namespace = strings.TrimSpace(namespace)
	name = strings.TrimSpace(name)
	return namespace == "image_gen" && name == "imagegen" || name == "image_gen.imagegen" || name == "image_gen__imagegen"
}

// HasSSEFraming recognizes physical SSE fields, not strings inside JSON values.
func HasSSEFraming(body []byte) bool {
	for _, line := range bytes.Split(body, []byte("\n")) {
		line = bytes.TrimRight(line, "\r")
		if bytes.HasPrefix(line, []byte("data:")) || bytes.HasPrefix(line, []byte("event:")) {
			return true
		}
	}
	return false
}

// SplitResponseDocuments recognizes concatenated, complete typed Responses
// events. Forwarding and measurement use the same supported wire format.
func SplitResponseDocuments(payload []byte) ([][]byte, bool) {
	payload = bytes.TrimSpace(payload)
	if len(payload) == 0 || len(payload) > MaxConcatenatedJSONBytes || json.Valid(payload) {
		return nil, false
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	documents := make([][]byte, 0, 2)
	for {
		var raw json.RawMessage
		err := decoder.Decode(&raw)
		if err != nil {
			if err == io.EOF && len(documents) > 1 {
				return documents, true
			}
			return nil, false
		}
		raw = bytes.TrimSpace(raw)
		var envelope struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(raw, &envelope); err != nil {
			return nil, false
		}
		eventType := strings.TrimSpace(envelope.Type)
		if eventType == "" || strings.ContainsAny(eventType, "\r\n") || len(documents) == 16 {
			return nil, false
		}
		documents = append(documents, raw)
	}
}
