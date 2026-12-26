package analytics

import (
	"testing"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/entity/entitytest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// linkedFixture adds a pegged ETH row to the ETH fixture: one pegETH worth 1990
// USD at +4.74%, pointing at the canonical eth (2000 USD, +5.26%). The two rows
// share one leaf by default and split when split_rows is set.
func linkedFixture() (*fakeStore, *fakeMD) {
	st, md := fixture()
	md.assets["ethpeg"] = &apiv1.Asset{
		Id: "ethpeg", Name: "Binance-peg Ethereum", Symbol: new("BETH"),
		UnderlyingAssetId: new("eth"),
	}
	md.latest["ethpeg|USD"] = price("ethpeg", "USD", "199000", 2)
	md.hist["ethpeg|USD"] = price("ethpeg", "USD", "190000", 2)
	st.holdings = append(st.holdings, &entity.Holding{
		ID: "h3", AssetID: "ethpeg", AccountID: "a1", PortfolioID: "p1",
		Amount: dec("1000000000000000000"), Decimals: 18, // 1 pegETH
	})
	return st, md
}

// nodeByID keys the response nodes by id so a test names the leaf it asserts on
// rather than its sort position.
func nodeByID(resp *apiv1.GetHeatmapResponse) map[string]*apiv1.HeatmapNode {
	out := make(map[string]*apiv1.HeatmapNode, len(resp.Nodes))
	for _, n := range resp.Nodes {
		out[n.Id] = n
	}
	return out
}

// TestGetHeatmap_GroupsLinkedRowsByCanonical: the default leaf is the canonical
// asset. It sums its members, carries the canonical's price (not the member's),
// is colored by the change of all of them, and lists the members with their sizes.
func TestGetHeatmap_GroupsLinkedRowsByCanonical(t *testing.T) {
	st, md := linkedFixture()
	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)

	resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest())
	require.NoError(t, err)

	// BTC (0.5 * 40000 = 20000) is the largest leaf; the ETH group is second.
	require.Len(t, resp.Msg.Nodes, 2)
	eth := resp.Msg.Nodes[1]
	assert.Equal(t, "eth", eth.Id)
	assert.Equal(t, "ETH", eth.Label)
	assert.Equal(t, "eth", eth.AssetId)
	assert.InDelta(t, 5990, eth.Size, 1e-6, "2 ETH * 2000 + 1 pegETH * 1990")

	require.NotNil(t, eth.Price)
	assert.InDelta(t, 2000, *eth.Price, 1e-6, "the canonical's price, never the member's 1990")

	assert.InDelta(t, 100*290.0/5700, eth.GetColorValue(), 1e-9, "3800 and 1900 became 4000 and 1990")

	require.Len(t, eth.Members, 2)
	sizes := map[string]float64{}
	labels := map[string]string{}
	for _, m := range eth.Members {
		sizes[m.AssetId] = m.Size
		labels[m.AssetId] = m.Label
	}
	assert.InDelta(t, 4000, sizes["eth"], 1e-6)
	assert.InDelta(t, 1990, sizes["ethpeg"], 1e-6)
	assert.Equal(t, "BETH", labels["ethpeg"], "a member keeps its own label")
	assert.Equal(t, "ETH", labels["eth"])
}

// TestGetHeatmap_LiquidityAddsUpToTheLeaf: staked and unflagged money is told
// apart from liquid, linked rows included, in both forms of the map.
func TestGetHeatmap_LiquidityAddsUpToTheLeaf(t *testing.T) {
	st, md := linkedFixture()
	st.holdings[len(st.holdings)-1].Liquidity = entity.LiquidityLiquid
	st.holdings = append(st.holdings, &entity.Holding{
		ID: "h4", AssetID: "eth", AccountID: "a1", PortfolioID: "p1",
		Amount: dec("1000000000000000000"), Decimals: 18, Liquidity: entity.LiquidityStaked,
	})
	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)

	for _, split := range []bool{false, true} {
		resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest(func(m *apiv1.GetHeatmapRequest) { m.SplitRows = split }))
		require.NoError(t, err)
		for _, n := range resp.Msg.Nodes {
			sum := 0.0
			for _, part := range n.ByLiquidity {
				sum += part.Size
			}
			assert.InDelta(t, n.Size, sum, 1e-6, "leaf %s, split %v", n.Id, split)
		}
		if split {
			continue
		}
		parts := map[string]float64{}
		for _, part := range nodeByID(resp.Msg)["eth"].ByLiquidity {
			parts[part.Liquidity] = part.Size
		}
		assert.Equal(t, map[string]float64{"": 4000, "liquid": 1990, "staked": 2000}, parts)
	}
}

// TestGetHeatmap_SplitRowsKeepsOneLeafPerRow: the request flag restores the
// pre-link breakdown, one leaf per stored row, each priced and colored by its
// own asset, and with no member list.
func TestGetHeatmap_SplitRowsKeepsOneLeafPerRow(t *testing.T) {
	st, md := linkedFixture()
	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)

	resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest(func(m *apiv1.GetHeatmapRequest) {
		m.SplitRows = true
	}))
	require.NoError(t, err)

	require.Len(t, resp.Msg.Nodes, 3) // btc, eth, ethpeg
	byID := nodeByID(resp.Msg)

	eth := byID["eth"]
	require.NotNil(t, eth)
	assert.InDelta(t, 4000, eth.Size, 1e-6)
	require.NotNil(t, eth.Price)
	assert.InDelta(t, 2000, *eth.Price, 1e-6)
	assert.Empty(t, eth.Members)

	peg := byID["ethpeg"]
	require.NotNil(t, peg)
	assert.InDelta(t, 1990, peg.Size, 1e-6)
	require.NotNil(t, peg.Price)
	assert.InDelta(t, 1990, *peg.Price, 1e-6, "per-row leaves keep the row's own price")
	assert.InDelta(t, 4.7368, peg.GetColorValue(), 1e-3)
	assert.Empty(t, peg.Members)
}

// TestGetHeatmap_QuarantinedMemberStaysOutOfTheGroup: a member the owner
// quarantined is neither summed into the group nor listed in it, as a
// quarantined row is out of every total.
func TestGetHeatmap_QuarantinedMemberStaysOutOfTheGroup(t *testing.T) {
	st, md := linkedFixture()
	md.assets["ethscam"] = &apiv1.Asset{
		Id: "ethscam", Name: "Fake ETH", Symbol: new("ETH"),
		UnderlyingAssetId: new("eth"),
	}
	md.latest["ethscam|USD"] = price("ethscam", "USD", "200000", 2)
	st.holdings = append(st.holdings, entitytest.Holding(entity.Holding{
		ID: "h4", AssetID: "ethscam", AccountID: "a1", PortfolioID: "p1",
		Amount: dec("5000000000000000000"), Decimals: 18, // 5 fake ETH
	}, entitytest.HoldingState{Excluded: true, ExcludedSource: entity.ExcludedByQuarantine}))

	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)
	resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest())
	require.NoError(t, err)

	require.Len(t, resp.Msg.Nodes, 2)
	eth := resp.Msg.Nodes[1]
	assert.InDelta(t, 5990, eth.Size, 1e-6, "the quarantined member is not summed")
	for _, m := range eth.Members {
		assert.NotEqual(t, "ethscam", m.AssetId)
	}
	assert.Zero(t, resp.Msg.Coverage.UnpricedCount, "a quarantined row is not unpriced")
}

// TestGetHeatmap_LiveQuarantineDropsTheMember: the holding's Excluded flag is a
// materialized sync result and lags a verdict written in between, so the map
// derives the current quarantine from the asset, as the total does. A member
// whose own verdict is scam is not summed into its canonical leaf, not listed
// in it and not counted as unpriced — in grouped and split_rows mode alike.
func TestGetHeatmap_LiveQuarantineDropsTheMember(t *testing.T) {
	for _, tc := range []struct {
		name      string
		split     bool
		wantETHSz float64
	}{
		{"grouped", false, 5990},
		{"split", true, 4000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, md := linkedFixture()
			// Verdict scam on the asset, but the holding carries no Excluded
			// flag: the sync has not run since the verdict landed.
			md.assets["ethscam"] = &apiv1.Asset{
				Id: "ethscam", Name: "Fake ETH", Symbol: new("ETH"),
				UnderlyingAssetId: new("eth"), IdentityVerdict: new("scam"),
			}
			md.latest["ethscam|USD"] = price("ethscam", "USD", "200000", 2)
			st.holdings = append(st.holdings, &entity.Holding{
				ID: "h4", AssetID: "ethscam", AccountID: "a1", PortfolioID: "p1",
				Amount: dec("5000000000000000000"), Decimals: 18, // 5 fake ETH
			})

			h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)
			resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest(func(m *apiv1.GetHeatmapRequest) {
				m.SplitRows = tc.split
			}))
			require.NoError(t, err)

			for _, n := range resp.Msg.Nodes {
				assert.NotEqual(t, "ethscam", n.AssetId, "the scam member draws no node")
				for _, m := range n.Members {
					assert.NotEqual(t, "ethscam", m.AssetId, "the scam member is not listed")
				}
			}
			eth := nodeByID(resp.Msg)["eth"]
			require.NotNil(t, eth)
			assert.InDelta(t, tc.wantETHSz, eth.Size, 1e-6, "the scam member is not summed")
			assert.Zero(t, resp.Msg.Coverage.UnpricedCount, "a quarantined row is not unpriced")
		})
	}
}

// TestGetHeatmap_UnpricedMemberNamedInCoverage: a member with no usable price
// draws no size and is not summed; it is named in coverage instead, the same as
// any unpriced holding.
func TestGetHeatmap_UnpricedMemberNamedInCoverage(t *testing.T) {
	st, md := linkedFixture()
	// No price rows for ethghost: it is unpriced.
	md.assets["ethghost"] = &apiv1.Asset{
		Id: "ethghost", Name: "Ghost ETH", Symbol: new("ETH"),
		UnderlyingAssetId: new("eth"),
	}
	st.holdings = append(st.holdings, &entity.Holding{
		ID: "h4", AssetID: "ethghost", AccountID: "a1", PortfolioID: "p1",
		Amount: dec("1000000000000000000"), Decimals: 18,
	})

	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)
	resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest())
	require.NoError(t, err)

	require.Len(t, resp.Msg.Nodes, 2)
	eth := resp.Msg.Nodes[1]
	assert.InDelta(t, 5990, eth.Size, 1e-6, "the unpriced member is not summed")
	require.Len(t, eth.Members, 2)

	cov := resp.Msg.Coverage
	assert.Equal(t, uint32(1), cov.UnpricedCount)
	require.Len(t, cov.Unpriced, 1)
	assert.Equal(t, "ethghost", cov.Unpriced[0].AssetId)
	assert.Equal(t, "h4", cov.Unpriced[0].HoldingId)
}

// TestGetHeatmap_CanonicalWithoutHoldingsKeepsItsLabelAndPrice: the canonical
// asset need not be held itself. Its leaf still takes the canonical's symbol
// and price, which the handler reads for that reason.
func TestGetHeatmap_CanonicalWithoutHoldingsKeepsItsLabelAndPrice(t *testing.T) {
	st, md := fixture()
	md.assets["ethpeg"] = &apiv1.Asset{
		Id: "ethpeg", Name: "Binance-peg Ethereum", Symbol: new("BETH"),
		UnderlyingAssetId: new("eth"),
	}
	md.latest["ethpeg|USD"] = price("ethpeg", "USD", "199000", 2)
	md.hist["ethpeg|USD"] = price("ethpeg", "USD", "190000", 2)
	st.holdings = []*entity.Holding{
		{ID: "h1", AssetID: "ethpeg", AccountID: "a1", PortfolioID: "p1", Amount: dec("1000000000000000000"), Decimals: 18},
	}

	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)
	resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest())
	require.NoError(t, err)

	require.Len(t, resp.Msg.Nodes, 1)
	n := resp.Msg.Nodes[0]
	assert.Equal(t, "eth", n.Id, "the leaf is the canonical the member points at")
	assert.Equal(t, "ETH", n.Label, "the canonical's label, not the member's BETH")
	require.NotNil(t, n.Price)
	assert.InDelta(t, 2000, *n.Price, 1e-6, "the canonical's own price, read even though it holds nothing")
	require.Len(t, n.Members, 1)
	assert.Equal(t, "ethpeg", n.Members[0].AssetId)
}

// TestGetHeatmap_PriceEmptyWhenCanonicalUnpriced: the leaf's price is the
// canonical's or nothing. A canonical with no usable price leaves the leaf
// without one, even though its member is priced: averaging or borrowing the
// member's price would hide a peg's deviation.
func TestGetHeatmap_PriceEmptyWhenCanonicalUnpriced(t *testing.T) {
	st, md := fixture()
	md.assets["dark"] = &apiv1.Asset{Id: "dark", Name: "Dark Coin", Symbol: new("DARK")}
	md.assets["darkpeg"] = &apiv1.Asset{
		Id: "darkpeg", Name: "Pegged Dark", Symbol: new("PDARK"), UnderlyingAssetId: new("dark"),
	}
	md.latest["darkpeg|USD"] = price("darkpeg", "USD", "1000", 2) // 10 USD; no price for dark
	st.holdings = []*entity.Holding{
		{ID: "h1", AssetID: "darkpeg", AccountID: "a1", PortfolioID: "p1", Amount: dec("3"), Decimals: 0},
	}

	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)
	resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest())
	require.NoError(t, err)

	require.Len(t, resp.Msg.Nodes, 1)
	n := resp.Msg.Nodes[0]
	assert.Equal(t, "dark", n.AssetId)
	assert.InDelta(t, 30, n.Size, 1e-9, "the member is still summed at its own price")
	assert.Nil(t, n.Price, "no canonical price, so no leaf price")
}

// TestGetHeatmap_MemberWithoutHistoryDoesNotDiluteColor: a member priced now
// but with no price at the window start has no measured move; the leaf's color
// is the move of the rows that have one, not pulled toward flat, and breadth's
// best leaf reports the same number.
func TestGetHeatmap_MemberWithoutHistoryDoesNotDiluteColor(t *testing.T) {
	st, md := linkedFixture()
	delete(md.hist, "ethpeg|USD")

	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)
	resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest())
	require.NoError(t, err)

	eth := nodeByID(resp.Msg)["eth"]
	require.NotNil(t, eth)
	assert.InDelta(t, 5990, eth.Size, 1e-6, "the member is still summed")
	assert.InDelta(t, 5.2632, eth.GetColorValue(), 1e-3, "only the canonical row moved: +5.26%%")
	require.NotNil(t, resp.Msg.Breadth)
	require.NotNil(t, resp.Msg.Breadth.Best)
	assert.InDelta(t, eth.GetColorValue(), resp.Msg.Breadth.Best.ChangePct, 1e-9)
}

// TestGetHeatmap_ZeroHoldingKeepsItsMove: a per-row leaf of a zero holding
// shows its asset's move, as it did before rows could be coalesced.
func TestGetHeatmap_ZeroHoldingKeepsItsMove(t *testing.T) {
	st, md := fixture()
	st.holdings[1].Amount = dec("0") // btc

	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)
	resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest(func(m *apiv1.GetHeatmapRequest) {
		m.SplitRows = true
	}))
	require.NoError(t, err)

	btc := nodeByID(resp.Msg)["btc"]
	require.NotNil(t, btc)
	assert.Zero(t, btc.Size)
	assert.InDelta(t, -4.7619, btc.GetColorValue(), 1e-3, "40000 against 42000 at the window start")
}

