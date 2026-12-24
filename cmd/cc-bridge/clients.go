package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/alexrmsouza/cc-bridge/internal/bridge"
)

const (
	minTokenLength = 16
	// Variables with this prefix are withheld from stateless run processes.
	tokenEnvPrefix = "CC_BRIDGE_"
)

type clientConfig struct {
	TokenEnv    string `toml:"token_env"`
	TokenSHA256 string `toml:"token_sha256"`
	Scopes      []string
}

// apiClients combines the single full-access token with the named clients.
func apiClients(token string, configured map[string]clientConfig, getenv func(string) string) ([]bridge.Client, error) {
	var clients []bridge.Client
	if token != "" {
		if len(token) < minTokenLength {
			return nil, errors.New("CC_BRIDGE_TOKEN must contain at least 16 characters")
		}
		clients = append(clients, bridge.Client{Name: "default", TokenSHA256: sha256.Sum256([]byte(token)), Scopes: bridge.Scopes})
	}
	names := make([]string, 0, len(configured))
	for name := range configured {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		config := configured[name]
		client := bridge.Client{Name: name}
		if name == "default" {
			return nil, errors.New("the client name \"default\" is reserved for CC_BRIDGE_TOKEN")
		}
		switch {
		case (config.TokenEnv == "") == (config.TokenSHA256 == ""):
			return nil, fmt.Errorf("client %q: set exactly one of token_env and token_sha256", name)
		case config.TokenEnv != "":
			if !strings.HasPrefix(config.TokenEnv, tokenEnvPrefix) {
				return nil, fmt.Errorf("client %q: token_env must start with %s", name, tokenEnvPrefix)
			}
			value := getenv(config.TokenEnv)
			if len(value) < minTokenLength {
				return nil, fmt.Errorf("client %q: %s must contain at least 16 characters", name, config.TokenEnv)
			}
			client.TokenSHA256 = sha256.Sum256([]byte(value))
		default:
			digest, err := hex.DecodeString(config.TokenSHA256)
			if err != nil || len(digest) != sha256.Size {
				return nil, fmt.Errorf("client %q: token_sha256 must be 64 hexadecimal characters", name)
			}
			client.TokenSHA256 = [sha256.Size]byte(digest)
		}
		for _, value := range config.Scopes {
			scope := bridge.Scope(value)
			if !slices.Contains(bridge.Scopes, scope) {
				return nil, fmt.Errorf("client %q: unknown scope %q", name, value)
			}
			client.Scopes = append(client.Scopes, scope)
		}
		if len(client.Scopes) == 0 {
			return nil, fmt.Errorf("client %q: at least one scope is required", name)
		}
		for _, other := range clients {
			if other.TokenSHA256 == client.TokenSHA256 {
				return nil, fmt.Errorf("clients %q and %q share a token", other.Name, name)
			}
		}
		clients = append(clients, client)
	}
	if len(clients) == 0 {
		return nil, errors.New("set CC_BRIDGE_TOKEN or configure at least one client")
	}
	return clients, nil
}
