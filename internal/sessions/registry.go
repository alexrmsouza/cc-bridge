package sessions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Registry discovers only active, locally addressable Claude Code sessions.
// Dir is the Claude Code configuration directory, not its sessions subdirectory.
type Registry struct {
	Dir string
	// Allow is an explicit list of exact names or IDs. "*" allows all.
	Allow []string
}

type Session struct {
	PID            int    `json:"pid"`
	ID             string `json:"id"`
	Name           string `json:"name"`
	SocketPath     string `json:"-"`
	ProcStart      string `json:"-"`
	PIDDomain      string `json:"-"`
	Status         string `json:"status"`
	Version        string `json:"version"`
	Entrypoint     string `json:"entrypoint"`
	TranscriptPath string `json:"-"`
}

type record struct {
	PID         int    `json:"pid"`
	ID          string `json:"sessionId"`
	Name        string `json:"name"`
	CWD         string `json:"cwd"`
	SocketPath  string `json:"messagingSocketPath"`
	ProcStart   string `json:"procStart"`
	ProcStartFT string `json:"procStartFt"`
	PIDDomain   string `json:"pidDomain"`
	Status      string `json:"status"`
	Version     string `json:"version"`
	Entrypoint  string `json:"entrypoint"`
	Protocol    int    `json:"peerProtocol"`
}

var (
	ErrNotFound         = errors.New("active session not found")
	ErrAmbiguous        = errors.New("session selector is ambiguous")
	sessionIDPattern    = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	registryFilePattern = regexp.MustCompile(`^[1-9][0-9]{0,9}\.json$`)
	projectSlugPattern  = regexp.MustCompile(`[^a-zA-Z0-9]`)
)

func (r Registry) configDir() (string, error) {
	if r.Dir != "" {
		return filepath.Abs(r.Dir)
	}
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return filepath.Abs(dir)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".claude"), nil
}

func (r Registry) allowed(s Session) bool {
	if len(r.Allow) == 0 {
		return false
	}
	for _, selector := range r.Allow {
		if selector == "*" || selector == s.ID || selector == s.Name {
			return true
		}
	}
	return false
}

func (r Registry) List(ctx context.Context) ([]Session, error) {
	root, err := r.configDir()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(root, "sessions")
	if err := realDirectory(dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []Session{}, nil
		}
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	result := make([]Session, 0)
	domain := localPIDDomain()
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !registryFilePattern.MatchString(entry.Name()) {
			continue
		}
		pid, err := strconv.Atoi(strings.TrimSuffix(entry.Name(), ".json"))
		if err != nil {
			continue
		}
		var rec record
		if err := readRecord(filepath.Join(dir, entry.Name()), &rec); err != nil {
			continue
		}
		if rec.PID != pid || !sessionIDPattern.MatchString(rec.ID) || rec.Protocol != 1 {
			continue
		}
		if rec.PIDDomain != "" && rec.PIDDomain != domain {
			continue
		}
		start := rec.ProcStart
		if rec.ProcStartFT != "" {
			start = rec.ProcStartFT
		}
		if start == "" || !validSocket(rec.SocketPath, pid) || !liveProcess(ctx, pid, start) {
			continue
		}
		s := Session{
			PID: pid, ID: rec.ID, Name: rec.Name, SocketPath: rec.SocketPath,
			ProcStart: start, PIDDomain: rec.PIDDomain, Status: rec.Status,
			Version: rec.Version, Entrypoint: rec.Entrypoint,
		}
		if !r.allowed(s) {
			continue
		}
		s.TranscriptPath = findTranscript(root, rec.CWD, rec.ID)
		result = append(result, s)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].PID < result[j].PID })
	return result, nil
}

func (r Registry) Resolve(ctx context.Context, id string) (Session, error) {
	if id == "" {
		return Session{}, ErrNotFound
	}
	all, err := r.List(ctx)
	if err != nil {
		return Session{}, err
	}
	var found Session
	matches := 0
	for _, session := range all {
		if session.ID == id || session.Name == id {
			found = session
			matches++
		}
	}
	switch matches {
	case 0:
		return Session{}, ErrNotFound
	case 1:
		return found, nil
	default:
		return Session{}, ErrAmbiguous
	}
}

func readRecord(path string, out *record) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > 64*1024 {
		return errors.New("invalid session registration")
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return errors.New("session registration changed while opening")
	}
	data, err := io.ReadAll(io.LimitReader(file, 64*1024+1))
	if err != nil {
		return err
	}
	if len(data) > 64*1024 {
		return errors.New("oversized session registration")
	}
	return json.Unmarshal(data, out)
}

func realDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("unsafe directory: %s", path)
	}
	return nil
}

func regularFile(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

// Current and legacy project slugs may differ; use the cwd-derived candidate
// first, otherwise match the exact session ID in one immediate project folder.
func findTranscript(root, cwd, id string) string {
	projects := filepath.Join(root, "projects")
	if realDirectory(projects) != nil {
		return ""
	}
	slug := projectSlugPattern.ReplaceAllString(cwd, "-")
	if slug != "" {
		dir := filepath.Join(projects, slug)
		path := filepath.Join(dir, id+".jsonl")
		if realDirectory(dir) == nil && regularFile(path) {
			return path
		}
	}
	entries, err := os.ReadDir(projects)
	if err != nil {
		return ""
	}
	found := ""
	for _, entry := range entries {
		dir := filepath.Join(projects, entry.Name())
		if !entry.IsDir() || realDirectory(dir) != nil {
			continue
		}
		path := filepath.Join(dir, id+".jsonl")
		if !regularFile(path) {
			continue
		}
		if found != "" {
			return ""
		}
		found = path
	}
	return found
}
