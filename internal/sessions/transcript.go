package sessions

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	maxTranscriptLine   = 1024 * 1024
	maxTranscriptBatch  = 4 * 1024 * 1024
	maxTranscriptEvents = 128
)

type TranscriptEvent struct {
	Type      string `json:"type"`
	Role      string `json:"role"`
	Text      string `json:"text"`
	Timestamp string `json:"timestamp,omitempty"`
	MessageID string `json:"message_id,omitempty"`
	Offset    int64  `json:"offset"`
}

type transcriptOrigin struct {
	Kind      string `json:"kind"`
	Body      string `json:"body"`
	MessageID string `json:"msg_id"`
}

type transcriptRecord struct {
	Type      string           `json:"type"`
	SessionID string           `json:"sessionId"`
	Sidechain bool             `json:"isSidechain"`
	Meta      bool             `json:"isMeta"`
	Timestamp string           `json:"timestamp"`
	Origin    transcriptOrigin `json:"origin"`
	Message   struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	Attachment struct {
		Type   string           `json:"type"`
		Origin transcriptOrigin `json:"origin"`
		Prompt json.RawMessage  `json:"prompt"`
	} `json:"attachment"`
}

// ReadTranscript reads only complete JSONL records for this exact session.
// The returned cursor advances over ignored records too and never over a
// partially written line. A bounded line buffer prevents large tool outputs
// from making memory grow with transcript size.
func ReadTranscript(ctx context.Context, session Session, offset int64) ([]TranscriptEvent, int64, error) {
	events := make([]TranscriptEvent, 0)
	if !sessionIDPattern.MatchString(session.ID) || offset < 0 {
		return nil, offset, errors.New("invalid transcript cursor or session")
	}
	if session.TranscriptPath == "" {
		return events, offset, nil
	}
	path := session.TranscriptPath
	if filepath.Base(path) != session.ID+".jsonl" || realDirectory(filepath.Dir(path)) != nil ||
		realDirectory(filepath.Dir(filepath.Dir(path))) != nil {
		return nil, offset, errors.New("invalid transcript path")
	}
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return events, offset, nil
		}
		return nil, offset, err
	}
	if !info.Mode().IsRegular() {
		return nil, offset, errors.New("transcript must be a regular file")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, offset, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, offset, errors.New("transcript changed while opening")
	}
	if offset > opened.Size() {
		offset = 0
	}
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return nil, offset, err
	}
	reader := bufio.NewReaderSize(file, 64*1024)
	cursor := offset
	for cursor-offset < maxTranscriptBatch && len(events) < maxTranscriptEvents {
		if err := ctx.Err(); err != nil {
			return events, cursor, err
		}
		data, consumed, err := completeLine(ctx, reader)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return events, cursor, err
		}
		cursor += consumed
		if len(data) == 0 {
			continue
		}
		if event, ok := parseEvent(data, session.ID); ok {
			event.Offset = cursor
			events = append(events, event)
		}
	}
	return events, cursor, nil
}

func completeLine(ctx context.Context, reader *bufio.Reader) ([]byte, int64, error) {
	var line []byte
	var count int64
	tooLarge := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		fragment, err := reader.ReadSlice('\n')
		count += int64(len(fragment))
		if !tooLarge {
			if len(line)+len(fragment) <= maxTranscriptLine {
				line = append(line, fragment...)
			} else {
				line = nil
				tooLarge = true
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			return nil, 0, err
		}
		return line, count, nil
	}
}

func parseEvent(data []byte, sessionID string) (TranscriptEvent, bool) {
	var record transcriptRecord
	if json.Unmarshal(data, &record) != nil || record.SessionID != sessionID || record.Sidechain {
		return TranscriptEvent{}, false
	}
	event := TranscriptEvent{Type: record.Type, Timestamp: record.Timestamp}
	switch record.Type {
	case "user", "assistant":
		if record.Message.Role != record.Type {
			return TranscriptEvent{}, false
		}
		if record.Meta && record.Origin.Kind != "peer" {
			return TranscriptEvent{}, false
		}
		event.Role = record.Message.Role
		event.MessageID = record.Origin.MessageID
		event.Text = record.Origin.Body
		if event.Text == "" {
			event.Text = contentText(record.Message.Content)
		}
	case "attachment":
		if record.Attachment.Type != "queued_command" || record.Attachment.Origin.Kind != "peer" {
			return TranscriptEvent{}, false
		}
		event.Role = "user"
		event.MessageID = record.Attachment.Origin.MessageID
		event.Text = record.Attachment.Origin.Body
		if event.Text == "" {
			event.Text = contentText(record.Attachment.Prompt)
		}
	default:
		return TranscriptEvent{}, false
	}
	return event, event.Text != ""
}

func contentText(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, block := range blocks {
		if block.Type == "text" && block.Text != "" {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "\n")
}
