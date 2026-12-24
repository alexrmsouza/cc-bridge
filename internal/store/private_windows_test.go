//go:build windows

package store

import (
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func checkUserOnly(t *testing.T, path string) {
	t.Helper()
	descriptor, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	control, _, err := descriptor.Control()
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := descriptor.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if control&windows.SE_DACL_PROTECTED == 0 || dacl.AceCount != 1 || !strings.Contains(descriptor.String(), "(A;") {
		t.Fatalf("%s is not restricted to one account: %s", path, descriptor)
	}
}
