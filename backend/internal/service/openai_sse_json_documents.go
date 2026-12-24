package service

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strings"
)

const (
	maxOpenAIConcatenatedJSONDocuments = 16
	maxOpenAIConcatenatedJSONBytes     = 16 * 1024 * 1024
)

// splitOpenAIConcatenatedJSONDocuments recognizes the narrow corruption shape
// produced when multiple complete Responses events arrive in one transport
// message. Other malformed payloads are left untouched for normal error paths.
func splitOpenAIConcatenatedJSONDocuments(payload []byte) ([][]byte, bool) {
	payload = bytes.TrimSpace(payload)
	if len(payload) == 0 || len(payload) > maxOpenAIConcatenatedJSONBytes || json.Valid(payload) {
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
		if eventType == "" || strings.ContainsAny(eventType, "\r\n") {
			return nil, false
		}
		if len(documents) == maxOpenAIConcatenatedJSONDocuments {
			return nil, false
		}
		documents = append(documents, raw)
	}
}

type openAISSEJSONDocumentScanner struct {
	scanner  *bufio.Scanner
	pending  []string
	current  string
	buffered []string
	inEvent  bool
}

func newOpenAISSEJSONDocumentScanner(scanner *bufio.Scanner) *openAISSEJSONDocumentScanner {
	return &openAISSEJSONDocumentScanner{scanner: scanner}
}

// Some relays use an empty data field as a heartbeat. JSON clients try to
// decode it, even when the event is named "keepalive". Look ahead only for
// these prefixes because a blank line inside a multiline payload is legitimate.
// Pass through oversized prefixes and explicitly typed responses/errors.
func (s *openAISSEJSONDocumentScanner) nextLine() (string, bool) {
	if len(s.buffered) > 0 {
		line := s.buffered[0]
		s.buffered[0] = ""
		s.buffered = s.buffered[1:]
		return line, true
	}
	const maxPrefixBytes = 8 * 1024
	const maxPrefixLines = 16
	var prefix []string
	size := 0
	sawEmpty := false
	for s.scanner.Scan() {
		line := s.scanner.Text()
		if !s.inEvent {
			if line == "" && sawEmpty {
				prefix = prefix[:0]
				size, sawEmpty = 0, false
				continue
			}
			if len(prefix) < maxPrefixLines && size+len(line) <= maxPrefixBytes {
				data, isData := extractOpenAISSEDataLine(line)
				empty := (isData && data == "") || line == "data"
				event, _ := extractOpenAISSEEventLine(line)
				if empty || event == "keepalive" || event == "ping" || event == "message" ||
					(len(prefix) > 0 && strings.HasPrefix(line, ":")) ||
					strings.HasPrefix(line, "id:") || strings.HasPrefix(line, "retry:") {
					sawEmpty = sawEmpty || empty
					size += len(line)
					prefix = append(prefix, line)
					continue
				}
			}
		}
		s.inEvent = line != "" && (s.inEvent || !strings.HasPrefix(line, ":"))
		if len(prefix) == 0 {
			return line, true
		}
		s.buffered = append(prefix[1:], line)
		return prefix[0], true
	}
	if len(prefix) > 0 && !sawEmpty {
		s.buffered = prefix[1:]
		return prefix[0], true
	}
	return "", false
}

func (s *openAISSEJSONDocumentScanner) Scan() bool {
	if len(s.pending) > 0 {
		s.current = s.pending[0]
		s.pending = s.pending[1:]
		return true
	}
	if s.scanner == nil {
		return false
	}
	line, ok := s.nextLine()
	if !ok {
		return false
	}

	data, ok := extractOpenAISSEDataLine(line)
	if !ok {
		s.current = line
		return true
	}
	if len(data) > maxOpenAIConcatenatedJSONBytes {
		s.current = line
		return true
	}
	documents, repaired := splitOpenAIConcatenatedJSONDocuments([]byte(data))
	if repaired {
		expanded := make([]string, 0, len(documents)*3)
		for i, document := range documents {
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
		s.inEvent = false
		return true
	}
	if compacted, consumed, prettyRepaired := s.repairPrettyPrintedJSONDataLine(data); prettyRepaired {
		s.current = compacted
		return true
	} else if len(consumed) > 0 {
		// 若预读行里已包含空行事件分隔符，需同步重置 s.inEvent，避免后续空心跳帧失灵。
		for _, cl := range consumed {
			if cl == "" {
				s.inEvent = false
			} else if !strings.HasPrefix(cl, ":") {
				s.inEvent = true
			}
		}
		s.pending = append(s.pending, consumed...)
	}
	s.current = line
	return true
}

// repairPrettyPrintedJSONDataLine 修复上游把 pretty-printed JSON 错误地拆成
// “首行 data:、后续裸 JSON 行”的事件；若后续每一行本身都是合法的 SSE data: 行，
// 则保留原有 SSE 多行帧格式，不改写合法事件；只有在出现裸续行且拼接结果成为完整
// JSON 文档后才压成单行，无法确认时原样回放。
func (s *openAISSEJSONDocumentScanner) repairPrettyPrintedJSONDataLine(firstData string) (string, []string, bool) {
	trimmed := strings.TrimSpace(firstData)
	if len(trimmed) == 0 || trimmed == "[DONE]" || json.Valid([]byte(trimmed)) || (trimmed[0] != '{' && trimmed[0] != '[') {
		return "", nil, false
	}

	var payload bytes.Buffer
	_, _ = payload.WriteString(firstData)
	consumed := make([]string, 0, 8)
	sawBareContinuationLine := false
	for payload.Len() <= maxOpenAIConcatenatedJSONBytes && s.scanner != nil && s.scanner.Scan() {
		line := s.scanner.Text()
		consumed = append(consumed, line)
		if line == "" || openAISSELineStartsNewField(line) {
			return "", consumed, false
		}
		fragment := line
		if data, ok := extractOpenAISSEDataLine(line); ok {
			fragment = data
		} else {
			sawBareContinuationLine = true
		}
		_ = payload.WriteByte('\n')
		_, _ = payload.WriteString(fragment)
		if payload.Len() > maxOpenAIConcatenatedJSONBytes {
			return "", consumed, false
		}
		candidate := bytes.TrimSpace(payload.Bytes())
		if !json.Valid(candidate) {
			continue
		}
		if !sawBareContinuationLine {
			return "", consumed, false
		}
		var compacted bytes.Buffer
		if err := json.Compact(&compacted, candidate); err != nil {
			return "", consumed, false
		}
		return "data: " + compacted.String(), nil, true
	}
	return "", consumed, false
}

func openAISSELineStartsNewField(line string) bool {
	trimmed := strings.TrimLeft(line, " \t")
	return strings.HasPrefix(trimmed, "event:") ||
		strings.HasPrefix(trimmed, "id:") ||
		strings.HasPrefix(trimmed, "retry:") ||
		strings.HasPrefix(trimmed, ":")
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
