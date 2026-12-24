package bridge

import (
	"time"
)

type appender interface{ Append(any) error }

type auditRecord struct {
	Time        string `json:"time"`
	Kind        string `json:"kind"`
	Client      string `json:"client,omitempty"`
	SessionID   string `json:"session_id,omitempty"`
	SessionName string `json:"session_name,omitempty"`
	MessageID   string `json:"message_id,omitempty"`
	ReplyTo     string `json:"reply_to,omitempty"`
	Profile     string `json:"profile,omitempty"`
	RunID       string `json:"run_id,omitempty"`
	Status      string `json:"status,omitempty"`
	Text        string `json:"text,omitempty"`
	Truncated   bool   `json:"truncated,omitempty"`
}

func (s *Service) record(entry auditRecord) error {
	if s.audit == nil {
		return nil
	}
	entry.Time = time.Now().UTC().Format(time.RFC3339Nano)
	return s.audit.Append(entry)
}
