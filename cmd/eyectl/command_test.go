package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/foxcool/greedy-eye/internal/eyectl/config"
)

// eyectl runs the program in this process against be.
func eyectl(t *testing.T, be *fakeBackend, stdin string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	srv := httptest.NewServer(be)
	defer srv.Close()
	t.Setenv("GREEDY_EYE_BACKEND_URL", srv.URL)
	t.Setenv("GREEDY_EYE_AUTH_TOKEN", testToken)
	t.Setenv("ENABLE_MUTATIONS", "false") // the terminal does not read it
	var out, errOut bytes.Buffer
	code = run(args, strings.NewReader(stdin), &out, &errOut)
	return code, out.String(), errOut.String()
}

func testConfig(url string) config.Config {
	return config.Config{BackendURL: url, AuthToken: testToken, RequestTimeout: time.Minute, SyncTimeout: time.Minute}
}

func untouchable(t *testing.T) *fakeBackend {
	be := &fakeBackend{}
	be.use(func(rpc string, in []byte, _ proto.Message) error {
		t.Errorf("the backend was asked: %s %s", rpc, in)
		return nil
	})
	return be
}

// TestCallAnswersAsMCP repeats the recorded MCP calls with `eyectl call`: the
// same requests to the backend, the same text back.
func TestCallAnswersAsMCP(t *testing.T) {
	be := &fakeBackend{}
	srv := httptest.NewServer(be)
	defer srv.Close()
	s := newSession(testConfig(srv.URL))
	repeated := map[string]bool{}
	for _, r := range readRecords(t) {
		var req struct {
			Method string
			Params struct {
				Name      string
				Arguments map[string]any
			}
		}
		var ans struct {
			Result *struct {
				IsError bool
				Content []struct{ Text string }
			}
		}
		if err := json.Unmarshal(r.Request, &req); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(r.Answer, &ans); err != nil {
			t.Fatal(err)
		}
		if req.Method != "tools/call" || ans.Result == nil || req.Params.Name == "eye_get_server_version" {
			continue
		}
		var args []string
		if dry, given := req.Params.Arguments[dryRunArg]; given {
			switch dry {
			case false:
				args = append(args, "--write")
			case true:
			default:
				continue // refused in the terminal, see TestOnlyTheFlagCommits
			}
		}
		in, err := json.Marshal(req.Params.Arguments)
		if err != nil {
			t.Fatal(err)
		}
		tool, parsed, err := parseCall(s.tools, append(args, req.Params.Name, "-"), bytes.NewReader(in))
		if err != nil {
			t.Errorf("%s: %v", r.Request, err)
			continue
		}
		var stdout bytes.Buffer
		done := be.replay(t, r)
		err = s.invoke(tool.Tool.Name, parsed, &stdout, io.Discard)
		done()

		want, got := ans.Result.Content[0].Text, strings.TrimSuffix(stdout.String(), "\n")
		if ans.Result.IsError {
			if err == nil || stdout.Len() > 0 {
				t.Errorf("%s: error %v, stdout %q", r.Request, err, &stdout)
				continue
			}
			got = err.Error()
			// Only a call the backend never saw is a mistake in the command line.
			misuse := usageError("")
			if errors.As(err, &misuse) != (len(r.Backend) == 0) {
				t.Errorf("%s: asked the backend %d times, error %T", r.Request, len(r.Backend), err)
			}
		}
		// Not inside a JSON string here, so the quotes are not escaped.
		got = strings.ReplaceAll(normalize(strings.ReplaceAll(got, `"`, `\"`), ""), `\"`, `"`)
		if got != want {
			t.Errorf("%v %s\n got %s\nwant %s", args, r.Request, got, want)
		}
		repeated[req.Params.Name] = true
	}
	if len(repeated) != len(s.tools)-1 {
		t.Errorf("repeated calls of %d tools out of %d", len(repeated), len(s.tools))
	}
}

