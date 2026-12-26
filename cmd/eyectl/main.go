// Command eyectl is the client program of a greedy-eye instance. It holds no
// state and needs none of the server's configuration: every action is a
// Connect-RPC call to the backend it is pointed at.
//
// One tool set is served three ways: `eyectl mcp` is an MCP server over stdio,
// `eyectl <command>` runs a tool from the terminal, `eyectl call` runs one with
// JSON arguments. An MCP client speaks JSON-RPC over stdin/stdout, so all logging
// goes to stderr.
package main

import (
	"errors"
	"flag"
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
  eyectl <command> [flags]                 run one action, eyectl <command> --help explains it
  eyectl call [--write] <tool> [<json>|-]  the same with the arguments as a JSON object
  eyectl tools [<tool>]                    print the tools with their JSON schemas
  eyectl mcp                               serve the tools to an MCP client over stdin/stdout
  eyectl version                           print which build this is
  eyectl help                              list the commands

An action that writes shows its plan; only --write commits it.
Exit codes: 0 done, 1 failed, 2 wrong command line, 3 done in part, 4 a write
whose outcome is unknown: check before repeating it.
Configuration comes from the environment, see docs/eyectl.md.
`

const (
	exitFailure = 1 // nothing of what was asked is done
	exitUsage   = 2 // the command line is wrong, the backend was not asked
	exitPartial = 3 // a part is done, stderr names the rest
	exitUnknown = 4 // a write was sent and no answer came: it may be done
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, usage)
		return exitUsage
	}
	if args[0] == "mcp" && len(args) == 1 {
		return serveMCP(stderr)
	}
	err := runCommand(args[0], args[1:], stdin, stdout, stderr)
	if err == nil {
		return 0
	}
	_, _ = fmt.Fprintf(stderr, "eyectl: %v\n", err)
	var misuse usageError
	var partial partialError
	var unknown *backend.UnknownOutcomeError
	switch {
	case errors.As(err, &misuse):
		return exitUsage
	case errors.As(err, &partial):
		return exitPartial
	case errors.As(err, &unknown):
		return exitUnknown
	default:
		return exitFailure
	}
}

func runCommand(name string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	// The schemas need no backend, so help works in a bad environment.
	tools := toolset(config.Config{})
	switch name {
	case "help", "-h", "--help":
		_, _ = fmt.Fprint(stdout, usage)
		printCommands(tools, stdout)
		return nil
	case "mcp", "version", "tools":
		if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
			_, err := fmt.Fprint(stdout, usage)
			return err
		}
		if name == "tools" {
			return printTools(tools, args, stdout)
		}
		if len(args) > 0 {
			return usageError(name + " takes no arguments")
		}
		_, err := fmt.Fprintln(stdout, buildinfo.String())
		return err
	}

	var in map[string]any
	var err error
	tool, isCommand := tools[toolName(name)]
	switch {
	case name == "call":
		tool, in, err = parseCall(tools, args, stdin)
		if errors.Is(err, flag.ErrHelp) {
			_, err := fmt.Fprint(stdout, callHelp)
			return err
		}
	case isCommand:
		in, err = parseCommand(tool, args)
		if errors.Is(err, flag.ErrHelp) {
			printCommandHelp(tool.Tool, stdout)
			return nil
		}
	default:
		return usageError(fmt.Sprintf("unknown command %q, see eyectl help", name))
	}
	if err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if w := cfg.Warning(); w != "" {
		_, _ = fmt.Fprintln(stderr, "warning: "+w)
	}
	return newSession(cfg).invoke(tool.Tool.Name, in, stdout, stderr)
}

func serveMCP(stderr io.Writer) int {
	// stdout carries the MCP protocol; logs must not touch it.
	logger := slog.New(slog.NewJSONHandler(stderr, nil))

	cfg, err := config.Load()
	if err != nil {
		logger.Error("invalid configuration", "error", err)
		return exitFailure
	}

	if w := cfg.Warning(); w != "" {
		logger.Warn(w)
	}

	s := mcpserver.New(cfg, backend.New(cfg))

	logger.Info("starting MCP stdio server",
		"build", buildinfo.String(),
		"backend", cfg.LogURL(),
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
