//go:build linux || darwin

package transport

import (
	"os"
	"testing"
)

func testTarget(t *testing.T, path string) Target {
	t.Helper()
	return Target{PID: os.Getpid(), SessionID: "test-session", SocketPath: path}
}
