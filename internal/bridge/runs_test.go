package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/alexrmsouza/cc-bridge/internal/runs"
)

type fakeRunManager struct {
	started     []runs.Run
	prompts     []string
	startErr    error
	cancelCalls int
}

func (m *fakeRunManager) Profiles() []runs.ProfileInfo {
	return []runs.ProfileInfo{{Name: "collect", Model: "haiku", TimeoutSeconds: 30}}
}

func (m *fakeRunManager) Start(profile, message string) (runs.Run, error) {
	if m.startErr != nil {
		return runs.Run{}, m.startErr
	}
	if profile != "collect" {
		return runs.Run{}, runs.ErrNotFound
	}
	run := runs.Run{ID: fmt.Sprintf("run-%d", len(m.started)+1), Profile: profile, Status: "running"}
	m.started = append(m.started, run)
	m.prompts = append(m.prompts, message)
	return run, nil
}

func (m *fakeRunManager) Get(id string) (runs.Run, error) {
	for _, run := range m.started {
		if run.ID == id {
			return run, nil
		}
	}
	return runs.Run{}, runs.ErrNotFound
}

func (m *fakeRunManager) List() []runs.Run { return m.started }

func (m *fakeRunManager) Cancel(id string) (runs.Run, error) {
	for index, run := range m.started {
		if run.ID == id {
			m.cancelCalls++
			run.Status = "canceled"
			m.started[index] = run
			return run, nil
		}
	}
	return runs.Run{}, runs.ErrNotFound
}

func TestStatelessRunAPI(t *testing.T) {
	manager := &fakeRunManager{}
	service := New(context.Background(), nil, nil, testToken, manager)
	for _, endpoint := range []struct{ method, path string }{
		{http.MethodGet, "/profiles"}, {http.MethodGet, "/runs"},
		{http.MethodPost, "/runs"}, {http.MethodGet, "/runs/run-1"},
		{http.MethodPost, "/runs/run-1/cancel"},
	} {
		if got := call(service, endpoint.method, endpoint.path, "", "").Code; got != http.StatusUnauthorized {
			t.Fatalf("auth %s %s: %d", endpoint.method, endpoint.path, got)
		}
	}
	response := call(service, "GET", "/profiles", "", testToken)
	var profiles []runs.ProfileInfo
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &profiles) != nil || len(profiles) != 1 || profiles[0].Name != "collect" {
		t.Fatalf("profile listing: %d %s", response.Code, response.Body)
	}
	response = call(service, "POST", "/runs", `{"profile":"collect","message":"collect data"}`, testToken)
	var run runs.Run
	if response.Code != 202 || json.Unmarshal(response.Body.Bytes(), &run) != nil || run.ID != "run-1" || run.Status != "running" || response.Header().Get("Location") != "/runs/run-1" {
		t.Fatalf("start run: %d %s", response.Code, response.Body)
	}
	if len(manager.prompts) != 1 || manager.prompts[0] != "collect data" {
		t.Fatal(manager.prompts)
	}
	response = call(service, "GET", "/runs/run-1", "", testToken)
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &run) != nil || run.ID != "run-1" {
		t.Fatalf("get run: %d %s", response.Code, response.Body)
	}
	response = call(service, "GET", "/runs", "", testToken)
	var list []runs.Run
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &list) != nil || len(list) != 1 || list[0].ID != "run-1" {
		t.Fatalf("list runs: %d %s", response.Code, response.Body)
	}
	for _, body := range []string{"", "{}"} {
		response = call(service, "POST", "/runs/run-1/cancel", body, testToken)
		if response.Code != 202 || json.Unmarshal(response.Body.Bytes(), &run) != nil || run.Status != "canceled" {
			t.Fatalf("cancel run: %d %s", response.Code, response.Body)
		}
	}
	if response := call(service, "GET", "/sessions", "", testToken); response.Code != 200 || strings.TrimSpace(response.Body.String()) != "[]" {
		t.Fatalf("stateless-only sessions: %d %s", response.Code, response.Body)
	}
	if got := call(service, "GET", "/sessions/run-1", "", testToken).Code; got != 404 {
		t.Fatalf("stateless run must not become a session: %d", got)
	}
}

func TestStatelessInvalidRequests(t *testing.T) {
	manager := &fakeRunManager{}
	service := New(context.Background(), nil, nil, testToken, manager)
	for _, body := range []string{
		`{"profile":"collect","message":"hello","args":["--resume"]}`,
		`{"profile":"collect","message":"hello","path":"C:/"}`,
		`{"profile":"collect","message":"hello","executable":"cmd.exe"}`,
		`{"profile":"collect","message":"hello"}{}`,
		`{"profile":"collect","message":" "}`,
		`{"message":"hello"}`,
		`null`,
		`{"profile":"collect","message":"` + strings.Repeat("x", maxRunRequestBytes) + `"}`,
	} {
		if got := call(service, "POST", "/runs", body, testToken).Code; got != 400 {
			t.Fatalf("invalid run status %d", got)
		}
	}
	if len(manager.started) != 0 {
		t.Fatal("malformed requests reached runner", manager.started)
	}
	if got := call(service, "POST", "/runs", `{"profile":"missing","message":"hello"}`, testToken).Code; got != 404 {
		t.Fatalf("unknown profile: %d", got)
	}
	if got := call(service, "GET", "/runs/nonexistent", "", testToken).Code; got != 404 {
		t.Fatalf("unknown run: %d", got)
	}
	if got := call(service, "POST", "/runs/nonexistent/cancel", "", testToken).Code; got != 404 {
		t.Fatalf("unknown cancel target: %d", got)
	}
	if got := call(service, "POST", "/runs/nonexistent/cancel", `{"id":"other"}`, testToken).Code; got != 400 || manager.cancelCalls != 0 {
		t.Fatalf("cancel body must not change target: %d", got)
	}
	for _, item := range []struct {
		err  error
		code int
	}{
		{fmt.Errorf("wrapped: %w", runs.ErrBusy), 429},
		{runs.ErrInvalid, 400},
		{errors.New("internal detail"), 500},
	} {
		manager.startErr = item.err
		response := call(service, "POST", "/runs", `{"profile":"collect","message":"hello"}`, testToken)
		if response.Code != item.code || strings.Contains(response.Body.String(), "internal detail") {
			t.Fatalf("runner error exposed: %d %s", response.Code, response.Body)
		}
	}
}

func TestStatelessDisabled(t *testing.T) {
	service := New(context.Background(), nil, nil, testToken)
	for _, path := range []string{"/profiles", "/runs"} {
		response := call(service, "GET", path, "", testToken)
		if response.Code != 200 || strings.TrimSpace(response.Body.String()) != "[]" {
			t.Fatalf("disabled listing: %d %s", response.Code, response.Body)
		}
	}
	for _, endpoint := range []struct{ method, path string }{
		{"POST", "/runs"}, {"GET", "/runs/run-1"}, {"POST", "/runs/run-1/cancel"},
	} {
		if got := call(service, endpoint.method, endpoint.path, "", testToken).Code; got != 503 {
			t.Fatalf("disabled endpoint %s: %d", endpoint.path, got)
		}
	}
}
