package main

import (
	"encoding/json"
	"errors"
	"maps"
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

		// commit runs the tool; its write answers with answer, or is refused.
		commit := func(answer proto.Message) (code int, stdout, stderr string) {
			be, asked := &fakeBackend{}, false
			be.use(func(got string, _ []byte, out proto.Message) error {
				if got == rpc {
					asked = true
					if answer == nil {
						return errors.New("permission_denied")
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

		if code, stdout, stderr := commit(nil); code != exitFailure || stdout != "" || !strings.Contains(stderr, "permission_denied") {
			t.Errorf("%s refused: exit %d, stdout %q, stderr %q", name, code, stdout, stderr)
		}
		if code, _, stderr := commit(out); code != 0 || stderr != "" {
			t.Errorf("%s with nothing wrong: exit %d, stderr %q", name, code, stderr)
		}
		for _, f := range suspects(out.ProtoReflect().Descriptor()) {
			failed := proto.Clone(out)
			f.set(failed.ProtoReflect())
			code, stdout, stderr := commit(failed)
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
				if code, _, stderr := commit(partly); code != exitPartial || !strings.Contains(stderr, f.says) {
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
		{"not an answer", `done`, exitFailure, []string{"unknown"}},
		{"a flag and an object under a counter's name", `{"skipped":true,"deleted":{"id":"x"},"errors":["boom"]}`, exitFailure, []string{"boom"}},
	} {
		err := committed("eye_x", tc.answer)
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
		for _, s := range tc.says {
			if !strings.Contains(err.Error(), s) {
				t.Errorf("%s: %q does not say %q", tc.name, err, s)
			}
		}
	}
}
