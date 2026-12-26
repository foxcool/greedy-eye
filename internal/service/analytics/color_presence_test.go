package analytics

import (
	"encoding/json"
	"testing"
	"time"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// jsonColors is colorValue per node id as a JSON client reads it: nil when the
// field is not in the answer.
func jsonColors(t *testing.T, resp *apiv1.GetHeatmapResponse) map[string]*float64 {
	t.Helper()
	raw, err := protojson.Marshal(resp)
	require.NoError(t, err)
	var got struct {
		Nodes []struct {
			ID         string   `json:"id"`
			ColorValue *float64 `json:"colorValue"`
		} `json:"nodes"`
	}
	require.NoError(t, json.Unmarshal(raw, &got))
	out := map[string]*float64{}
	for _, n := range got.Nodes {
		out[n.ID] = n.ColorValue
	}
	return out
}

// flatAndUnknown is the linked fixture with a btc that stood still and neither
// eth row with history: btc in account a2, the eth rows in a1.
func flatAndUnknown() (*fakeStore, *fakeMD) {
	st, md := linkedFixture()
	md.hist["btc|USD"] = proto.CloneOf(md.latest["btc|USD"])
	delete(md.hist, "eth|USD")
	delete(md.hist, "ethpeg|USD")
	return st, md
}

// TestGetHeatmap_ZeroChangeIsNotUnknown: a price that stood still is sent as an
// exact zero and a price without history as no value, on both holdings maps.
func TestGetHeatmap_ZeroChangeIsNotUnknown(t *testing.T) {
	for name, scope := range map[string]func(*apiv1.GetHeatmapRequest){
		"portfolio": func(*apiv1.GetHeatmapRequest) {},
		"balance": func(m *apiv1.GetHeatmapRequest) {
			m.Scope, m.ScopeId = apiv1.HeatmapScope_HEATMAP_SCOPE_BALANCE, ""
		},
	} {
		for _, split := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				st, md := flatAndUnknown()
				h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)
				resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest(scope, func(m *apiv1.GetHeatmapRequest) {
					m.SplitRows = split
				}))
				require.NoError(t, err)

				colors := jsonColors(t, resp.Msg)
				require.Contains(t, colors, "btc")
				require.Contains(t, colors, "eth")
				if assert.NotNil(t, colors["btc"], "a price that stood still") {
					assert.Zero(t, *colors["btc"])
				}
				assert.Nil(t, colors["eth"], "no history")
				assert.Nil(t, colors["ethpeg"], "no history")
			})
		}
	}
}

// TestGetHeatmap_GroupChangeIsOfItsKnownParts: a part with no known change does
// not pull its leaf or its group toward zero, a group with no known part has no
// change, and one whose known parts stood still has an exact zero.
func TestGetHeatmap_GroupChangeIsOfItsKnownParts(t *testing.T) {
	st, md := flatAndUnknown()
	st.holdings = append(st.holdings, &entity.Holding{
		ID: "h4", AssetID: "eth", AccountID: "a2", PortfolioID: "p1",
		Amount: dec("1000000000000000000"), Decimals: 18,
	})
	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)
	draw := func() map[string]*float64 {
		resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest(func(m *apiv1.GetHeatmapRequest) {
			m.GroupBy = apiv1.HeatmapGroupBy_HEATMAP_GROUP_BY_ACCOUNT
		}))
		require.NoError(t, err)
		return jsonColors(t, resp.Msg)
	}

	colors := draw()
	require.Contains(t, colors, "a1")
	if assert.NotNil(t, colors["a2"], "btc is known and stood still, eth is not") {
		assert.Zero(t, *colors["a2"])
	}
	assert.Nil(t, colors["a1"], "nothing in it has history")

	// Now only the linked member has history: eth and its group follow it alone.
	md.hist["ethpeg|USD"] = price("ethpeg", "USD", "190000", 2)
	delete(md.hist, "btc|USD")
	colors = draw()
	for _, id := range []string{"a1", "a1:eth"} {
		if assert.NotNil(t, colors[id], id) {
			assert.InDelta(t, 4.7368, *colors[id], 1e-3, id)
		}
	}
	require.Contains(t, colors, "a2")
	assert.Nil(t, colors["a2"], "a group that lost its only known part")
}

// TestGetHeatmap_MarketZeroChangeIsNotUnknown is the same for scope MARKET.
func TestGetHeatmap_MarketZeroChangeIsNotUnknown(t *testing.T) {
	st, md := marketFixture()
	ranking := marketRanking()
	ranking.Coins[0].Change24h = proto.Float64(0)
	ranking.Coins[1].Change24h = nil
	h := marketHandler(st, md, &fakeRanker{ranking: ranking})

	resp, err := h.GetHeatmap(userCtx("u1"), marketRequest())
	require.NoError(t, err)

	colors := jsonColors(t, resp.Msg)
	flat, unknown := "coingecko:"+ranking.Coins[0].CoinID, "coingecko:"+ranking.Coins[1].CoinID
	require.Contains(t, colors, flat)
	require.Contains(t, colors, unknown)
	if assert.NotNil(t, colors[flat]) {
		assert.Zero(t, *colors[flat])
	}
	assert.Nil(t, colors[unknown])
}

