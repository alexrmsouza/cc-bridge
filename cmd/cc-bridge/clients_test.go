package main

import (
	"strings"
	"testing"
)

func TestAPIClients(t *testing.T) {
	env := map[string]string{"CC_BRIDGE_TOKEN_DOT": "dot-token-123456789"}
	getenv := func(name string) string { return env[name] }
	legacy := "legacy-token-123456"

	clients, err := apiClients(legacy, nil, getenv)
	if err != nil || len(clients) != 1 || clients[0].Name != "default" || len(clients[0].Scopes) != 3 {
		t.Fatal("single token no longer has full access", clients, err)
	}
	clients, err = apiClients("", map[string]clientConfig{
		"dot":   {TokenEnv: "CC_BRIDGE_TOKEN_DOT", Scopes: []string{"read", "send"}},
		"panel": {TokenSHA256: strings.Repeat("ab", 32), Scopes: []string{"read"}},
	}, getenv)
	if err != nil || len(clients) != 2 || clients[0].Name != "dot" || len(clients[0].Scopes) != 2 {
		t.Fatal(clients, err)
	}
	for name, config := range map[string]map[string]clientConfig{
		"no client":    nil,
		"both sources": {"a": {TokenEnv: "CC_BRIDGE_TOKEN_DOT", TokenSHA256: strings.Repeat("ab", 32), Scopes: []string{"read"}}},
		"no source":    {"a": {Scopes: []string{"read"}}},
		"foreign env":  {"a": {TokenEnv: "DOT_TOKEN", Scopes: []string{"read"}}},
		"missing env":  {"a": {TokenEnv: "CC_BRIDGE_TOKEN_NONE", Scopes: []string{"read"}}},
		"bad digest":   {"a": {TokenSHA256: "abc", Scopes: []string{"read"}}},
		"no scope":     {"a": {TokenEnv: "CC_BRIDGE_TOKEN_DOT"}},
		"bad scope":    {"a": {TokenEnv: "CC_BRIDGE_TOKEN_DOT", Scopes: []string{"admin"}}},
		"reserved":     {"default": {TokenEnv: "CC_BRIDGE_TOKEN_DOT", Scopes: []string{"read"}}},
		"shared token": {"a": {TokenEnv: "CC_BRIDGE_TOKEN_DOT", Scopes: []string{"read"}}, "b": {TokenEnv: "CC_BRIDGE_TOKEN_DOT", Scopes: []string{"send"}}},
	} {
		if _, err := apiClients("", config, getenv); err == nil {
			t.Error("accepted:", name)
		}
	}
}
