package opsdelivery

import (
	"bytes"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tidwall/gjson"
)

// Body counts downstream content and publishes streaming counts at the flush boundary.
type Body struct {
	Session                *Session
	ImageOnly              bool
	line, data             []byte
	event                  string
	pending                Counts
	responses              responsesText
	dropping, lineHasData  bool
	skipLF                 bool
	streamed, done, failed bool
}

const maxEventBytes = 2 << 20

func (b *Body) frame(raw []byte, event string) {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("[DONE]")) {
		b.done = true
		return
	}
	if !gjson.ValidBytes(raw) {
		b.Session.Missing()
		return
	}
	root := gjson.ParseBytes(raw)
	typ := root.Get("type").String()
	if typ == "" {
		typ = event
	}
	add := b.pending.addText
	switch typ {
	case "response.output_text.delta", "response.refusal.delta", "response.output_text.done", "response.refusal.done":
		part := responsesTextPart{index: root.Get("content_index").Int(), refusal: strings.HasPrefix(typ, "response.refusal.")}
		snapshot := strings.HasSuffix(typ, ".done")
		text := root.Get("delta")
		if snapshot {
			if part.refusal {
				text = root.Get("refusal")
			} else {
				text = root.Get("text")
			}
		}
		b.responsesPart(root.Get("output_index"), root.Get("item_id").String(), part, text, root.Get("logprobs"), snapshot, &b.pending)
	case "response.content_part.added", "response.content_part.done":
		b.responsesSnapshotPart(root.Get("output_index"), root.Get("item_id").String(), root.Get("content_index").Int(), root.Get("part"), &b.pending)
	case "response.output_item.added", "response.output_item.done":
		b.responsesSnapshotItem(root.Get("output_index"), root.Get("item"), &b.pending)
	case "content_block_delta":
		if root.Get("delta.type").String() == "text_delta" {
			add(root.Get("delta.text"), gjson.Result{})
		}
	case "content_block_start":
		if root.Get("content_block.type").String() == "text" {
			add(root.Get("content_block.text"), gjson.Result{})
		}
	case "error":
		b.failed = true
	case "response.completed", "response.done", "response.failed", "response.incomplete", "response.cancelled", "response.canceled":
		b.done = true
		b.failed = b.failed || (typ != "response.completed" && typ != "response.done")
		switch root.Get("response.status").String() {
		case "failed", "incomplete", "cancelled", "canceled":
			b.failed = true
		}
		b.responsesSnapshot(root.Get("response.output"))
	case "message_stop", "image_generation.completed", "image_edit.completed":
		b.done = true
	default:
		if root.Get("error").Exists() {
			b.failed = true
		}
		root.Get("choices").ForEach(func(_, v gjson.Result) bool {
			add(v.Get("delta.content"), v.Get("logprobs.content"))
			add(v.Get("delta.refusal"), v.Get("logprobs.refusal"))
			add(v.Get("message.content"), v.Get("logprobs.content"))
			add(v.Get("message.refusal"), v.Get("logprobs.refusal"))
			add(v.Get("text"), gjson.Result{})
			return true
		})
		root.Get("candidates").ForEach(func(_, v gjson.Result) bool {
			v.Get("content.parts").ForEach(func(_, part gjson.Result) bool {
				if !part.Get("thought").Bool() {
					add(part.Get("text"), gjson.Result{})
				}
				return true
			})
			if v.Get("finishReason").String() != "" {
				b.done = true
			}
			return true
		})
		if !b.streamed {
			root.Get("content").ForEach(func(_, part gjson.Result) bool {
				if part.Get("type").String() == "text" {
					add(part.Get("text"), gjson.Result{})
				}
				return true
			})
			b.responsesSnapshot(root.Get("output"))
			switch root.Get("status").String() {
			case "failed", "incomplete", "cancelled", "canceled":
				b.failed = true
			}
		}
	}
}

func (b *Body) responsesSnapshot(output gjson.Result) {
	for index, item := range output.Array() {
		b.responsesSnapshotItem(gjson.Result{Type: gjson.Number, Num: float64(index)}, item, &b.pending)
	}
}

