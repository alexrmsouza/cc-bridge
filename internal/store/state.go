package store

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var callbackPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// Open prepares the state directory. A directory created here is private to
// the current user; an existing one is left as it is.
func Open(dir string) error {
	if dir == "" {
		return errors.New("state directory is required")
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		return err
	}
	if err := mkdir(dir); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("state path is not a regular directory")
	}
	return nil
}

// CallbackName returns the random name of this bridge's callback address,
// creating it on first use so that it survives restarts.
func CallbackName(dir string) (string, error) {
	path := filepath.Join(dir, "callback-name")
	data, err := os.ReadFile(path)
	if err == nil {
		if name := strings.TrimSpace(string(data)); callbackPattern.MatchString(name) {
			return name, nil
		}
		return "", errors.New("invalid callback name file; delete it to generate a new one: " + path)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	name := hex.EncodeToString(random[:])
	file, err := openAppend(path)
	if err != nil {
		return "", err
	}
	_, err = file.WriteString(name + "\n")
	if err = errors.Join(err, file.Close()); err != nil {
		return "", err
	}
	return name, nil
}
