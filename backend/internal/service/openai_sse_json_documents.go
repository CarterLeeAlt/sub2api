package service

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/opsdelivery"
	"github.com/tidwall/gjson"
)

type openAISSEJSONDocumentScanner struct {
	scanner *bufio.Scanner
	pending []string
	current string
	capture *opsdelivery.Capture
	event   string
}

func newOpenAISSEJSONDocumentScanner(scanner *bufio.Scanner, reader io.Reader) *openAISSEJSONDocumentScanner {
	return &openAISSEJSONDocumentScanner{scanner: scanner, capture: opsdelivery.ClaimUpstream(reader)}
}

func (s *openAISSEJSONDocumentScanner) Scan() bool {
	if len(s.pending) > 0 {
		s.current = s.pending[0]
		s.pending = s.pending[1:]
		return true
	}
	if s.scanner == nil || !s.scanner.Scan() {
		if s.scanner != nil && s.scanner.Err() != nil && !errors.Is(s.scanner.Err(), context.Canceled) && !errors.Is(s.scanner.Err(), context.DeadlineExceeded) {
			s.capture.Invalid("stream_read_error")
		}
		s.capture.Finish()
		return false
	}

	line := s.scanner.Text()
	if event, ok := extractOpenAISSEEventLine(line); ok {
		s.event = event
	}
	if line == "" {
		s.event = ""
	}
	data, ok := extractOpenAISSEDataLine(line)
	if !ok {
		s.current = line
		return true
	}
	if len(data) > openai.MaxConcatenatedJSONBytes {
		s.observe(data)
		s.current = line
		return true
	}
	documents, repaired := openai.SplitResponseDocuments([]byte(data))
	if !repaired {
		s.observe(data)
		s.current = line
		return true
	}

	expanded := make([]string, 0, len(documents)*3)
	for i, document := range documents {
		s.observe(string(document))
		if i > 0 {
			var envelope struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal(document, &envelope)
			expanded = append(expanded, "event: "+strings.TrimSpace(envelope.Type))
		}
		expanded = append(expanded, "data: "+string(document), "")
	}
	s.current = expanded[0]
	s.pending = expanded[1:]
	return true
}

func (s *openAISSEJSONDocumentScanner) observe(data string) {
	if s.capture == nil {
		return
	}
	at := s.capture.ReceivedAt()
	if strings.TrimSpace(data) == "[DONE]" {
		s.capture.Done(at)
		return
	}
	if !gjson.Valid(data) {
		s.capture.Invalid("invalid_json")
		return
	}
	s.capture.Observe(at, gjson.Parse(data), s.event, "text/event-stream")
}

func (s *openAISSEJSONDocumentScanner) Text() string {
	return s.current
}

func (s *openAISSEJSONDocumentScanner) Err() error {
	if s.scanner == nil {
		return nil
	}
	return s.scanner.Err()
}
