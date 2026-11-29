package service

import "github.com/tidwall/gjson"

// Gemini finishes each candidate separately. Relays may instead end the whole
// response with [DONE]; an HTTP EOF alone is not a protocol completion.
type geminiStreamCompletion struct {
	done       bool
	candidates map[int64]bool
}

func (s *geminiStreamCompletion) observe(payload []byte) {
	if !gjson.ValidBytes(payload) {
		return
	}
	root := gjson.ParseBytes(payload)
	if inner := root.Get("response"); inner.IsObject() {
		root = inner
	}
	blockReason := root.Get("promptFeedback.blockReason").String()
	if root.Get("error").IsObject() || (blockReason != "" && blockReason != "BLOCKED_REASON_UNSPECIFIED") {
		s.done = true
	}
	root.Get("candidates").ForEach(func(position, candidate gjson.Result) bool {
		index := position.Int()
		if explicit := candidate.Get("index"); explicit.Exists() {
			index = explicit.Int()
		}
		if s.candidates == nil {
			s.candidates = make(map[int64]bool)
		}
		reason := candidate.Get("finishReason").String()
		if reason == "" {
			reason = candidate.Get("finish_reason").String()
		}
		s.candidates[index] = s.candidates[index] || (reason != "" && reason != "FINISH_REASON_UNSPECIFIED")
		return true
	})
}

func (s *geminiStreamCompletion) complete() bool {
	if s.done {
		return true
	}
	if len(s.candidates) == 0 {
		return false
	}
	for _, finished := range s.candidates {
		if !finished {
			return false
		}
	}
	return true
}
