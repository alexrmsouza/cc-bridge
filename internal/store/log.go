// Package store keeps the bridge's on-disk state. Files are readable only by
// the current user, and nothing written here is retained in memory.
package store

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"sync"
)

// Log is an append-only JSON Lines file with size-based rotation. It holds no
// open handle and no records between calls.
type Log struct {
	path     string
	maxBytes int64
	backups  int
	mu       sync.Mutex
}

// NewLog keeps path below about maxBytes, plus the given number of older files
// named path.1, path.2 and so on.
func NewLog(path string, maxBytes int64, backups int) *Log {
	return &Log{path: path, maxBytes: maxBytes, backups: backups}
}

// Append writes one record as a single line.
func (l *Log) Append(record any) (err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if info, statErr := os.Stat(l.path); statErr == nil && info.Size() >= l.maxBytes {
		// A reader holding the file open can block renaming on Windows. Keep
		// recording and rotate on a later call.
		if err := l.rotate(); err != nil {
			log.Printf("cc-bridge: could not rotate %s: %v", l.path, err)
		}
	}
	file, err := openAppend(l.path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	return json.NewEncoder(file).Encode(record)
}

func (l *Log) backup(n int) string { return fmt.Sprintf("%s.%d", l.path, n) }

func (l *Log) rotate() error {
	if l.backups < 1 {
		return os.Remove(l.path)
	}
	for n := l.backups - 1; n > 0; n-- {
		if err := os.Rename(l.backup(n), l.backup(n+1)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return os.Rename(l.path, l.backup(1))
}

// Each streams every retained line, oldest first. The slice passed to visit is
// reused between calls.
func (l *Log) Each(visit func(line []byte)) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	for n := l.backups; n >= 0; n-- {
		path := l.path
		if n > 0 {
			path = l.backup(n)
		}
		file, err := os.Open(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		scanner := bufio.NewScanner(file)
		scanner.Buffer(make([]byte, 1024), 1<<20)
		for scanner.Scan() {
			visit(scanner.Bytes())
		}
		err = errors.Join(scanner.Err(), file.Close())
		if err != nil {
			return err
		}
	}
	return nil
}
