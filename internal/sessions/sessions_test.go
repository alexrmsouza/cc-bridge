package sessions

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const fixtureID = "12345678-1234-4abc-8abc-0123456789ab"

func makeTranscript(t *testing.T, body string) Session {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "projects", "sample")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, fixtureID+".jsonl")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return Session{ID: fixtureID, TranscriptPath: path}
}

func TestReadTranscriptIncrementally(t *testing.T) {
	peer := `{"type":"user","sessionId":"` + fixtureID + `","isMeta":true,"origin":{"kind":"peer","body":"hello","msg_id":"test-message"},"message":{"role":"user","content":"internal instructions"}}` + "\n"
	user := `{"type":"user","sessionId":"` + fixtureID + `","message":{"role":"user","content":"regular message"}}` + "\n"
	assistant := `{"type":"assistant","sessionId":"` + fixtureID + `","message":{"role":"assistant","content":[{"type":"thinking","text":"secret"},{"type":"text","text":"reply"},{"type":"tool_use","text":"secret"}]}}`
	session := makeTranscript(t, peer+user+assistant)
	events, cursor, err := ReadTranscript(context.Background(), session, 0)
	if err != nil || len(events) != 2 || cursor != int64(len(peer+user)) {
		t.Fatalf("first batch: %#v %d %v", events, cursor, err)
	}
	if events[0].Text != "hello" || events[0].MessageID != "test-message" || events[1].Text != "regular message" {
		t.Fatalf("wrong events: %#v", events)
	}
	f, err := os.OpenFile(session.TranscriptPath, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString("\n")
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	events, offset, err := ReadTranscript(context.Background(), session, cursor)
	if err != nil || len(events) != 1 || events[0].Text != "reply" || offset != int64(len(peer+user+assistant+"\n")) {
		t.Fatalf("second batch: %#v %d %v", events, offset, err)
	}
}

func TestTranscriptFiltersAndLargeRecords(t *testing.T) {
	other := `{"type":"assistant","sessionId":"00000000-0000-0000-0000-000000000000","message":{"role":"assistant","content":"secret"}}` + "\n"
	sidechain := `{"type":"assistant","isSidechain":true,"sessionId":"` + fixtureID + `","message":{"role":"assistant","content":"secret"}}` + "\n"
	blob := strings.Repeat("x", maxTranscriptLine+1) + "\n"
	queued := `{"type":"attachment","sessionId":"` + fixtureID + `","attachment":{"type":"queued_command","prompt":"during turn","origin":{"kind":"peer","msg_id":"queued-id"}}}` + "\n"
	session := makeTranscript(t, other+sidechain+blob+queued)
	events, cursor, err := ReadTranscript(context.Background(), session, 0)
	if err != nil || len(events) != 1 || cursor != int64(len(other+sidechain+blob+queued)) {
		t.Fatalf("events=%#v cursor=%d err=%v", events, cursor, err)
	}
	if events[0].Text != "during turn" || events[0].MessageID != "queued-id" {
		t.Fatalf("bad queued event %#v", events[0])
	}
}

func TestRegistryAllowAndMissing(t *testing.T) {
	empty := Registry{Dir: t.TempDir(), Allow: []string{"allowed"}}
	if empty.allowed(Session{Name: "not allowed", ID: "other"}) || !empty.allowed(Session{Name: "allowed"}) || (Registry{}).allowed(Session{Name: "unlisted"}) || !(Registry{Allow: []string{"*"}}).allowed(Session{Name: "any"}) {
		t.Fatal("allow list mismatch")
	}
	list, err := empty.List(context.Background())
	if err != nil || len(list) != 0 {
		t.Fatalf("list=%#v err=%v", list, err)
	}
}

func TestRegistryRejectsUnsafeRecords(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "sessions")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	rec := record{PID: 1, ID: fixtureID, Name: "fake", SocketPath: "arbitrary-target", Protocol: 1, ProcStart: "1"}
	payload, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"1.json", "01.json", "not-a-pid.json"} {
		if err := os.WriteFile(filepath.Join(dir, name), payload, 0600); err != nil {
			t.Fatal(err)
		}
	}
	list, err := (Registry{Dir: root, Allow: []string{"*"}}).List(context.Background())
	if err != nil || len(list) != 0 {
		t.Fatalf("unexpected records %#v %v", list, err)
	}
}

func TestTranscriptPathDiscovery(t *testing.T) {
	root := t.TempDir()
	cwd := filepath.Join(root, "my-work")
	dir := filepath.Join(root, "projects", projectSlugPattern.ReplaceAllString(cwd, "-"))
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, fixtureID+".jsonl")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if found := findTranscript(root, cwd, fixtureID); found != path {
		t.Fatalf("got %s", found)
	}
}
