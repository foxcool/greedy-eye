package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// recordCalls drives another server through every tool against made-up backend
// answers and writes down what happened. It runs only under -record-from:
//
//	go test ./cmd/eyectl -run TestReplaysRecordedCalls -record-from=/path/to/greedy-eye-mcp
func recordCalls(t *testing.T, bin string) {
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)

	for _, mutations := range []bool{false, true} {
		be := &fakeBackend{}
		s := startServer(t, be, mutations, bin)
		send := func(request string, answer backendMode) json.RawMessage {
			var seen []exchange
			be.use(func(rpc string, in []byte, msg proto.Message) error {
				e := exchange{RPC: rpc, Request: in}
				err := answer(len(seen), msg)
				if err != nil {
					e.Error = err.Error()
				} else {
					e.Response = canonical(msg)
				}
				seen = append(seen, e)
				return err
			})
			r := record{Mutations: mutations, Request: json.RawMessage(request)}
			r.Answer = json.RawMessage(s.call(t, r.Request))
			r.Backend = seen
			if err := enc.Encode(r); err != nil {
				t.Fatal(err)
			}
			return r.Answer
		}

		send(initialize, filled)
		send(`{"jsonrpc":"2.0","id":2,"method":"ping"}`, filled)
		send(`{"jsonrpc":"2.0","id":3,"method":"resources/list"}`, filled)
		send(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"eye_no_such_tool","arguments":{}}}`, filled)
		send(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"eye_delete_holding","arguments":{"holding_id":"`+uuidN(1)+`"}}}`, filled)
		var list struct {
			Result struct{ Tools []recordedTool }
		}
		if err := json.Unmarshal(send(`{"jsonrpc":"2.0","id":6,"method":"tools/list"}`, filled), &list); err != nil {
			t.Fatal(err)
		}

		id := 100
		for _, tool := range list.Result.Tools {
			_, writes := tool.InputSchema.Properties["dry_run"]
			if mutations && !writes {
				continue // the same with mutations off, and recorded there
			}
			for _, c := range tool.cases(writes) {
				id++
				params, err := json.Marshal(map[string]any{"name": tool.Name, "arguments": c.args})
				if err != nil {
					t.Fatal(err)
				}
				send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":%s}`, id, params), c.answer)
			}
		}
	}
	if err := os.WriteFile(recordFile, out.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

type recordedTool struct {
	Name        string
	InputSchema struct {
		Properties map[string]struct {
			Type string
			Enum []string
		}
		Required []string
	}
}

type recordedCase struct {
	args   map[string]any
	answer backendMode
}

func (tool recordedTool) cases(writes bool) []recordedCase {
	all, required := map[string]any{}, map[string]any{}
	for name := range tool.InputSchema.Properties {
		if name == "dry_run" {
			continue
		}
		all[name] = tool.argument(name)
		if slices.Contains(tool.InputSchema.Required, name) {
			required[name] = all[name]
		}
	}
	for _, name := range conflicting[tool.Name] {
		delete(all, name)
	}
	maps.Copy(required, needed[tool.Name])

	with := func(args map[string]any, name string, value any) map[string]any {
		out := maps.Clone(args)
		out[name] = value
		return out
	}
	cases := []recordedCase{
		{map[string]any{}, filled},
		{required, filled}, {all, filled},
		{required, empty}, {all, empty},
		{required, refused}, {required, refusedAfterFirst},
	}
	// Other enum values and flags in the backend's answer reach other wording.
	for shift := 1; shift <= 4; shift++ {
		cases = append(cases, recordedCase{all, filledShifted(shift)})
		if writes {
			cases = append(cases, recordedCase{with(all, "dry_run", false), filledShifted(shift)})
		}
	}
	if writes {
		for _, v := range []any{nil, "no", true} { // none of them may commit
			cases = append(cases, recordedCase{with(required, "dry_run", v), filled})
		}
		for _, answer := range []backendMode{filled, empty, refused, refusedAfterFirst} {
			cases = append(cases, recordedCase{with(required, "dry_run", false), answer}, recordedCase{with(all, "dry_run", false), answer})
		}
	}
	for _, extra := range variants[tool.Name] {
		args := maps.Clone(required)
		maps.Copy(args, extra)
		cases = append(cases, recordedCase{args, filled})
	}
	for _, name := range slices.Sorted(maps.Keys(tool.InputSchema.Properties)) {
		for _, v := range tool.InputSchema.Properties[name].Enum {
			cases = append(cases, recordedCase{with(required, name, v), filled})
		}
	}
	return cases
}

// Arguments the schema alone cannot make right.
var (
	specialArguments = map[string]any{
		"positions": `[{"symbol":"BTC","amount":"0.5"},{"symbol":"SBER","amount":"10","market":"moex","asset_type":"stock","decimals":2}]`,
		"transactions": `[{"kind":"trade","executed_at":"2026-01-02T03:04:05Z","external_ref":"tx-1","legs":[` +
			`{"symbol":"BTC","direction":"in","role":"principal","amount":"0.1"},{"symbol":"USDT","direction":"out","role":"counter","amount":"6000"}]}]`,
		"classifications": `[{"event_id":"` + uuidN(1) + `","kind":"spend","category_id":"` + uuidN(1) + `"},` +
			`{"event_id":"` + uuidN(2) + `","kind":"own_transfer"}]`,
		"kinds":    []string{"stablecoin", "ofz"},
		"months":   6,
		"decimals": 8,
		"reason":   "never_priced",
	}
	conflicting = map[string][]string{
		"eye_import_outflow":  {"asset_id"},
		"eye_income_report":   {"account_id"},
		"eye_set_manual_burn": {"clear"},
	}
	needed = map[string]map[string]any{
		"eye_import_outflow":         {"symbol": "USDT"},
		"eye_income_report":          {"account_id": uuidN(1)},
		"eye_set_manual_burn":        {"monthly_amount": "1500.50", "currency": "USD"},
		"eye_update_planned_expense": {"note": "moved"},
	}
	variants = map[string][]map[string]any{
		"eye_set_manual_burn": {
			{"monthly_amount": "", "currency": "", "clear": true},
			{"monthly_amount": "", "currency": "", "clear": true, "dry_run": false},
		},
		"eye_import_positions":       {{"positions": "not json"}, {"positions": `[{"symbol":"BTC","asset_type":"equity"}]`}, {"positions": `[{"nope":1}]`}},
		"eye_import_transactions":    {{"transactions": `[{"kind":"gift"}]`}},
		"eye_classify_outflows":      {{"classifications": `[]`}, {"classifications": `[{"event_id":"x","kind":"lunch"}]`}},
		"eye_create_planned_expense": {{"date": "tomorrow"}},
		"eye_list_ledger":            {{"executed_from": "yesterday"}},
		"eye_list_accounts":          {{"type": "piggybank"}},
	}
)

func (tool recordedTool) argument(name string) any {
	if v, ok := specialArguments[name]; ok {
		return v
	}
	p := tool.InputSchema.Properties[name]
	for _, v := range p.Enum {
		if v != "" {
			return v
		}
	}
	switch p.Type {
	case "boolean":
		return true
	case "number":
		return 5
	case "array":
		return []string{stringFor(name, 1), stringFor(name, 2)}
	}
	switch name {
	case "from", "executed_from", "executed_at", "raised_since", "simulate_at":
		return "2026-01-02T03:04:05Z"
	case "to", "executed_to":
		return "2026-07-02T03:04:05Z"
	case "rule_type":
		return "dca"
	}
	return stringFor(name, 1)
}

// backendMode decides the answer to the n-th RPC of one tool call.
type backendMode func(n int, out proto.Message) error

func filled(n int, out proto.Message) error { return filledShifted(0)(n, out) }
func filledShifted(shift int) backendMode {
	return func(_ int, out proto.Message) error { filler(shift).fill(out.ProtoReflect(), 1, 0); return nil }
}
func empty(int, proto.Message) error   { return nil }
func refused(int, proto.Message) error { return errors.New("permission_denied") }
func refusedAfterFirst(n int, out proto.Message) error {
	if n == 0 {
		return filled(n, out)
	}
	return errors.New("unavailable")
}

const maxDepth = 5

// filler makes up answers; its value moves every enum, flag and count along.
type filler int

// fill sets every field of m. index tells list elements apart; ids come from a
// small pool so that a row and what it refers to find each other.
func (s filler) fill(m protoreflect.Message, index, depth int) {
	switch m.Descriptor().FullName() {
	case "google.protobuf.Timestamp":
		m.Set(m.Descriptor().Fields().ByName("seconds"), protoreflect.ValueOfInt64(1767323045+int64(index)*86400))
		return
	case "google.protobuf.Struct", "google.protobuf.Any":
		return
	}
	fields := m.Descriptor().Fields()
	for i := range fields.Len() {
		f := fields.Get(i)
		if o := f.ContainingOneof(); o != nil && !o.IsSynthetic() && m.WhichOneof(o) != nil {
			continue
		}
		switch {
		case f.IsMap():
			if f.MapValue().Message() == nil {
				m.Mutable(f).Map().Set(s.scalar(f.MapKey(), i, index).MapKey(), s.scalar(f.MapValue(), i, index))
			}
		case f.IsList():
			list := m.Mutable(f).List()
			for n := 1; n <= 2; n++ {
				if f.Message() == nil {
					list.Append(s.scalar(f, i, n))
				} else if depth < maxDepth {
					e := list.NewElement()
					s.fill(e.Message(), n, depth+1)
					list.Append(e)
				}
			}
		case f.Message() != nil:
			if depth < maxDepth {
				s.fill(m.Mutable(f).Message(), index, depth+1)
			}
		default:
			m.Set(f, s.scalar(f, i, index))
		}
	}
}

func (s filler) scalar(f protoreflect.FieldDescriptor, position, index int) protoreflect.Value {
	n := position + index + int(s)
	count := n % 4 // a zero count has wording of its own
	if f.Name() == "decimals" {
		count = 8
	}
	switch f.Kind() {
	case protoreflect.BoolKind:
		return protoreflect.ValueOfBool(n%2 == 0)
	case protoreflect.EnumKind:
		values := f.Enum().Values()
		return protoreflect.ValueOfEnum(values.Get(n % values.Len()).Number())
	case protoreflect.StringKind:
		return protoreflect.ValueOfString(s.stringFor(string(f.Name()), index))
	case protoreflect.BytesKind:
		return protoreflect.ValueOfBytes([]byte{byte(index)})
	case protoreflect.DoubleKind:
		return protoreflect.ValueOfFloat64(float64(n) + 0.25)
	case protoreflect.FloatKind:
		return protoreflect.ValueOfFloat32(float32(n) + 0.25)
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return protoreflect.ValueOfUint32(uint32(count))
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return protoreflect.ValueOfUint64(uint64(count))
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return protoreflect.ValueOfInt64(int64(count))
	default:
		return protoreflect.ValueOfInt32(int32(count))
	}
}

var (
	idName     = regexp.MustCompile(`(^|_)ids?$`)
	dateName   = regexp.MustCompile(`(^|_)(date|on)$|^horizon_|^yield_to_date$`)
	numberName = regexp.MustCompile(`amount|value|price|size|cap$|volume|share|rate$|percent|quota$|^(open|high|low|close|last)$`)
)

// words are values the tools tell apart; each position of the filler takes another.
var words = map[string][]string{
	"source":           {"onchain:ethereum", "coingecko", "cmc", "binance"},
	"chain":            {"ethereum", "base"},
	"identity_verdict": {"legit", "scam", "suspect", "unknown"},
	"verdict_source":   {"user", "auto"},
}

func (s filler) stringFor(name string, index int) string {
	if w := words[name]; w != nil {
		return w[(index-1+int(s))%len(w)]
	}
	return stringFor(name, index)
}

func stringFor(name string, index int) string {
	switch {
	case idName.MatchString(name):
		return uuidN(index)
	case dateName.MatchString(name):
		if index == 1 {
			return "2199-01-15" // still ahead, whenever this runs
		}
		return "2026-01-15"
	case strings.Contains(name, "currency"):
		return "USD"
	case strings.Contains(name, "symbol"):
		return []string{"BTC", "USDT", "SBER"}[index%3]
	case numberName.MatchString(name):
		return fmt.Sprintf("%d2345678901", index)
	}
	return fmt.Sprintf("%s %d <&>", strings.ReplaceAll(name, "_", " "), index)
}

func uuidN(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }
