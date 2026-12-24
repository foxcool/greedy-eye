package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// commitRPC is the call that does each tool's write. A new writing tool has to
// be added, and then its answer is searched for failures it could hide.
var commitRPC = map[string]string{
	"eye_classify_outflows":       "PortfolioService/ClassifyOutflows",
	"eye_create_expense_category": "PortfolioService/CreateExpenseCategory",
	"eye_create_manual_account":   "PortfolioService/CreateAccount",
	"eye_create_planned_expense":  "PortfolioService/CreatePlannedExpense",
	"eye_delete_holding":          "PortfolioService/DeleteHolding",
	"eye_delete_planned_expense":  "PortfolioService/DeletePlannedExpense",
	"eye_fetch_external_prices":   "MarketDataService/FetchExternalPrices",
	"eye_find_or_create_asset":    "MarketDataService/FindOrCreateAsset",
	"eye_import_outflow":          "PortfolioService/ImportOutflow",
	"eye_import_positions":        "PortfolioService/ImportPositions",
	"eye_import_transactions":     "PortfolioService/ImportTransactions",
	"eye_link_asset":              "MarketDataService/LinkAsset",
	"eye_merge_assets":            "MarketDataService/MergeAssets",
	"eye_reset_sweep_schedule":    "MarketDataService/ResetSweepSchedule",
	"eye_set_asset_verdict":       "MarketDataService/SetAssetVerdict",
	"eye_set_manual_burn":         "SettingsService/SetSetting",
	"eye_sync_account":            "PortfolioService/SyncAccount",
	"eye_unbind_asset_ref":        "MarketDataService/DeleteAssetExternalRef",
	"eye_unlink_asset":            "MarketDataService/UnlinkAsset",
	"eye_update_planned_expense":  "PortfolioService/UpdatePlannedExpense",
}

// A field so named may say that a write failed.
var suspicious = regexp.MustCompile(`error|fail|skip|suppress|warning|idle|deferred|defaulted|mismatch|refus|reject|unread|missing|incomplete`)

// harmless are the suspicious fields that say no such thing.
var harmless = map[string]string{
	"SyncAccountResponse.assets_defaulted_market":   "the positions are written",
	"SyncAccountResponse.positions_type_mismatched": "the positions are written",
	"FetchExternalPricesResponse.deferred_assets":   "only background work reports it",
	"ImportPositionsResponse.skipped":               "already as asked",
	"ImportTransactionsResponse.skipped":            "already recorded",
	"ImportOutflowResponse.skipped":                 "already recorded",
	"ImportOutflowResponse.warnings":                "only a plan has them, a commit is refused instead",
	"ClassifyOutflowsResponse.warnings":             "only a plan has them, a commit is refused instead",
}

