// Command eyectl is the client program of a greedy-eye instance. It holds no
// state and needs none of the server's configuration: every action is a
// Connect-RPC call to the backend it is pointed at.
//
// `eyectl mcp` runs the tool set as an MCP server over stdio. An MCP client
// launches it and speaks JSON-RPC over stdin/stdout, so all logging goes to
// stderr.
package main

import (
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"

	"github.com/mark3labs/mcp-go/server"

	"github.com/foxcool/greedy-eye/internal/eyectl/backend"
	"github.com/foxcool/greedy-eye/internal/eyectl/buildinfo"
	"github.com/foxcool/greedy-eye/internal/eyectl/config"
	"github.com/foxcool/greedy-eye/internal/eyectl/mcpserver"
)

const usage = `eyectl - client of a greedy-eye instance

Usage:
  eyectl mcp        serve the tools to an MCP client over stdin/stdout
  eyectl version    print which build this is

Configuration comes from the environment, see docs/eyectl.md.
`

const (
	exitFailure = 1
	exitUsage   = 2
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		_, _ = fmt.Fprint(stderr, usage)
		return exitUsage
	}
	switch args[0] {
	case "mcp":
		return serveMCP(stderr)
	case "version":
		_, _ = fmt.Fprintln(stdout, buildinfo.String())
		return 0
	case "help", "-h", "--help":
		_, _ = fmt.Fprint(stdout, usage)
		return 0
	default:
		_, _ = fmt.Fprintf(stderr, "eyectl: unknown command %q\n\n%s", args[0], usage)
		return exitUsage
	}
}

func serveMCP(stderr io.Writer) int {
	// stdout carries the MCP protocol; logs must not touch it.
	logger := slog.New(slog.NewJSONHandler(stderr, nil))

	cfg, err := config.Load()
	if err != nil {
		logger.Error("invalid configuration", "error", err)
		return exitFailure
	}

	s := mcpserver.New(cfg, backend.New(cfg))

	logger.Info("starting MCP stdio server",
		"build", buildinfo.String(),
		"backend", cfg.BackendURL,
		"protocol", cfg.Protocol,
		"mutations_enabled", cfg.EnableMutations,
	)

	// ServeStdio reads from stdin / writes to stdout and handles SIGINT/SIGTERM
	// for graceful shutdown. Its internal error logger is routed to stderr.
	errLog := log.New(stderr, "", log.LstdFlags)
	if err := server.ServeStdio(s, server.WithErrorLogger(errLog)); err != nil {
		logger.Error("server failed", "error", err)
		return exitFailure
	}
	logger.Info("server stopped")
	return 0
}
