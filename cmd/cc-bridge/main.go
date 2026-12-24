package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/alexrmsouza/cc-bridge/internal/bridge"
	"github.com/alexrmsouza/cc-bridge/internal/runs"
	"github.com/alexrmsouza/cc-bridge/internal/sessions"
	"github.com/alexrmsouza/cc-bridge/internal/store"
	"github.com/alexrmsouza/cc-bridge/internal/transport"
)

const maxProcs = 2

type fileConfig struct {
	Runs   runs.Config `toml:"runs"`
	Server struct {
		Host     string
		Port     int
		Token    string
		StateDir string `toml:"state_dir"`
	}
	Sessions struct {
		Allow     []string
		ConfigDir string `toml:"config_dir"`
	}
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	// The bridge mostly waits on I/O. Fewer processors keep fewer allocator
	// caches and threads resident on machines with many cores.
	if os.Getenv("GOMAXPROCS") == "" && runtime.NumCPU() > maxProcs {
		runtime.GOMAXPROCS(maxProcs)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	listen := flag.String("listen", "127.0.0.1:7432", "loopback HTTP address")
	token := flag.String("token", os.Getenv("CC_BRIDGE_TOKEN"), "API bearer token; prefer CC_BRIDGE_TOKEN")
	defaultDir := os.Getenv("CLAUDE_CONFIG_DIR")
	if defaultDir == "" {
		defaultDir = filepath.Join(home, ".claude")
	}
	configDir := flag.String("config-dir", defaultDir, "Claude configuration directory")
	allow := flag.String("allow", "", "comma-separated session names or IDs; * allows all")
	config := flag.String("config", "", "optional TOML configuration file")
	stateDir := flag.String("state-dir", "", "directory for restart state (default: cc-bridge in the user configuration directory)")
	flag.Parse()
	var cfg fileConfig
	if *config != "" {
		metadata, err := toml.DecodeFile(*config, &cfg)
		if err != nil {
			return fmt.Errorf("read config: %w", err)
		}
		if len(metadata.Undecoded()) != 0 {
			return errors.New("unknown TOML configuration keys")
		}
		explicit := map[string]bool{}
		flag.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
		if !explicit["listen"] && (cfg.Server.Host != "" || cfg.Server.Port != 0) {
			host := cfg.Server.Host
			if host == "" {
				host = "127.0.0.1"
			}
			port := cfg.Server.Port
			if port == 0 {
				port = 7432
			}
			if port < 1 || port > 65535 {
				return errors.New("invalid configured port")
			}
			*listen = net.JoinHostPort(host, fmt.Sprint(port))
		}
		if !explicit["token"] && *token == "" {
			*token = cfg.Server.Token
		}
		if !explicit["allow"] {
			*allow = strings.Join(cfg.Sessions.Allow, ",")
		}
		if !explicit["config-dir"] && cfg.Sessions.ConfigDir != "" {
			*configDir = cfg.Sessions.ConfigDir
		}
		if !explicit["state-dir"] {
			*stateDir = cfg.Server.StateDir
		}
	}
	if len(*token) < 16 {
		return errors.New("CC_BRIDGE_TOKEN must contain at least 16 characters")
	}
	host, _, err := net.SplitHostPort(*listen)
	if err != nil || (host != "127.0.0.1" && host != "::1") {
		return errors.New("listen address must be numeric loopback")
	}
	var allowed []string
	for _, name := range strings.Split(*allow, ",") {
		if v := strings.TrimSpace(name); v != "" {
			allowed = append(allowed, v)
		}
	}
	if len(allowed) == 0 && len(cfg.Runs.Profiles) == 0 {
		return errors.New("enable at least one session with --allow or configure a stateless run profile")
	}
	resolvedDir, err := filepath.Abs(*configDir)
	if err != nil {
		return fmt.Errorf("resolve Claude config directory: %w", err)
	}
	*configDir = resolvedDir
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	var manager *runs.Manager
	if len(cfg.Runs.Profiles) > 0 {
		cfg.Runs.ConfigDir = resolvedDir
		manager, err = runs.New(ctx, cfg.Runs)
		if err != nil {
			return fmt.Errorf("configure stateless runner: %w", err)
		}
		defer manager.Close()
	}
	listener, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	defer listener.Close()
	var service *bridge.Service
	if len(allowed) > 0 {
		if *stateDir == "" {
			base, err := os.UserConfigDir()
			if err != nil {
				return fmt.Errorf("locate state directory; set --state-dir: %w", err)
			}
			*stateDir = filepath.Join(base, "cc-bridge")
		}
		if err := store.Open(*stateDir); err != nil {
			return fmt.Errorf("prepare state directory: %w", err)
		}
		name, err := store.CallbackName(*stateDir)
		if err != nil {
			return fmt.Errorf("load callback address: %w", err)
		}
		client, err := transport.New(*configDir, name)
		if err != nil {
			return fmt.Errorf("open bridge inbox: %w", err)
		}
		defer client.Close()
		registry := sessions.Registry{Dir: *configDir, Allow: allowed}
		if manager == nil {
			service = bridge.New(ctx, registry, client, *token)
		} else {
			service = bridge.New(ctx, registry, client, *token, manager)
		}
	} else {
		service = bridge.New(ctx, nil, nil, *token, manager)
	}
	server := &http.Server{Handler: service, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 * 1024}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	log.Printf("cc-bridge listening on %s", listener.Addr())
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return server.Shutdown(shutdownCtx)
	case err := <-done:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}