// TestOnlyTheFlagCommits: nothing but --write makes a tool write, whatever the
// arguments say about dry_run. A refusal comes before the tool is run.
func TestOnlyTheFlagCommits(t *testing.T) {
	tools := toolset(config.Config{})
	refused := func(args ...string) bool {
		_, _, err := parseCall(tools, args, strings.NewReader(""))
		misuse := usageError("")
		return errors.As(err, &misuse) && strings.Contains(err.Error(), "--write")
	}
	count := 0
	for name, tool := range tools {
		if !writes(tool.Tool) {
			if !refused("--write", name) {
				t.Errorf("%s writes nothing but took --write", name)
			}
			continue
		}
		count++
		for _, dry := range []string{"false", `"false"`, "0", `"no"`, "null"} {
			if !refused(name, fmt.Sprintf(`{"dry_run":%s}`, dry)) {
				t.Errorf("%s took dry_run=%s without --write", name, dry)
			}
		}
		if !refused("--write", name, `{"dry_run":true}`) {
			t.Errorf("%s took --write together with dry_run=true", name)
		}
	}
	if count == 0 {
		t.Error("no tool writes")
	}
}

// TestExitCodes runs the whole program: an answer goes to stdout with 0, what
// the backend refuses to stderr with 1.
func TestExitCodes(t *testing.T) {
	be := &fakeBackend{}
	be.use(func(string, []byte, proto.Message) error { return nil })
	for _, args := range [][]string{{"list-portfolios"}, {"call", "eye_list_portfolios"}} {
		if code, stdout, stderr := eyectl(t, be, "", args...); code != 0 || stdout == "" || stderr != "" {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, stdout, stderr)
		}
	}
	be.use(func(string, []byte, proto.Message) error { return errors.New("permission_denied") })
	for _, args := range [][]string{{"list-portfolios"}, {"call", "eye_list_portfolios"}} {
		if code, stdout, stderr := eyectl(t, be, "", args...); code != exitFailure || stdout != "" || !strings.Contains(stderr, "permission_denied") {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, stdout, stderr)
		}
	}
}

// TestHelpNeedsNoSetup: help is what a person with a broken setup reads.
func TestHelpNeedsNoSetup(t *testing.T) {
	t.Setenv("REQUEST_TIMEOUT", "soon")
	for _, args := range [][]string{
		{"help"}, {"--help"}, {"mcp", "--help"}, {"tools", "--help"}, {"version", "-h"},
		{"call", "--help"}, {"get-burn", "--help"}, {"delete-holding", "-h"}, {"tools"},
	} {
		if code, stdout, stderr := eyectl(t, untouchable(t), "", args...); code != 0 || stdout == "" || stderr != "" {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, stdout, stderr)
		}
	}
	if code, _, stderr := eyectl(t, untouchable(t), "", "get-burn"); code != exitFailure || !strings.Contains(stderr, "REQUEST_TIMEOUT") {
		t.Errorf("a bad environment: exit %d, stderr %q", code, stderr)
	}
}

func TestCommandFlagsBecomeArguments(t *testing.T) {
	tools := toolset(config.Config{})
	for _, tc := range []struct {
		args []string
		want map[string]any
	}{
		{[]string{"get-burn"}, map[string]any{}},
		{[]string{"get-burn", "--quote-asset-id", "EUR", "--include-excluded-portfolios"},
			map[string]any{"quote_asset_id": "EUR", "include_excluded_portfolios": true}},
		{[]string{"get-expense-forecast", "--months=6"}, map[string]any{"months": 6.0}},
		{[]string{"list-assets", "--tags", "a", "--tags", "b,c"}, map[string]any{"tags": []any{"a", "b,c"}}},
		{[]string{"delete-holding", "--holding-id", "x"}, map[string]any{"holding_id": "x", "dry_run": true}},
		{[]string{"delete-holding", "--holding-id", "x", "--write"}, map[string]any{"holding_id": "x", "dry_run": false}},
	} {
		got, err := parseCommand(tools[toolName(tc.args[0])], tc.args[1:])
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%v: got %v, %v, want %v", tc.args, got, err, tc.want)
		}
	}
}

