//go:build windows

package transport

import (
	"os"
	"testing"
)

func testTarget(t *testing.T, path string) Target {
	t.Helper()
	start, err := processStart(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	domain, err := localPIDDomain()
	if err != nil {
		t.Fatal(err)
	}
	return Target{PID: os.Getpid(), SessionID: "test-session", SocketPath: path, ProcStart: start, PIDDomain: domain}
}

func TestKeyRegistrationLifecycle(t *testing.T) {
	dir := t.TempDir()
	client, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	path := keyFile(dir, os.Getpid(), client.address)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("registration was not created: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("registration remained after closure: %v", err)
	}
}

func TestRejectStaleTargetProcess(t *testing.T) {
	dir := t.TempDir()
	client, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	target := testTarget(t, client.address)
	target.ProcStart = "invalid process start"
	if _, err := validateTarget(dir, target); err == nil {
		t.Fatal("stale target was not rejected")
	}
}
