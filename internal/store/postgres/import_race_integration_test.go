//go:build integration

package postgres

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/entity/entitytest"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
)

const (
	raceImports = 8
	raceRounds  = 5
)

// importsAtOnce commits one batch per element of batches at the same moment and
// returns their answers.
func importsAtOnce(t *testing.T, f *moveFixture, h *portfolio.Handler, batches []*apiv1.ImportPositionsRequest) []*apiv1.ImportPositionsResponse {
	t.Helper()
	ctx, cancel := context.WithTimeout(middleware.ContextWithUser(context.Background(), f.user), raceTimeout)
	defer cancel()
	var wg sync.WaitGroup
	start := make(chan struct{})
	answers, errs := make([]*apiv1.ImportPositionsResponse, len(batches)), make([]error, len(batches))
	for i, batch := range batches {
		wg.Go(func() {
			<-start
			resp, err := h.ImportPositions(ctx, connect.NewRequest(batch))
			if errs[i] = err; err == nil {
				answers[i] = resp.Msg
			}
		})
	}
	close(start)
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	return answers
}

// TestImportsAtOnceKeepOnePosition: imports of one asset that run at the same
// moment leave one position: one creates it and the others update or skip it.
func TestImportsAtOnceKeepOnePosition(t *testing.T) {
	f := newMoveFixture(t)
	h := portfolio.NewHandler(f.store, slog.New(slog.DiscardHandler)).WithMarketDataClient(f.cashMD())
	for round := range raceRounds {
		t.Run(fmt.Sprintf("round %d", round+1), func(t *testing.T) {
			acct := newRaceAccount(t, f, entity.AccountTypeManual)
			var batches []*apiv1.ImportPositionsRequest
			for i := range raceImports {
				batches = append(batches, &apiv1.ImportPositionsRequest{AccountId: acct.ID, Positions: []*apiv1.ImportPositionItem{
					{AssetId: &f.cash.ID, Amount: fmt.Sprint(i + 1), Decimals: new(uint32(2)), Liquidity: new("liquid")}}})
			}

			answers := importsAtOnce(t, f, h, batches)

			hld := f.onlyHolding(t, acct)
			created, last := 0, false
			for _, a := range answers {
				require.Zero(t, a.Failed, "%v", a.Items)
				created += int(a.Created)
				last = last || a.Items[0].Amount == hld.Amount.String()
			}
			assert.Equal(t, 1, created, "the others found the position the first one made")
			assert.True(t, last, "the amount is the one some import gave: got %s", hld.Amount)
		})
	}
}

// TestImportsAtOnceInOppositeOrderDoNotDeadlock: batches that name the same two
// positions in opposite orders wait for each other on the account, before
// either has locked a position.
func TestImportsAtOnceInOppositeOrderDoNotDeadlock(t *testing.T) {
	f := newMoveFixture(t)
	h := portfolio.NewHandler(f.store, slog.New(slog.DiscardHandler)).WithMarketDataClient(f.cashMD())
	acct := newRaceAccount(t, f, entity.AccountTypeManual)
	other := createTestAsset(t, NewMarketDataStore(testDB.Pool), "Race other")
	for round := range raceRounds {
		var batches []*apiv1.ImportPositionsRequest
		for i := range raceImports {
			ids := []string{f.cash.ID, other.ID}
			if i%2 == 1 {
				ids[0], ids[1] = ids[1], ids[0]
			}
			batch := &apiv1.ImportPositionsRequest{AccountId: acct.ID}
			for _, id := range ids {
				batch.Positions = append(batch.Positions, &apiv1.ImportPositionItem{
					AssetId: &id, Amount: fmt.Sprint(round*raceImports + i + 1), Decimals: new(uint32(2))})
			}
			batches = append(batches, batch)
		}
		for _, a := range importsAtOnce(t, f, h, batches) {
			require.Zero(t, a.Failed, "%v", a.Items)
		}
		hs, _, err := f.store.ListHoldings(context.Background(), portfolio.ListHoldingsOpts{AccountID: acct.ID})
		require.NoError(t, err)
		require.Len(t, hs, 2)
		assert.Equal(t, hs[0].Amount.String(), hs[1].Amount.String(), "both are from one batch")
	}
}

// wedgedStore runs between once, after an import has planned its batch and
// before its transaction starts.
type wedgedStore struct {
	*PortfolioStore
	between func()
}

