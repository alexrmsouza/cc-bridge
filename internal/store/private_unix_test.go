//go:build !windows

package store

import (
	"os"
	"testing"
)

func checkUserOnly(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0077 != 0 {
		t.Fatalf("%s permits other users: %v", path, info.Mode())
	}
}
