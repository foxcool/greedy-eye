package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"

	"connectrpc.com/connect"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/foxcool/greedy-eye/internal/eyectl/backend"
	"github.com/foxcool/greedy-eye/internal/eyectl/config"
	"github.com/foxcool/greedy-eye/internal/eyectl/mcpserver"
)

// Terminal commands, `call` and `tools` are read off the registered MCP tools:
// names, arguments and help texts have no second description here.

const (
	toolPrefix = "eye_"
	dryRunArg  = "dry_run"
	writeFlag  = "write"
)

// toolset is every tool, the writing ones included: in the terminal a write is
// allowed per call by --write, so ENABLE_MUTATIONS has no say.
func toolset(cfg config.Config, opts ...connect.ClientOption) map[string]*server.ServerTool {
	cfg.EnableMutations = true
	return mcpserver.New(cfg, backend.New(cfg, opts...)).ListTools()
}

const callHelp = `Usage: eyectl call [--write] <tool> [<arguments as a JSON object> | -]

With - the arguments are read from stdin. "eyectl tools" lists the tools and
their schemas. --write commits; without it a tool that writes shows its plan.
`

func commandName(tool string) string {
	return strings.ReplaceAll(strings.TrimPrefix(tool, toolPrefix), "_", "-")
}

func toolName(command string) string {
	return toolPrefix + strings.ReplaceAll(command, "-", "_")
}

func writes(t mcp.Tool) bool {
	_, ok := t.InputSchema.Properties[dryRunArg]
	return ok
}

// property is the part of an argument's JSON schema the terminal needs.
type property struct {
	kind, description string
	enum              []string
}

func propertyOf(t mcp.Tool, name string) property {
	schema, _ := t.InputSchema.Properties[name].(map[string]any)
	p := property{}
	p.kind, _ = schema["type"].(string)
	p.description, _ = schema["description"].(string)
	p.enum, _ = schema["enum"].([]string)
	return p
}

// printTools writes the schemas the way an MCP tools/list answer carries them:
// all of them, or the one named.
func printTools(tools map[string]*server.ServerTool, args []string, stdout io.Writer) error {
	if len(args) > 1 {
		return usageError("tools takes at most one name")
	}
	list := make([]mcp.Tool, 0, len(tools))
	for _, name := range slices.Sorted(maps.Keys(tools)) {
		list = append(list, tools[name].Tool)
	}
	enc := json.NewEncoder(stdout)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if len(args) == 0 {
		return enc.Encode(map[string]any{"tools": list})
	}
	t, ok := tools[args[0]]
	if !ok {
		return usageError(fmt.Sprintf("no tool %q", args[0]))
	}
	return enc.Encode(t.Tool)
}

// parseCall reads `call [--write] <tool> [<json>|-]`.
func parseCall(tools map[string]*server.ServerTool, args []string, stdin io.Reader) (*server.ServerTool, map[string]any, error) {
	fs := newFlagSet("call")
	write := fs.Bool(writeFlag, false, "")
	if err := parseFlags(fs, args); err != nil {
		return nil, nil, err
	}
	if fs.NArg() < 1 || fs.NArg() > 2 {
		return nil, nil, usageError("call takes a tool name and one JSON object; flags go before the name")
	}
	tool, ok := tools[fs.Arg(0)]
	if !ok {
		return nil, nil, usageError(fmt.Sprintf("no tool %q", fs.Arg(0)))
	}
	// An empty argument is an unset shell variable, not a call without arguments.
	raw := []byte("{}")
	if fs.NArg() == 2 {
		raw = []byte(fs.Arg(1))
	}
	if fs.Arg(1) == "-" {
		var err error
		if raw, err = io.ReadAll(stdin); err != nil {
			return nil, nil, fmt.Errorf("read the arguments: %w", err)
		}
	}
	var in map[string]any
	if err := json.Unmarshal(raw, &in); err != nil || in == nil {
		return nil, nil, usageError("the arguments are not a JSON object")
	}
	// An MCP client is told nothing about a misspelt argument; here it is an error.
	for _, name := range slices.Sorted(maps.Keys(in)) {
		if _, ok := tool.Tool.InputSchema.Properties[name]; !ok {
			return nil, nil, usageError(fmt.Sprintf("%s has no argument %q", tool.Tool.Name, name))
		}
	}
	if err := allowWrite(tool.Tool, in, *write); err != nil {
		return nil, nil, err
	}
	return tool, in, nil
}

// allowWrite makes --write the only way to commit. dry_run in the arguments may
// repeat what the flag says and never overrules it: tools read "false" and 0 as
// false too, so anything but a plain true needs the flag.
func allowWrite(t mcp.Tool, args map[string]any, write bool) error {
	if !writes(t) {
		if write {
			return usageError(t.Name + " writes nothing: drop --" + writeFlag)
		}
		return nil
	}
	if given, ok := args[dryRunArg]; ok && given != !write {
		if write {
			return usageError("--" + writeFlag + " commits, and " + dryRunArg + " in the arguments does not say false")
		}
		return usageError("a commit needs --" + writeFlag + "; without it " + dryRunArg + " can only be true")
	}
	args[dryRunArg] = !write
	return nil
}

// parseCommand reads `<command> [--flags]`, the flags being the tool's arguments.
func parseCommand(tool *server.ServerTool, args []string) (map[string]any, error) {
	t := tool.Tool
	in := map[string]any{}
	fs := newFlagSet(commandName(t.Name))
	write := fs.Bool(writeFlag, false, "")
	for name := range t.InputSchema.Properties {
		if name == dryRunArg {
			continue
		}
		flagName := strings.ReplaceAll(name, "_", "-")
		switch p := propertyOf(t, name); p.kind {
		case "string":
			fs.Func(flagName, "", func(v string) error {
				if len(p.enum) > 0 && !slices.Contains(p.enum, v) {
					return fmt.Errorf("want one of %s", choices(p.enum))
				}
				in[name] = v
				return nil
			})
		case "number":
			fs.Func(flagName, "", func(v string) error {
				n, err := strconv.ParseFloat(v, 64)
				if err != nil {
					return errors.New("want a number")
				}
				in[name] = n
				return nil
			})
		case "boolean":
			fs.BoolFunc(flagName, "", func(v string) error {
				b, err := strconv.ParseBool(v)
				if err != nil {
					return errors.New("want true or false")
				}
				in[name] = b
				return nil
			})
		case "array":
			fs.Func(flagName, "", func(v string) error {
				list, _ := in[name].([]any)
				in[name] = append(list, v)
				return nil
			})
		default:
			return nil, fmt.Errorf("argument %s of %s has type %q, which has no flag: use eyectl call", name, t.Name, p.kind)
		}
	}
	if err := parseFlags(fs, args); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		return nil, usageError(fmt.Sprintf("unexpected argument %q: everything is passed by flags", fs.Arg(0)))
	}
	for _, name := range t.InputSchema.Required {
		if _, ok := in[name]; !ok {
			return nil, usageError("missing --" + strings.ReplaceAll(name, "_", "-"))
		}
	}
	return in, allowWrite(t, in, *write)
}

// newFlagSet is a flag set that prints nothing itself: a mistake is reported in
// one line, and help goes to stdout.
func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

// parseFlags returns flag.ErrHelp as it is and any other mistake as misuse.
func parseFlags(fs *flag.FlagSet, args []string) error {
	err := fs.Parse(args)
	if err == nil || errors.Is(err, flag.ErrHelp) {
		return err
	}
	return usageError(fmt.Sprintf("%v, see eyectl %s --help", err, fs.Name()))
}