// TestGetHeatmap_ZeroPastPriceIsUnknown: a percentage of a zero price is not
// defined, so the row counts as one without history: out of the change of its
// leaf, its group and the whole map, while its value stays in every size.
func TestGetHeatmap_ZeroPastPriceIsUnknown(t *testing.T) {
	st, md := linkedFixture()
	md.hist["ethpeg|USD"] = price("ethpeg", "USD", "0", 2)
	delete(md.hist, "btc|USD")
	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)
	draw := func(split bool) *apiv1.GetHeatmapResponse {
		resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest(func(m *apiv1.GetHeatmapRequest) {
			m.GroupBy = apiv1.HeatmapGroupBy_HEATMAP_GROUP_BY_ACCOUNT
			m.SplitRows = split
		}))
		require.NoError(t, err)
		return resp.Msg
	}

	split := jsonColors(t, draw(true))
	require.Contains(t, split, "a1:ethpeg")
	assert.Nil(t, split["a1:ethpeg"], "the row's own leaf")

	resp := draw(false)
	nodes := nodeByID(resp)
	for _, id := range []string{"a1:eth", "a1"} { // eth alone: 1900 -> 2000
		require.Contains(t, nodes, id)
		assert.InDelta(t, 5.2632, nodes[id].GetColorValue(), 1e-3, id)
		assert.InDelta(t, 5990, nodes[id].Size, 1e-6, id)
	}
	assert.InDelta(t, 5.2632, resp.Breadth.GetWeightedChangePct(), 1e-3)
	assert.Equal(t, uint32(2), resp.Breadth.NoHistoryCount, "btc and the zero one")
}

// TestGetHeatmap_OnlyQuoteIsNotItsOwnHistory: a window's first price that is not
// earlier than the current quote is no history, whether it is that quote or
// another source's of the same instant. Two equal prices apart in time are a
// real zero. The peg is the row under test, beside eth at +5.2632%.
func TestGetHeatmap_OnlyQuoteIsNotItsOwnHistory(t *testing.T) {
	quotedAt := time.Now().Add(-5 * time.Minute).Truncate(time.Minute)
	for name, tc := range map[string]struct {
		first     string // the window's first price; the current one is 199000
		firstAt   time.Time
		source    string
		known     bool
		mixed     float64 // the change of the eth leaf, its group and the map
		noHistory uint32
	}{
		"one quote":                       {"199000", quotedAt, "s1", false, 5.2632, 1},
		"two sources at one instant":      {"190000", quotedAt, "s2", false, 5.2632, 1},
		"written between the two reads":   {"190000", quotedAt.Add(time.Minute), "s1", false, 5.2632, 1},
		"equal prices at different times": {"199000", quotedAt.Add(-20 * time.Hour), "s1", true, 100 * 200.0 / 5790, 0},
	} {
		for _, scope := range []apiv1.HeatmapScope{
			apiv1.HeatmapScope_HEATMAP_SCOPE_PORTFOLIO, apiv1.HeatmapScope_HEATMAP_SCOPE_BALANCE,
		} {
			t.Run(name+"/"+scope.String(), func(t *testing.T) {
				st, md := linkedFixture()
				st.holdings = append(st.holdings[:1], st.holdings[2:]...) // eth and its peg, no btc
				latest, first := md.latest["ethpeg|USD"], price("ethpeg", "USD", tc.first, 2)
				latest.SourceId, latest.Timestamp = "s1", timestamppb.New(quotedAt)
				first.SourceId, first.Timestamp = tc.source, timestamppb.New(tc.firstAt)
				md.hist["ethpeg|USD"] = first
				h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)
				draw := func(split bool) *apiv1.GetHeatmapResponse {
					resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest(func(m *apiv1.GetHeatmapRequest) {
						m.GroupBy = apiv1.HeatmapGroupBy_HEATMAP_GROUP_BY_ACCOUNT
						m.SplitRows = split
						if m.Scope = scope; scope == apiv1.HeatmapScope_HEATMAP_SCOPE_BALANCE {
							m.ScopeId = ""
						}
					}))
					require.NoError(t, err)
					return resp.Msg
				}

				split := jsonColors(t, draw(true))
				require.Contains(t, split, "a1:ethpeg")
				if tc.known {
					if assert.NotNil(t, split["a1:ethpeg"]) {
						assert.Zero(t, *split["a1:ethpeg"])
					}
				} else {
					assert.Nil(t, split["a1:ethpeg"])
				}

				resp := draw(false)
				nodes := nodeByID(resp)
				for _, id := range []string{"a1:eth", "a1"} {
					require.Contains(t, nodes, id)
					assert.InDelta(t, tc.mixed, nodes[id].GetColorValue(), 1e-3, id)
					assert.InDelta(t, 5990, nodes[id].Size, 1e-6, "the size does not depend on history")
				}
				assert.InDelta(t, tc.mixed, resp.Breadth.GetWeightedChangePct(), 1e-3)
				assert.Equal(t, tc.noHistory, resp.Breadth.NoHistoryCount)

				// Alone in its group, the peg is all the group has.
				st.holdings = st.holdings[1:]
				resp = draw(false)
				assert.Equal(t, tc.known, nodeByID(resp)["a1"].ColorValue != nil, "group")
				assert.Equal(t, tc.known, resp.Breadth.WeightedChangePct != nil, "map")
			})
		}
	}
}
