package mcpserver

import (
	"context"
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/mark3labs/mcp-go/mcp"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	apiv1connect "github.com/foxcool/greedy-eye/api/v1/apiv1connect"
	"github.com/foxcool/greedy-eye/internal/eyectl/backend"
	"github.com/foxcool/greedy-eye/internal/eyectl/config"
)

// fakeLinks answers the link RPCs like the backend: it plans unless dry_run is
// an explicit false.
type fakeLinks struct {
	apiv1connect.MarketDataServiceClient
	asset         *apiv1.Asset
	candidates    *apiv1.ListAssetCandidatesResponse
	unchanged     bool
	err           error
	linkReq       *apiv1.LinkAssetRequest
	unlinkReq     *apiv1.UnlinkAssetRequest
	candidatesReq *apiv1.ListAssetCandidatesRequest
}

func (f *fakeLinks) GetAsset(context.Context, *connect.Request[apiv1.GetAssetRequest]) (*connect.Response[apiv1.Asset], error) {
	return connect.NewResponse(f.asset), nil
}

func (f *fakeLinks) LinkAsset(_ context.Context, r *connect.Request[apiv1.LinkAssetRequest]) (*connect.Response[apiv1.LinkAssetResponse], error) {
	f.linkReq = r.Msg
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&apiv1.LinkAssetResponse{
		DryRun: r.Msg.DryRun == nil || *r.Msg.DryRun, Changed: !f.unchanged,
		Asset:      &apiv1.LinkedAsset{Id: r.Msg.AssetId, Symbol: "ETH", Market: "bsc"},
		Underlying: &apiv1.LinkedAsset{Id: r.Msg.UnderlyingAssetId, Symbol: "ETH", Market: "crypto"},
	}), nil
}

func (f *fakeLinks) UnlinkAsset(_ context.Context, r *connect.Request[apiv1.UnlinkAssetRequest]) (*connect.Response[apiv1.UnlinkAssetResponse], error) {
	f.unlinkReq = r.Msg
	if f.err != nil {
		return nil, f.err
	}
	resp := &apiv1.UnlinkAssetResponse{DryRun: r.Msg.DryRun == nil || *r.Msg.DryRun, Changed: !f.unchanged}
	if !f.unchanged {
		resp.PreviousUnderlyingAssetId = new("canon")
	}
	return connect.NewResponse(resp), nil
}

func (f *fakeLinks) ListAssetCandidates(_ context.Context, r *connect.Request[apiv1.ListAssetCandidatesRequest]) (*connect.Response[apiv1.ListAssetCandidatesResponse], error) {
	f.candidatesReq = r.Msg
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(f.candidates), nil
}

func callLinks(t *testing.T, f *fakeLinks, name string, args map[string]any) (string, bool) {
	t.Helper()
	tools := New(config.Config{EnableMutations: true}, &backend.Clients{MarketData: f}).ListTools()
	res, err := tools[name].Handler(context.Background(), callWith(args))
	if err != nil {
		t.Fatal(err)
	}
	return res.Content[0].(mcp.TextContent).Text, res.IsError
}

// Without dry_run the tools must send an explicit true, and say nothing was
// written; only an explicit false commits.
func TestLinkToolsWriteOnlyOnExplicitDryRunFalse(t *testing.T) {
	for _, tool := range []string{"eye_link_asset", "eye_unlink_asset"} {
		for _, tc := range []struct {
			name   string
			args   map[string]any
			dryRun bool
			note   string
		}{
			{"omitted", map[string]any{}, true, "nothing was written"},
			{"true", map[string]any{"dry_run": true}, true, "nothing was written"},
			{"false", map[string]any{"dry_run": false}, false, "Committed"},
		} {
			t.Run(tool+"/"+tc.name, func(t *testing.T) {
				f := &fakeLinks{}
				args := map[string]any{"asset_id": "member", "underlying_asset_id": "canon"}
				for k, v := range tc.args {
					args[k] = v
				}
				text, isErr := callLinks(t, f, tool, args)
				if isErr {
					t.Fatal(text)
				}
				sent := f.unlinkReq.GetAssetId()
				dryRun := (*bool)(nil)
				if tool == "eye_link_asset" {
					sent = f.linkReq.GetAssetId()
					dryRun = f.linkReq.DryRun
					if got := f.linkReq.GetUnderlyingAssetId(); got != "canon" {
						t.Errorf("underlying_asset_id = %q", got)
					}
				} else {
					dryRun = f.unlinkReq.DryRun
				}
				if sent != "member" {
					t.Errorf("asset_id = %q", sent)
				}
				if dryRun == nil || *dryRun != tc.dryRun {
					t.Errorf("dry_run sent = %v, want explicit %v", dryRun, tc.dryRun)
				}
				out := decodeObject(t, text)
				if out["dry_run"] != tc.dryRun || out["changed"] != true {
					t.Errorf("dry_run/changed = %v/%v", out["dry_run"], out["changed"])
				}
				wantAll(t, out["link_note"].(string), tc.note)
				if tool == "eye_link_asset" {
					if out["asset"].(map[string]any)["id"] != "member" || out["underlying"].(map[string]any)["id"] != "canon" {
						t.Errorf("plan rows = %v / %v", out["asset"], out["underlying"])
					}
				} else if out["previous_underlying_asset_id"] != "canon" {
					t.Errorf("previous_underlying_asset_id = %v", out["previous_underlying_asset_id"])
				}
			})
		}
	}
}

