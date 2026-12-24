package main

import (
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"testing"

	"github.com/foxcool/greedy-eye/internal/adapter/ratelimit"
	"github.com/foxcool/greedy-eye/internal/metrics"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMetricsAreOffByDefault(t *testing.T) {
	orig := os.Args
	t.Cleanup(func() { os.Args = orig })
	os.Args = []string{"eye"}

	cfg, err := getConfig()
	require.NoError(t, err)
	assert.Empty(t, cfg.Metrics.Listen)

	t.Setenv("EYE_METRICS_LISTEN", ":9100")
	cfg, err = getConfig()
	require.NoError(t, err)
	assert.Equal(t, ":9100", cfg.Metrics.Listen)
}

func TestValidateMetrics(t *testing.T) {
	for listen, ok := range map[string]bool{
		"": true, ":9100": true, "127.0.0.1:9100": true, "[::1]:9100": true,
		// The API's port, which the proxy publishes.
		":8080": false, "127.0.0.1:8080": false,
		"9100": false, ":": false, ":0": false, ":http": false, ":70000": false,
	} {
		c := &Config{}
		c.Server.Port = 8080
		c.Metrics.Listen = listen
		assert.Equal(t, ok, validateMetrics(c) == nil, "listen %q", listen)
	}
}

func TestServeMetrics(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	free, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := free.Addr().String()

	_, err = serveMetrics(addr, metrics.New(ratelimit.NewRegistry()), log)
	require.Error(t, err, "a taken port must stop the start")
	require.NoError(t, free.Close())

	server, err := serveMetrics(addr, metrics.New(ratelimit.NewRegistry()), log)
	require.NoError(t, err)
	t.Cleanup(func() { _ = server.Close() })
	for path, want := range map[string]int{"/metrics": http.StatusOK, "/": http.StatusNotFound} {
		resp, err := http.Get("http://" + addr + path)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		assert.Equal(t, want, resp.StatusCode, path)
	}
}
