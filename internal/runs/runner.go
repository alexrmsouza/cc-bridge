package runs

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

var (
	ErrNotFound = errors.New("run or profile not found")
	ErrBusy     = errors.New("stateless runner is unavailable or at capacity")
	ErrInvalid  = errors.New("invalid stateless run")
	profileName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,79}$`)
)

const (
	maxHistory     = 32
	maxPromptBytes = 64 * 1024
)

type Profile struct {
	WorkDir        string   `toml:"workdir"`
	Model          string   `toml:"model"`
	SystemPrompt   string   `toml:"system_prompt"`
	Tools          []string `toml:"tools"`
	AllowedTools   []string `toml:"allowed_tools"`
	PermissionMode string   `toml:"permission_mode"`
	MaxTurns       int      `toml:"max_turns"`
	TimeoutSeconds int      `toml:"timeout_seconds"`
	SettingSources []string `toml:"setting_sources"`
	MCPConfig      string   `toml:"mcp_config"`
	MaxOutputBytes int      `toml:"max_output_bytes"`
	MaxBudgetUSD   float64  `toml:"max_budget_usd"`
	JSONSchema     string   `toml:"json_schema"`
	EnableSkills   bool     `toml:"enable_skills"`
}

type Config struct {
	Executable    string             `toml:"executable"`
	ConfigDir     string             `toml:"-"`
	MaxConcurrent int                `toml:"max_concurrent"`
	Profiles      map[string]Profile `toml:"profiles"`
}

type ProfileInfo struct {
	Name           string `json:"name"`
	Model          string `json:"model,omitempty"`
	TimeoutSeconds int    `json:"timeout_seconds"`
}

type Run struct {
	ID              string          `json:"id"`
	Profile         string          `json:"profile"`
	Status          string          `json:"status"`
	CreatedAt       time.Time       `json:"created_at"`
	FinishedAt      *time.Time      `json:"finished_at,omitempty"`
	Result          json.RawMessage `json:"result,omitempty"`
	Output          string          `json:"output,omitempty"`
	Stderr          string          `json:"stderr,omitempty"`
	StderrTruncated bool            `json:"stderr_truncated,omitempty"`
	Error           string          `json:"error,omitempty"`
	ExitCode        *int            `json:"exit_code,omitempty"`
	Truncated       bool            `json:"truncated"`
}

type entry struct {
	run    Run
	cancel context.CancelFunc
}

type Manager struct {
	ctx     context.Context
	cancel  context.CancelFunc
	config  Config
	command func(string, ...string) *exec.Cmd
	mu      sync.Mutex
	active  int
	closed  bool
	runs    map[string]*entry
	order   []string
	wg      sync.WaitGroup
}

func New(ctx context.Context, config Config) (*Manager, error) {
	if config.MaxConcurrent == 0 {
		config.MaxConcurrent = 2
	}
	if config.MaxConcurrent < 1 || config.MaxConcurrent > 8 {
		return nil, fmt.Errorf("max_concurrent must be between 1 and 8")
	}
	profiles := make(map[string]Profile, len(config.Profiles))
	for name, profile := range config.Profiles {
		if !profileName.MatchString(name) {
			return nil, fmt.Errorf("invalid profile name %q", name)
		}
		normalized, err := normalize(profile)
		if err != nil {
			return nil, fmt.Errorf("profile %q: %w", name, err)
		}
		profiles[name] = normalized
	}
	config.Profiles = profiles
	if len(profiles) > 0 {
		executable := config.Executable
		if executable == "" {
			executable = "claude"
		} else if !filepath.IsAbs(executable) {
			return nil, fmt.Errorf("executable must be an absolute path")
		}
		found, err := exec.LookPath(executable)
		if err != nil {
			return nil, fmt.Errorf("Claude CLI unavailable: %w", err)
		}
		config.Executable, err = filepath.Abs(found)
		if err != nil {
			return nil, err
		}
	}
	managerCtx, cancel := context.WithCancel(ctx)
	return &Manager{ctx: managerCtx, cancel: cancel, config: config, command: exec.Command, runs: make(map[string]*entry)}, nil
}

func normalize(p Profile) (Profile, error) {
	if !filepath.IsAbs(p.WorkDir) {
		return p, errors.New("workdir must be an absolute directory")
	}
	info, err := os.Stat(p.WorkDir)
	if err != nil || !info.IsDir() {
		return p, errors.New("workdir must be an existing directory")
	}
	if p.TimeoutSeconds == 0 {
		p.TimeoutSeconds = 120
	}
	if p.TimeoutSeconds < 1 || p.TimeoutSeconds > 3600 {
		return p, errors.New("timeout_seconds must be between 1 and 3600")
	}
	if p.MaxTurns == 0 {
		p.MaxTurns = 10
	}
	if p.MaxTurns < 1 || p.MaxTurns > 100 {
		return p, errors.New("max_turns must be between 1 and 100")
	}
	if p.MaxOutputBytes == 0 {
		p.MaxOutputBytes = 256 * 1024
	}
	if p.MaxOutputBytes < 1024 || p.MaxOutputBytes > 1024*1024 {
		return p, errors.New("max_output_bytes must be between 1024 and 1048576")
	}
	if p.PermissionMode == "" || p.PermissionMode == "default" {
		p.PermissionMode = "manual"
	}
	switch p.PermissionMode {
	case "manual", "plan", "acceptEdits", "dontAsk", "auto":
	default:
		return p, errors.New("unsupported permission_mode; bypass is unavailable")
	}
	for _, source := range p.SettingSources {
		switch source {
		case "user", "project", "local":
		default:
			return p, errors.New("setting_sources must contain user, project, or local")
		}
	}
	if p.MCPConfig != "" {
		if !filepath.IsAbs(p.MCPConfig) {
			return p, errors.New("mcp_config must be an absolute file path")
		}
		file, err := os.Stat(p.MCPConfig)
		if err != nil || !file.Mode().IsRegular() {
			return p, errors.New("mcp_config must be an existing regular file")
		}
	}
	if math.IsNaN(p.MaxBudgetUSD) || math.IsInf(p.MaxBudgetUSD, 0) || p.MaxBudgetUSD < 0 || p.MaxBudgetUSD > 1000 {
		return p, errors.New("max_budget_usd must be between 0 and 1000")
	}
	if p.JSONSchema != "" {
		var schema map[string]json.RawMessage
		if json.Unmarshal([]byte(p.JSONSchema), &schema) != nil || schema == nil {
			return p, errors.New("json_schema must be a JSON object")
		}
	}
	for _, tools := range [][]string{p.Tools, p.AllowedTools} {
		for _, tool := range tools {
			if strings.TrimSpace(tool) == "" || strings.HasPrefix(tool, "-") || strings.ContainsRune(tool, 0) {
				return p, errors.New("invalid tool selector")
			}
		}
	}
	// Explicit tool configuration is trusted local configuration, not HTTP input.
	p.Tools = append([]string(nil), p.Tools...)
	p.AllowedTools = append([]string(nil), p.AllowedTools...)
	p.SettingSources = append([]string(nil), p.SettingSources...)
	return p, nil
}

func (m *Manager) Profiles() []ProfileInfo {
	profiles := make([]ProfileInfo, 0, len(m.config.Profiles))
	for name, p := range m.config.Profiles {
		profiles = append(profiles, ProfileInfo{Name: name, Model: p.Model, TimeoutSeconds: p.TimeoutSeconds})
	}
	sort.Slice(profiles, func(i, j int) bool { return profiles[i].Name < profiles[j].Name })
	return profiles
}

func (m *Manager) Start(profile, message string) (Run, error) {
	if !utf8.ValidString(message) || strings.TrimSpace(message) == "" || len(message) > maxPromptBytes {
		return Run{}, fmt.Errorf("%w: message must contain 1 to 65536 bytes of UTF-8 text", ErrInvalid)
	}
	p, ok := m.config.Profiles[profile]
	if !ok {
		return Run{}, ErrNotFound
	}
	var idBytes [16]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		return Run{}, err
	}
	id := hex.EncodeToString(idBytes[:])
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.ctx.Err() != nil || m.active >= m.config.MaxConcurrent {
		return Run{}, ErrBusy
	}
	if len(m.order) >= maxHistory {
		for i, oldID := range m.order {
			if m.runs[oldID].run.FinishedAt != nil {
				delete(m.runs, oldID)
				m.order = append(m.order[:i], m.order[i+1:]...)
				break
			}
		}
	}
	ctx, cancel := context.WithTimeout(m.ctx, time.Duration(p.TimeoutSeconds)*time.Second)
	run := Run{ID: id, Profile: profile, Status: "running", CreatedAt: time.Now().UTC()}
	item := &entry{run: run, cancel: cancel}
	m.runs[id] = item
	m.order = append(m.order, id)
	m.active++
	m.wg.Add(1)
	go m.execute(ctx, item, p, message)
	return run, nil
}

func (m *Manager) Get(id string) (Run, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	item, ok := m.runs[id]
	if !ok {
		return Run{}, ErrNotFound
	}
	return clone(item.run), nil
}
func (m *Manager) List() []Run {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make([]Run, 0, len(m.order))
	for i := len(m.order) - 1; i >= 0; i-- {
		result = append(result, clone(m.runs[m.order[i]].run))
	}
	return result
}
func (m *Manager) Cancel(id string) (Run, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	item, ok := m.runs[id]
	if !ok {
		return Run{}, ErrNotFound
	}
	if item.run.FinishedAt == nil {
		item.cancel()
	}
	return clone(item.run), nil
}
func (m *Manager) Close() error {
	m.mu.Lock()
	m.closed = true
	m.cancel()
	m.mu.Unlock()
	m.wg.Wait()
	return nil
}

func clone(run Run) Run {
	run.Result = append(json.RawMessage(nil), run.Result...)
	if run.FinishedAt != nil {
		value := *run.FinishedAt
		run.FinishedAt = &value
	}
	if run.ExitCode != nil {
		value := *run.ExitCode
		run.ExitCode = &value
	}
	return run
}

func arguments(p Profile) []string {
	args := []string{"--print", "--output-format", "json", "--no-session-persistence", "--permission-prompts", "none", "--strict-mcp-config", "--permission-mode", p.PermissionMode, "--tools", strings.Join(p.Tools, ","), "--setting-sources", strings.Join(p.SettingSources, ","), "--max-turns", strconv.Itoa(p.MaxTurns)}
	if !p.EnableSkills {
		args = append(args, "--disable-slash-commands")
	}
	if p.Model != "" {
		args = append(args, "--model="+p.Model)
	}
	if p.SystemPrompt != "" {
		args = append(args, "--system-prompt="+p.SystemPrompt)
	}
	if len(p.AllowedTools) > 0 {
		args = append(args, "--allowed-tools", strings.Join(p.AllowedTools, ","))
	}
	if p.MCPConfig != "" {
		args = append(args, "--mcp-config", p.MCPConfig)
	}
	if p.MaxBudgetUSD > 0 {
		args = append(args, "--max-budget-usd", strconv.FormatFloat(p.MaxBudgetUSD, 'f', -1, 64))
	}
	if p.JSONSchema != "" {
		args = append(args, "--json-schema", p.JSONSchema)
	}
	return args
}

func childEnv(configDir string) []string {
	environment := make([]string, 0, len(os.Environ()))
	for _, setting := range os.Environ() {
		name, _, _ := strings.Cut(setting, "=")
		if strings.HasPrefix(strings.ToUpper(name), "CC_BRIDGE_") || (configDir != "" && strings.EqualFold(name, "CLAUDE_CONFIG_DIR")) {
			continue
		}
		environment = append(environment, setting)
	}
	if configDir != "" {
		environment = append(environment, "CLAUDE_CONFIG_DIR="+configDir)
	}
	return environment
}

func (m *Manager) execute(ctx context.Context, item *entry, p Profile, message string) {
	defer m.wg.Done()
	defer item.cancel()
	stdout := &limitedBuffer{limit: p.MaxOutputBytes}
	stderr := &limitedBuffer{limit: 16 * 1024}
	cmd := m.command(m.config.Executable, arguments(p)...)
	cmd.Dir = p.WorkDir
	cmd.Env = childEnv(m.config.ConfigDir)
	cmd.Stdin = strings.NewReader(message)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.WaitDelay = 2 * time.Second
	var runErr error
	if err := ctx.Err(); err != nil {
		runErr = err
	} else {
		runErr = waitProcess(ctx, cmd)
	}
	result := Run{Status: "succeeded", Truncated: stdout.truncated}
	if cmd.ProcessState != nil {
		code := cmd.ProcessState.ExitCode()
		result.ExitCode = &code
	}
	data := bytes.TrimSpace(stdout.buffer.Bytes())
	if len(data) > 0 {
		if !stdout.truncated && json.Valid(data) {
			result.Result = append(json.RawMessage(nil), data...)
			var payload struct {
				IsError bool `json:"is_error"`
			}
			if json.Unmarshal(data, &payload) == nil && payload.IsError {
				result.Status = "failed"
				result.Error = "Claude CLI reported an execution error"
			}
		} else {
			result.Output = strings.ToValidUTF8(string(data), "")
		}
	}
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		result.Status = "timed_out"
		result.Error = "execution timeout"
	case errors.Is(ctx.Err(), context.Canceled):
		result.Status = "canceled"
		result.Error = "execution canceled"
	case runErr != nil:
		result.Status = "failed"
		result.Error = "Claude CLI execution failed"
	case stdout.truncated:
		result.Status = "failed"
		result.Error = "Claude CLI output exceeded the configured limit"
	case !json.Valid(result.Result):
		result.Status = "failed"
		result.Error = "Claude CLI returned no complete JSON result"
	}
	if result.Status != "succeeded" {
		result.Stderr = strings.ToValidUTF8(string(bytes.TrimSpace(stderr.buffer.Bytes())), "")
		result.StderrTruncated = stderr.truncated
	}
	now := time.Now().UTC()
	result.FinishedAt = &now
	m.mu.Lock()
	result.ID = item.run.ID
	result.Profile = item.run.Profile
	result.CreatedAt = item.run.CreatedAt
	item.run = result
	m.active--
	m.mu.Unlock()
}

// The bounded writer drains the child even after the configured limit is reached.
type limitedBuffer struct {
	buffer    bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	count := len(p)
	remaining := b.limit - b.buffer.Len()
	if remaining < count {
		b.truncated = true
	}
	if remaining > 0 {
		if remaining > count {
			remaining = count
		}
		_, _ = b.buffer.Write(p[:remaining])
	}
	return count, nil
}

func waitProcess(ctx context.Context, cmd *exec.Cmd) error {
	kill, cleanup, err := startProcess(cmd)
	if err != nil {
		return err
	}
	defer cleanup()
	done := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			kill()
		case <-done:
		}
	}()
	err = cmd.Wait()
	close(done)
	<-watchDone
	return err
}
