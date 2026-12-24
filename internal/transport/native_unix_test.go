//go:build linux || darwin

package transport

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func testTarget(t *testing.T, path string) Target {
	t.Helper()
	// Targets must be named after their process, unlike the bridge's callback.
	link := filepath.Join(filepath.Dir(path), strconv.Itoa(os.Getpid())+".sock")
	if err := os.Link(path, link); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(link) })
	return Target{PID: os.Getpid(), SessionID: "test-session", SocketPath: link}
}
