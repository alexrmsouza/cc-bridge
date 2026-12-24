package store

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestLogRotatesAndStaysBounded(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := Open(dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "audit.jsonl")
	log := NewLog(path, 200, 2)
	for i := range 100 {
		if err := log.Append(map[string]string{"n": strconv.Itoa(i), "pad": strings.Repeat("x", 50)}); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Fatalf("expected the live file and two backups, got %v", entries)
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() > 300 {
			t.Fatalf("%s grew to %d bytes", entry.Name(), info.Size())
		}
		checkUserOnly(t, filepath.Join(dir, entry.Name()))
	}
	checkUserOnly(t, dir)
	var lines []string
	if err := log.Each(func(line []byte) { lines = append(lines, string(line)) }); err != nil {
		t.Fatal(err)
	}
	if len(lines) == 0 || !strings.Contains(lines[len(lines)-1], `"n":"99"`) {
		t.Fatal("newest record is missing", lines)
	}
}

func TestCallbackNameIsStable(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := Open(dir); err != nil {
		t.Fatal(err)
	}
	first, err := CallbackName(dir)
	if err != nil {
		t.Fatal(err)
	}
	second, err := CallbackName(dir)
	if err != nil || first != second || !callbackPattern.MatchString(first) {
		t.Fatal(first, second, err)
	}
	checkUserOnly(t, filepath.Join(dir, "callback-name"))
}
