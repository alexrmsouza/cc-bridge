package bridge

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexrmsouza/cc-bridge/internal/sessions"
	"github.com/alexrmsouza/cc-bridge/internal/transport"
)

type testRegistry struct{ session sessions.Session }

func (r testRegistry) List(context.Context) ([]sessions.Session, error) {
	return []sessions.Session{r.session}, nil
}
func (r testRegistry) Resolve(_ context.Context, id string) (sessions.Session, error) {
	if id != r.session.ID {
		return sessions.Session{}, errors.New("unknown")
	}
	return r.session, nil
}

type testTransport struct {
	mu         sync.Mutex
	messages   []string
	priorities []string
	in         chan transport.Incoming
}

func (t *testTransport) Send(_ context.Context, _ transport.Target, id, text, priority string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.messages = append(t.messages, id+":"+text)
	t.priorities = append(t.priorities, priority)
	return nil
}
func (t *testTransport) Incoming() <-chan transport.Incoming { return t.in }

const testToken = "test-token-123456789"

func testClient(name, token string, scopes ...Scope) Client {
	return Client{Name: name, TokenSHA256: sha256.Sum256([]byte(token)), Scopes: scopes}
}

// newTest builds a service with one full-access client and the transcript on.
func newTest(ctx context.Context, reg registry, native nativeTransport, manager runManager) *Service {
	return New(ctx, Options{Registry: reg, Native: native, Runs: manager, Clients: []Client{testClient("default", testToken, Scopes...)}, Transcript: true})
}

func call(s http.Handler, method, path, body, token string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}
func TestAPI(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	native := &testTransport{in: make(chan transport.Incoming, 1)}
	s := newTest(ctx, testRegistry{sessions.Session{ID: "test-id", Name: "test", Status: "busy", SocketPath: "test-pipe"}}, native, nil)
	if got := call(s, "GET", "/sessions", "", "").Code; got != 401 {
		t.Fatalf("auth status %d", got)
	}
	if got := call(s, "GET", "/sessions/no-such", "", testToken).Code; got != 404 {
		t.Fatalf("missing status %d", got)
	}
	if got := call(s, "POST", "/sessions/test-id/messages", `{"command":"whoami"}`, testToken).Code; got != 400 {
		t.Fatalf("command status %d", got)
	}
	body := `{"message":"hello","message_id":"request-one"}`
	if got := call(s, "POST", "/sessions/test-id/messages", body, testToken).Code; got != 202 {
		t.Fatalf("send status %d", got)
	}
	if got := call(s, "POST", "/sessions/test-id/messages", body, testToken).Code; got != 200 {
		t.Fatalf("dedup status %d", got)
	}
	if got := call(s, "POST", "/sessions/test-id/messages", `{"message":"changed","message_id":"request-one"}`, testToken).Code; got != 409 {
		t.Fatalf("conflict status %d", got)
	}
	native.in <- transport.Incoming{Type: "user", From: "uds:test-pipe", Text: "cc-bridge-reply:request-one\nhello from session", MessageID: "reply-id"}
	deadline := time.Now().Add(time.Second)
	for {
		w := call(s, "GET", "/sessions/test-id/messages", "", testToken)
		var events []Event
		if err := json.Unmarshal(w.Body.Bytes(), &events); err != nil {
			t.Fatal(err)
		}
		if len(events) == 3 {
			if events[2].Text != "hello from session" || events[2].Status != "processed" || events[2].ReplyTo != "request-one" {
				t.Fatal(events)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("callback not recorded")
		}
		time.Sleep(time.Millisecond)
	}
	if got := call(s, "POST", "/sessions/test-id/interrupt", "", testToken).Code; got != 202 {
		t.Fatalf("interrupt status %d", got)
	}
	native.mu.Lock()
	defer native.mu.Unlock()
	if len(native.messages) != 2 || native.priorities[0] != "next" || native.priorities[1] != "now" {
		t.Fatal(native.messages, native.priorities)
	}
}
func TestConcurrentDuplicate(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	native := &testTransport{in: make(chan transport.Incoming)}
	s := newTest(ctx, testRegistry{sessions.Session{ID: "test", Status: "idle"}}, native, nil)
	var wg sync.WaitGroup
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code := call(s, "POST", "/sessions/test/messages", `{"message":"one","message_id":"shared"}`, testToken).Code
			if code != 200 && code != 202 {
				t.Errorf("status %d", code)
			}
		}()
	}
	wg.Wait()
	if len(native.messages) != 1 {
		t.Fatalf("sent %d times", len(native.messages))
	}
}

func TestSSE(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	native := &testTransport{in: make(chan transport.Incoming)}
	service := newTest(ctx, testRegistry{sessions.Session{ID: "test", Status: "idle"}}, native, nil)
	if got := call(service, "POST", "/sessions/test/messages", `{"message":"hello","message_id":"stream-id"}`, testToken).Code; got != 202 {
		t.Fatal(got)
	}
	var existing []Event
	if err := json.Unmarshal(call(service, "GET", "/sessions/test/messages", "", testToken).Body.Bytes(), &existing); err != nil || len(existing) != 2 {
		t.Fatal(existing, err)
	}
	server := httptest.NewServer(service)
	defer server.Close()
	streamCtx, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, server.URL+"/sessions/test/events?after="+strconv.FormatUint(existing[0].Sequence, 10), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatal(resp.StatusCode, resp.Header)
	}
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "data: ") {
			var event Event
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event); err != nil {
				t.Fatal(err)
			}
			if event.Sequence != existing[1].Sequence || event.Status != "sent" || event.MessageID != "stream-id" {
				t.Fatal(event)
			}
			return
		}
	}
	t.Fatal("no event received", scanner.Err())
}
