package bridge

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/alexrmsouza/cc-bridge/internal/sessions"
	"github.com/alexrmsouza/cc-bridge/internal/transport"
)

const (
	maxEvents   = 128
	maxSessions = 32
	maxText     = 8192
)

var messageIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,80}$`)

type registry interface {
	List(context.Context) ([]sessions.Session, error)
	Resolve(context.Context, string) (sessions.Session, error)
}
type nativeTransport interface {
	Send(context.Context, transport.Target, string, string, string) error
	Incoming() <-chan transport.Incoming
}
type Event struct {
	Sequence  uint64 `json:"sequence"`
	Type      string `json:"type"`
	SessionID string `json:"session_id"`
	MessageID string `json:"message_id,omitempty"`
	ReplyTo   string `json:"reply_to,omitempty"`
	Text      string `json:"text,omitempty"`
	Status    string `json:"status,omitempty"`
	Timestamp string `json:"timestamp"`
	Truncated bool   `json:"truncated,omitempty"`
}
type requestState struct {
	digest  [32]byte
	pending bool
	order   uint64
}
type sessionState struct {
	session  sessions.Session
	offset   int64
	ordinal  uint64
	events   []Event
	next     uint64
	requests map[string]requestState
	lastUsed time.Time
}

// Options configures a Service. Registry and Native enable session messaging
// and Runs enables stateless runs. Audit and Journal may be nil.
type Options struct {
	Registry registry
	Native   nativeTransport
	Runs     runManager
	Clients  []Client
	// Audit records what was sent and received.
	Audit appender
	// Journal keeps submitted message IDs so replies correlate after a restart.
	Journal journal
	// Transcript exposes session transcript and uncorrelated callbacks. When
	// false, only events tied to a submitted message are returned.
	Transcript bool
}

type Service struct {
	registry   registry
	native     nativeTransport
	runs       runManager
	clients    []Client
	audit      appender
	journal    journal
	transcript bool
	mux        *http.ServeMux
	mu         sync.Mutex
	active     map[string]*sessionState
}

func New(ctx context.Context, options Options) *Service {
	s := &Service{registry: options.Registry, native: options.Native, runs: options.Runs, clients: options.Clients, audit: options.Audit, journal: options.Journal, transcript: options.Transcript, mux: http.NewServeMux(), active: make(map[string]*sessionState)}
	s.handle("GET /health", "", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, map[string]string{"status": "ok"}) })
	s.handle("GET /sessions", ScopeRead, s.list)
	s.handle("GET /sessions/{id}", ScopeRead, s.status)
	s.handle("POST /sessions/{id}/messages", ScopeSend, s.send)
	s.handle("GET /sessions/{id}/messages", ScopeRead, s.messages)
	s.handle("GET /sessions/{id}/events", ScopeRead, s.stream)
	s.handle("POST /sessions/{id}/interrupt", ScopeSend, s.interrupt)
	s.registerRuns()
	if s.native != nil && s.registry != nil {
		go s.receive(ctx)
	}
	return s
}
func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
func fail(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
func publicSession(session sessions.Session) map[string]any {
	return map[string]any{"id": session.ID, "name": session.Name, "status": session.Status, "pid": session.PID, "version": session.Version, "entrypoint": session.Entrypoint}
}
func (s *Service) list(w http.ResponseWriter, r *http.Request) {
	if s.registry == nil || s.native == nil {
		writeJSON(w, 200, []map[string]any{})
		return
	}
	all, err := s.registry.List(r.Context())
	if err != nil {
		fail(w, 503, "session registry unavailable")
		return
	}
	result := make([]map[string]any, 0, len(all))
	for _, session := range all {
		result = append(result, publicSession(session))
	}
	writeJSON(w, 200, result)
}
func (s *Service) resolve(w http.ResponseWriter, r *http.Request) (sessions.Session, bool) {
	if s.registry == nil || s.native == nil {
		fail(w, 404, "session unavailable or not allowed")
		return sessions.Session{}, false
	}
	session, err := s.registry.Resolve(r.Context(), r.PathValue("id"))
	if err != nil {
		fail(w, 404, "session unavailable or not allowed")
		return sessions.Session{}, false
	}
	return session, true
}
func (s *Service) status(w http.ResponseWriter, r *http.Request) {
	if session, ok := s.resolve(w, r); ok {
		writeJSON(w, 200, publicSession(session))
	}
}
func (s *Service) stateLocked(session sessions.Session) (*sessionState, error) {
	if state := s.active[session.ID]; state != nil {
		if state.session.TranscriptPath != session.TranscriptPath {
			state.offset = transcriptEnd(session)
		}
		state.session = session
		state.lastUsed = time.Now()
		return state, nil
	}
	if len(s.active) >= maxSessions {
		var oldest *sessionState
		for _, candidate := range s.active {
			busy := false
			for _, req := range candidate.requests {
				if req.pending {
					busy = true
					break
				}
			}
			if !busy && (oldest == nil || candidate.lastUsed.Before(oldest.lastUsed)) {
				oldest = candidate
			}
		}
		if oldest == nil {
			return nil, errors.New("too many tracked sessions")
		}
		delete(s.active, oldest.session.ID)
	}
	// Sequences start at the clock so a client's cursor stays valid after a
	// restart or an eviction.
	state := &sessionState{session: session, offset: transcriptEnd(session), next: uint64(time.Now().UnixMilli()), requests: make(map[string]requestState), lastUsed: time.Now()}
	s.restore(state)
	s.active[session.ID] = state
	return state, nil
}
func transcriptEnd(session sessions.Session) int64 {
	if stat, err := os.Stat(session.TranscriptPath); err == nil {
		return stat.Size()
	}
	return 0
}
func (state *sessionState) append(event Event) {
	state.next++
	event.Sequence = state.next
	event.SessionID = state.session.ID
	if event.Timestamp == "" {
		event.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if len(event.Text) > maxText {
		event.Text = event.Text[:maxText]
		for !utf8.ValidString(event.Text) && len(event.Text) > 0 {
			event.Text = event.Text[:len(event.Text)-1]
		}
		event.Truncated = true
	}
	if len(state.events) == maxEvents {
		copy(state.events, state.events[1:])
		state.events = state.events[:maxEvents-1]
	}
	state.events = append(state.events, event)
}
func makeID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:], nil
}
func (s *Service) send(w http.ResponseWriter, r *http.Request) {
	session, ok := s.resolve(w, r)
	if !ok {
		return
	}
	var request struct {
		Message   string `json:"message"`
		MessageID string `json:"message_id"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32*1024))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&request); err != nil {
		fail(w, 400, "invalid message body")
		return
	}
	if dec.Decode(new(any)) != io.EOF {
		fail(w, 400, "expected one JSON object")
		return
	}
	if strings.TrimSpace(request.Message) == "" || len(request.Message) > maxText || strings.HasPrefix(strings.TrimSpace(request.Message), "/") {
		fail(w, 400, "message must be nonempty text up to 8192 bytes; slash commands unsupported")
		return
	}
	s.deliver(w, r, session, request.MessageID, request.Message, "next")
}
func (s *Service) interrupt(w http.ResponseWriter, r *http.Request) {
	session, ok := s.resolve(w, r)
	if !ok {
		return
	}
	if session.Status != "busy" && session.Status != "waiting" {
		writeJSON(w, 200, map[string]string{"status": "already_idle"})
		return
	}
	s.deliver(w, r, session, "", "The bridge requests interruption of the current turn. Stop the current work and briefly report where it stopped. Do not start additional tools or work.", "now")
}
func (s *Service) deliver(w http.ResponseWriter, r *http.Request, session sessions.Session, id, text, priority string) {
	if id == "" {
		var err error
		id, err = makeID()
		if err != nil {
			fail(w, 500, "could not generate message ID")
			return
		}
	}
	if !messageIDPattern.MatchString(id) {
		fail(w, 400, "invalid message ID")
		return
	}
	s.mu.Lock()
	state, err := s.stateLocked(session)
	if err != nil {
		s.mu.Unlock()
		fail(w, 429, err.Error())
		return
	}
	digest := sha256.Sum256([]byte(text))
	if old, exists := state.requests[id]; exists {
		s.mu.Unlock()
		if old.digest != digest {
			fail(w, 409, "message ID already used")
			return
		}
		writeJSON(w, 200, map[string]string{"message_id": id, "status": "previously_submitted"})
		return
	}
	if len(state.requests) >= maxEvents {
		oldestID := ""
		var oldest uint64
		for key, req := range state.requests {
			if !req.pending && (oldestID == "" || req.order < oldest) {
				oldestID = key
				oldest = req.order
			}
		}
		if oldestID == "" {
			s.mu.Unlock()
			fail(w, 429, "too many concurrent messages")
			return
		}
		delete(state.requests, oldestID)
	}
	// Nothing is sent unless it is on record first.
	record := auditRecord{Kind: "send", Client: clientName(r), SessionID: session.ID, SessionName: session.Name, MessageID: id, Text: text}
	if err := errors.Join(s.record(record), s.remember(session.ID, id, digest)); err != nil {
		s.mu.Unlock()
		log.Printf("cc-bridge: could not record submission: %v", err)
		fail(w, 500, "could not record the message; it was not sent")
		return
	}
	state.ordinal++
	state.requests[id] = requestState{digest: digest, pending: true, order: state.ordinal}
	state.append(Event{Type: "submission", MessageID: id, Status: "accepted"})
	s.mu.Unlock()
	target := transport.Target{PID: session.PID, SessionID: session.ID, SocketPath: session.SocketPath, ProcStart: session.ProcStart, PIDDomain: session.PIDDomain}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	// A failed write may have reached the target. Retain the ID to prevent blind retries.
	err = s.native.Send(ctx, target, id, withReplyInstruction(text, id), priority)
	record.Kind, record.Text, record.Status = "send_result", "", "sent"
	if err != nil {
		record.Status = "unknown"
	}
	if recordErr := s.record(record); recordErr != nil {
		log.Printf("cc-bridge: could not record delivery status: %v", recordErr)
	}
	s.mu.Lock()
	reqState := state.requests[id]
	reqState.pending = false
	state.requests[id] = reqState
	if err != nil {
		state.append(Event{Type: "submission", MessageID: id, Status: "unknown"})
	} else {
		state.append(Event{Type: "submission", MessageID: id, Status: "sent"})
	}
	s.mu.Unlock()
	if err != nil {
		writeJSON(w, 502, map[string]string{"message_id": id, "status": "unknown", "error": "native send failed"})
		return
	}
	writeJSON(w, 202, map[string]string{"message_id": id, "status": "sent"})
}
func (s *Service) receive(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case incoming, ok := <-s.native.Incoming():
			if !ok {
				return
			}
			s.accept(ctx, incoming)
		}
	}
}

