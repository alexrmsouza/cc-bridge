package bridge

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"log"
	"time"
)

type appender interface{ Append(any) error }

type journal interface {
	appender
	Each(func([]byte)) error
}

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

type journalRecord struct {
	Session string `json:"session"`
	ID      string `json:"id"`
	Digest  string `json:"digest"`
}

func (s *Service) record(entry auditRecord) error {
	if s.audit == nil {
		return nil
	}
	entry.Time = time.Now().UTC().Format(time.RFC3339Nano)
	return s.audit.Append(entry)
}

func (s *Service) remember(session, id string, digest [32]byte) error {
	if s.journal == nil {
		return nil
	}
	return s.journal.Append(journalRecord{Session: session, ID: id, Digest: hex.EncodeToString(digest[:])})
}

// scan visits journal records containing the given value.
func (s *Service) scan(value string, visit func(journalRecord)) {
	if s.journal == nil {
		return
	}
	needle := []byte(`"` + value + `"`)
	err := s.journal.Each(func(line []byte) {
		var entry journalRecord
		// A line cut short by a crash is skipped.
		if bytes.Contains(line, needle) && json.Unmarshal(line, &entry) == nil {
			visit(entry)
		}
	})
	if err != nil {
		log.Printf("cc-bridge: could not read submitted messages: %v", err)
	}
}

// restore reloads the latest submissions for a newly observed session.
func (s *Service) restore(state *sessionState) {
	s.scan(state.session.ID, func(entry journalRecord) {
		var digest [32]byte
		if n, err := hex.Decode(digest[:], []byte(entry.Digest)); err != nil || n != len(digest) || entry.Session != state.session.ID {
			return
		}
		if _, exists := state.requests[entry.ID]; !exists && len(state.requests) >= maxEvents {
			oldest := ""
			for id, request := range state.requests {
				if oldest == "" || request.order < state.requests[oldest].order {
					oldest = id
				}
			}
			delete(state.requests, oldest)
		}
		state.ordinal++
		state.requests[entry.ID] = requestState{digest: digest, order: state.ordinal}
	})
}

func (s *Service) sessionsFor(messageID string) map[string]bool {
	ids := map[string]bool{}
	s.scan(messageID, func(entry journalRecord) {
		if entry.ID == messageID {
			ids[entry.Session] = true
		}
	})
	return ids
}