// TestGetHeatmap_QuarantinedCanonicalDoesNotAbsorbMembers: a link is refused to
// a scam row, but a verdict can land on the canonical after the link. A real
// member is then drawn as itself, never under the fake's name and price.
func TestGetHeatmap_QuarantinedCanonicalDoesNotAbsorbMembers(t *testing.T) {
	st, md := linkedFixture()
	md.assets["eth"].IdentityVerdict = new("scam")

	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)
	resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest())
	require.NoError(t, err)

	byID := nodeByID(resp.Msg)
	peg := byID["ethpeg"]
	require.NotNil(t, peg, "the member keeps its own leaf")
	assert.Equal(t, "BETH", peg.Label)
	require.NotNil(t, peg.Price)
	assert.InDelta(t, 1990, *peg.Price, 1e-6)
	if eth := byID["eth"]; eth != nil {
		for _, m := range eth.Members {
			assert.NotEqual(t, "ethpeg", m.AssetId, "not listed under the quarantined canonical")
		}
	}
}

// TestGetHeatmap_MemberIsOneRowAcrossHoldings: a member is the linked asset row,
// so the same row held on two accounts is one member with the summed size.
func TestGetHeatmap_MemberIsOneRowAcrossHoldings(t *testing.T) {
	st, md := linkedFixture()
	st.holdings = append(st.holdings, &entity.Holding{
		ID: "h4", AssetID: "ethpeg", AccountID: "a2", PortfolioID: "p1",
		Amount: dec("1000000000000000000"), Decimals: 18,
	})

	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)
	resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest())
	require.NoError(t, err)

	eth := nodeByID(resp.Msg)["eth"]
	require.NotNil(t, eth)
	require.Len(t, eth.Members, 2, "eth and ethpeg, once each")
	for _, m := range eth.Members {
		if m.AssetId == "ethpeg" {
			assert.InDelta(t, 3980, m.Size, 1e-6, "two holdings of 1990 each")
		}
	}
}

// TestGetHeatmap_GroupColorWeighsOnlyMeasuredRows: a group node's color is the
// move of the money that moved. A leaf whose member has no history counts in
// the group's color only by its measured rows, so the group agrees with
// breadth's weighted change instead of being tinted by the unmeasured member.
func TestGetHeatmap_GroupColorWeighsOnlyMeasuredRows(t *testing.T) {
	st, md := linkedFixture()
	delete(md.hist, "ethpeg|USD")   // the member is priced but has no window start
	st.holdings[1].AccountID = "a1" // btc joins the same account group as eth

	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)
	resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest(func(m *apiv1.GetHeatmapRequest) {
		m.GroupBy = apiv1.HeatmapGroupBy_HEATMAP_GROUP_BY_ACCOUNT
	}))
	require.NoError(t, err)

	group := nodeByID(resp.Msg)["a1"]
	require.NotNil(t, group, "one account group holding every leaf")
	require.NotNil(t, resp.Msg.Breadth.WeightedChangePct)
	// Measured: eth from 3800 to 4000, btc from 21000 to 20000; the peg's 1990 is not.
	assert.InDelta(t, 100*-800.0/24800, group.GetColorValue(), 1e-9)
	assert.InDelta(t, *resp.Msg.Breadth.WeightedChangePct, group.GetColorValue(), 1e-6,
		"the group and breadth weigh the same rows")
}

// TestGetHeatmap_UnmeasuredValueIsNotABreadthExtreme: a leaf whose whole value
// sits in a row without history is not measured, even when a zero row of the
// same group moved, so it is neither colored nor reported as best or worst.
func TestGetHeatmap_UnmeasuredValueIsNotABreadthExtreme(t *testing.T) {
	st, md := linkedFixture()
	delete(md.hist, "ethpeg|USD")
	st.holdings[0].Amount = dec("0") // eth: measured, but worth nothing

	h := NewHandler(st.client(), testLogger()).WithMarketDataClient(md)
	resp, err := h.GetHeatmap(userCtx("u1"), heatmapRequest())
	require.NoError(t, err)

	eth := nodeByID(resp.Msg)["eth"]
	require.NotNil(t, eth)
	assert.InDelta(t, 1990, eth.Size, 1e-6)
	assert.Nil(t, eth.ColorValue, "the change of the value that is there is not known")
	if b := resp.Msg.Breadth; b != nil && b.Best != nil {
		assert.NotEqual(t, "eth", b.Best.AssetId)
	}
}
