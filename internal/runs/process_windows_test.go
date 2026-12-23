//go:build windows

package runs

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestCancelTerminatesChildProcess(t *testing.T) {
	m := testManager(t, Profile{}, "spawn")
	run, err := m.Start("collect", "test")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(m.config.Profiles["collect"].WorkDir, "child.pid")
	deadline := time.Now().Add(5 * time.Second)
	var childPID uint64
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err == nil {
			childPID, err = strconv.ParseUint(string(data), 10, 32)
			if err == nil {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if childPID == 0 {
		t.Fatal("helper child did not start")
	}
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(childPID))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(handle)
	if _, err = m.Cancel(run.ID); err != nil {
		t.Fatal(err)
	}
	run = awaitRun(t, m, run.ID)
	if run.Status != "canceled" {
		t.Fatal(run)
	}
	result, err := windows.WaitForSingleObject(handle, 2000)
	if err != nil || result != windows.WAIT_OBJECT_0 {
		t.Fatalf("descendant still running: result=%d error=%v", result, err)
	}
}