func sameAddress(a, b string) bool {
	return a != "" && (a == b || (runtime.GOOS == "windows" && strings.EqualFold(a, b)))
}

// sender finds the observed session a callback came from. After a restart or an
// eviction it is rediscovered from the registry. The caller holds no lock.
func (s *Service) sender(ctx context.Context, incoming transport.Incoming) *sessionState {
	address := strings.TrimPrefix(incoming.From, "uds:")
	// Some native status receipts lack a sender address. Attribute only a unique,
	// known submission.
	receipt := incoming.From == "" && incoming.Type == "peer_message_status" && incoming.MessageID != ""
	s.mu.Lock()
	var matched []*sessionState
	for _, state := range s.active {
		_, known := state.requests[incoming.MessageID]
		if sameAddress(address, state.session.SocketPath) || (receipt && known) {
			matched = append(matched, state)
		}
	}
	s.mu.Unlock()
	if len(matched) == 1 {
		return matched[0]
	}
	if len(matched) > 1 || (address == "" && !receipt) {
		return nil
	}
	all, err := s.registry.List(ctx)
	if err != nil {
		return nil
	}
	ids := map[string]bool{}
	if receipt {
		ids = s.sessionsFor(incoming.MessageID)
		if len(ids) != 1 {
			return nil
		}
	}
	for _, session := range all {
		if sameAddress(address, session.SocketPath) || ids[session.ID] {
			s.mu.Lock()
			defer s.mu.Unlock()
			state, err := s.stateLocked(session)
			if err != nil {
				return nil
			}
			return state
		}
	}
	return nil
}

