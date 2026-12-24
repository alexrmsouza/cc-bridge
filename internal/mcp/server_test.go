package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func exchange(t *testing.T, handler http.HandlerFunc, lines ...string) []map[string]any {
	t.Helper()
	api := httptest.NewServer(handler)
	defer api.Close()
	var out bytes.Buffer
	if err := Serve(context.Background(), strings.NewReader(strings.Join(lines, "\n")+"\n"), &out, api.URL, "client-token"); err != nil {
		t.Fatal(err)
	}
	var replies []map[string]any
	decoder := json.NewDecoder(&out)
	for decoder.More() {
		var reply map[string]any
		if err := decoder.Decode(&reply); err != nil {
			t.Fatal(err)
		}
		replies = append(replies, reply)
	}
	return replies
}

func toolText(t *testing.T, reply map[string]any) (string, bool) {
	t.Helper()
	result := reply["result"].(map[string]any)
	return result["content"].([]any)[0].(map[string]any)["text"].(string), result["isError"].(bool)
}

func TestHandshakeAndTools(t *testing.T) {
	replies := exchange(t, func(http.ResponseWriter, *http.Request) { t.Error("no API call expected") },
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"unknown"}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"nothing"}}`,
		`not json`,
	)
	if len(replies) != 5 {
		t.Fatal(replies)
	}
	if replies[0]["result"].(map[string]any)["protocolVersion"] != "2025-06-18" {
		t.Fatal(replies[0])
	}
	if got := len(replies[1]["result"].(map[string]any)["tools"].([]any)); got != len(tools) {
		t.Fatal(got)
	}
	for _, reply := range replies[2:] {
		if reply["error"] == nil {
			t.Fatal(reply)
		}
	}
}

func TestToolsCallTheAPI(t *testing.T) {
	var seen []string
	replies := exchange(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer client-token" {
			t.Error("token not sent")
		}
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		seen = append(seen, r.Method+" "+r.URL.RequestURI()+" "+body["message"])
		if strings.HasPrefix(r.URL.Path, "/runs") {
			w.WriteHeader(403)
		}
		w.Write([]byte(`{"ok":true}`))
	},
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"send_message","arguments":{"session_id":"abc","message":"hi"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"read_events","arguments":{"session_id":"abc","after":7}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"start_run","arguments":{"profile":"p","message":"go"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"get_session","arguments":{"session_id":"../runs"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"get_run","arguments":{}}}`,
	)
	want := []string{"POST /sessions/abc/messages hi", "GET /sessions/abc/messages?after=7 ", "POST /runs go"}
	if strings.Join(seen, "|") != strings.Join(want, "|") {
		t.Fatal(seen)
	}
	for index, failed := range []bool{false, false, true, true, true} {
		if _, isError := toolText(t, replies[index]); isError != failed {
			t.Fatal(index, replies[index])
		}
	}
}

func TestGetReplyWaits(t *testing.T) {
	previous := pollInterval
	pollInterval = time.Millisecond
	defer func() { pollInterval = previous }()
	polls := 0
	replies := exchange(t, func(w http.ResponseWriter, _ *http.Request) {
		polls++
		events := `[{"message_id":"mine","status":"sent"},{"message_id":"other"}]`
		if polls == 3 {
			events = `[{"message_id":"mine","status":"sent"},{"message_id":"other"},{"reply_to":"mine","text":"done"}]`
		}
		w.Write([]byte(events))
	}, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_reply","arguments":{"session_id":"abc","message_id":"mine","wait_seconds":5}}}`)
	text, isError := toolText(t, replies[0])
	if isError || polls != 3 || !strings.Contains(text, `"replied":true`) || !strings.Contains(text, "done") || strings.Contains(text, "other") {
		t.Fatal(polls, text)
	}
}
