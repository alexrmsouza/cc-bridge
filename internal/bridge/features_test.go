package bridge

import (
	"context"
	"testing"

	"github.com/alexrmsouza/cc-bridge/internal/sessions"
	"github.com/alexrmsouza/cc-bridge/internal/transport"
)

const testSession = "11111111-2222-4333-8444-555555555555"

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