func (s *Service) accept(ctx context.Context, incoming transport.Incoming) {
	state := s.sender(ctx, incoming)
	record := auditRecord{Kind: "reply", MessageID: incoming.MessageID, Text: incoming.Text, Truncated: incoming.Truncated}
	if state != nil {
		s.mu.Lock()
		event := Event{Type: incoming.Type, MessageID: incoming.MessageID, Text: incoming.Text, Status: incoming.Status, Truncated: incoming.Truncated}
		_, correlated := state.requests[incoming.MessageID]
		if incoming.Type == "user" {
			event.Status = "received"
			correlated = false
			const replyPrefix = "cc-bridge-reply:"
			if line, body, ok := strings.Cut(incoming.Text, "\n"); ok && strings.HasPrefix(line, replyPrefix) {
				replyID := strings.TrimSpace(strings.TrimPrefix(line, replyPrefix))
				if _, exists := state.requests[replyID]; exists {
					event.ReplyTo, event.Status, event.Text = replyID, "processed", body
					record.ReplyTo, correlated = replyID, true
				}
			}
		}
		record.SessionID, record.SessionName = state.session.ID, state.session.Name
		if s.transcript || correlated {
			state.append(event)
		}
		s.mu.Unlock()
	}
	if incoming.Type == "user" {
		if err := s.record(record); err != nil {
			log.Printf("cc-bridge: could not record reply: %v", err)
		}
	}
}

