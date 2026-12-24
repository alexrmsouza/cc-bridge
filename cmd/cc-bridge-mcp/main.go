// Command cc-bridge-mcp serves a running bridge's API as MCP tools over
// standard input and output. It is a separate program so that the bridge does
// not carry its code; it runs only while an MCP client uses it.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net"
	"net/url"
	"os"

	"github.com/alexrmsouza/cc-bridge/internal/mcp"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	address := flag.String("url", "http://127.0.0.1:7432", "address of the running bridge")
	flag.Parse()
	token := os.Getenv("CC_BRIDGE_TOKEN")
	if token == "" {
		return errors.New("set CC_BRIDGE_TOKEN to this client's token")
	}
	base, err := loopback(*address)
	if err != nil {
		return err
	}
	// Default signal handling: the process is blocked reading standard input.
	return mcp.Serve(context.Background(), os.Stdin, os.Stdout, base, token)
}

// loopback keeps the token on this machine.
func loopback(address string) (string, error) {
	parsed, err := url.Parse(address)
	if err != nil || parsed.Scheme != "http" || parsed.Path != "" && parsed.Path != "/" || parsed.User != nil {
		return "", errors.New("--url must be http://127.0.0.1:PORT")
	}
	if ip := net.ParseIP(parsed.Hostname()); ip == nil || !ip.IsLoopback() {
		return "", errors.New("--url must be numeric loopback")
	}
	return "http://" + parsed.Host, nil
}
