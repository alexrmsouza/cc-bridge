package sessions

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsRegistryLiveIdentity(t *testing.T) {
	pid := os.Getpid()
	var start, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(windows.CurrentProcess(), &start, &exit, &kernel, &user); err != nil {
		t.Fatal(err)
	}
	identity := strconv.FormatUint(uint64(start.HighDateTime)<<32|uint64(start.LowDateTime), 10)
	root := t.TempDir()
	dir := filepath.Join(root, "sessions")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	rec := record{PID: pid, ID: fixtureID, Name: "testing", ProcStart: identity, PIDDomain: localPIDDomain(), Protocol: 1, SocketPath: `\\.\pipe\LOCAL\cc-msg-0123456789abcdef0123456789abcdef`}
	path := filepath.Join(dir, strconv.Itoa(pid)+".json")
	payload, _ := json.Marshal(rec)
	if err := os.WriteFile(path, payload, 0600); err != nil {
		t.Fatal(err)
	}
	r := Registry{Dir: root, Allow: []string{"testing"}}
	found, err := r.Resolve(context.Background(), "testing")
	if err != nil || found.ID != fixtureID || found.PID != pid {
		t.Fatalf("found=%#v err=%v", found, err)
	}
	rec.ProcStart = "1"
	payload, _ = json.Marshal(rec)
	if err := os.WriteFile(path, payload, 0600); err != nil {
		t.Fatal(err)
	}
	list, err := r.List(context.Background())
	if err != nil || len(list) != 0 {
		t.Fatalf("stale record accepted: %#v %v", list, err)
	}
}

func TestWindowsSocketShape(t *testing.T) {
	valid := `\\.\pipe\LOCAL\cc-msg-f3ee3c179214402a4add36b3bd1bdcb5`
	if !validSocket(valid, 1) {
		t.Fatal("valid native pipe rejected")
	}
	for _, path := range []string{`\\remote\pipe\LOCAL\cc-msg-f3ee3c179214402a4add36b3bd1bdcb5`, `\\.\pipe\malicious`, `C:\somefile`} {
		if validSocket(path, 1) {
			t.Fatalf("unsafe pipe accepted: %s", path)
		}
	}
}
