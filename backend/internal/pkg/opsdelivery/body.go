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
	Upstream               *Attempt
	ImageOnly              bool
	line, data             []byte
	event                  string
	pending                Counts
	pendingContent         contentEvent
	responses              responsesText
	dropping, lineHasData  bool
	skipLF                 bool
	streamed, done, failed bool
}

const maxEventBytes = 2 << 20

func (b *Body) frame(at time.Time, raw []byte, event string) {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("[DONE]")) {
		b.done = true
		b.Upstream.End(at, "completed")
		return
	}
	if !gjson.ValidBytes(raw) {
		b.missing()
		return
	}
	root := gjson.ParseBytes(raw)
	typ := root.Get("type").String()
	if typ == "" {
		typ = event
	}
	content := classifyContent(root, typ)
	if b.Upstream != nil {
		b.Upstream.Content(at, content)
		switch typ {
		case "response.completed", "response.done", "message_stop":
			b.done = true
		case "error", "response.failed", "response.incomplete", "response.cancelled", "response.canceled":
			b.failed = true
		}
		switch root.Get("response.status").String() {
		case "failed", "incomplete", "cancelled", "canceled":
			b.failed = true
		}
		b.failed = b.failed || root.Get("error").Exists()
		root.Get("candidates").ForEach(func(_, v gjson.Result) bool {
			b.done = b.done || v.Get("finishReason").String() != ""
			return true
		})
		if b.failed {
			b.Upstream.End(at, "failed")
		} else if b.done {
			b.Upstream.End(at, "completed")
		}
		return
	}
	b.pendingContent.kinds.add(content.kinds)
	if b.pendingContent.kind == "" || (b.pendingContent.kind == "media" && content.kind != "" && content.kind != "media") {
		b.pendingContent.kind, b.pendingContent.event = content.kind, content.event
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
		b.pendingContent = contentEvent{kind: "media", event: "image_response", kinds: ContentKinds{Media: true}}
		return
	}
	if strings.HasPrefix(contentType, "application/json") {
		if !b.dropping {
			if len(p)+len(b.data) > maxEventBytes {
				b.missing()
				b.dropping = true
				b.data = nil
			} else {
				b.data = append(b.data, p...)
				if gjson.ValidBytes(b.data) {
					b.frame(at, b.data, "")
					b.data = nil
				}
			}
		}
		return
	}
	if !strings.HasPrefix(contentType, "text/event-stream") {
		if len(p) > 0 && (strings.HasPrefix(contentType, "image/") || strings.HasPrefix(contentType, "audio/") || strings.HasPrefix(contentType, "video/")) {
			b.pendingContent = contentEvent{kind: "media", event: "media_response", kinds: ContentKinds{Media: true}}
		} else if len(p) > 0 {
			b.missing()
		}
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
			b.missing()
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
				b.frame(at, b.data, b.event)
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
	if b.pendingContent.kind != "" {
		b.Session.Content(at, b.pendingContent)
	}
	b.Session.Output(at, b.pending)
	b.pending = Counts{}
	b.pendingContent = contentEvent{}
}

func (b *Body) HasPendingContent() bool { return b.pending.Chars > 0 || b.pendingContent.kind != "" }

func (b *Body) missing() {
	if b.Upstream != nil {
		b.Upstream.Missing()
	} else {
		b.Session.Missing()
	}
}

func (b *Body) Finish() {
	if b.dropping || len(b.line) > 0 || len(b.data) > 0 || b.HasPendingContent() {
		b.missing()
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
	s.wsFrameLocked(payload, err)
}

// WriteWSFrame serializes a successful terminal write and its measurement with
// the next response.create. A fast client may send the next turn before Write returns.
func (s *Session) WriteWSFrame(payload []byte, write func() error) error {
	if s == nil {
		return write()
	}
	s.wsMu.Lock()
	defer s.wsMu.Unlock()
	err := write()
	s.wsFrameLocked(payload, err)
	return err
}

func (s *Session) wsFrameLocked(payload []byte, err error) {
	if err != nil {
		s.Finish(time.Now(), "cancelled")
		return
	}
	if s.wsBody == nil {
		s.wsBody = &Body{Session: s, streamed: true}
	}
	body := s.wsBody
	now := time.Now()
	body.frame(now, payload, "")
	body.Flush(now)
	if body.failed {
		s.FailAttempt(int(gjson.GetBytes(payload, "status").Int()))
	}
	if body.done || body.failed {
		s.Finish(now, body.Outcome(200, false, false, false))
	}
}
