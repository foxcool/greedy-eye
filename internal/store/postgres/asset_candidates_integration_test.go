//go:build integration

package postgres

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/entity/entitytest"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// createSymbolAsset makes a catalogue row with an explicit symbol and market,
// so a test can build two rows that share a symbol: the unique
// (symbol, market, type) index still holds because they differ by market.
func createSymbolAsset(t *testing.T, md *MarketDataStore, symbol, name, market string) *entity.Asset {
	t.Helper()
	a, err := md.CreateAsset(context.Background(), &entity.Asset{
		Symbol: symbol, Name: name, Type: entity.AssetTypeCryptocurrency, Market: market,
	})
	require.NoError(t, err)
	return a
}

func listCandidates(t *testing.T, h *marketdata.Handler, ctx context.Context, pageSize int32, pageToken string) *apiv1.ListAssetCandidatesResponse {
	t.Helper()
	req := &apiv1.ListAssetCandidatesRequest{}
	if pageSize != 0 {
		req.PageSize = &pageSize
	}
	if pageToken != "" {
		req.PageToken = &pageToken
	}
	resp, err := h.ListAssetCandidates(ctx, connect.NewRequest(req))
	require.NoError(t, err)
	return resp.Msg
}

func candidateIDs(p *apiv1.AssetCandidatePair) []string {
	return []string{p.GetA().GetId(), p.GetB().GetId()}
}

