package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	_ "github.com/foxcool/greedy-eye/api/v1" // registers the messages the fake backend answers with
)

// The records began as calls to greedy-eye-mcp v0.18.0, where these tools came
// from; a deliberate change of an answer rewrites its line. Each line is one JSON-RPC request, what the server asked the backend and
// was told, and the answer the client read. The data is synthetic.
const recordFile = "testdata/tool-calls.jsonl"

const (
	childEnv  = "EYECTL_TEST_RUN_MAIN"
	testToken = "test-token"
	buildMark = "<build>"
)

var (
	recordFrom = flag.String("record-from", "", "make "+recordFile+" anew with this server command")
	update     = flag.Bool("update", false, "rewrite the answers in "+recordFile+", keeping what the backend was asked and said")
)

// TestMain lets the test binary stand in for eyectl, so the replay covers the
// whole program: arguments, environment, stdin and stdout.
func TestMain(m *testing.M) {
	if os.Getenv(childEnv) != "" {
		main()
		return
	}
	os.Exit(m.Run())
}

type exchange struct {
	RPC      string          `json:"rpc"`
	Request  json.RawMessage `json:"request"`
	Response json.RawMessage `json:"response,omitempty"`
	Error    string          `json:"error,omitempty"`
}

type record struct {
	Mutations bool            `json:"mutations"`
	Request   json.RawMessage `json:"request"`
	Backend   []exchange      `json:"backend,omitempty"`
	Answer    json.RawMessage `json:"answer"`
}

// TestReplaysRecordedCalls: eyectl mcp asks the backend the same and answers
// byte for byte as recorded, but for what normalize names.
func TestReplaysRecordedCalls(t *testing.T) {
	if *recordFrom != "" {
		recordCalls(t, strings.Fields(*recordFrom))
		return
	}
	records := readRecords(t)
	for _, mutations := range []bool{false, true} {
		t.Run(fmt.Sprintf("mutations=%t", mutations), func(t *testing.T) {
			be := &fakeBackend{}
			s := startServer(t, be, mutations, os.Args[0], "mcp")
			count := 0
			for i, r := range records {
				if r.Mutations != mutations {
					continue
				}
				count++
				done := be.replay(t, r)
				got := s.call(t, r.Request)
				done()
				if *update {
					records[i].Answer = json.RawMessage(got)
				} else if got != string(r.Answer) {
					t.Errorf("%s\n got %s\nwant %s", r.Request, got, r.Answer)
				}
			}
			if count == 0 {
				t.Error("no records")
			}
		})
	}
	if *update && !t.Failed() {
		writeRecords(t, records)
	}
}

// replay makes the backend answer as it did in r. The returned function checks
// that everything r asked was asked again.
func (b *fakeBackend) replay(t *testing.T, r record) (done func()) {
	left := slices.Clone(r.Backend)
	b.use(func(rpc string, in []byte, out proto.Message) error {
		i := slices.IndexFunc(left, func(e exchange) bool { return e.RPC == rpc && bytes.Equal(e.Request, in) })
		if i < 0 {
			t.Errorf("%s\nasked the backend what is not recorded: %s %s", r.Request, rpc, in)
			return errors.New("internal")
		}
		e := left[i]
		left = slices.Delete(left, i, i+1)
		if e.Error != "" {
			return errors.New(e.Error)
		}
		return protojson.Unmarshal(e.Response, out)
	})
	return func() {
		for _, e := range left {
			t.Errorf("%s\ndid not ask the backend: %s %s", r.Request, e.RPC, e.Request)
		}
	}
}

// TestRecordsCoverEveryTool keeps the comparison honest: a tool nobody recorded
// would pass it unseen. The recorded tool list is itself one of the records.
func TestRecordsCoverEveryTool(t *testing.T) {
	answered := map[string]bool{}
	var listed []string
	for _, r := range readRecords(t) {
		var req struct {
			Method string
			Params struct{ Name string }
		}
		var ans struct {
			Result struct {
				IsError bool
				Tools   []struct{ Name string }
			}
		}
		if err := errors.Join(json.Unmarshal(r.Request, &req), json.Unmarshal(r.Answer, &ans)); err != nil {
			t.Fatal(err)
		}
		if req.Method == "tools/list" && r.Mutations {
			for _, tool := range ans.Result.Tools {
				listed = append(listed, tool.Name)
			}
		}
		if req.Method == "tools/call" && !ans.Result.IsError {
			answered[req.Params.Name] = true
		}
	}
	if len(listed) == 0 {
		t.Fatal("no recorded tool list")
	}
	for _, name := range listed {
		if !answered[name] {
			t.Errorf("%s has no recorded call that succeeds", name)
		}
	}
}

