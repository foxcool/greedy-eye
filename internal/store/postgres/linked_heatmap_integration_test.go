//go:build integration

package postgres

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/entity/entitytest"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/service/analytics"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// linkedHeatmap holds a canonical row and a linked member the owner both holds,
// priced through the real store, market-data handler and analytics handler.
type linkedHeatmap struct {
	ctx       context.Context
	handler   *analytics.Handler
	usd       string
	canonical *entity.Asset
	member    *entity.Asset
	other     *entity.Asset
}

func newLinkedHeatmap(t *testing.T) *linkedHeatmap {
	t.Helper()
	pool := getTestPool(t)
	ctx := context.Background()
	log := slog.New(slog.DiscardHandler)

	users := NewUserStore(pool)
	pfStore := NewPortfolioStore(pool)
	mdStore := NewMarketDataStore(pool)

	user := createTestUser(t, users)
	usd := createTestAsset(t, mdStore, "Linked USD")
	canonical := createTestAsset(t, mdStore, "Linked ETH")
	member := createTestAsset(t, mdStore, "Linked ETH Member")
	other := createTestAsset(t, mdStore, "Linked Other")

	// The member is the same real thing as the canonical: it points at it.
	_, err := mdStore.LinkAsset(ctx, marketdata.LinkAssetOpts{
		AssetID: member.ID, UnderlyingID: canonical.ID,
	})
	require.NoError(t, err)

	account, err := pfStore.CreateAccount(ctx, &entity.Account{
		UserID: user.ID, Name: "linked-wallet", Type: entity.AccountTypeManual,
		Capabilities: []entity.AccountCapability{entity.CapabilityManualPositions},
	})
	require.NoError(t, err)
	create := func(assetID, amount string, decimals uint32) {
		t.Helper()
		_, err := pfStore.CreateHolding(ctx, entitytest.Holding(entity.Holding{
			AssetID: assetID, AccountID: account.ID,
			Amount: decimal.RequireFromString(amount), Decimals: decimals,
		}, entitytest.HoldingState{Source: entity.SourceManual}))
		require.NoError(t, err)
	}
	create(canonical.ID, "2000000000000000000", 18) // 2 ETH
	create(member.ID, "1000000000000000000", 18)    // 1 pegETH
	create(other.ID, "50000000", 8)                 // 0.5 other

	// Prices: latest now, plus a row inside the 24h window so change is
	// measured. ETH 2000, peg 1990, other 40000.
	put := func(asset *entity.Asset, at time.Duration, last string) {
		t.Helper()
		_, err := mdStore.CreatePrice(ctx, &entity.StoredPrice{
			SourceID: "linked-test", AssetID: asset.ID, BaseAssetID: usd.ID, Interval: "latest",
			Decimals: 2, Last: decimal.RequireFromString(last), Timestamp: time.Now().UTC().Add(at),
		})
		require.NoError(t, err)
	}
	put(canonical, 0, "200000")
	put(canonical, -23*time.Hour, "190000")
	put(member, 0, "199000")
	put(member, -23*time.Hour, "190000")
	put(other, 0, "4000000")
	put(other, -23*time.Hour, "4200000")

	md := marketdata.NewHandler(mdStore, log)
	pf := portfolio.NewHandler(pfStore, log).WithMarketDataClient(md)
	handler := analytics.NewHandler(pf, log).WithMarketDataClient(md)

	return &linkedHeatmap{
		ctx:       middleware.ContextWithUser(ctx, user),
		handler:   handler,
		usd:       usd.ID,
		canonical: canonical,
		member:    member,
		other:     other,
	}
}

func (f *linkedHeatmap) request(mut ...func(*apiv1.GetHeatmapRequest)) *connect.Request[apiv1.GetHeatmapRequest] {
	msg := &apiv1.GetHeatmapRequest{
		Scope:        apiv1.HeatmapScope_HEATMAP_SCOPE_BALANCE,
		QuoteAssetId: f.usd,
	}
	for _, m := range mut {
		m(msg)
	}
	return connect.NewRequest(msg)
}

func heatmapNodeByID(resp *apiv1.GetHeatmapResponse) map[string]*apiv1.HeatmapNode {
	out := make(map[string]*apiv1.HeatmapNode, len(resp.Nodes))
	for _, n := range resp.Nodes {
		out[n.Id] = n
	}
	return out
}

