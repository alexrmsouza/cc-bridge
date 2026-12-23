//go:build linux || darwin

package sessions

import (
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

func validSocket(path string, pid int) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Base(path) != strconv.Itoa(pid)+".sock" {
		return false
	}
	dir := filepath.Dir(path)
	base := filepath.Base(dir)
	if base != "cc-socks" && base != "cc-socks-"+strconv.Itoa(os.Getuid()) {
		return false
	}
	parent, err := os.Lstat(dir)
	if err != nil || !parent.IsDir() || parent.Mode()&os.ModeSymlink != 0 || parent.Mode().Perm()&0077 != 0 {
		return false
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		return false
	}
	parentStat, ok := parent.Sys().(*syscall.Stat_t)
	if !ok || parentStat.Uid != uint32(os.Getuid()) {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Getuid())
}