func readRecords(t *testing.T) []record {
	t.Helper()
	raw, err := os.ReadFile(recordFile)
	if err != nil {
		t.Fatal(err)
	}
	var out []record
	for line := range bytes.Lines(raw) {
		var r record
		if err := json.Unmarshal(line, &r); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func writeRecords(t *testing.T, records []record) {
	t.Helper()
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	for _, r := range records {
		if err := enc.Encode(r); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(recordFile, out.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

// fakeBackend answers any RPC of the API with what the current call says.
type fakeBackend struct {
	mu     sync.Mutex
	answer func(rpc string, in []byte, out proto.Message) error
}

func (b *fakeBackend) use(answer func(rpc string, in []byte, out proto.Message) error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.answer = answer
}

func (b *fakeBackend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	rpc := strings.TrimPrefix(r.URL.Path, "/")
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	in, out, err := messagesOf(rpc)
	if err == nil {
		err = proto.Unmarshal(body, in)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	code := ""
	if r.Header.Get("Authorization") != "Bearer "+testToken {
		code = "unauthenticated"
	} else if err := b.answer(rpc, canonical(in), out); errors.Is(err, errDropped) {
		panic(http.ErrAbortHandler) // closes the connection without an answer
	} else if err != nil {
		code = err.Error()
	}
	if code != "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `{"code":%q,"message":"the backend said %s"}`, code, code)
		return
	}
	raw, err := proto.Marshal(out)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/proto")
	_, _ = w.Write(raw)
}

// errDropped makes the fake backend take a request and never answer it.
var errDropped = errors.New("dropped")

func messagesOf(rpc string) (in, out proto.Message, err error) {
	d, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(strings.ReplaceAll(rpc, "/", ".")))
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", rpc, err)
	}
	m, ok := d.(protoreflect.MethodDescriptor)
	if !ok {
		return nil, nil, fmt.Errorf("%s is not a method", rpc)
	}
	inType, inErr := protoregistry.GlobalTypes.FindMessageByName(m.Input().FullName())
	outType, outErr := protoregistry.GlobalTypes.FindMessageByName(m.Output().FullName())
	if err := errors.Join(inErr, outErr); err != nil {
		return nil, nil, err
	}
	return inType.New().Interface(), outType.New().Interface(), nil
}

// canonical is a message as JSON without the spaces protojson varies by build.
func canonical(m proto.Message) []byte {
	raw, err := protojson.Marshal(m)
	if err != nil {
		panic(err)
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

// stdioServer is a server process driven the way an MCP client drives it.
type stdioServer struct {
	stdin io.Writer
	lines *bufio.Reader
	build string
}

func startServer(t *testing.T, be http.Handler, mutations bool, bin string, args ...string) *stdioServer {
	t.Helper()
	srv := httptest.NewServer(be)
	cmd := exec.Command(bin, args...) // #nosec G204 -- the test's own binary or the one its flag names
	cmd.Env = append(os.Environ(),
		childEnv+"=1",
		"GREEDY_EYE_BACKEND_URL="+srv.URL,
		"GREEDY_EYE_AUTH_TOKEN="+testToken,
		"BACKEND_PROTOCOL=connect",
		"REQUEST_TIMEOUT=30s",
		"SYNC_TIMEOUT=4m",
		fmt.Sprintf("ENABLE_MUTATIONS=%t", mutations),
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdin, inErr := cmd.StdinPipe()
	stdout, outErr := cmd.StdoutPipe()
	if err := errors.Join(inErr, outErr, cmd.Start()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		if err := cmd.Wait(); err != nil {
			t.Errorf("server: %v\n%s", err, &stderr)
		}
		srv.Close()
	})

	s := &stdioServer{stdin: stdin, lines: bufio.NewReader(stdout)}
	var ans struct {
		Result struct{ ServerInfo struct{ Version string } }
	}
	if err := json.Unmarshal([]byte(s.call(t, json.RawMessage(initialize))), &ans); err != nil {
		t.Fatal(err)
	}
	if s.build = ans.Result.ServerInfo.Version; s.build == "" {
		t.Fatal("the server does not say which build it is")
	}
	return s
}

const initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18",` +
	`"capabilities":{},"clientInfo":{"name":"replay","version":"0"}}}`

// call sends one request and returns the answer line, normalized.
func (s *stdioServer) call(t *testing.T, request json.RawMessage) string {
	t.Helper()
	if _, err := fmt.Fprintf(s.stdin, "%s\n", request); err != nil {
		t.Fatal(err)
	}
	line, err := s.lines.ReadString('\n')
	if err != nil {
		t.Fatalf("%s: %v", request, err)
	}
	return normalize(strings.TrimSuffix(line, "\n"), s.build)
}

var (
	// protojson puts one or two spaces after a key, and a plain or a
	// non-breaking space into its errors, by a hash of the running binary: two
	// builds of one source differ in it.
	keySpaces  = regexp.MustCompile(`(\\":) +`)
	errorSpace = regexp.MustCompile("proto:[ \u00a0]")
	// How long ago a recorded time was depends on the day the test runs.
	agePhrase = regexp.MustCompile(`\d+ (minute|hour|day)s? ago`)
)

// normalize removes the only differences the comparison forgives: the build
// string, protojson's deliberately unstable spacing, and ages.
func normalize(answer, build string) string {
	if build != "" {
		answer = strings.ReplaceAll(answer, build, buildMark)
	}
	answer = keySpaces.ReplaceAllString(answer, "$1 ")
	answer = errorSpace.ReplaceAllString(answer, "proto: ")
	return agePhrase.ReplaceAllString(answer, "<age> ago")
}