// TestNoWriteFailsSilently takes every tool that writes and makes its write fail
// in each way the API can say so: refused, or reported inside the answer. Each
// has to end with a code other than 0 and a reason on stderr.
func TestNoWriteFailsSilently(t *testing.T) {
	commits := recordedCommits(t)
	for name, tool := range newSession(testConfig("")).tools {
		if !writes(tool.Tool) {
			continue
		}
		rpc, listed := commitRPC[name]
		rec, recorded := commits[name]
		if !listed || !recorded {
			t.Errorf("%s writes and is not covered: in commitRPC %t, a recorded commit %t", name, listed, recorded)
			continue
		}
		rpc = "eye.v1." + rpc
		_, out, err := messagesOf(rpc)
		if err != nil {
			t.Fatal(err)
		}

		// commit runs the tool; its write answers with answer, or with fail.
		commit := func(answer proto.Message, fail error) (code int, stdout, stderr string) {
			be, asked := &fakeBackend{}, false
			be.use(func(got string, _ []byte, out proto.Message) error {
				if got == rpc {
					asked = true
					if fail != nil {
						return fail
					}
					proto.Merge(out, answer)
					return nil
				}
				i := slices.IndexFunc(rec.Backend, func(e exchange) bool { return e.RPC == got })
				if i < 0 {
					return errors.New("unavailable")
				}
				return protojson.Unmarshal(rec.Backend[i].Response, out)
			})
			code, stdout, stderr = eyectl(t, be, string(rec.args), "call", "--write", name, "-")
			if !asked {
				t.Errorf("%s did not call %s", name, rpc)
			}
			return code, stdout, stderr
		}

		if code, stdout, stderr := commit(nil, errors.New("permission_denied")); code != exitFailure || stdout != "" || !strings.Contains(stderr, "permission_denied") {
			t.Errorf("%s refused: exit %d, stdout %q, stderr %q", name, code, stdout, stderr)
		}
		if code, stdout, stderr := commit(nil, errDropped); code != exitUnknown || stdout != "" ||
			!strings.Contains(stderr, "OUTCOME UNKNOWN") || !strings.Contains(stderr, "before repeating") {
			t.Errorf("%s left without an answer: exit %d, stdout %q, stderr %q", name, code, stdout, stderr)
		}
		if code, _, stderr := commit(out, nil); code != 0 || stderr != "" {
			t.Errorf("%s with nothing wrong: exit %d, stderr %q", name, code, stderr)
		}
		for _, f := range suspects(out.ProtoReflect().Descriptor()) {
			failed := proto.Clone(out)
			f.set(failed.ProtoReflect())
			code, stdout, stderr := commit(failed, nil)
			want := exitFailure
			if f.name == "SyncAccountResponse.ledger_errors" {
				want = exitPartial // the balances are written without it
			}
			if code != want || stdout == "" || !strings.Contains(stderr, f.says) {
				t.Errorf("%s with %s: exit %d, want %d, stderr %q must say %q", name, f.name, code, want, stderr, f.says)
			}
			for _, done := range doneFields {
				d := out.ProtoReflect().Descriptor().Fields().ByName(protoreflect.Name(done))
				if d == nil || d.Kind() != protoreflect.Int32Kind {
					continue
				}
				partly := proto.Clone(failed)
				partly.ProtoReflect().Set(d, protoreflect.ValueOfInt32(2))
				if code, _, stderr := commit(partly, nil); code != exitPartial || !strings.Contains(stderr, f.says) {
					t.Errorf("%s with %s and %s: exit %d, stderr %q", name, f.name, done, code, stderr)
				}
			}
		}
	}
}

type suspect struct {
	name, says string
	set        func(protoreflect.Message)
}

// suspects are the ways a response can report a failure: its own fields and
// those of the rows it lists.
func suspects(d protoreflect.MessageDescriptor) []suspect {
	const boom = "boom: it broke"
	var out []suspect
	for i := range d.Fields().Len() {
		f := d.Fields().Get(i)
		name := string(d.Name()) + "." + string(f.Name())
		if f.IsList() && f.Message() != nil && strings.HasSuffix(string(f.Message().Name()), "Result") {
			for _, row := range suspects(f.Message()) {
				out = append(out, suspect{row.name, row.says, func(m protoreflect.Message) {
					list := m.Mutable(f).List()
					e := list.NewElement()
					row.set(e.Message())
					list.Append(e)
				}})
			}
			continue
		}
		if !suspicious.MatchString(string(f.Name())) || harmless[name] != "" {
			continue
		}
		s := suspect{name: name, says: string(f.Name())}
		switch {
		case f.IsList():
			s.says = boom
			s.set = func(m protoreflect.Message) { m.Mutable(f).List().Append(protoreflect.ValueOfString(boom)) }
		case f.IsMap():
			s.says = "binance was not asked: not_configured"
			s.set = func(m protoreflect.Message) {
				m.Mutable(f).Map().Set(protoreflect.ValueOfString("binance").MapKey(), protoreflect.ValueOfString("not_configured"))
			}
		case f.Kind() == protoreflect.StringKind:
			s.says = boom
			s.set = func(m protoreflect.Message) { m.Set(f, protoreflect.ValueOfString(boom)) }
		case f.Kind() == protoreflect.BoolKind:
			s.set = func(m protoreflect.Message) { m.Set(f, protoreflect.ValueOfBool(true)) }
		default:
			s.set = func(m protoreflect.Message) { m.Set(f, protoreflect.ValueOfInt32(3)) }
		}
		out = append(out, s)
	}
	return out
}

