// Package config loads runtime configuration from the environment.
package config

import (
	"errors"
	"fmt"
	"net"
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
	// ClearTextHost is where the token goes unencrypted, by GREEDY_EYE_ALLOW_HTTP;
	// empty when it does not leave this machine in clear text.
	ClearTextHost string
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
	allowHTTP := getEnv("GREEDY_EYE_ALLOW_HTTP", "false")
	if allowHTTP != "true" && allowHTTP != "false" {
		return Config{}, fmt.Errorf("invalid GREEDY_EYE_ALLOW_HTTP %q (want true|false)", allowHTTP)
	}
	if cfg.AuthToken != "" && u.Scheme == "http" && !isLoopback(u.Hostname()) {
		// A private address proves nothing: a stranger's Wi-Fi has them too.
		if allowHTTP != "true" {
			return Config{}, fmt.Errorf("GREEDY_EYE_AUTH_TOKEN would go in clear text to %s: use https://, "+
				"or for a backend on this machine http://localhost or a loopback address. Where a VPN already encrypts "+
				"the traffic, or the network is your own and trusted, set GREEDY_EYE_ALLOW_HTTP=true", u.Host)
		}
		cfg.ClearTextHost = u.Host
	}

	return cfg, nil
}

// Warning is what to say at the start about the token in clear text, empty when
// there is nothing to say.
func (c Config) Warning() string {
	if c.ClearTextHost == "" {
		return ""
	}
	return "the token goes in clear text to " + c.ClearTextHost + " (GREEDY_EYE_ALLOW_HTTP=true)"
}

// isLoopback reports whether requests to host stay on this machine. Of names it
// takes "localhost" alone, spelled as Go's HTTP_PROXY exemption has it: any other,
// such as "eye.localhost", may go to a proxy or be resolved elsewhere.
func isLoopback(host string) bool {
	return host == "localhost" || net.ParseIP(host).IsLoopback()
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
