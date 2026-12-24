package bridge

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"slices"
	"strings"
)

// Scope is a permission carried by a client token.
type Scope string

const (
	ScopeRead Scope = "read" // sessions, events, profiles and runs
	ScopeSend Scope = "send" // message and interrupt sessions
	ScopeRun  Scope = "run"  // start and cancel stateless runs
)

// Scopes lists every scope.
var Scopes = []Scope{ScopeRead, ScopeSend, ScopeRun}

// Client is one API consumer. Only the digest of its token is kept.
type Client struct {
	Name        string
	TokenSHA256 [sha256.Size]byte
	Scopes      []Scope
}

type clientKey struct{}

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	client := s.authenticate(r.Header.Get("Authorization"))
	if client == nil {
		fail(w, 401, "unauthorized")
		return
	}
	s.mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), clientKey{}, client)))
}

func (s *Service) authenticate(header string) *Client {
	token, ok := strings.CutPrefix(header, "Bearer ")
	if !ok {
		return nil
	}
	digest := sha256.Sum256([]byte(token))
	var found *Client
	for i := range s.clients {
		if subtle.ConstantTimeCompare(digest[:], s.clients[i].TokenSHA256[:]) == 1 {
			found = &s.clients[i]
		}
	}
	return found
}

// handle registers a route. An empty scope admits any authenticated client.
func (s *Service) handle(pattern string, scope Scope, handler http.HandlerFunc) {
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		client, _ := r.Context().Value(clientKey{}).(*Client)
		if scope != "" && (client == nil || !slices.Contains(client.Scopes, scope)) {
			fail(w, 403, "token lacks the "+string(scope)+" scope")
			return
		}
		handler(w, r)
	})
}

func clientName(r *http.Request) string {
	if client, ok := r.Context().Value(clientKey{}).(*Client); ok {
		return client.Name
	}
	return ""
}