// TestGetHeatmap_GroupsLinkedRowsByCanonicalIntegration: through the real store
// and handlers, the default map draws one leaf per canonical asset. The ETH
// leaf sums the canonical row and the linked member, carries the canonical's
// price and lists both rows.
func TestGetHeatmap_GroupsLinkedRowsByCanonicalIntegration(t *testing.T) {
	f := newLinkedHeatmap(t)

	resp, err := f.handler.GetHeatmap(f.ctx, f.request())
	require.NoError(t, err)

	nodes := heatmapNodeByID(resp.Msg)
	eth := nodes[f.canonical.ID]
	require.NotNil(t, eth, "one leaf for the canonical asset")
	assert.Equal(t, "LINKEDETH", eth.Label)
	assert.InDelta(t, 5990, eth.Size, 1e-6, "2 ETH * 2000 + 1 pegETH * 1990")
	require.NotNil(t, eth.Price)
	assert.InDelta(t, 2000, *eth.Price, 1e-6, "the canonical's price, not the member's 1990")
	require.Len(t, eth.Members, 2)

	// The member no longer draws its own leaf.
	assert.Nil(t, nodes[f.member.ID], "the member is folded into the canonical leaf")
	other := nodes[f.other.ID]
	require.NotNil(t, other, "an unlinked row keeps its own leaf")
	assert.InDelta(t, 20000, other.Size, 1e-6, "0.5 at 40000, untouched by grouping")
	require.NotNil(t, other.Price)
	assert.InDelta(t, 40000, *other.Price, 1e-6)
	require.Len(t, other.Members, 1, "an unlinked leaf is its own only member")
	assert.Equal(t, f.other.ID, other.Members[0].AssetId)
}

// TestGetHeatmap_SplitRowsKeepsOneLeafPerRowIntegration: the request flag
// restores the per-row breakdown, each leaf priced by its own asset.
func TestGetHeatmap_SplitRowsKeepsOneLeafPerRowIntegration(t *testing.T) {
	f := newLinkedHeatmap(t)

	resp, err := f.handler.GetHeatmap(f.ctx, f.request(func(m *apiv1.GetHeatmapRequest) {
		m.SplitRows = true
	}))
	require.NoError(t, err)

	nodes := heatmapNodeByID(resp.Msg)
	canon := nodes[f.canonical.ID]
	require.NotNil(t, canon)
	assert.InDelta(t, 4000, canon.Size, 1e-6)
	require.NotNil(t, canon.Price)
	assert.InDelta(t, 2000, *canon.Price, 1e-6)
	assert.Empty(t, canon.Members)

	member := nodes[f.member.ID]
	require.NotNil(t, member, "the member draws its own leaf again")
	assert.InDelta(t, 1990, member.Size, 1e-6)
	require.NotNil(t, member.Price)
	assert.InDelta(t, 1990, *member.Price, 1e-6)
	assert.Empty(t, member.Members)
}

// TestListHoldingsCanonicalFilterIntegration: the filter returns the holdings
// of the canonical and of every row linked to it, and nothing else.
func TestListHoldingsCanonicalFilterIntegration(t *testing.T) {
	pool := getTestPool(t)
	ctx := context.Background()

	users := NewUserStore(pool)
	pfStore := NewPortfolioStore(pool)
	mdStore := NewMarketDataStore(pool)

	user := createTestUser(t, users)
	canonical := createTestAsset(t, mdStore, "Filter ETH")
	member := createTestAsset(t, mdStore, "Filter ETH Member")
	stranger := createTestAsset(t, mdStore, "Filter Stranger")

	_, err := mdStore.LinkAsset(ctx, marketdata.LinkAssetOpts{
		AssetID: member.ID, UnderlyingID: canonical.ID,
	})
	require.NoError(t, err)

	account, err := pfStore.CreateAccount(ctx, &entity.Account{
		UserID: user.ID, Name: "filter-wallet", Type: entity.AccountTypeManual,
		Capabilities: []entity.AccountCapability{entity.CapabilityManualPositions},
	})
	require.NoError(t, err)
	newHolding := func(assetID string) string {
		t.Helper()
		h, err := pfStore.CreateHolding(ctx, entitytest.Holding(entity.Holding{
			AssetID: assetID, AccountID: account.ID,
			Amount: decimal.NewFromInt(1), Decimals: 0,
		}, entitytest.HoldingState{Source: entity.SourceManual}))
		require.NoError(t, err)
		return h.ID
	}
	canonHolding := newHolding(canonical.ID)
	memberHolding := newHolding(member.ID)
	newHolding(stranger.ID)

	got, _, err := pfStore.ListHoldings(ctx, portfolio.ListHoldingsOpts{
		UserID: user.ID, CanonicalAssetID: canonical.ID,
	})
	require.NoError(t, err)
	ids := make([]string, 0, len(got))
	for _, h := range got {
		ids = append(ids, h.ID)
	}
	assert.ElementsMatch(t, []string{canonHolding, memberHolding}, ids,
		"the canonical and its member, not the stranger")

	// The exact-row filter still keeps one row only.
	got, _, err = pfStore.ListHoldings(ctx, portfolio.ListHoldingsOpts{
		UserID: user.ID, AssetID: canonical.ID,
	})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, canonHolding, got[0].ID)

	// The id is client input: anything that is not one is refused as an
	// invalid argument, not passed to Postgres to fail as an internal error.
	_, _, err = pfStore.ListHoldings(ctx, portfolio.ListHoldingsOpts{
		UserID: user.ID, CanonicalAssetID: "x'",
	})
	assert.ErrorIs(t, err, store.ErrInvalidArgument)
}