func (s *wedgedStore) InHoldingsTx(ctx context.Context, fn func(portfolio.HoldingWriter) error) error {
	if run := s.between; run != nil {
		s.between = nil
		run()
	}
	return s.PortfolioStore.InHoldingsTx(ctx, fn)
}

// TestImportRefusesAnAccountThatStartedSyncing: the account is turned into a
// wallet and synced after the import found it manual. Its positions are the
// sync's now, so the import writes nothing: a full snapshot would delete them.
func TestImportRefusesAnAccountThatStartedSyncing(t *testing.T) {
	f := newMoveFixture(t)
	acct := newRaceAccount(t, f, entity.AccountTypeManual)
	other := createTestAsset(t, NewMarketDataStore(testDB.Pool), "Race other")
	ctx := middleware.ContextWithUser(context.Background(), f.user)
	log := slog.New(slog.DiscardHandler)
	store := &wedgedStore{PortfolioStore: f.store, between: func() {
		acct.Type = entity.AccountTypeWallet
		acct.Data = map[string]string{"address": "0xabc", "chain": "eth"}
		acct.Capabilities = []entity.AccountCapability{entity.CapabilityPortfolioSync}
		_, err := f.store.UpdateAccount(ctx, acct, []string{"type", "data", "capabilities"})
		require.NoError(t, err)
		_, err = portfolio.NewHandler(f.store, log).WithMarketDataClient(f.cashMD()).WithWalletSyncer(&parkingSyncer{}).
			SyncAccount(ctx, connect.NewRequest(&apiv1.SyncAccountRequest{AccountId: acct.ID}))
		require.NoError(t, err)
	}}

	_, err := portfolio.NewHandler(store, log).WithMarketDataClient(f.cashMD()).
		ImportPositions(ctx, connect.NewRequest(&apiv1.ImportPositionsRequest{
			AccountId: acct.ID, FullSnapshot: true,
			Positions: []*apiv1.ImportPositionItem{{AssetId: &other.ID, Amount: "5"}},
		}))

	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), "%v", err)
	assert.ErrorContains(t, err, "manual account")
	hld := f.onlyHolding(t, acct)
	assert.Equal(t, f.cash.ID, hld.AssetID, "the synced position stays")
	assert.Equal(t, entity.SourceSync, hld.Source())
}

// TestImportRefusesAPositionThatBecameTwo: a second position of an asset appears
// after the batch was planned. The plan made under the lock cannot tell which
// one to update, and the rest of the batch is not written without it.
func TestImportRefusesAPositionThatBecameTwo(t *testing.T) {
	f := newMoveFixture(t)
	acct := newRaceAccount(t, f, entity.AccountTypeManual)
	other := createTestAsset(t, NewMarketDataStore(testDB.Pool), "Race other")
	ctx := middleware.ContextWithUser(context.Background(), f.user)
	add := func(mark entity.Liquidity) {
		_, err := f.store.CreateHolding(ctx, entitytest.Holding(entity.Holding{
			AssetID: f.cash.ID, AccountID: acct.ID, Amount: decimal.NewFromInt(100), Decimals: 2, Liquidity: mark,
		}, entitytest.HoldingState{Source: entity.SourceManual}))
		require.NoError(t, err)
	}
	add(entity.LiquidityLiquid)
	store := &wedgedStore{PortfolioStore: f.store, between: func() { add(entity.LiquidityLocked) }}

	resp, err := portfolio.NewHandler(store, slog.New(slog.DiscardHandler)).WithMarketDataClient(f.cashMD()).
		ImportPositions(ctx, connect.NewRequest(&apiv1.ImportPositionsRequest{AccountId: acct.ID, Positions: []*apiv1.ImportPositionItem{
			{AssetId: &f.cash.ID, Amount: "7", Decimals: new(uint32(2))},
			{AssetId: &other.ID, Amount: "5", Decimals: new(uint32(2))},
		}}))

	require.NoError(t, err)
	require.Len(t, resp.Msg.Items, 2)
	assert.Contains(t, resp.Msg.Items[0].GetError(), "the account has 2 positions in this asset")
	assert.Contains(t, resp.Msg.Items[1].GetError(), "another item in the batch failed")
	assert.Equal(t, int32(2), resp.Msg.Failed)
	hs, _, err := f.store.ListHoldings(ctx, portfolio.ListHoldingsOpts{AccountID: acct.ID})
	require.NoError(t, err)
	require.Len(t, hs, 2, "nothing was created")
	for _, h := range hs {
		assert.Equal(t, "100", h.Amount.String(), "nothing was updated")
	}
}
