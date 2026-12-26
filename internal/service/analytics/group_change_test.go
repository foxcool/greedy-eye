package analytics

import (
	"fmt"
	"testing"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// part is one token of its own asset: what it was worth and is worth, in USD.
// An empty then is an asset without history.
type part struct {
	then, now string
	amount    string // "1" when empty
	verdict   string
}

// partsFixture holds the parts in one account, all linked to one canonical asset
// nobody holds, so the leaf, the group and the breadth are of the same parts.
func partsFixture(parts []part) (*fakeStore, *fakeMD) {
	st, md := fixture()
	st.holdings = nil
	md.assets["whole"] = &apiv1.Asset{Id: "whole", Name: "Whole", Symbol: new("WHOLE")}
	for i, p := range parts {
		id := fmt.Sprintf("part%d", i)
		a := &apiv1.Asset{Id: id, Name: id, Symbol: new(id), UnderlyingAssetId: new("whole")}
		if p.verdict != "" {
			a.IdentityVerdict = new(p.verdict)
		}
		md.assets[id] = a
		md.latest[id+"|USD"] = price(id, "USD", p.now, 0)
		if p.then != "" {
			md.hist[id+"|USD"] = price(id, "USD", p.then, 0)
		}
		amount := "1"
		if p.amount != "" {
			amount = p.amount
		}
		st.holdings = append(st.holdings, &entity.Holding{
			ID: "h" + id, AssetID: id, AccountID: "a1", PortfolioID: "p1", Amount: dec(amount),
		})
	}
	return st, md
}

// TestGetHeatmap_ChangeOfPartsTogether: a leaf of linked rows, a group and the
// breadth change by (now - then) / then over the parts whose change is known.
func TestGetHeatmap_ChangeOfPartsTogether(t *testing.T) {
	for name, tc := range map[string]struct {
		parts []part
		want  *float64
		size  float64
		leaf  *float64 // the leaf's own, where it differs from the group's
	}{
		"one doubled, one stood still":  {parts: []part{{then: "100", now: "200"}, {then: "200", now: "200"}}, want: ptr(100.0 / 3), size: 400},
		"one fell by half":              {parts: []part{{then: "200", now: "100"}, {then: "100", now: "100"}}, want: ptr(-100.0 / 3), size: 200},
		"one almost gone":               {parts: []part{{then: "1000000", now: "1"}, {then: "1000000", now: "1000000"}}, want: ptr(-49.99995), size: 1000001},
		"one gone":                      {parts: []part{{then: "300", now: "0"}, {then: "100", now: "100"}}, want: ptr(-75), size: 100},
		"all gone":                      {parts: []part{{then: "300", now: "0"}, {then: "100", now: "0"}}, want: ptr(-100), size: 0},
		"a part without history":        {parts: []part{{then: "100", now: "200"}, {now: "700"}}, want: ptr(100), size: 900},
		"a part that was worth nothing": {parts: []part{{then: "100", now: "200"}, {then: "0", now: "700"}}, want: ptr(100), size: 900},
		"nothing but such a part":       {parts: []part{{then: "0", now: "700"}}, size: 700},
		"a quarantined part":            {parts: []part{{then: "100", now: "110"}, {then: "100", now: "900", verdict: "scam"}}, want: ptr(10), size: 110},
		"a zero holding":                {parts: []part{{then: "100", now: "110", amount: "0"}}, size: 0, leaf: ptr(10)},
		// Nothing writes a negative amount; one stored before must not flip a sign.
		"a negative amount that outweighs": {parts: []part{{then: "100", now: "200"}, {then: "100", now: "100", amount: "-2"}}, size: 0, leaf: ptr(100)},
		"a negative amount that does not":  {parts: []part{{then: "300", now: "300"}, {then: "100", now: "150", amount: "-1"}}, want: ptr(-25), size: 150},
	} {
		t.Run(name, func(t *testing.T) {
			st, md := partsFixture(tc.parts)
			h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)
			resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest(func(m *apiv1.GetHeatmapRequest) {
				m.GroupBy = apiv1.HeatmapGroupBy_HEATMAP_GROUP_BY_ACCOUNT
			}))
			require.NoError(t, err)

			check := func(what string, want, got *float64) {
				t.Helper()
				if want == nil {
					assert.Nil(t, got, what)
					return
				}
				if assert.NotNil(t, got, what) {
					assert.InDelta(t, *want, *got, 1e-9, what)
				}
			}
			nodes := nodeByID(resp.Msg)
			require.Contains(t, nodes, "a1:whole")
			leaf := tc.leaf
			if leaf == nil {
				leaf = tc.want
			}
			check("leaf", leaf, nodes["a1:whole"].ColorValue)
			check("group", tc.want, nodes["a1"].ColorValue)
			check("breadth", tc.want, resp.Msg.Breadth.WeightedChangePct)
			assert.InDelta(t, tc.size, nodes["a1"].Size, 1e-9, "the size is the value now")
		})
	}
}