// A repeat that changes nothing must print changed=false, not leave it out, and
// must not claim a commit.
func TestLinkToolsSayWhenNothingChanges(t *testing.T) {
	for tool, want := range map[string]string{
		"eye_link_asset":   "the link already exists",
		"eye_unlink_asset": "the asset has no link",
	} {
		text, isErr := callLinks(t, &fakeLinks{unchanged: true}, tool,
			map[string]any{"asset_id": "member", "underlying_asset_id": "canon", "dry_run": false})
		if isErr {
			t.Fatal(text)
		}
		out := decodeObject(t, text)
		if out["changed"] != false || out["dry_run"] != false {
			t.Errorf("%s: changed/dry_run = %v/%v, want both printed as false", tool, out["changed"], out["dry_run"])
		}
		note := out["link_note"].(string)
		wantAll(t, note, want)
		if strings.Contains(note, "Committed") {
			t.Errorf("%s claims a commit: %s", tool, note)
		}
	}
}

func TestLinkToolsPassRefusalReason(t *testing.T) {
	const reason = "asset member is already linked to other; unlink it first"
	for _, tool := range []string{"eye_link_asset", "eye_unlink_asset", "eye_list_asset_candidates"} {
		f := &fakeLinks{err: connect.NewError(connect.CodeFailedPrecondition, errors.New(reason))}
		text, isErr := callLinks(t, f, tool, map[string]any{"asset_id": "member", "underlying_asset_id": "canon"})
		if !isErr || !strings.Contains(text, reason) {
			t.Errorf("%s: isErr=%v text=%q, want the backend's reason", tool, isErr, text)
		}
	}
}

func TestLinkToolsRequireIDs(t *testing.T) {
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"eye_link_asset", map[string]any{"underlying_asset_id": "canon"}},
		{"eye_link_asset", map[string]any{"asset_id": "member"}},
		{"eye_unlink_asset", map[string]any{}},
	} {
		f := &fakeLinks{}
		if text, isErr := callLinks(t, f, tc.tool, tc.args); !isErr || f.linkReq != nil || f.unlinkReq != nil {
			t.Errorf("%s %v: want a refusal before the backend is called, got %s", tc.tool, tc.args, text)
		}
	}
}

// Every pair shows all its signals: a false overlap is a signal too, and an
// absent coin id stays absent rather than becoming an empty id.
func TestListAssetCandidates(t *testing.T) {
	f := &fakeLinks{candidates: &apiv1.ListAssetCandidatesResponse{
		Pairs: []*apiv1.AssetCandidatePair{
			{
				A: &apiv1.AssetCandidate{Id: "a1", Symbol: "ETH", Name: "Ethereum", Type: apiv1.AssetType_ASSET_TYPE_CRYPTOCURRENCY, Market: "crypto", CoingeckoId: new("ethereum")},
				B: &apiv1.AssetCandidate{Id: "b1", Symbol: "ETH", Name: "Binance-Peg Ethereum", Type: apiv1.AssetType_ASSET_TYPE_CRYPTOCURRENCY, Market: "bsc", CoingeckoId: new("binance-peg-ethereum")},
			},
			{
				A:               &apiv1.AssetCandidate{Id: "a2", Symbol: "T"},
				B:               &apiv1.AssetCandidate{Id: "b2", Symbol: "T"},
				HoldingsOverlap: true,
			},
		},
		NextPageToken: "next",
	}}
	text, isErr := callLinks(t, f, "eye_list_asset_candidates", map[string]any{"page_size": float64(2), "page_token": "tok"})
	if isErr {
		t.Fatal(text)
	}
	if f.candidatesReq.GetPageSize() != 2 || f.candidatesReq.GetPageToken() != "tok" {
		t.Errorf("request = %v", f.candidatesReq)
	}
	out := decodeObject(t, text)
	pairs := out["pairs"].([]any)
	first, second := pairs[0].(map[string]any), pairs[1].(map[string]any)
	if first["holdings_overlap"] != false || second["holdings_overlap"] != true {
		t.Errorf("holdings_overlap = %v / %v", first["holdings_overlap"], second["holdings_overlap"])
	}
	b := first["b"].(map[string]any)
	for k, want := range map[string]any{
		"id": "b1", "symbol": "ETH", "name": "Binance-Peg Ethereum", "type": "ASSET_TYPE_CRYPTOCURRENCY",
		"market": "bsc", "coingecko_id": "binance-peg-ethereum",
	} {
		if b[k] != want {
			t.Errorf("b.%s = %v, want %v", k, b[k], want)
		}
	}
	if id, ok := second["a"].(map[string]any)["coingecko_id"]; ok {
		t.Errorf("absent coin id printed as %q", id)
	}
	if out["next_page_token"] != "next" {
		t.Errorf("next_page_token = %v", out["next_page_token"])
	}
	wantAll(t, out["page_note"].(string), "2 pair(s)", "MORE REMAIN", `"next"`)
}