// TestListAssetCandidates_ProposesOnlyUnlinkedHeldPairs builds a bridged pair,
// linked pairs in both id orders, two members of one canonical asset, a scam
// twin and duplicates nobody holds, and asserts only the bridged pair is
// proposed, with its signals.
func TestListAssetCandidates_ProposesOnlyUnlinkedHeldPairs(t *testing.T) {
	pool := getTestPool(t) // truncates, so the page holds only this fixture
	md := NewMarketDataStore(pool)
	ps := NewPortfolioStore(pool)
	h := linkHandler()
	ctx := context.Background()

	user := createTestUser(t, NewUserStore(pool))
	pf, err := ps.CreatePortfolio(ctx, &entity.Portfolio{UserID: user.ID, Name: "candidates"})
	require.NoError(t, err)
	account, err := ps.CreateAccount(ctx, &entity.Account{
		UserID: user.ID, Name: "candidates", Type: entity.AccountTypeManual, PortfolioID: pf.ID,
	})
	require.NoError(t, err)

	hold := func(assetID string, amount int64) {
		t.Helper()
		_, err := ps.CreateHolding(ctx, entitytest.Holding(entity.Holding{
			AssetID: assetID, AccountID: account.ID, Amount: decimal.NewFromInt(amount), Decimals: 18,
		}, entitytest.HoldingState{Source: entity.SourceManual}))
		require.NoError(t, err)
	}
	bind := func(assetID, ref string) {
		t.Helper()
		_, err := md.CreateAssetExternalRef(ctx, &entity.AssetExternalRef{
			AssetID: assetID, Source: entity.SourceCoinGecko, Ref: ref, Origin: entity.RefOriginManual,
		})
		require.NoError(t, err)
	}

	// The bridged pair: one instrument on two markets, both held on the same
	// account, each with its own coin id.
	mainRow := createSymbolAsset(t, md, "CANDBRDG", "Bridged Main", entity.MarketCrypto)
	pegRow := createSymbolAsset(t, md, "CANDBRDG", "Bridged Peg", entity.ContractMarket("bsc", "0xbridge"))
	hold(mainRow.ID, 100)
	hold(pegRow.ID, 4)
	bind(mainRow.ID, "ethereum")
	bind(pegRow.ID, "binance-peg-eth")

	// A linked pair: the member points at the canonical row, so the question has
	// already been answered. Pairs are enumerated with a.id < b.id, so a link
	// reads as "a points at b" or "b points at a" depending on which row sorts
	// first; ids are time-ordered, and the two pairs below are created in
	// opposite orders so both directions are exercised.
	linkCanon := createSymbolAsset(t, md, "CANDLINK", "Link Canon", entity.MarketCrypto)
	linkMember := createSymbolAsset(t, md, "CANDLINK", "Link Member", entity.ContractMarket("eth", "0xlink"))
	revMember := createSymbolAsset(t, md, "CANDLINKREV", "Rev Member", entity.ContractMarket("eth", "0xlinkrev"))
	revCanon := createSymbolAsset(t, md, "CANDLINKREV", "Rev Canon", entity.MarketCrypto)
	require.Less(t, linkCanon.ID, linkMember.ID, "fixture: canonical sorts first")
	require.Less(t, revMember.ID, revCanon.ID, "fixture: member sorts first")
	for _, p := range [][2]*entity.Asset{{linkMember, linkCanon}, {revMember, revCanon}} {
		hold(p[0].ID, 10)
		hold(p[1].ID, 10)
		_, err = link(linkAdminCtx(), h, p[0].ID, p[1].ID, false)
		require.NoError(t, err)
	}

	// Two members of the same canonical asset: also already answered. Both
	// members are held, so only the same-canonical rule can drop their pair.
	groupCanon := createSymbolAsset(t, md, "CANDGROUP", "Group Canon", entity.MarketCrypto)
	groupA := createSymbolAsset(t, md, "CANDGROUP", "Group A", entity.ContractMarket("eth", "0xgroupa"))
	groupB := createSymbolAsset(t, md, "CANDGROUP", "Group B", entity.ContractMarket("eth", "0xgroupb"))
	hold(groupCanon.ID, 10)
	hold(groupA.ID, 10)
	hold(groupB.ID, 10)
	for _, m := range []*entity.Asset{groupA, groupB} {
		_, err := link(linkAdminCtx(), h, m.ID, groupCanon.ID, false)
		require.NoError(t, err)
	}

	// A scam twin: a scam or impersonation verdict disqualifies the row, since a
	// link to a fake would read as a confirmation it is the real thing.
	scamReal := createSymbolAsset(t, md, "CANDSCAM", "Scam Real", entity.MarketCrypto)
	scamTwin := createSymbolAsset(t, md, "CANDSCAM", "Scam Twin", entity.ContractMarket("eth", "0xscam"))
	hold(scamReal.ID, 5)
	hold(scamTwin.ID, 5)
	wrote, err := md.SetAssetVerdict(ctx, scamTwin.ID, "scam", nil, nil, "user:admin-1")
	require.NoError(t, err)
	require.True(t, wrote)

	// A duplicate nobody holds is litter, not a position to fix. A zero holding
	// is not held either.
	litterA := createSymbolAsset(t, md, "CANDLITTER", "Litter A", entity.MarketCrypto)
	litterB := createSymbolAsset(t, md, "CANDLITTER", "Litter B", entity.ContractMarket("eth", "0xlitter"))
	zeroA := createSymbolAsset(t, md, "CANDZERO", "Zero A", entity.MarketCrypto)
	zeroB := createSymbolAsset(t, md, "CANDZERO", "Zero B", entity.ContractMarket("eth", "0xzero"))
	hold(zeroA.ID, 0)
	hold(zeroB.ID, 0)

	resp := listCandidates(t, h, linkAdminCtx(), 10, "")
	require.Len(t, resp.Pairs, 1, "only the bridged pair is proposed")
	pair := resp.Pairs[0]
	assert.ElementsMatch(t, []string{mainRow.ID, pegRow.ID}, candidateIDs(pair))
	assert.True(t, pair.HoldingsOverlap, "both rows are held on one account")

	byID := map[string]*apiv1.AssetCandidate{pair.A.Id: pair.A, pair.B.Id: pair.B}
	main := byID[mainRow.ID]
	require.NotNil(t, main, "the main row is one side of the pair")
	assert.Equal(t, "CANDBRDG", main.Symbol)
	assert.Equal(t, apiv1.AssetType_ASSET_TYPE_CRYPTOCURRENCY, main.Type)
	assert.Equal(t, entity.MarketCrypto, main.Market)
	assert.Equal(t, "ethereum", main.GetCoingeckoId())

	peg := byID[pegRow.ID]
	require.NotNil(t, peg, "the bridged row is the other side of the pair")
	assert.Equal(t, entity.ContractMarket("bsc", "0xbridge"), peg.Market)
	assert.Equal(t, "binance-peg-eth", peg.GetCoingeckoId())

	// Nothing else is listed, whatever its symbol.
	listed := map[string]bool{}
	for _, p := range resp.Pairs {
		for _, id := range candidateIDs(p) {
			listed[id] = true
		}
	}
	for _, excluded := range []string{
		linkCanon.ID, linkMember.ID, revCanon.ID, revMember.ID,
		groupCanon.ID, groupA.ID, groupB.ID,
		scamReal.ID, scamTwin.ID,
		litterA.ID, litterB.ID, zeroA.ID, zeroB.ID,
	} {
		assert.False(t, listed[excluded], "row %s must not be proposed", excluded)
	}

	// The list spans every holder's rows, so only an admin may read it.
	plain := middleware.ContextWithUser(context.Background(), &entity.User{ID: "user-1"})
	_, err = h.ListAssetCandidates(plain, connect.NewRequest(&apiv1.ListAssetCandidatesRequest{}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
}

// TestListAssetCandidates_OverlapPredictsMergeRefusal asserts holdings_overlap
// uses the key MergeAssets refuses on (account, chain, liquidity), whatever the
// amounts: a zero row on the same key overlaps, the same account on two chains
// does not, and the prediction matches what MergeAssets then does.
func TestListAssetCandidates_OverlapPredictsMergeRefusal(t *testing.T) {
	pool := getTestPool(t)
	md := NewMarketDataStore(pool)
	ps := NewPortfolioStore(pool)
	h := linkHandler()
	ctx := context.Background()

	user := createTestUser(t, NewUserStore(pool))
	pf, err := ps.CreatePortfolio(ctx, &entity.Portfolio{UserID: user.ID, Name: "overlap"})
	require.NoError(t, err)
	account, err := ps.CreateAccount(ctx, &entity.Account{
		UserID: user.ID, Name: "overlap", Type: entity.AccountTypeManual, PortfolioID: pf.ID,
	})
	require.NoError(t, err)
	hold := func(assetID, chain string, amount int64) {
		t.Helper()
		_, err := ps.CreateHolding(ctx, entitytest.Holding(entity.Holding{
			AssetID: assetID, AccountID: account.ID, Chain: chain, Amount: decimal.NewFromInt(amount), Decimals: 18,
		}, entitytest.HoldingState{Source: entity.SourceManual}))
		require.NoError(t, err)
	}

	// Same key, one side zero: the merge refuses, so the overlap is true.
	zeroA := createSymbolAsset(t, md, "CANDOVZERO", "Zero A", entity.MarketCrypto)
	zeroB := createSymbolAsset(t, md, "CANDOVZERO", "Zero B", entity.ContractMarket("eth", "0xovzero"))
	hold(zeroA.ID, "eth", 5)
	hold(zeroB.ID, "eth", 0)
	// Same account, different chains: the merge proceeds, so no overlap.
	chainA := createSymbolAsset(t, md, "CANDOVCHAIN", "Chain A", entity.MarketCrypto)
	chainB := createSymbolAsset(t, md, "CANDOVCHAIN", "Chain B", entity.ContractMarket("bsc", "0xovchain"))
	hold(chainA.ID, "eth", 5)
	hold(chainB.ID, "bsc", 5)

	overlap := map[string]bool{}
	for _, p := range listCandidates(t, h, linkAdminCtx(), 10, "").Pairs {
		overlap[p.A.Symbol] = p.HoldingsOverlap
	}
	require.Contains(t, overlap, "CANDOVZERO")
	require.Contains(t, overlap, "CANDOVCHAIN")
	assert.True(t, overlap["CANDOVZERO"], "a zero row on the same key still collides")
	assert.False(t, overlap["CANDOVCHAIN"], "two chains are two keys")

	merge := func(source, target *entity.Asset) error {
		_, err := h.MergeAssets(linkAdminCtx(), connect.NewRequest(&apiv1.MergeAssetsRequest{
			SourceId: source.ID, TargetId: target.ID,
			ExpectedSourceSymbol: source.Symbol, ExpectedTargetSymbol: target.Symbol, DryRun: new(false),
		}))
		return err
	}
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(merge(zeroB, zeroA)),
		"overlap=true: the merge refuses on the holding key")
	err = merge(chainB, chainA)
	assert.NoError(t, err, "overlap=false: the merge goes through")
}

// TestListAssetCandidates_Pages walks the list one pair per page and asserts
// every pair comes back exactly once, with no overlap between pages.
func TestListAssetCandidates_Pages(t *testing.T) {
	pool := getTestPool(t)
	md := NewMarketDataStore(pool)
	ps := NewPortfolioStore(pool)
	h := linkHandler()
	ctx := context.Background()

	user := createTestUser(t, NewUserStore(pool))
	pf, err := ps.CreatePortfolio(ctx, &entity.Portfolio{UserID: user.ID, Name: "pages"})
	require.NoError(t, err)
	account, err := ps.CreateAccount(ctx, &entity.Account{
		UserID: user.ID, Name: "pages", Type: entity.AccountTypeManual, PortfolioID: pf.ID,
	})
	require.NoError(t, err)

	for _, sym := range []string{"CANDPG1", "CANDPG2", "CANDPG3"} {
		a := createSymbolAsset(t, md, sym, sym+" A", entity.MarketCrypto)
		b := createSymbolAsset(t, md, sym, sym+" B", entity.ContractMarket("eth", "0x"+sym))
		for _, id := range []string{a.ID, b.ID} {
			_, err := ps.CreateHolding(ctx, entitytest.Holding(entity.Holding{
				AssetID: id, AccountID: account.ID, Amount: decimal.NewFromInt(1), Decimals: 18,
			}, entitytest.HoldingState{Source: entity.SourceManual}))
			require.NoError(t, err)
		}
	}

	seen := map[string]bool{}
	token := ""
	for pages := 0; pages < 10; pages++ {
		req := &apiv1.ListAssetCandidatesRequest{}
		size := int32(1)
		req.PageSize = &size
		if token != "" {
			req.PageToken = &token
		}
		resp, err := h.ListAssetCandidates(linkAdminCtx(), connect.NewRequest(req))
		require.NoError(t, err)
		require.LessOrEqual(t, len(resp.Msg.Pairs), 1, "page_size is a maximum")
		for _, p := range resp.Msg.Pairs {
			key := p.A.Id + "/" + p.B.Id
			require.False(t, seen[key], "pair %s repeats across pages", key)
			seen[key] = true
		}
		token = resp.Msg.NextPageToken
		if token == "" {
			break
		}
	}
	assert.Len(t, seen, 3, "every pair is returned exactly once")
}
