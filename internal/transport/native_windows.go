//go:build windows

package transport

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

var pipePattern = regexp.MustCompile(`(?i)^\\\\\.\\pipe\\LOCAL\\cc-msg-[0-9a-f]{32}$`)

type peerKey struct {
	Token     string `json:"peerToken"`
	ProcStart string `json:"procStartFt"`
	PIDDomain string `json:"pidDomain"`
}

func requiresAuth() bool { return true }

func dial(ctx context.Context, path string) (net.Conn, error) {
	return winio.DialPipeContext(ctx, path)
}

func listen(configDir, name, token string) (net.Listener, string, func() error, error) {
	path := `\\.\pipe\LOCAL\cc-msg-` + name
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, "", nil, err
	}
	descriptor := "D:P(A;;GA;;;" + user.User.Sid.String() + ")"
	listener, err := winio.ListenPipe(path, &winio.PipeConfig{SecurityDescriptor: descriptor})
	if err != nil {
		// Creating the first instance fails while another process serves the name.
		return nil, "", nil, fmt.Errorf("callback address unavailable (is another bridge using this state directory?): %w", err)
	}
	fail := func(err error) (net.Listener, string, func() error, error) {
		listener.Close()
		return nil, "", nil, err
	}

	start, err := processStart(os.Getpid())
	if err != nil {
		return fail(err)
	}
	domain, err := localPIDDomain()
	if err != nil {
		return fail(err)
	}
	key := peerKey{Token: token, ProcStart: start, PIDDomain: domain}
	dir := filepath.Join(configDir, "sessions")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fail(err)
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fail(errors.New("Claude session directory is not a regular directory"))
	}
	// This process now owns the address, so any other key for it was left by an
	// earlier run that did not shut down.
	if err := removeStaleKeys(dir, path); err != nil {
		return fail(err)
	}
	keyPath := keyFile(configDir, os.Getpid(), path)
	file, err := createPeerKey(keyPath, descriptor)
	if err != nil {
		return fail(err)
	}
	err = json.NewEncoder(file).Encode(key)
	closeErr := file.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(keyPath)
		return fail(err)
	}
	return listener, path, func() error { return os.Remove(keyPath) }, nil
}

func validateTarget(configDir string, target Target) (string, error) {
	if target.PID <= 0 || !pipePattern.MatchString(target.SocketPath) {
		return "", errors.New("invalid Claude native pipe target")
	}
	domain, err := localPIDDomain()
	if err != nil {
		return "", err
	}
	if target.PIDDomain != domain {
		return "", errors.New("target belongs to a different process domain")
	}
	procStart, err := processStart(target.PID)
	if err != nil {
		return "", fmt.Errorf("Claude target is unavailable: %w", err)
	}
	if target.ProcStart == "" || procStart != target.ProcStart {
		return "", errors.New("Claude target process identity changed")
	}
	path := keyFile(configDir, target.PID, target.SocketPath)
	info, err := os.Lstat(path)
	if err != nil {
		return "", fmt.Errorf("Claude peer authentication key unavailable: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() > 4096 {
		return "", errors.New("invalid Claude peer key file")
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	var key peerKey
	if err := json.NewDecoder(io.LimitReader(file, 4096)).Decode(&key); err != nil {
		return "", errors.New("invalid Claude peer key")
	}
	tokenBytes, err := hex.DecodeString(key.Token)
	if err != nil || len(tokenBytes) != 16 || key.ProcStart != procStart || key.PIDDomain != domain {
		return "", errors.New("Claude peer key does not match target process")
	}
	return key.Token, nil
}

func keyFile(configDir string, pid int, path string) string {
	hash := sha256.Sum256([]byte(strings.ToLower(path)))
	return filepath.Join(configDir, "sessions", fmt.Sprintf("%d.%x.key", pid, hash))
}

func removeStaleKeys(dir, path string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	suffix := fmt.Sprintf(".%x.key", sha256.Sum256([]byte(strings.ToLower(path))))
	for _, entry := range entries {
		pid, found := strings.CutSuffix(entry.Name(), suffix)
		if !found {
			continue
		}
		if _, err := strconv.Atoi(pid); err != nil {
			continue
		}
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func localPIDDomain() (string, error) {
	host, err := os.Hostname()
	if err != nil {
		return "", err
	}
	return "win32:" + strings.ToLower(host), nil
}

func processStart(pid int) (string, error) {
	if pid <= 0 || uint64(pid) > uint64(^uint32(0)) {
		return "", errors.New("invalid process ID")
	}
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(handle)
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(handle, &created, &exited, &kernel, &user); err != nil {
		return "", err
	}
	var exitCode uint32
	if err := windows.GetExitCodeProcess(handle, &exitCode); err != nil {
		return "", err
	}
	if exitCode != 259 {
		return "", errors.New("Claude process has exited")
	}
	return strconv.FormatUint(uint64(created.HighDateTime)<<32|uint64(created.LowDateTime), 10), nil
}

func createPeerKey(path, descriptor string) (*os.File, error) {
	security, err := windows.SecurityDescriptorFromString(descriptor)
	if err != nil {
		return nil, err
	}
	attributes := windows.SecurityAttributes{SecurityDescriptor: security}
	attributes.Length = uint32(unsafe.Sizeof(attributes))
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_WRITE, windows.FILE_SHARE_READ, &attributes, windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(handle), path), nil
}
