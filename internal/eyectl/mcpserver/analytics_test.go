package mcpserver

import "testing"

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
