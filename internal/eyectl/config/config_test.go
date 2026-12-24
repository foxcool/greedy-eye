package config

import (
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
