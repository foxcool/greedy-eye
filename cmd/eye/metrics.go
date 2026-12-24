package main

import (
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/foxcool/greedy-eye/internal/metrics"
)

// validateMetrics refuses to serve metrics on the API's port: the edge publishes
// that one.
func validateMetrics(config *Config) error {
	if config.Metrics.Listen == "" {
		return nil
	}
	_, port, err := net.SplitHostPort(config.Metrics.Listen)
	if err != nil {
		return fmt.Errorf("metrics.listen: want host:port or :port: %w", err)
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 {
		return fmt.Errorf("metrics.listen %q: want a port from 1 to 65535", config.Metrics.Listen)
	}
	if int(n) == config.Server.Port {
		return fmt.Errorf("metrics.listen %q: port %d serves the API and is published by the proxy, use another", config.Metrics.Listen, n)
	}
	return nil
}

// serveMetrics answers GET /metrics on its own listener, so no route to the API
// reaches it. A port that cannot be bound fails the start: metrics that are asked
// for and missing would look like a dead service.
func serveMetrics(listen string, m *metrics.Metrics, log *slog.Logger) (*http.Server, error) {
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return nil, fmt.Errorf("serve metrics: %w", err)
	}
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", m.Handler(log))
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
			log.Error("metrics server stopped", slog.Any("error", err))
		}
	}()
	log.Info("metrics served", slog.String("address", listener.Addr().String()))
	return server, nil
}
