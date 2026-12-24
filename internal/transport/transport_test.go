package transport

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

const testName = "0123456789abcdef0123456789abcdef"

func TestNativeRoundTrip(t *testing.T) {
	dir := t.TempDir()
	client, err := New(dir, testName)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	target := testTarget(t, client.address)
	const text = "integration simulator message"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Send(ctx, target, "sample-message", text, "next"); err != nil {
		t.Fatal(err)
	}
	select {
	case msg := <-client.Incoming():
		if msg.Type != "user" || msg.MessageID != "sample-message" || msg.From != "uds:"+client.address || msg.Text != text || msg.SessionID != target.SessionID {
			t.Fatalf("unexpected native message: %+v", msg)
		}
	case <-ctx.Done():
		t.Fatal("native message was not received")
	}

	target.SocketPath = "invalid native address"
	if err := client.Send(ctx, target, "invalid-target", text, "next"); err == nil {
		t.Fatal("invalid socket target was accepted")
	}
}

func TestClientClose(t *testing.T) {
	client, err := New(t.TempDir(), testName)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if _, ok := <-client.Incoming(); ok {
		t.Fatal("incoming channel was not closed")
	}
	err = client.Send(context.Background(), Target{SessionID: "session"}, "id", "text", "next")
	if err == nil {
		t.Fatal("send succeeded after closure")
	}
}

func TestIncomingReceiptCorrelation(t *testing.T) {
	var receipt frame
	if err := json.Unmarshal([]byte(`{"type":"control","subtype":"peer_message_status","msg_id":"receipt","orig_msg_id":"original","status":"delivered"}`), &receipt); err != nil {
		t.Fatal(err)
	}
	msg, ok := asIncoming(receipt)
	if !ok || msg.Type != "peer_message_status" || msg.MessageID != "original" || msg.Status != "delivered" {
		t.Fatalf("unexpected receipt: %+v", msg)
	}
}

func TestUnauthenticatedCallback(t *testing.T) {
	if !requiresAuth() {
		t.Skip("native Unix transport uses socket ownership and permission checks")
	}
	client, err := New(t.TempDir(), testName)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	conn, err := dial(context.Background(), client.address)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	encoder := json.NewEncoder(conn)
	if err := encoder.Encode(frame{Type: "auth", Token: "Invalid authentication token"}); err != nil {
		t.Fatal(err)
	}
	err = encoder.Encode(frame{Type: "user", MessageID: "invalid-auth", Message: &message{Role: "user", Content: "should not be delivered"}})
	if err != nil && !errors.Is(err, os.ErrClosed) {
		t.Log("receiver closed the rejected connection")
	}
	select {
	case msg := <-client.Incoming():
		t.Fatalf("unauthenticated frame delivered: %+v", msg)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestUnsupportedFrameVersion(t *testing.T) {
	_, ok := asIncoming(frame{Version: 2, Type: "user", Message: &message{Role: "user", Content: "future protocol"}})
	if ok {
		t.Fatal("unknown message protocol was accepted")
	}
}

func TestIncomingTextIsBounded(t *testing.T) {
	text := strings.Repeat("a", maxRetainedTextBytes-1) + "😀" + "tail"
	msg, ok := asIncoming(frame{Type: "user", Message: &message{Role: "user", Content: text}})
	if !ok || !msg.Truncated || len(msg.Text) > maxRetainedTextBytes || !utf8.ValidString(msg.Text) {
		t.Fatal("overlong incoming text was not safely truncated")
	}
}