type recordedCommit struct {
	record
	args json.RawMessage
}

// recordedCommits is one successful recorded commit of every writing tool.
func recordedCommits(t *testing.T) map[string]recordedCommit {
	out := map[string]recordedCommit{}
	for _, r := range readRecords(t) {
		var req struct {
			Params struct {
				Name      string
				Arguments map[string]any
			}
		}
		if err := json.Unmarshal(r.Request, &req); err != nil {
			t.Fatal(err)
		}
		failed := slices.ContainsFunc(r.Backend, func(e exchange) bool { return e.Error != "" })
		_, have := out[req.Params.Name]
		if req.Params.Arguments[dryRunArg] != false || have || failed || strings.Contains(string(r.Answer), `"isError":true`) {
			continue
		}
		args := maps.Clone(req.Params.Arguments)
		delete(args, dryRunArg)
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		out[req.Params.Name] = recordedCommit{r, raw}
	}
	return out
}

func TestCommitted(t *testing.T) {
	for _, tc := range []struct {
		name, answer string
		want         int
		says         []string
	}{
		{"every row refused", `{"failed":2,"items":[{"symbol":"NOPE","error":"no market"},{"event_id":"e1","error":"not found"}]}`,
			exitFailure, []string{"failed:", "item 1 (NOPE): no market", "item 2 (e1): not found"}},
		{"one row of two", `{"created":1,"failed":1,"items":[{"symbol":"BTC"},{"symbol":"NOPE","error":"no market"}]}`,
			exitPartial, []string{"only in part", "item 2 (NOPE): no market"}},
		{"nothing was due", `{"idle_sources":{"cbr":"nothing_due","moex":"covered"}}`, 0, nil},
		{"one source of two", `{"prices_fetched":5,"idle_sources":{"moex":"unusable: key rejected"}}`,
			exitPartial, []string{"moex was not asked: unusable: key rejected"}},
		{"a deferred source", `{"idle_sources":{"cbr":"all_deferred"}}`, 0, []string{"cbr was not asked: all_deferred"}},
		{"a deferred source and a broken one", `{"idle_sources":{"cbr":"all_deferred","moex":"not_configured"}}`,
			exitFailure, []string{"cbr was not asked: all_deferred", "moex was not asked: not_configured"}},
		{"not an answer", `done`, exitFailure, []string{"unknown"}},
		{"a flag and an object under a counter's name", `{"skipped":true,"deleted":{"id":"x"},"errors":["boom"]}`, exitFailure, []string{"boom"}},
	} {
		notes, err := committed("eye_x", tc.answer)
		got := 0
		partial := partialError{}
		if errors.As(err, &partial) {
			got = exitPartial
		} else if err != nil {
			got = exitFailure
		}
		if got != tc.want {
			t.Errorf("%s: code %d, want %d (%v)", tc.name, got, tc.want, err)
		}
		said := fmt.Sprint(notes, err)
		for _, s := range tc.says {
			if !strings.Contains(said, s) {
				t.Errorf("%s: %q does not say %q", tc.name, said, s)
			}
		}
	}
}