// TestEveryToolIsACommand: a tool with an argument the terminal cannot take, or
// a name it cannot spell, fails here and not at its first use.
func TestEveryToolIsACommand(t *testing.T) {
	for name, tool := range toolset(config.Config{}) {
		if toolName(commandName(name)) != name {
			t.Errorf("%s does not survive the command name %s", name, commandName(name))
		}
		code, help, _ := eyectl(t, untouchable(t), "", commandName(name), "--help")
		if code != 0 {
			t.Errorf("%s --help: exit %d", name, code)
		}
		for arg := range tool.Tool.InputSchema.Properties {
			want := "--" + strings.ReplaceAll(arg, "_", "-") + " ("
			if arg == dryRunArg {
				want = "--write"
			}
			if !strings.Contains(help, want) {
				t.Errorf("%s --help does not name %s", name, want)
			}
		}
	}
}

func TestMisuseIsRefusedBeforeTheBackend(t *testing.T) {
	for _, args := range [][]string{
		{},
		{"no-such-command"},
		{"mcp", "extra"},
		{"version", "extra"},
		{"tools", "eye_no_such_tool"},
		{"call"},
		{"call", "eye_no_such_tool"},
		{"call", "eye_get_burn", ""},
		{"call", "--write", "eye_fetch_external_prices", ""},
		{"call", "eye_get_burn", "-"}, // with nothing on stdin
		{"call", "eye_delete_holding", "{}"},
		{"get-expense-forecast", "--months", "2.7"},
		{"call", "eye_get_burn", "[]"},
		{"call", "eye_get_burn", "null"},
		{"call", "eye_get_burn", "{"},
		{"call", "eye_get_burn", `{"qoute_asset_id":"USD"}`},
		{"get-burn", "extra"},
		{"get-burn", "--write"},
		{"get-burn", "--no-such-flag"},
		{"get-asset"},
		{"get-expense-forecast", "--months", "six"},
		{"set-asset-verdict", "--asset-id", "x", "--verdict", "fine"},
		{"delete-holding", "--holding-id", "x", "--dry-run=false"},
	} {
		code, stdout, stderr := eyectl(t, untouchable(t), "", args...)
		if code != exitUsage || stdout != "" || stderr == "" {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, stdout, stderr)
		}
	}
}

