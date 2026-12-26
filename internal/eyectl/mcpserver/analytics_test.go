package mcpserver

import (
	"testing"

	"google.golang.org/protobuf/proto"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
)

// TestHeatmapRequest: linked assets stay merged unless split_rows asks for
// separate leaves, and an unknown axis or window is refused.
func TestHeatmapRequest(t *testing.T) {
	in, err := heatmapRequest(callWith(map[string]any{"portfolio_id": "p"}))
	if err != nil {
		t.Fatal(err)
	}
	if in.GetScopeId() != "p" || in.GetSplitRows() {
		t.Errorf("default request = %v, want scope p without split_rows", in)
	}
	in, err = heatmapRequest(callWith(map[string]any{"portfolio_id": "p", "split_rows": true}))
	if err != nil {
		t.Fatal(err)
	}
	if !in.GetSplitRows() {
		t.Error("split_rows=true must reach the backend")
	}
	for _, bad := range []map[string]any{
		{},
		{"portfolio_id": "p", "group_by": "sector"},
		{"portfolio_id": "p", "window": "1y"},
	} {
		if _, err := heatmapRequest(callWith(bad)); err == nil {
			t.Errorf("%v must be refused", bad)
		}
	}
}

// TestHeatmapZeroChangeIsNotUnknown: the answer prints a change of exactly zero
// and leaves out one that is not known.
func TestHeatmapZeroChangeIsNotUnknown(t *testing.T) {
	m, err := protoMap(&apiv1.GetHeatmapResponse{Nodes: []*apiv1.HeatmapNode{
		{Id: "flat", ColorValue: proto.Float64(0)}, {Id: "unknown"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	nodes := m["nodes"].([]any)
	if got, ok := nodes[0].(map[string]any)["color_value"]; !ok || got != 0.0 {
		t.Errorf("flat color_value = %v, %v; want 0", got, ok)
	}
	if got, ok := nodes[1].(map[string]any)["color_value"]; ok {
		t.Errorf("unknown color_value = %v, want it absent", got)
	}
}