// TestGetHeatmap_ChangeOfPartsKeepsThePair: a part quoted in another currency
// changes in that pair, so both of its values are at today's rate.
func TestGetHeatmap_ChangeOfPartsKeepsThePair(t *testing.T) {
	st, md := partsFixture([]part{{then: "200", now: "200"}, {}})
	delete(md.latest, "part1|USD")
	md.latest["part1|"] = price("part1", "RUB", "20000", 0)
	md.hist["part1|RUB"] = price("part1", "RUB", "10000", 0)
	md.latest["RUB|USD"] = price("RUB", "USD", "1", 2)
	md.hist["RUB|USD"] = price("RUB", "USD", "5", 2) // the rate's own move is not the part's

	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)
	resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest())
	require.NoError(t, err)
	require.Len(t, resp.Msg.Nodes, 1)
	assert.InDelta(t, 400, resp.Msg.Nodes[0].Size, 1e-9)
	assert.InDelta(t, 100.0/3, resp.Msg.Nodes[0].GetColorValue(), 1e-9)
}

// TestGetHeatmap_QuoteAssetStandsStill: the currency the map is drawn in is worth
// one of itself at any time, so its change is an exact zero and it counts with
// that in the change of its group and of the map. Another currency is a rate
// like any price.
func TestGetHeatmap_QuoteAssetStandsStill(t *testing.T) {
	st, md := fixture()
	md.latest["RUB|USD"] = price("RUB", "USD", "1", 2)
	st.holdings = []*entity.Holding{
		{ID: "h1", AssetID: "eth", AccountID: "a1", PortfolioID: "p1", Amount: dec("1")}, // 1900 -> 2000
		{ID: "h2", AssetID: "USD", AccountID: "a1", PortfolioID: "p1", Amount: dec("2000")},
		{ID: "h3", AssetID: "RUB", AccountID: "a2", PortfolioID: "p1", Amount: dec("100")},
	}
	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)
	resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest(func(m *apiv1.GetHeatmapRequest) {
		m.GroupBy = apiv1.HeatmapGroupBy_HEATMAP_GROUP_BY_ACCOUNT
	}))
	require.NoError(t, err)

	colors := jsonColors(t, resp.Msg)
	if assert.NotNil(t, colors["a1:USD"]) {
		assert.Zero(t, *colors["a1:USD"])
	}
	assert.Nil(t, colors["a2:RUB"], "a rate without history is not known")
	if assert.NotNil(t, colors["a1"]) {
		assert.InDelta(t, 100.0/39, *colors["a1"], 1e-9)
	}
	b := resp.Msg.Breadth
	assert.InDelta(t, 100.0/39, b.GetWeightedChangePct(), 1e-9)
	assert.Equal(t, uint32(1), b.NoHistoryCount, "the rouble alone")
	assert.Equal(t, uint32(1), b.UpCount, "standing still is not rising")
	assert.Equal(t, "a1:USD", b.Worst.GetNodeId())
}