func printCommandHelp(t mcp.Tool, w io.Writer) {
	_, _ = fmt.Fprintf(w, "Usage: eyectl %s [flags]\n\n%s\n\nFlags:\n", commandName(t.Name), t.Description)
	for _, name := range slices.Sorted(maps.Keys(t.InputSchema.Properties)) {
		if name == dryRunArg {
			continue
		}
		p := propertyOf(t, name)
		kind := p.kind
		if kind == "array" {
			kind = "string, repeatable"
		}
		if slices.Contains(t.InputSchema.Required, name) {
			kind += ", required"
		}
		_, _ = fmt.Fprintf(w, "  --%s (%s)\n      %s\n", strings.ReplaceAll(name, "_", "-"), kind, p.description)
		if len(p.enum) > 0 {
			_, _ = fmt.Fprintf(w, "      One of: %s\n", choices(p.enum))
		}
	}
	if writes(t) {
		_, _ = fmt.Fprintf(w, "  --%s\n      Commit. Without it the command only shows its plan. It stands for dry_run=false above.\n", writeFlag)
	}
}

// choices lists an enum without the empty value that stands for "not given".
func choices(enum []string) string {
	return strings.Join(slices.DeleteFunc(slices.Clone(enum), func(v string) bool { return v == "" }), ", ")
}

func printCommands(tools map[string]*server.ServerTool, w io.Writer) {
	for _, section := range []struct {
		title  string
		writes bool
	}{{"Commands that read:", false}, {"Commands that write (a plan without --" + writeFlag + "):", true}} {
		_, _ = fmt.Fprintf(w, "\n%s\n", section.title)
		for _, name := range slices.Sorted(maps.Keys(tools)) {
			if writes(tools[name].Tool) == section.writes {
				_, _ = fmt.Fprintf(w, "  %s\n", commandName(name))
			}
		}
	}
}

// session runs tools against a backend and knows what the text of an answer does
// not carry: whether the last one asked the backend, and whether its write was
// left without an answer.
type session struct {
	tools   map[string]*server.ServerTool
	asked   atomic.Bool
	unknown atomic.Pointer[backend.UnknownOutcomeError]
}

func newSession(cfg config.Config) *session {
	s := &session{}
	s.tools = toolset(cfg, connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			s.asked.Store(true)
			resp, err := next(ctx, req)
			var unknown *backend.UnknownOutcomeError
			if errors.As(err, &unknown) {
				s.unknown.Store(unknown)
			}
			return resp, err
		}
	})))
	return s
}

// invoke runs a tool and prints its answer to stdout. What the tool or the
// answer says went wrong comes back as an error; what is only worth knowing goes
// to stderr.
func (s *session) invoke(name string, args map[string]any, stdout, stderr io.Writer) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	s.asked.Store(false)
	s.unknown.Store(nil)
	var req mcp.CallToolRequest
	req.Params.Name, req.Params.Arguments = name, args
	res, err := s.tools[name].Handler(ctx, req)
	if err != nil {
		return err
	}
	var text strings.Builder
	for _, c := range res.Content {
		t, ok := c.(mcp.TextContent)
		if !ok {
			return fmt.Errorf("%s answered with something other than text", name)
		}
		text.WriteString(t.Text)
	}
	if res.IsError {
		if !s.asked.Load() {
			return usageError(text.String()) // the tool refused its arguments
		}
		if unknown := s.unknown.Load(); unknown != nil {
			return unknown
		}
		return errors.New(text.String())
	}
	if _, err := fmt.Fprintln(stdout, text.String()); err != nil {
		return err
	}
	if dry, writes := args[dryRunArg]; writes && dry == false {
		notes, err := committed(name, text.String())
		for _, note := range notes {
			_, _ = fmt.Fprintf(stderr, "eyectl: note: %s\n", note)
		}
		return err
	}
	return nil
}

// usageError is a mistake in the command line, as opposed to a failed call.
type usageError string

func (e usageError) Error() string { return string(e) }
