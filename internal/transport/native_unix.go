//go:build linux || darwin

package transport

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

func requiresAuth() bool { return false }

func dial(ctx context.Context, path string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, "unix", path)
}

func socketDirectory() string {
	return filepath.Join("/tmp", fmt.Sprintf("cc-socks-%d", os.Getuid()))
}

func listen(_, name, _ string) (net.Listener, string, func() error, error) {
	dir := socketDirectory()
	if err := os.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
		return nil, "", nil, err
	}
	if err := checkOwned(dir, os.ModeDir); err != nil {
		return nil, "", nil, err
	}
	// Claude Code accepts hexadecimal socket names of up to 16 characters.
	path := filepath.Join(dir, name[:16]+".sock")
	if err := removeStaleSocket(path); err != nil {
		return nil, "", nil, err
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, "", nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		listener.Close()
		return nil, "", nil, err
	}
	return listener, path, func() error { return nil }, nil
}

// removeStaleSocket deletes a socket left by a bridge that did not shut down.
func removeStaleSocket(path string) error {
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := checkOwned(path, os.ModeSocket); err != nil {
		return err
	}
	conn, err := net.Dial("unix", path)
	if err == nil {
		conn.Close()
		return errors.New("callback address in use; is another bridge using this state directory?")
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		return err
	}
	return os.Remove(path)
}

func validateTarget(_ string, target Target) (string, error) {
	path := target.SocketPath
	if target.PID <= 0 || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return "", errors.New("invalid Claude native socket target")
	}
	if filepath.Base(path) != strconv.Itoa(target.PID)+".sock" {
		return "", errors.New("Claude native socket does not match target process")
	}
	dir := filepath.Dir(path)
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if dir != socketDirectory() && (runtimeDir == "" || dir != filepath.Join(runtimeDir, "cc-socks")) {
		return "", errors.New("Claude socket is outside the supported native inbox directories")
	}
	if err := syscall.Kill(target.PID, 0); err != nil {
		return "", fmt.Errorf("Claude target is unavailable: %w", err)
	}
	if err := checkOwned(dir, os.ModeDir); err != nil {
		return "", err
	}
	if err := checkOwned(path, os.ModeSocket); err != nil {
		return "", err
	}
	return "", nil
}

func checkOwned(path string, kind os.FileMode) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Getuid()) || info.Mode().Type() != kind {
		return errors.New("Claude inbox path has an unexpected owner or file type")
	}
	if info.Mode().Perm()&0077 != 0 {
		return errors.New("Claude inbox path permits access by other users")
	}
	return nil
}