func (c *Counts) addText(text, tokens gjson.Result) {
	if text.Type != gjson.String || text.Str == "" {
		return
	}
	n := int64(utf8.RuneCountInString(text.Str))
	c.Chars += n
	// Logprobs carry one entry per emitted token. Require an exact byte-for-byte match.
	if tokens.IsArray() {
		var reconstructed strings.Builder
		var entries int64
		valid := true
		tokens.ForEach(func(_, entry gjson.Result) bool {
			bs := entry.Get("bytes")
			if !bs.IsArray() {
				valid = false
				return false
			}
			bs.ForEach(func(_, value gjson.Result) bool { reconstructed.WriteByte(byte(value.Int())); return true })
			entries++
			return true
		})
		if valid && entries > 0 && reconstructed.String() == text.Str {
			c.Tokens += entries
			return
		}
	}
	c.UnknownChars += n
}

func (b *Body) Write(at time.Time, contentType string, p []byte) {
	if b.ImageOnly {
		return // The image handler records its delivery result after forwarding.
	}
	if strings.HasPrefix(contentType, "application/json") {
		if !b.dropping {
			if len(p)+len(b.data) > maxEventBytes {
				b.Session.Missing()
				b.dropping = true
				b.data = nil
			} else {
				b.data = append(b.data, p...)
				if gjson.ValidBytes(b.data) {
					b.frame(b.data, "")
					b.data = nil
					b.Flush(at)
				}
			}
		}
		return
	}
	if !strings.HasPrefix(contentType, "text/event-stream") {
		return
	}
	b.streamed = true
	for len(p) > 0 {
		if b.skipLF {
			p = bytes.TrimPrefix(p, []byte{'\n'})
			b.skipLF = false
			if len(p) == 0 {
				return
			}
		}
		i := bytes.IndexAny(p, "\r\n")
		part := p
		if i >= 0 {
			part = p[:i]
		}
		b.lineHasData = b.lineHasData || len(part) > 0
		if len(b.line)+len(part)+len(b.data) > maxEventBytes {
			b.dropping = true
			b.Session.Missing()
			b.line = nil
			b.data = nil
		}
		if !b.dropping {
			b.line = append(b.line, part...)
		}
		if i < 0 {
			return
		}
		b.skipLF = p[i] == '\r'
		p = p[i+1:]
		line := b.line
		if !b.dropping && len(line) == 0 {
			if len(b.data) > 0 {
				b.frame(b.data, b.event)
				b.data = b.data[:0]
			}
			b.event = ""
		} else if !b.dropping && bytes.HasPrefix(line, []byte("data:")) {
			if len(b.data) > 0 {
				b.data = append(b.data, '\n')
			}
			b.data = append(b.data, bytes.TrimPrefix(line[5:], []byte{' '})...)
		} else if !b.dropping && bytes.HasPrefix(line, []byte("event:")) {
			b.event = string(bytes.TrimSpace(line[6:]))
		} else if b.dropping && !b.lineHasData {
			b.dropping = false
			b.event = ""
		}
		b.line = b.line[:0]
		b.lineHasData = false
	}
}

func (b *Body) Flush(at time.Time) {
	b.Session.Output(at, b.pending)
	b.pending = Counts{}
}

func (b *Body) HasPendingText() bool { return b.pending.Chars > 0 }

func (b *Body) Finish() {
	if b.dropping || len(b.line) > 0 || len(b.data) > 0 || b.HasPendingText() {
		b.Session.Missing()
	}
}

func (b *Body) Outcome(status int, canceled, limited, streamFailure bool) string {
	switch {
	case canceled:
		return "cancelled"
	case limited:
		return "limited"
	case status >= 400 || b.failed || streamFailure || b.streamed && !b.done:
		return "failed"
	default:
		return "completed"
	}
}
func (b *Body) StreamFailed() bool { return b.streamed && (b.failed || !b.done) }

func (s *Session) WSFrame(payload []byte, err error) {
	if s == nil {
		return
	}
	s.wsMu.Lock()
	defer s.wsMu.Unlock()
	if err != nil {
		s.Finish(time.Now(), "cancelled")
		return
	}
	if s.wsBody == nil {
		s.wsBody = &Body{Session: s, streamed: true}
	}
	body := s.wsBody
	now := time.Now()
	body.frame(payload, "")
	body.Flush(now)
	if body.failed {
		s.FailAttempt(int(gjson.GetBytes(payload, "status").Int()))
	}
	if body.done || body.failed {
		s.Finish(now, body.Outcome(200, false, false, false))
	}
}
