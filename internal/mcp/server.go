// Package mcp is a minimal Model Context Protocol server over stdio. Each tool
// is one call to the bridge's HTTP API, so the bridge's own checks apply.
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
)

const (
	maxRequestBytes  = 1 << 20
	maxResponseBytes = 8 << 20
)

// Newest first.
var protocolVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

type request struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params struct {
		ProtocolVersion string          `json:"protocolVersion"`
		Name            string          `json:"name"`
		Arguments       json.RawMessage `json:"arguments"`
	} `json:"params"`
}

type response struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type server struct {
	base, token string
	client      *http.Client
}

// Serve answers newline-delimited JSON-RPC requests until in is closed.
func Serve(ctx context.Context, in io.Reader, out io.Writer, base, token string) error {
	// A proxy or a redirect must not receive the token.
	s := &server{base: base, token: token, client: &http.Client{
		Transport:     &http.Transport{Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 4096), maxRequestBytes)
	encoder := json.NewEncoder(out)
	for scanner.Scan() {
		if len(scanner.Bytes()) == 0 {
			continue
		}
		var req request
		reply := response{Version: "2.0"}
		if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
			reply.ID, reply.Error = json.RawMessage("null"), &rpcError{-32700, "parse error"}
		} else if len(req.ID) == 0 {
			continue // Notifications take no reply.
		} else {
			reply.ID = req.ID
			reply.Result, reply.Error = s.dispatch(ctx, req)
		}
		if err := encoder.Encode(reply); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

func (s *server) dispatch(ctx context.Context, req request) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		version := req.Params.ProtocolVersion
		if !slices.Contains(protocolVersions, version) {
			version = protocolVersions[0]
		}
		return map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "cc-bridge", "version": "1"},
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": toolList()}, nil
	case "tools/call":
		text, err := s.call(ctx, req.Params.Name, req.Params.Arguments)
		if errors.Is(err, errUnknownTool) {
			return nil, &rpcError{-32602, err.Error()}
		}
		if err != nil {
			text = err.Error()
		}
		return map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}, "isError": err != nil}, nil
	default:
		return nil, &rpcError{-32601, "method not found"}
	}
}
