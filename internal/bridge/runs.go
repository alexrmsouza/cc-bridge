package bridge

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"

	"github.com/alexrmsouza/cc-bridge/internal/runs"
)

const maxRunRequestBytes = 400 * 1024

type runManager interface {
	Profiles() []runs.ProfileInfo
	Start(profile, message string) (runs.Run, error)
	Get(id string) (runs.Run, error)
	List() []runs.Run
	Cancel(id string) (runs.Run, error)
}

func (s *Service) registerRuns() {
	s.handle("GET /profiles", ScopeRead, s.listProfiles)
	s.handle("GET /runs", ScopeRead, s.listRuns)
	s.handle("POST /runs", ScopeRun, s.startRun)
	s.handle("GET /runs/{id}", ScopeRead, s.getRun)
	s.handle("POST /runs/{id}/cancel", ScopeRun, s.cancelRun)
}

func (s *Service) listProfiles(w http.ResponseWriter, _ *http.Request) {
	profiles := []runs.ProfileInfo{}
	if s.runs != nil {
		profiles = append(profiles, s.runs.Profiles()...)
	}
	writeJSON(w, http.StatusOK, profiles)
}

func (s *Service) listRuns(w http.ResponseWriter, _ *http.Request) {
	result := []runs.Run{}
	if s.runs != nil {
		result = append(result, s.runs.List()...)
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Service) runsEnabled(w http.ResponseWriter) bool {
	if s.runs == nil {
		fail(w, http.StatusServiceUnavailable, "stateless runs are not configured")
		return false
	}
	return true
}

func runError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, runs.ErrInvalid):
		fail(w, http.StatusBadRequest, "invalid run request")
	case errors.Is(err, runs.ErrNotFound):
		fail(w, http.StatusNotFound, "profile or run not found")
	case errors.Is(err, runs.ErrBusy):
		fail(w, http.StatusTooManyRequests, "stateless runner unavailable or at capacity")
	default:
		fail(w, http.StatusInternalServerError, "stateless runner failed")
	}
}

func (s *Service) startRun(w http.ResponseWriter, r *http.Request) {
	if !s.runsEnabled(w) {
		return
	}
	var request struct {
		Profile string `json:"profile"`
		Message string `json:"message"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRunRequestBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || decoder.Decode(new(any)) != io.EOF {
		fail(w, http.StatusBadRequest, "expected one JSON object with profile and message")
		return
	}
	if strings.TrimSpace(request.Profile) == "" || strings.TrimSpace(request.Message) == "" {
		fail(w, http.StatusBadRequest, "profile and message are required")
		return
	}
	record := auditRecord{Kind: "run", Client: clientName(r), Profile: request.Profile, Text: request.Message}
	if err := s.record(record); err != nil {
		log.Printf("cc-bridge: could not record run: %v", err)
		fail(w, http.StatusInternalServerError, "could not record the run; it was not started")
		return
	}
	result, err := s.runs.Start(request.Profile, request.Message)
	if err != nil {
		runError(w, err)
		return
	}
	record.Kind, record.RunID, record.Text = "run_started", result.ID, ""
	if err := s.record(record); err != nil {
		log.Printf("cc-bridge: could not record run ID: %v", err)
	}
	w.Header().Set("Location", "/runs/"+result.ID)
	writeJSON(w, http.StatusAccepted, result)
}

func (s *Service) getRun(w http.ResponseWriter, r *http.Request) {
	if !s.runsEnabled(w) {
		return
	}
	result, err := s.runs.Get(r.PathValue("id"))
	if err != nil {
		runError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Service) cancelRun(w http.ResponseWriter, r *http.Request) {
	if !s.runsEnabled(w) {
		return
	}
	var request *struct{}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != io.EOF && (err != nil || request == nil || decoder.Decode(new(any)) != io.EOF) {
		fail(w, http.StatusBadRequest, "cancel accepts no parameters")
		return
	}
	result, err := s.runs.Cancel(r.PathValue("id"))
	if err != nil {
		runError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, result)
}
