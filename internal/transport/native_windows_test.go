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
	client, err := New(dir, testName)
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
	client, err := New(dir, testName)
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

func TestStableAddressAcrossRestarts(t *testing.T) {
	dir := t.TempDir()
	first, err := New(dir, testName)
	if err != nil {
		t.Fatal(err)
	}
	address := first.address
	if !pipePattern.MatchString(address) {
		t.Fatal("address is not one Claude Code accepts", address)
	}
	if _, err := New(dir, testName); err == nil {
		t.Fatal("a second bridge took over a live address")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	// A crashed bridge leaves its key behind under another process ID.
	stale := keyFile(dir, 999999, address)
	if err := os.WriteFile(stale, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	second, err := New(dir, testName)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if second.address != address {
		t.Fatal("address changed across restarts", address, second.address)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("stale key was not removed", err)
	}
}
