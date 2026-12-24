package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const maxWaitSeconds = 50

var errUnknownTool = errors.New("unknown tool")

// pollInterval is a variable so tests do not wait for real seconds.
var pollInterval = time.Second

type arguments struct {
	SessionID   string `json:"session_id,omitempty"`
	RunID       string `json:"run_id,omitempty"`
	Message     string `json:"message,omitempty"`
	MessageID   string `json:"message_id,omitempty"`
	Profile     string `json:"profile,omitempty"`
	After       uint64 `json:"after,omitempty"`
	WaitSeconds int    `json:"wait_seconds,omitempty"`
}

type tool struct {
	name, description  string
	required, optional []string
}

var tools = []tool{
	{"list_sessions", "List the Claude Code sessions the bridge allows.", nil, nil},
	{"get_session", "Get one session's status.", []string{"session_id"}, nil},
	{"send_message", "Send an instruction to a session. Returns a message_id to pass to get_reply. Reuse the same message_id only to retry the same message.", []string{"session_id", "message"}, []string{"message_id"}},
	{"get_reply", "Get the events of one sent message, including the reply (reply_to) once it arrives.", []string{"session_id", "message_id"}, []string{"wait_seconds"}},
	{"read_events", "Read a session's recent events. Pass the last sequence seen as after.", []string{"session_id"}, []string{"after"}},
	{"interrupt_session", "Ask a busy session to stop its current work.", []string{"session_id"}, nil},
	{"list_profiles", "List stateless run profiles.", nil, nil},
	{"start_run", "Start a stateless run from a profile.", []string{"profile", "message"}, nil},
	{"list_runs", "List recent stateless runs.", nil, nil},
	{"get_run", "Get a run's status and result.", []string{"run_id"}, nil},
	{"cancel_run", "Cancel a running run.", []string{"run_id"}, nil},
}

var properties = map[string]map[string]any{
	"session_id":   {"type": "string", "description": "Exact ID from list_sessions."},
	"run_id":       {"type": "string"},
	"message":      {"type": "string"},
	"message_id":   {"type": "string", "pattern": "^[a-zA-Z0-9_-]{1,80}$"},
	"profile":      {"type": "string", "description": "Name from list_profiles."},
	"after":        {"type": "integer", "minimum": 0},
	"wait_seconds": {"type": "integer", "minimum": 0, "maximum": maxWaitSeconds, "description": "Wait this long for the reply."},
}

func toolList() []any {
	list := make([]any, 0, len(tools))
	for _, t := range tools {
		fields := map[string]any{}
		for _, name := range slices.Concat(t.required, t.optional) {
			fields[name] = properties[name]
		}
		schema := map[string]any{"type": "object", "properties": fields, "additionalProperties": false}
		if len(t.required) > 0 {
			schema["required"] = t.required
		}
		list = append(list, map[string]any{"name": t.name, "description": t.description, "inputSchema": schema})
	}
	return list
}

func (s *server) call(ctx context.Context, name string, raw json.RawMessage) (string, error) {
	index := slices.IndexFunc(tools, func(t tool) bool { return t.name == name })
	if index < 0 {
		return "", errUnknownTool
	}
	var args arguments
	if len(raw) > 0 {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&args); err != nil {
			return "", fmt.Errorf("invalid arguments: %w", err)
		}
	}
	values := map[string]string{"session_id": args.SessionID, "run_id": args.RunID, "message": args.Message, "message_id": args.MessageID, "profile": args.Profile}
	for _, field := range tools[index].required {
		if strings.TrimSpace(values[field]) == "" {
			return "", errors.New(field + " is required")
		}
	}
	// IDs become path segments, so dot segments must not change the route.
	for _, id := range []string{args.SessionID, args.RunID} {
		if id != "" && !idPattern.MatchString(id) {
			return "", errors.New("invalid ID")
		}
	}
	session := "/sessions/" + args.SessionID
	run := "/runs/" + args.RunID
	switch name {
	case "list_sessions":
		return s.api(ctx, "GET", "/sessions", nil)
	case "get_session":
		return s.api(ctx, "GET", session, nil)
	case "send_message":
		return s.api(ctx, "POST", session+"/messages", map[string]string{"message": args.Message, "message_id": args.MessageID})
	case "get_reply":
		return s.reply(ctx, session, args.MessageID, args.WaitSeconds)
	case "read_events":
		return s.api(ctx, "GET", session+"/messages?after="+url.QueryEscape(strconv.FormatUint(args.After, 10)), nil)
	case "interrupt_session":
		return s.api(ctx, "POST", session+"/interrupt", nil)
	case "list_profiles":
		return s.api(ctx, "GET", "/profiles", nil)
	case "start_run":
		return s.api(ctx, "POST", "/runs", map[string]string{"profile": args.Profile, "message": args.Message})
	case "list_runs":
		return s.api(ctx, "GET", "/runs", nil)
	case "get_run":
		return s.api(ctx, "GET", run, nil)
	default:
		return s.api(ctx, "POST", run+"/cancel", nil)
	}
}

var idPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,80}$`)

func (s *server) reply(ctx context.Context, session, messageID string, wait int) (string, error) {
	deadline := time.Now().Add(time.Duration(min(max(wait, 0), maxWaitSeconds)) * time.Second)
	for {
		body, err := s.api(ctx, "GET", session+"/messages", nil)
		if err != nil {
			return "", err
		}
		var events []map[string]any
		if err := json.Unmarshal([]byte(body), &events); err != nil {
			return "", errors.New("unexpected response from the bridge")
		}
		matched := []map[string]any{}
		replied := false
		for _, event := range events {
			if event["reply_to"] == messageID {
				replied = true
			} else if event["message_id"] != messageID {
				continue
			}
			matched = append(matched, event)
		}
		if replied || !time.Now().Before(deadline) {
			result, err := json.Marshal(map[string]any{"replied": replied, "events": matched})
			return string(result), err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

func (s *server) api(ctx context.Context, method, path string, body any) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return "", err
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.base+path, reader)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("bridge unreachable: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxResponseBytes {
		return "", errors.New("bridge response is too large")
	}
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	return strings.TrimSpace(string(data)), nil
}
