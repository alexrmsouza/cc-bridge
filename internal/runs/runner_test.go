package runs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestHelperProcess(t *testing.T) {
	mode := ""
	for i, arg := range os.Args {
		if arg == "--" && i+1 < len(os.Args) {
			mode = os.Args[i+1]
			break
		}
	}
	if mode == "" {
		return
	}
	time.Sleep(60 * time.Millisecond)
	input, _ := io.ReadAll(os.Stdin)
	switch mode {
	case "success":
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"type": "result", "result": string(input), "token": os.Getenv("CC_BRIDGE_TOKEN"), "config": os.Getenv("CLAUDE_CONFIG_DIR")})
	case "cli-error":
		fmt.Fprintln(os.Stdout, `{"type":"result","subtype":"success","is_error":true,"result":"authentication expired"}`)
		os.Exit(1)
	case "structured-error":
		fmt.Fprintln(os.Stdout, `{"type":"result","is_error":true}`)
	case "large":
		fmt.Fprint(os.Stdout, strings.Repeat("x", 2*1024*1024))
	case "sleep":
		time.Sleep(15 * time.Second)
	case "spawn":
		child := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$", "--", "sleep")
		if err := child.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		if err := os.WriteFile("child.pid", []byte(fmt.Sprint(child.Process.Pid)), 0600); err != nil {
			_ = child.Process.Kill()
			_ = child.Wait()
			os.Exit(3)
		}
		_ = child.Wait()
	}
	os.Exit(0)
}

func testManager(t *testing.T, profile Profile, mode string) *Manager {
	t.Helper()
	profile.WorkDir = t.TempDir()
	if profile.TimeoutSeconds == 0 {
		profile.TimeoutSeconds = 10
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	m, err := New(context.Background(), Config{Executable: executable, ConfigDir: "test-config", MaxConcurrent: 1, Profiles: map[string]Profile{"collect": profile}})
	if err != nil {
		t.Fatal(err)
	}
	m.command = func(executable string, args ...string) *exec.Cmd {
		return exec.Command(executable, "-test.run=^TestHelperProcess$", "--", mode)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

func awaitRun(t *testing.T, m *Manager, id string) Run {
	t.Helper()
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		run, err := m.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		if run.FinishedAt != nil {
			return run
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("run did not finish")
	return Run{}
}

func TestProfileArguments(t *testing.T) {
	p, err := normalize(Profile{WorkDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	expected := []string{"--print", "--output-format", "json", "--no-session-persistence", "--permission-prompts", "none", "--strict-mcp-config", "--permission-mode", "manual", "--tools", "", "--setting-sources", "", "--max-turns", "10", "--disable-slash-commands"}
	if !reflect.DeepEqual(arguments(p), expected) {
		t.Fatalf("arguments: %q", arguments(p))
	}
	p.Model = "sonnet"
	p.MaxBudgetUSD = 1.5
	p.JSONSchema = `{"type":"object"}`
	p.EnableSkills = true
	args := strings.Join(arguments(p), " ")
	if !strings.Contains(args, "--model=sonnet") || !strings.Contains(args, "--max-budget-usd 1.5") || !strings.Contains(args, "--json-schema") || strings.Contains(args, "--disable-slash-commands") {
		t.Fatal(args)
	}
}

func TestRunResultAndEnvironment(t *testing.T) {
	t.Setenv("CC_BRIDGE_TOKEN", "secret-that-must-not-leak")
	t.Setenv("CC_BRIDGE_TOKEN_DOT", "another-secret-that-must-not-leak")
	m := testManager(t, Profile{}, "success")
	if got := m.Profiles(); len(got) != 1 || got[0].Name != "collect" {
		t.Fatal(got)
	}
	input := "--dangerously-skip-permissions should remain literal stdin"
	run, err := m.Start("collect", input)
	if err != nil {
		t.Fatal(err)
	}
	run = awaitRun(t, m, run.ID)
	if run.Status != "succeeded" || run.ExitCode == nil || *run.ExitCode != 0 {
		t.Fatal(run)
	}
	var result map[string]string
	if err = json.Unmarshal(run.Result, &result); err != nil {
		t.Fatal(err)
	}
	if result["result"] != input || result["token"] != "" || result["config"] != "test-config" {
		t.Fatal(result)
	}
	if len(m.List()) != 1 {
		t.Fatal(m.List())
	}
	run.Result[0] = '!'
	again, _ := m.Get(run.ID)
	if !json.Valid(again.Result) {
		t.Fatal("mutated stored result")
	}
}

func TestRunFailures(t *testing.T) {
	for _, mode := range []string{"cli-error", "structured-error", "large"} {
		t.Run(mode, func(t *testing.T) {
			m := testManager(t, Profile{MaxOutputBytes: 1024}, mode)
			run, err := m.Start("collect", "test")
			if err != nil {
				t.Fatal(err)
			}
			run = awaitRun(t, m, run.ID)
			if run.Status != "failed" {
				t.Fatal(run)
			}
			if mode == "large" {
				if !run.Truncated || len(run.Output) > 1024 {
					t.Fatal("output not bounded")
				}
			} else if !json.Valid(run.Result) {
				t.Fatal("lost structured error")
			}
		})
	}
}

func TestCapacityCancelAndClose(t *testing.T) {
	m := testManager(t, Profile{}, "sleep")
	run, err := m.Start("collect", "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.Start("collect", "test"); !errors.Is(err, ErrBusy) {
		t.Fatal(err)
	}
	if _, err = m.Start("missing", "test"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err = m.Start("collect", "   "); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if _, err = m.Cancel(run.ID); err != nil {
		t.Fatal(err)
	}
	run = awaitRun(t, m, run.ID)
	if run.Status != "canceled" {
		t.Fatal(run)
	}
	second, err := m.Start("collect", "test")
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Close(); err != nil {
		t.Fatal(err)
	}
	second, err = m.Get(second.ID)
	if err != nil || second.Status != "canceled" {
		t.Fatal(second, err)
	}
	if _, err = m.Start("collect", "test"); !errors.Is(err, ErrBusy) {
		t.Fatal(err)
	}
}

func TestTimeout(t *testing.T) {
	m := testManager(t, Profile{TimeoutSeconds: 1}, "sleep")
	run, err := m.Start("collect", "test")
	if err != nil {
		t.Fatal(err)
	}
	run = awaitRun(t, m, run.ID)
	if run.Status != "timed_out" {
		t.Fatal(run)
	}
}

func TestInvalidConfiguration(t *testing.T) {
	dir := t.TempDir()
	for _, profile := range []Profile{{WorkDir: "relative"}, {WorkDir: dir, PermissionMode: "bypassPermissions"}, {WorkDir: dir, TimeoutSeconds: -1}, {WorkDir: dir, MaxOutputBytes: 2 * 1024 * 1024}, {WorkDir: dir, JSONSchema: "null"}} {
		if _, err := normalize(profile); err == nil {
			t.Fatal("invalid profile accepted", profile)
		}
	}
}
