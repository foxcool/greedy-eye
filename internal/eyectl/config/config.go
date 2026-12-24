// Package config loads runtime configuration from the environment.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"
)

// Config holds all runtime settings for the MCP server.
type Config struct {
	// BackendURL is the base URL of the greedy-eye Connect-RPC backend
	// (for example "http://localhost:8080" or "http://greedy-eye:8080").
	BackendURL string
	// AuthToken is an optional psina credential (a personal access token) sent as
	// "Authorization: Bearer <token>" on every backend call. Required when the
	// backend sits behind psina ForwardAuth; empty for direct-to-eye dev.
	AuthToken string
	// Protocol selects how we talk to the backend: "connect" (default) or "grpc".
	// Connect works over plain HTTP/1.1; grpc requires HTTP/2 (h2c for plaintext).
	Protocol string
	// RequestTimeout bounds a single backend call, SyncTimeout one account sync.
	RequestTimeout time.Duration
	SyncTimeout    time.Duration
	// EnableMutations gates write/execute tools (create, delete, execute-rule, ...).
	// Off by default: an LLM-facing surface should not be able to move money
	// or mutate state unless explicitly opted in.
	EnableMutations bool
}

// Load reads configuration from environment variables, applying defaults.
func Load() (Config, error) {
	cfg := Config{
		BackendURL:      getEnv("GREEDY_EYE_BACKEND_URL", "http://localhost:8080"),
		AuthToken:       getEnv("GREEDY_EYE_AUTH_TOKEN", ""),
		Protocol:        strings.ToLower(getEnv("BACKEND_PROTOCOL", "connect")),
		EnableMutations: getEnv("ENABLE_MUTATIONS", "false") == "true",
	}

	timeoutStr := getEnv("REQUEST_TIMEOUT", "30s")
	d, err := time.ParseDuration(timeoutStr)
	if err != nil {
		return Config{}, fmt.Errorf("invalid REQUEST_TIMEOUT %q: %w", timeoutStr, err)
	}
	cfg.RequestTimeout = d

	// The backend bounds a sync at 3 minutes on its own clock and does not stop
	// when the caller hangs up, so the caller waits a little longer than that.
	syncStr := getEnv("SYNC_TIMEOUT", "4m")
	if cfg.SyncTimeout, err = time.ParseDuration(syncStr); err != nil {
		return Config{}, fmt.Errorf("invalid SYNC_TIMEOUT %q: %w", syncStr, err)
	}
	if cfg.SyncTimeout <= 0 {
		return Config{}, fmt.Errorf("invalid SYNC_TIMEOUT %q: must be positive", syncStr)
	}

	switch cfg.Protocol {
	case "connect", "grpc":
	default:
		return Config{}, fmt.Errorf("invalid BACKEND_PROTOCOL %q (want connect|grpc)", cfg.Protocol)
	}

	// The value may hold a password, so the error does not repeat it.
	u, err := url.Parse(cfg.BackendURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return Config{}, errors.New("invalid GREEDY_EYE_BACKEND_URL: want http://host[:port] or https://host[:port]")
	}

	return cfg, nil
}

// LogURL is BackendURL without the user and password it may hold.
func (c Config) LogURL() string {
	u, err := url.Parse(c.BackendURL)
	if err != nil {
		return "(not a URL)"
	}
	u.User = nil
	return u.String()
}

func getEnv(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return fallback
}
