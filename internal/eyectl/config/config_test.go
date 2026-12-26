package config

import (
	"strings"
	"testing"
	"time"
)

func TestLoadTimeouts(t *testing.T) {
	t.Setenv("REQUEST_TIMEOUT", "")
	t.Setenv("SYNC_TIMEOUT", "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RequestTimeout != 30*time.Second || cfg.SyncTimeout != 4*time.Minute {
		t.Errorf("defaults = %v and %v, want 30s and 4m", cfg.RequestTimeout, cfg.SyncTimeout)
	}

	t.Setenv("SYNC_TIMEOUT", "10m")
	if cfg, err = Load(); err != nil || cfg.SyncTimeout != 10*time.Minute || cfg.RequestTimeout != 30*time.Second {
		t.Errorf("SYNC_TIMEOUT=10m gives %v and %v, %v", cfg.RequestTimeout, cfg.SyncTimeout, err)
	}
	// Zero would mean no limit at all to the HTTP client.
	for _, bad := range []string{"long", "0s", "-1m"} {
		t.Setenv("SYNC_TIMEOUT", bad)
		if _, err := Load(); err == nil {
			t.Errorf("SYNC_TIMEOUT=%s is accepted", bad)
		}
	}
}

// TestLoadTokenInClearText: a token goes over plain http to this machine only.
func TestLoadTokenInClearText(t *testing.T) {
	for url, ok := range map[string]bool{
		"https://eye.example.com":             true,
		"http://localhost:8080":               true,
		"http://localhost":                    true,
		"http://127.0.0.1:8080":               true,
		"http://127.8.9.10":                   true,
		"http://[::1]:8080":                   true,
		"http://eye.example.com":              false,
		"HTTP://eye.example.com":              false,
		"http://localhost.example.com:8080":   false,
		"http://127.0.0.1.example.com":        false,
		"http://localhost@eye.example.com":    false,
		"http://user:hunter2@eye.example.com": false,
		"http://192.0.2.1:8080":               false,
		"http://10.0.0.1:8080":                false,
		"http://0.0.0.0:8080":                 false,
		"http://[2001:db8::1]:8080":           false,
		"http://greedy-eye:8080":              false,
		// A name that a resolver or HTTP_PROXY may send off this machine.
		"http://eye.localhost:8080": false,
		"http://localhost.:8080":    false,
	} {
		t.Setenv("GREEDY_EYE_BACKEND_URL", url)
		t.Setenv("GREEDY_EYE_AUTH_TOKEN", "psn_test")
		t.Setenv("GREEDY_EYE_ALLOW_HTTP", "")
		_, err := Load()
		if (err == nil) != ok {
			t.Errorf("a token to %s: %v, want accepted = %v", url, err, ok)
		}
		if err != nil && (!strings.Contains(err.Error(), "https://") || !strings.Contains(err.Error(), "VPN") ||
			!strings.Contains(err.Error(), "GREEDY_EYE_ALLOW_HTTP=true") || strings.Contains(err.Error(), "psn_test") || strings.Contains(err.Error(), "hunter2")) {
			t.Errorf("%s: the error must say what to do and hold no secret: %v", url, err)
		}
		// Allowed, it works, and a warning names the host when there is a reason.
		t.Setenv("GREEDY_EYE_ALLOW_HTTP", "true")
		cfg, err := Load()
		if err != nil || (cfg.Warning() == "") != ok || strings.Contains(cfg.Warning(), "hunter2") {
			t.Errorf("a token to %s, allowed: %v, warning %q", url, err, cfg.Warning())
		}
		t.Setenv("GREEDY_EYE_ALLOW_HTTP", "false")
		if _, err := Load(); (err == nil) != ok {
			t.Errorf("a token to %s, not allowed: %v", url, err)
		}
		t.Setenv("GREEDY_EYE_AUTH_TOKEN", "")
		if _, err := Load(); err != nil {
			t.Errorf("%s without a token: %v", url, err)
		}
	}
}

func TestLoadAllowHTTPValue(t *testing.T) {
	t.Setenv("GREEDY_EYE_BACKEND_URL", "https://eye.example.com")
	for _, bad := range []string{"1", "TRUE", "yes", "true ", "eye.example.com"} {
		t.Setenv("GREEDY_EYE_ALLOW_HTTP", bad)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "GREEDY_EYE_ALLOW_HTTP") {
			t.Errorf("GREEDY_EYE_ALLOW_HTTP=%q: %v", bad, err)
		}
	}
}