// TestOnlyAWriteHasAnUnknownOutcome: a read or a plan without an answer has
// failed and can be repeated freely, whatever it was asking.
func TestOnlyAWriteHasAnUnknownOutcome(t *testing.T) {
	seen := map[string]bool{}
	for _, r := range readRecords(t) {
		var req struct {
			Params struct {
				Name      string
				Arguments map[string]any
			}
		}
		if err := json.Unmarshal(r.Request, &req); err != nil {
			t.Fatal(err)
		}
		dry := req.Params.Arguments[dryRunArg]
		if len(r.Backend) == 0 || (dry != nil && dry != true) || seen[req.Params.Name] {
			continue
		}
		seen[req.Params.Name] = true
		args, err := json.Marshal(req.Params.Arguments)
		if err != nil {
			t.Fatal(err)
		}
		// Each request of the call in turn is the one left without an answer.
		for drop := range r.Backend {
			be, n := &fakeBackend{}, 0
			be.use(func(rpc string, _ []byte, out proto.Message) error {
				n++
				if n > drop {
					return errDropped
				}
				i := slices.IndexFunc(r.Backend, func(e exchange) bool { return e.RPC == rpc && e.Error == "" })
				if i < 0 {
					return errors.New("unavailable")
				}
				return protojson.Unmarshal(r.Backend[i].Response, out)
			})
			if code, _, stderr := eyectl(t, be, string(args), "call", req.Params.Name, "-"); code == exitUnknown || strings.Contains(stderr, "UNKNOWN") {
				t.Errorf("%s without an answer to request %d: exit %d, %s", req.Params.Name, drop+1, code, stderr)
			}
		}
	}
	if len(seen) < 40 {
		t.Errorf("only %d tools were tried", len(seen))
	}
}

// TestDeferredSourceIsANote: a scheduled fetch meets deferred sources all the
// time, and must not look broken for it.
func TestDeferredSourceIsANote(t *testing.T) {
	be := &fakeBackend{}
	be.use(func(_ string, _ []byte, out proto.Message) error {
		return protojson.Unmarshal([]byte(`{"idleSources":{"cbr":"all_deferred"}}`), out)
	})
	code, stdout, stderr := eyectl(t, be, "", "fetch-external-prices", "--write")
	if code != 0 || !strings.Contains(stdout, "all_deferred") || !strings.Contains(stderr, "note: source cbr was not asked") {
		t.Errorf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
}

// TestMCPSaysTheOutcomeIsUnknown: an assistant reads no exit code, so the text
// has to keep it from repeating the write.
func TestMCPSaysTheOutcomeIsUnknown(t *testing.T) {
	be := &fakeBackend{}
	s := startServer(t, be, true, os.Args[0], "mcp")
	be.use(func(string, []byte, proto.Message) error { return errDropped })
	got := s.call(t, json.RawMessage(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":`+
		`{"name":"eye_create_manual_account","arguments":{"name":"Cold","dry_run":false}}}`))
	if !strings.Contains(got, "OUTCOME UNKNOWN") || !strings.Contains(got, `"isError":true`) {
		t.Errorf("got %s", got)
	}
}

// TestBackendPasswordStaysOut: a password written into the address reaches
// neither the start line of the server nor an error.
func TestBackendPasswordStaysOut(t *testing.T) {
	const password = "hunter2"
	closed := httptest.NewServer(nil)
	closed.Close()
	address := strings.TrimPrefix(closed.URL, "http://")

	for url, wantInLog := range map[string]string{
		"http://user:" + password + "@" + address: `"backend":"http://` + address + `"`,
		"http://user:" + password + "@bad host":   "GREEDY_EYE_BACKEND_URL",
		"user:" + password + "@" + address:        "GREEDY_EYE_BACKEND_URL",
	} {
		cmd := exec.Command(os.Args[0], "mcp") // #nosec G204 -- the test's own binary
		cmd.Env = append(os.Environ(), childEnv+"=1", "GREEDY_EYE_BACKEND_URL="+url)
		log, _ := cmd.CombinedOutput() // a refused address is an error, and stdin is empty
		if strings.Contains(string(log), password) || !strings.Contains(string(log), wantInLog) {
			t.Errorf("mcp with %s logs %s", url, log)
		}

		t.Setenv("GREEDY_EYE_BACKEND_URL", url)
		var stdout, stderr bytes.Buffer
		for _, args := range [][]string{{"list-portfolios"}, {"create-manual-account", "--name", "x", "--write"}} {
			code := run(args, strings.NewReader(""), &stdout, &stderr)
			// Nothing was sent, so even the write is known to have failed.
			if code != exitFailure || strings.Contains(stdout.String()+stderr.String(), password) {
				t.Errorf("%v with %s: exit %d, stdout %s, stderr %s", args, url, code, &stdout, &stderr)
			}
		}
	}
}