// TestToolsPrintsWhatMCPLists: the schemas an agent reads from the terminal are
// the ones an MCP client gets.
func TestToolsPrintsWhatMCPLists(t *testing.T) {
	code, stdout, _ := eyectl(t, untouchable(t), "", "tools")
	var got, want struct {
		Tools  []map[string]any
		Result struct{ Tools []map[string]any }
	}
	if err := json.Unmarshal([]byte(stdout), &got); err != nil || code != 0 {
		t.Fatal(code, err)
	}
	for _, r := range readRecords(t) {
		if r.Mutations && bytes.Contains(r.Request, []byte(`"tools/list"`)) {
			if err := json.Unmarshal(r.Answer, &want); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(got.Tools) == 0 || !reflect.DeepEqual(got.Tools, want.Result.Tools) {
		t.Errorf("eyectl tools differs from tools/list: %d tools, want %d", len(got.Tools), len(want.Result.Tools))
	}

	_, one, _ := eyectl(t, untouchable(t), "", "tools", "eye_get_burn")
	var tool map[string]any
	if err := json.Unmarshal([]byte(one), &tool); err != nil || !reflect.DeepEqual(tool, find(got.Tools, "eye_get_burn")) {
		t.Errorf("one tool: %v, %s", err, one)
	}
}

func find(tools []map[string]any, name string) map[string]any {
	for _, t := range tools {
		if t["name"] == name {
			return t
		}
	}
	return nil
}

// TestTokenStaysOffPlainHTTP: every command and the MCP server refuse to send
// the token in clear text to another machine, and say which address it was.
func TestTokenStaysOffPlainHTTP(t *testing.T) {
	t.Setenv("GREEDY_EYE_BACKEND_URL", "http://eye.example.com:8080")
	t.Setenv("GREEDY_EYE_AUTH_TOKEN", testToken)
	t.Setenv("GREEDY_EYE_ALLOW_HTTP", "")
	t.Setenv("REQUEST_TIMEOUT", "1ms") // a call that is made after all fails at once
	for _, args := range [][]string{
		{"mcp"},
		{"list-portfolios"},
		{"create-manual-account", "--name", "x", "--write"},
		{"call", "eye_list_portfolios", "{}"},
	} {
		var stdout, stderr bytes.Buffer
		code := run(args, strings.NewReader(""), &stdout, &stderr)
		if code != exitFailure || stdout.Len() > 0 || !strings.Contains(stderr.String(), "clear text to eye.example.com:8080") {
			t.Errorf("%v: exit %d, stdout %s, stderr %s", args, code, &stdout, &stderr)
		}
	}
	for _, args := range [][]string{{"help"}, {"tools"}, {"version"}, {"list-portfolios", "--help"}} {
		var stdout, stderr bytes.Buffer
		if code := run(args, strings.NewReader(""), &stdout, &stderr); code != 0 {
			t.Errorf("%v asks no backend, yet exits %d: %s", args, code, &stderr)
		}
	}
}

// TestAllowedPlainHTTP: with GREEDY_EYE_ALLOW_HTTP=true the token goes to another
// machine, one line on stderr says so, stdout has the answer alone, and a
// redirect is refused all the same. A proxy stands in for the other machine, so
// this also shows that a proxy is given the token.
func TestAllowedPlainHTTP(t *testing.T) {
	const host = "eye.example.com:8080"
	be := &fakeBackend{} // refuses a request without the token
	be.use(func(string, []byte, proto.Message) error { return nil })
	redirects, asked := false, []string{}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Host)
		if redirects {
			http.Redirect(w, r, "http://other.example.com"+r.URL.Path, http.StatusTemporaryRedirect)
			return
		}
		be.ServeHTTP(w, r)
	}))
	defer proxy.Close()

	const callTool = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"eye_list_portfolios","arguments":{}}}` + "\n"
	for _, redirects = range []bool{false, true} {
		for _, args := range [][]string{{"list-portfolios"}, {"call", "eye_list_portfolios", "{}"}, {"mcp"}} {
			asked = nil
			cmd := exec.Command(os.Args[0], args...) // #nosec G204 -- the test's own binary
			cmd.Env = append(os.Environ(), childEnv+"=1", "GREEDY_EYE_BACKEND_URL=http://"+host, "GREEDY_EYE_AUTH_TOKEN="+testToken,
				"GREEDY_EYE_ALLOW_HTTP=true", "HTTP_PROXY="+proxy.URL, "http_proxy="+proxy.URL, "NO_PROXY=", "no_proxy=")
			var stdout, stderr bytes.Buffer
			cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(callTool), &stdout, &stderr
			err := cmd.Run()
			if (err != nil) != (redirects && args[0] != "mcp") {
				t.Errorf("%v, redirects %t: %v, stderr %s", args, redirects, err, &stderr)
			}
			if !reflect.DeepEqual(asked, []string{host}) {
				t.Errorf("%v, redirects %t: asked %v, want %s once", args, redirects, asked, host)
			}
			if n := strings.Count(stderr.String(), "clear text to "+host); n != 1 {
				t.Errorf("%v, redirects %t: %d warnings: %s", args, redirects, n, &stderr)
			}
			if strings.Contains(stdout.String(), "clear text") || strings.Contains(stderr.String(), testToken) {
				t.Errorf("%v, redirects %t: stdout %s, stderr %s", args, redirects, &stdout, &stderr)
			}
			if said := stdout.String() + stderr.String(); strings.Contains(said, "redirect to http://other.example.com/") != redirects {
				t.Errorf("%v, redirects %t: %s", args, redirects, said)
			}
			if args[0] == "mcp" && (strings.Count(stdout.String(), "\n") != 1 || !json.Valid(stdout.Bytes()) ||
				strings.Contains(stdout.String(), `"isError":true`) != redirects) {
				t.Errorf("mcp, redirects %t: stdout %s", redirects, &stdout)
			}
		}
	}
}