func TestListAssetCandidatesLastPage(t *testing.T) {
	f := &fakeLinks{candidates: &apiv1.ListAssetCandidatesResponse{}}
	text, isErr := callLinks(t, f, "eye_list_asset_candidates", nil)
	if isErr {
		t.Fatal(text)
	}
	if f.candidatesReq.PageSize != nil || f.candidatesReq.PageToken != nil {
		t.Errorf("paging nobody asked for was sent: %v", f.candidatesReq)
	}
	out := decodeObject(t, text)
	if pairs, ok := out["pairs"].([]any); !ok || len(pairs) != 0 {
		t.Errorf("pairs = %v, want an empty list", out["pairs"])
	}
	wantAll(t, out["page_note"].(string), "last page")
}

func TestGetAssetShowsLinks(t *testing.T) {
	canon := &apiv1.LinkedAsset{Id: "canon", Symbol: "ETH", Name: "Ethereum", Market: "crypto"}
	members := []*apiv1.LinkedAsset{{Id: "m1", Symbol: "ETH", Market: "bsc"}, {Id: "m2", Symbol: "ETH", Market: "ronin"}}

	for _, tc := range []struct {
		name    string
		asset   *apiv1.Asset
		note    []string
		under   any // id of the printed underlying
		members int
	}{
		{"member", &apiv1.Asset{Id: "x", UnderlyingAssetId: new("canon"), Underlying: canon},
			[]string{"canonical asset ETH (Ethereum, market crypto, id canon)"}, "canon", 0},
		{"member, linked rows not loaded", &apiv1.Asset{Id: "x", UnderlyingAssetId: new("canon")},
			[]string{"canonical asset canon", "did not load"}, nil, 0},
		{"canonical", &apiv1.Asset{Id: "x", Members: members},
			[]string{"Canonical asset: 2 linked"}, nil, 2},
		{"neither", &apiv1.Asset{Id: "x"},
			[]string{"reported no linked assets", "does not prove"}, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text, isErr := callLinks(t, &fakeLinks{asset: tc.asset}, "eye_get_asset", map[string]any{"id": "x"})
			if isErr {
				t.Fatal(text)
			}
			out := decodeObject(t, text)
			wantAll(t, out["link_note"].(string), tc.note...)
			under, _ := out["underlying"].(map[string]any)
			if under["id"] != tc.under {
				t.Errorf("underlying = %v, want id %v", under, tc.under)
			}
			got, printed := out["members"].([]any)
			if len(got) != tc.members || printed != (tc.members > 0) {
				t.Errorf("members = %v, want %d, and no empty list when none came", out["members"], tc.members)
			}
		})
	}
}

// The write tools need the gate; the candidate list must work without it.
func TestAssetLinkToolsFollowMutationsGate(t *testing.T) {
	off := New(config.Config{}, &backend.Clients{}).ListTools()
	if _, ok := off["eye_list_asset_candidates"]; !ok {
		t.Error("eye_list_asset_candidates must be registered with mutations off")
	}
	for _, name := range []string{"eye_link_asset", "eye_unlink_asset"} {
		if _, ok := off[name]; ok {
			t.Errorf("%s registered with mutations off", name)
		}
	}
}

// The rule about what must not be linked has to reach a client that reads only
// one of the descriptions.
func TestLinkDescriptionsExplainTheChoice(t *testing.T) {
	tools := New(config.Config{EnableMutations: true}, &backend.Clients{}).ListTools()
	for _, name := range []string{"eye_link_asset", "eye_list_asset_candidates"} {
		wantAll(t, tools[name].Tool.Description, "never moves holdings, prices or verdicts", "can be undone",
			"deletes the source row", "staked or wrapped coins, LP tokens")
	}
}
