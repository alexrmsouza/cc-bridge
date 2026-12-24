package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alexrmsouza/cc-bridge/internal/sessions"
	"github.com/alexrmsouza/cc-bridge/internal/store"
	"github.com/alexrmsouza/cc-bridge/internal/transport"
)

const testSession = "11111111-2222-4333-8444-555555555555"

var fullClient = []Client{testClient("default", testToken, Scopes...)}

func readEvents(t *testing.T, s *Service) []Event {
	t.Helper()
	response := call(s, "GET", "/sessions/"+testSession+"/messages", "", testToken)
	var events []Event
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &events) != nil {
		t.Fatal(response.Code, response.Body)
	}
	return events
}

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(time.Millisecond)
	}
}

func send(t *testing.T, s *Service, id string) {
	t.Helper()
	body := `{"message":"please report","message_id":"` + id + `"}`
	if response := call(s, "POST", "/sessions/"+testSession+"/messages", body, testToken); response.Code != 202 {
		t.Fatal(response.Code, response.Body)
	}
}

func auditLines(t *testing.T, log *store.Log) []auditRecord {
	t.Helper()
	var records []auditRecord
	if err := log.Each(func(line []byte) {
		var record auditRecord
		if err := json.Unmarshal(line, &record); err != nil {
			t.Error(err)
		}
		records = append(records, record)
	}); err != nil {
		t.Fatal(err)
	}
	return records
}

func TestAuditRecordsSendAndReply(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	native := &testTransport{in: make(chan transport.Incoming)}
	audit := store.NewLog(filepath.Join(t.TempDir(), "audit.jsonl"), 1<<20, 1)
	reg := testRegistry{sessions.Session{ID: testSession, Name: "worker", SocketPath: "pipe"}}
	s := New(ctx, Options{Registry: reg, Native: native, Clients: fullClient, Audit: audit})
	send(t, s, "audited")
	native.in <- transport.Incoming{Type: "user", From: "uds:pipe", Text: "cc-bridge-reply:audited\nall done"}
	waitFor(t, func() bool { return len(auditLines(t, audit)) == 3 })
	records := auditLines(t, audit)
	sent, result, reply := records[0], records[1], records[2]
	if sent.Kind != "send" || sent.Client != "default" || sent.SessionID != testSession || sent.SessionName != "worker" || sent.Text != "please report" || sent.Time == "" {
		t.Fatalf("send record: %+v", sent)
	}
	if result.Kind != "send_result" || result.Status != "sent" || result.Text != "" {
		t.Fatalf("result record: %+v", result)
	}
	if reply.Kind != "reply" || reply.ReplyTo != "audited" || reply.SessionID != testSession || !strings.Contains(reply.Text, "all done") {
		t.Fatalf("reply record: %+v", reply)
	}
}

type brokenLog struct{}

func (brokenLog) Append(any) error { return errors.New("disk full") }

func TestNothingIsSentWithoutARecord(t *testing.T) {
	native := &testTransport{in: make(chan transport.Incoming)}
	s := New(context.Background(), Options{Registry: testRegistry{sessions.Session{ID: testSession}}, Native: native, Clients: fullClient, Audit: brokenLog{}, Runs: &fakeRunManager{}})
	if got := call(s, "POST", "/sessions/"+testSession+"/messages", `{"message":"hello"}`, testToken).Code; got != 500 {
		t.Fatal(got)
	}
	if got := call(s, "POST", "/runs", `{"profile":"collect","message":"hello"}`, testToken).Code; got != 500 {
		t.Fatal(got)
	}
	if len(native.messages) != 0 {
		t.Fatal("unrecorded message was sent")
	}
}

func TestScopesAndRevocation(t *testing.T) {
	const reader, sender, runner = "reader-token-123456", "sender-token-123456", "runner-token-123456"
	options := Options{
		Registry: testRegistry{sessions.Session{ID: testSession}},
		Native:   &testTransport{in: make(chan transport.Incoming)},
		Runs:     &fakeRunManager{},
		Clients:  []Client{testClient("reader", reader, ScopeRead), testClient("sender", sender, ScopeSend), testClient("runner", runner, ScopeRun)},
	}
	s := New(context.Background(), options)
	session := "/sessions/" + testSession
	routes := []struct {
		method, path, body string
		scope              Scope
	}{
		{"GET", "/sessions", "", ScopeRead},
		{"GET", session, "", ScopeRead},
		{"GET", session + "/messages", "", ScopeRead},
		{"GET", "/profiles", "", ScopeRead},
		{"GET", "/runs", "", ScopeRead},
		{"GET", "/runs/none", "", ScopeRead},
		{"POST", session + "/messages", `{"message":"hello"}`, ScopeSend},
		{"POST", session + "/interrupt", "", ScopeSend},
		{"POST", "/runs", `{"profile":"collect","message":"hello"}`, ScopeRun},
		{"POST", "/runs/none/cancel", "", ScopeRun},
	}
	for _, client := range []struct {
		token string
		scope Scope
	}{{reader, ScopeRead}, {sender, ScopeSend}, {runner, ScopeRun}} {
		for _, route := range routes {
			code := call(s, route.method, route.path, route.body, client.token).Code
			if (code == 403) != (route.scope != client.scope) || code == 401 {
				t.Errorf("%s client on %s %s: %d", client.scope, route.method, route.path, code)
			}
		}
		if code := call(s, "GET", "/health", "", client.token).Code; code != 200 {
			t.Error(code)
		}
	}
	options.Clients = options.Clients[1:]
	revoked := New(context.Background(), options)
	if got := call(revoked, "GET", "/sessions", "", reader).Code; got != 401 {
		t.Fatal("revoked token still works", got)
	}
	if got := call(revoked, "POST", session+"/messages", `{"message":"hello"}`, sender).Code; got != 202 {
		t.Fatal("revoking one client affected another", got)
	}
}