func (s *Service) snapshot(ctx context.Context, session sessions.Session, after uint64) ([]Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state, err := s.stateLocked(session)
	if err != nil {
		return nil, err
	}
	if session.TranscriptPath != "" {
		events, offset, err := sessions.ReadTranscript(ctx, session, state.offset)
		if err == nil {
			state.offset = offset
			for _, e := range events {
				status := e.Role
				if e.MessageID != "" && e.Role == "user" {
					if _, exists := state.requests[e.MessageID]; exists {
						status = "delivered"
					}
				}
				if !s.transcript {
					if status != "delivered" {
						continue
					}
					e.Text = ""
				}
				state.append(Event{Type: "transcript_" + e.Type, MessageID: e.MessageID, Text: e.Text, Timestamp: e.Timestamp, Status: status})
			}
		}
	}
	output := make([]Event, 0, len(state.events))
	for _, event := range state.events {
		if event.Sequence > after {
			output = append(output, event)
		}
	}
	return output, nil
}
func cursor(r *http.Request) uint64 {
	raw := r.URL.Query().Get("after")
	if raw == "" {
		raw = r.Header.Get("Last-Event-ID")
	}
	n, _ := strconv.ParseUint(raw, 10, 64)
	return n
}
func (s *Service) messages(w http.ResponseWriter, r *http.Request) {
	session, ok := s.resolve(w, r)
	if !ok {
		return
	}
	events, err := s.snapshot(r.Context(), session, cursor(r))
	if err != nil {
		fail(w, 429, err.Error())
		return
	}
	writeJSON(w, 200, events)
}
func (s *Service) stream(w http.ResponseWriter, r *http.Request) {
	session, ok := s.resolve(w, r)
	if !ok {
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		fail(w, 500, "stream unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)
	flusher.Flush()
	after := cursor(r)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		events, err := s.snapshot(r.Context(), session, after)
		if err != nil {
			return
		}
		for _, event := range events {
			data, _ := json.Marshal(event)
			if _, err = fmt.Fprintf(w, "id: %d\nevent: message\ndata: %s\n\n", event.Sequence, data); err != nil {
				return
			}
			after = event.Sequence
		}
		if len(events) == 0 {
			if _, err = fmt.Fprint(w, ": heartbeat\n\n"); err != nil {
				return
			}
		}
		flusher.Flush()
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			session, err = s.registry.Resolve(r.Context(), session.ID)
			if err != nil {
				return
			}
		}
	}
}
