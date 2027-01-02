//go:build integration

package postgres

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/entity/entitytest"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	liqUSDC = "0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48"
	liqMKR  = "0x9f8f72aa9304c8b593d555f12ef6589cc3a579a2"
)

// liquidSyncer answers like the EVM reader once it stamps liquidity: the
// balances it lists, an optional error beside them, and per-contract answers
// when asked about a position missing from the listing.
type liquidSyncer struct {
	balances  []entity.WalletBalance
	err       error
	confirmed map[string]string
}

func (s *liquidSyncer) SyncWallet(context.Context, string, []string) ([]entity.WalletBalance, error) {
	return s.balances, s.err
}

func (s *liquidSyncer) ConfirmBalances(_ context.Context, _, _ string, contracts []string) (map[string]string, error) {
	out := map[string]string{}
	for _, c := range contracts {
		if v, ok := s.confirmed[c]; ok {
			out[c] = v
		}
	}
	return out, nil
}

// refMD resolves a balance by its contract binding and prices nothing;
// GetAsset is the real handler, so reconfirmation reads the stored refs.
type refMD struct {
	portfolio.MarketDataClient
	md *MarketDataStore
}

func (m *refMD) FindOrCreateAsset(ctx context.Context, req *connect.Request[apiv1.FindOrCreateAssetRequest]) (*connect.Response[apiv1.FindOrCreateAssetResponse], error) {
	id, err := m.md.FindAssetIDByExternalRef(ctx, req.Msg.GetExternalRefSource(), req.Msg.GetExternalRef())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.FindOrCreateAssetResponse{Asset: &apiv1.Asset{Id: id}}), nil
}

func (m *refMD) FetchExternalPrices(context.Context, *connect.Request[apiv1.FetchExternalPricesRequest]) (*connect.Response[apiv1.FetchExternalPricesResponse], error) {
	return connect.NewResponse(&apiv1.FetchExternalPricesResponse{}), nil
}

// failingLookupMD resolves every balance until failAt, where the catalogue
// lookup fails transiently — one pool of an asset unresolved while its sibling
// resolves.
type failingLookupMD struct {
	*refMD
	calls  int
	failAt int
}

func (m *failingLookupMD) FindOrCreateAsset(ctx context.Context, req *connect.Request[apiv1.FindOrCreateAssetRequest]) (*connect.Response[apiv1.FindOrCreateAssetResponse], error) {
	m.calls++
	if m.calls == m.failAt {
		return nil, errors.New("market data lookup failed")
	}
	return m.refMD.FindOrCreateAsset(ctx, req)
}

// symbolMD resolves exchange balances, which carry no contract, by symbol.
type symbolMD struct {
	*refMD
	bySymbol map[string]string
}

func (m *symbolMD) FindOrCreateAsset(_ context.Context, req *connect.Request[apiv1.FindOrCreateAssetRequest]) (*connect.Response[apiv1.FindOrCreateAssetResponse], error) {
	id, ok := m.bySymbol[req.Msg.GetSymbol()]
	if !ok {
		return nil, errors.New("unknown symbol " + req.Msg.GetSymbol())
	}
	return connect.NewResponse(&apiv1.FindOrCreateAssetResponse{Asset: &apiv1.Asset{Id: id}}), nil
}

type exchangeSyncer struct {
	balances []entity.ExchangeBalance
	err      error
}

func (s *exchangeSyncer) SyncExchange(context.Context) ([]entity.ExchangeBalance, error) {
	return s.balances, s.err
}

type exchangeSource struct {
	syncer entity.ExchangeSyncer
}

func (s exchangeSource) ExchangeSyncerForAccount(*entity.Account) (entity.ExchangeSyncer, error) {
	return s.syncer, nil
}

type liquidityFixture struct {
	ps      *PortfolioStore
	user    *entity.User
	account *entity.Account
	usdc    *entity.Asset
	mkr     *entity.Asset
	md      *refMD
}

func newLiquidityFixture(t *testing.T) *liquidityFixture {
	t.Helper()
	pool := getTestPool(t)
	ctx := context.Background()
	mds := NewMarketDataStore(pool)
	f := &liquidityFixture{ps: NewPortfolioStore(pool)}
	f.user = createTestUser(t, NewUserStore(pool))

	bound := func(name, contract string) *entity.Asset {
		a := createTestAsset(t, mds, name)
		_, err := mds.CreateAssetExternalRef(ctx, &entity.AssetExternalRef{
			AssetID: a.ID, Source: entity.OnchainSource("eth"), Ref: contract,
		})
		require.NoError(t, err)
		return a
	}
	f.usdc = bound("Liq USDC", liqUSDC)
	f.mkr = bound("Liq MKR", liqMKR)

	p, err := f.ps.CreatePortfolio(ctx, &entity.Portfolio{UserID: f.user.ID, Name: "liquidity"})
	require.NoError(t, err)
	f.account, err = f.ps.CreateAccount(ctx, &entity.Account{
		UserID: f.user.ID, Name: "hot", Type: entity.AccountTypeWallet, PortfolioID: p.ID,
		Data:         map[string]string{"address": "0xabc", "chain": "eth"},
		Capabilities: []entity.AccountCapability{entity.CapabilityPortfolioSync},
	})
	require.NoError(t, err)
	f.md = &refMD{MarketDataClient: marketdata.NewHandler(mds, slog.New(slog.DiscardHandler)), md: mds}
	return f
}

// syncedHolding writes a row as an earlier sync left it.
func (f *liquidityFixture) syncedHolding(t *testing.T, asset *entity.Asset, liquidity entity.Liquidity, raw int64) *entity.Holding {
	t.Helper()
	return f.syncedHoldingOn(t, f.account.ID, "eth", asset, liquidity, raw)
}

func (f *liquidityFixture) syncedHoldingOn(t *testing.T, accountID, chain string, asset *entity.Asset, liquidity entity.Liquidity, raw int64) *entity.Holding {
	t.Helper()
	at := time.Now().Add(-time.Hour)
	h, err := f.ps.CreateHolding(context.Background(), entitytest.Holding(entity.Holding{
		AssetID: asset.ID, AccountID: accountID, PortfolioID: f.account.PortfolioID,
		Amount: decimal.NewFromInt(raw), Decimals: 6, Chain: chain, Liquidity: liquidity, SyncedAt: &at,
	}, entitytest.HoldingState{Source: entity.SourceSync}))
	require.NoError(t, err)
	return h
}

func (f *liquidityFixture) setChains(t *testing.T, chains string) {
	t.Helper()
	f.account.Data["chain"] = chains
	_, err := f.ps.UpdateAccount(context.Background(), f.account, []string{"data"})
	require.NoError(t, err)
}

func (f *liquidityFixture) exchangeAccount(t *testing.T) *entity.Account {
	t.Helper()
	acct, err := f.ps.CreateAccount(context.Background(), &entity.Account{
		UserID: f.user.ID, Name: "binance", Type: entity.AccountTypeExchange, PortfolioID: f.account.PortfolioID,
	})
	require.NoError(t, err)
	return acct
}

func (f *liquidityFixture) sync(t *testing.T, syncer *liquidSyncer) *apiv1.SyncAccountResponse {
	t.Helper()
	return f.syncWallet(t, syncer, f.md)
}

func (f *liquidityFixture) syncWallet(t *testing.T, syncer entity.WalletSyncer, md portfolio.MarketDataClient) *apiv1.SyncAccountResponse {
	t.Helper()
	h := portfolio.NewHandler(f.ps, slog.New(slog.DiscardHandler)).
		WithMarketDataClient(md).WithWalletSyncer(syncer)
	ctx := middleware.ContextWithUser(context.Background(), f.user)
	resp, err := h.SyncAccount(ctx, connect.NewRequest(&apiv1.SyncAccountRequest{AccountId: f.account.ID}))
	require.NoError(t, err)
	return resp.Msg
}

func (f *liquidityFixture) syncExchange(t *testing.T, acct *entity.Account, syncer entity.ExchangeSyncer, md portfolio.MarketDataClient) *apiv1.SyncAccountResponse {
	t.Helper()
	h := portfolio.NewHandler(f.ps, slog.New(slog.DiscardHandler)).
		WithMarketDataClient(md).WithExchangeSyncerSource(exchangeSource{syncer: syncer})
	ctx := middleware.ContextWithUser(context.Background(), f.user)
	resp, err := h.SyncAccount(ctx, connect.NewRequest(&apiv1.SyncAccountRequest{AccountId: acct.ID}))
	require.NoError(t, err)
	return resp.Msg
}

func (f *liquidityFixture) holdings(t *testing.T) []*entity.Holding {
	t.Helper()
	return f.holdingsOf(t, f.account.ID)
}

func (f *liquidityFixture) holdingsOf(t *testing.T, accountID string) []*entity.Holding {
	t.Helper()
	hs, _, err := f.ps.ListHoldings(context.Background(), portfolio.ListHoldingsOpts{AccountID: accountID})
	require.NoError(t, err)
	return hs
}

func holdingsTotal(hs []*entity.Holding) decimal.Decimal {
	total := decimal.Zero
	for _, h := range hs {
		total = total.Add(h.Amount)
	}
	return total
}

// TestSyncStampingLiquidityKeepsOnePositionPerRow: a wallet synced before its
// reader stamped liquidity holds USDC with liquidity unset. The next sync reports
// the same USDC as liquid. The account must end with one USDC row carrying
// the amount once, even when the snapshot carries an unscoped error and cannot
// zero by inference: an old row left beside the new one doubles the position.
func TestSyncStampingLiquidityKeepsOnePositionPerRow(t *testing.T) {
	for name, syncErr := range map[string]error{
		"complete snapshot":         nil,
		"unscoped partial snapshot": errors.New("unscoped provider hiccup"),
	} {
		t.Run(name, func(t *testing.T) {
			f := newLiquidityFixture(t)
			old := f.syncedHolding(t, f.usdc, entity.LiquidityUnknown, 1_000_000)

			f.sync(t, &liquidSyncer{err: syncErr, balances: []entity.WalletBalance{{
				Symbol: "USDC", Amount: "1500000", Decimals: 6, ContractAddress: liqUSDC,
				Chain: "eth", Liquidity: entity.LiquidityLiquid,
			}}})

			hs := f.holdings(t)
			require.Len(t, hs, 1, "the unstamped row is adopted, not left beside the liquid one")
			assert.Equal(t, old.ID, hs[0].ID, "adoption keeps the row's id and history")
			assert.Equal(t, entity.LiquidityLiquid, hs[0].Liquidity)
			assert.Equal(t, "eth", hs[0].Chain)
			assert.True(t, hs[0].Amount.Equal(decimal.NewFromInt(1_500_000)),
				"total is the synced amount, not doubled: got %s", hs[0].Amount)
		})
	}
}

// TestSyncLockedPoolIsKeptOnUnscopedPartialSnapshot: a frozen pool is stamped
// locked beside the spendable liquid row, and is not the other stamp of that
// balance. An unscoped error withholds the whole account, so when the partial
// snapshot names only liquid 100 the locked 20 is kept rather than inferred
// gone: the total stays 120 until a scoped or complete snapshot can zero it.
func TestSyncLockedPoolIsKeptOnUnscopedPartialSnapshot(t *testing.T) {
	f := newLiquidityFixture(t)
	usdc := func(amount string, liquidity entity.Liquidity) entity.WalletBalance {
		return entity.WalletBalance{
			Symbol: "USDC", Amount: amount, Decimals: 6, ContractAddress: liqUSDC,
			Chain: "eth", Liquidity: liquidity,
		}
	}
	f.sync(t, &liquidSyncer{balances: []entity.WalletBalance{
		usdc("80000000", entity.LiquidityLiquid),
		usdc("20000000", entity.LiquidityLocked),
	}})

	hs := f.holdings(t)
	require.Len(t, hs, 2)
	byLiquidity := map[entity.Liquidity]*entity.Holding{}
	for _, h := range hs {
		byLiquidity[h.Liquidity] = h
	}
	require.Contains(t, byLiquidity, entity.LiquidityLiquid)
	require.Contains(t, byLiquidity, entity.LiquidityLocked)
	assert.True(t, byLiquidity[entity.LiquidityLiquid].Amount.Equal(decimal.NewFromInt(80_000_000)))
	assert.True(t, byLiquidity[entity.LiquidityLocked].Amount.Equal(decimal.NewFromInt(20_000_000)))

	f.sync(t, &liquidSyncer{
		err: errors.New("unscoped provider hiccup"),
		balances: []entity.WalletBalance{
			usdc("100000000", entity.LiquidityLiquid),
		},
	})

	hs = f.holdings(t)
	byLiquidity = map[entity.Liquidity]*entity.Holding{}
	for _, h := range hs {
		byLiquidity[h.Liquidity] = h
	}
	require.Contains(t, byLiquidity, entity.LiquidityLocked)
	assert.True(t, byLiquidity[entity.LiquidityLocked].Amount.Equal(decimal.NewFromInt(20_000_000)),
		"an unscoped error withholds the account, so the locked pool stays: got %s", byLiquidity[entity.LiquidityLocked].Amount)
	assert.True(t, holdingsTotal(hs).Equal(decimal.NewFromInt(120_000_000)),
		"total keeps both the updated liquid 100 and the withheld locked 20: got %s", holdingsTotal(hs))
}

// TestSyncLockedPoolVanishesOnChainScopedPartialSnapshot: the account spans
// two chains and the second chain fails with a chain-scoped error. The first
// chain answered liquid 100 after liquid 80 + locked 20; every failure was
// scoped, so the locked pool it no longer names is zeroed and the total is 100.
func TestSyncLockedPoolVanishesOnChainScopedPartialSnapshot(t *testing.T) {
	f := newLiquidityFixture(t)
	f.setChains(t, "eth,arbitrum")
	usdc := func(amount string, liquidity entity.Liquidity) entity.WalletBalance {
		return entity.WalletBalance{
			Symbol: "USDC", Amount: amount, Decimals: 6, ContractAddress: liqUSDC,
			Chain: "eth", Liquidity: liquidity,
		}
	}
	f.sync(t, &liquidSyncer{balances: []entity.WalletBalance{
		usdc("80000000", entity.LiquidityLiquid),
		usdc("20000000", entity.LiquidityLocked),
	}})

	f.sync(t, &liquidSyncer{
		err: &entity.ChainError{Chain: "arbitrum", Err: errors.New("status 503")},
		balances: []entity.WalletBalance{
			usdc("100000000", entity.LiquidityLiquid),
		},
	})

	hs := f.holdings(t)
	byLiquidity := map[entity.Liquidity]*entity.Holding{}
	for _, h := range hs {
		byLiquidity[h.Liquidity] = h
	}
	require.Contains(t, byLiquidity, entity.LiquidityLocked)
	assert.True(t, byLiquidity[entity.LiquidityLocked].Amount.IsZero(),
		"the locked pool the snapshot no longer names is zeroed, not left at %s", byLiquidity[entity.LiquidityLocked].Amount)
	assert.True(t, holdingsTotal(hs).Equal(decimal.NewFromInt(100_000_000)),
		"total is the spendable 100, not 100 plus the stale locked 20: got %s", holdingsTotal(hs))
}

// TestSyncUnresolvedPoolKeepsItsSiblingOnSameChain: the liquid pool resolved
// its asset and named (USDC, eth), but the locked pool's lookup failed
// transiently. That lookup failure makes the failure unscoped, so nothing is
// inferred: the existing locked row on the same chain stays.
func TestSyncUnresolvedPoolKeepsItsSiblingOnSameChain(t *testing.T) {
	f := newLiquidityFixture(t)
	liquid := f.syncedHolding(t, f.usdc, entity.LiquidityLiquid, 80_000_000)
	locked := f.syncedHolding(t, f.usdc, entity.LiquidityLocked, 20_000_000)
	md := &failingLookupMD{refMD: f.md, failAt: 2}

	f.syncWallet(t, &liquidSyncer{balances: []entity.WalletBalance{
		{Symbol: "USDC", Amount: "100000000", Decimals: 6, ContractAddress: liqUSDC, Chain: "eth", Liquidity: entity.LiquidityLiquid},
		{Symbol: "USDC", Amount: "20000000", Decimals: 6, ContractAddress: liqUSDC, Chain: "eth", Liquidity: entity.LiquidityLocked},
	}}, md)

	hs := f.holdings(t)
	require.Len(t, hs, 2)
	byID := map[string]*entity.Holding{}
	for _, h := range hs {
		byID[h.ID] = h
	}
	require.Contains(t, byID, liquid.ID)
	assert.True(t, byID[liquid.ID].Amount.Equal(decimal.NewFromInt(100_000_000)))
	require.Contains(t, byID, locked.ID)
	assert.True(t, byID[locked.ID].Amount.Equal(decimal.NewFromInt(20_000_000)),
		"a lookup failure withholds the account, so the sibling pool on the same chain stays: got %s", byID[locked.ID].Amount)
	assert.True(t, holdingsTotal(hs).Equal(decimal.NewFromInt(120_000_000)))
}

// TestSyncChainlessRowsAreKeptOnPartialSnapshot: an exchange account's rows
// carry no chain. A partial snapshot never zeroes them by the named-pool rule:
// an exchange error is unscoped, so the whole account is withheld.
func TestSyncChainlessRowsAreKeptOnPartialSnapshot(t *testing.T) {
	f := newLiquidityFixture(t)
	acct := f.exchangeAccount(t)
	liquid := f.syncedHoldingOn(t, acct.ID, "", f.usdc, entity.LiquidityLiquid, 80_000_000)
	locked := f.syncedHoldingOn(t, acct.ID, "", f.usdc, entity.LiquidityLocked, 20_000_000)
	md := &symbolMD{refMD: f.md, bySymbol: map[string]string{"USDC": f.usdc.ID}}

	f.syncExchange(t, acct, &exchangeSyncer{
		err: errors.New("unscoped exchange hiccup"),
		balances: []entity.ExchangeBalance{
			{Symbol: "USDC", Amount: "100000000", Decimals: 6, Liquidity: entity.LiquidityLiquid},
		},
	}, md)

	hs := f.holdingsOf(t, acct.ID)
	require.Len(t, hs, 2)
	byID := map[string]*entity.Holding{}
	for _, h := range hs {
		byID[h.ID] = h
	}
	require.Contains(t, byID, liquid.ID)
	assert.True(t, byID[liquid.ID].Amount.Equal(decimal.NewFromInt(100_000_000)))
	require.Contains(t, byID, locked.ID)
	assert.True(t, byID[locked.ID].Amount.Equal(decimal.NewFromInt(20_000_000)),
		"a chainless row is not zeroed on a partial snapshot: got %s", byID[locked.ID].Amount)
	assert.True(t, holdingsTotal(hs).Equal(decimal.NewFromInt(120_000_000)))
}

// TestSyncLockedAdoptionLeavesWholeBalanceToLiquid: a legacy whole balance is
// adopted by the liquid position when the snapshot names both pools with the
// locked pool first. The guarded locked adoption must not steal the unstamped
// row before liquid claims its counterpart; swapping the guard for true loses
// the locked pool.
func TestSyncLockedAdoptionLeavesWholeBalanceToLiquid(t *testing.T) {
	f := newLiquidityFixture(t)
	whole := f.syncedHolding(t, f.usdc, entity.LiquidityUnknown, 100_000_000)

	f.sync(t, &liquidSyncer{balances: []entity.WalletBalance{
		{Symbol: "USDC", Amount: "20000000", Decimals: 6, ContractAddress: liqUSDC, Chain: "eth", Liquidity: entity.LiquidityLocked},
		{Symbol: "USDC", Amount: "80000000", Decimals: 6, ContractAddress: liqUSDC, Chain: "eth", Liquidity: entity.LiquidityLiquid},
	}})

	hs := f.holdings(t)
	require.Len(t, hs, 2, "liquid adopts the unstamped row and locked is written beside it")
	assert.True(t, holdingsTotal(hs).Equal(decimal.NewFromInt(100_000_000)),
		"the split keeps the whole 100: got %s", holdingsTotal(hs))
	byLiquidity := map[entity.Liquidity]*entity.Holding{}
	for _, h := range hs {
		byLiquidity[h.Liquidity] = h
	}
	require.Contains(t, byLiquidity, entity.LiquidityLiquid)
	require.Contains(t, byLiquidity, entity.LiquidityLocked)
	assert.Equal(t, whole.ID, byLiquidity[entity.LiquidityLiquid].ID, "liquid adopts the legacy whole balance")
	assert.True(t, byLiquidity[entity.LiquidityLiquid].Amount.Equal(decimal.NewFromInt(80_000_000)))
	assert.True(t, byLiquidity[entity.LiquidityLocked].Amount.Equal(decimal.NewFromInt(20_000_000)))
}

// TestSyncLegacyFrozenRowConvergesToLocked: rows synced before the frozen pool
// was stamped locked hold that pool unstamped beside the liquid row. The first
// snapshot after the change names the pool locked and must adopt the old row as
// that pool, not leave it counting beside a new locked row, even when the
// snapshot carries an unscoped error: adoption is not inferred removal.
func TestSyncLegacyFrozenRowConvergesToLocked(t *testing.T) {
	for name, syncErr := range map[string]error{
		"complete snapshot":         nil,
		"unscoped partial snapshot": errors.New("unscoped provider hiccup"),
	} {
		t.Run(name, func(t *testing.T) {
			f := newLiquidityFixture(t)
			liquid := f.syncedHolding(t, f.usdc, entity.LiquidityLiquid, 80_000_000)
			frozen := f.syncedHolding(t, f.usdc, entity.LiquidityUnknown, 20_000_000)

			f.sync(t, &liquidSyncer{err: syncErr, balances: []entity.WalletBalance{
				{Symbol: "USDC", Amount: "80000000", Decimals: 6, ContractAddress: liqUSDC,
					Chain: "eth", Liquidity: entity.LiquidityLiquid},
				{Symbol: "USDC", Amount: "20000000", Decimals: 6, ContractAddress: liqUSDC,
					Chain: "eth", Liquidity: entity.LiquidityLocked},
			}})

			hs := f.holdings(t)
			total := decimal.Zero
			byID := map[string]*entity.Holding{}
			for _, h := range hs {
				total = total.Add(h.Amount)
				byID[h.ID] = h
				if h.Liquidity == entity.LiquidityUnknown {
					assert.True(t, h.Amount.IsZero(),
						"no unstamped frozen row is left counting: got %s at %s", h.Amount, h.ID)
				}
			}
			assert.True(t, total.Equal(decimal.NewFromInt(100_000_000)),
				"total is the one 100 balance, not the frozen 20 counted twice: got %s", total)
			require.Contains(t, byID, frozen.ID)
			assert.Equal(t, entity.LiquidityLocked, byID[frozen.ID].Liquidity,
				"the old unstamped frozen pool is adopted as the locked row")
			require.Contains(t, byID, liquid.ID)
			assert.True(t, byID[liquid.ID].Amount.Equal(decimal.NewFromInt(80_000_000)))
		})
	}
}

// TestSyncReconfirmsAVanishedLiquidRow: MKR, sold, drops out of the reader's
// listing while an unrelated error keeps the snapshot from zeroing by
// inference. Its row is liquid now, and asked by contract the chain says 0, so
// it is zeroed. A staked row of the same token is a pool a balance read says
// nothing about, and stays.
func TestSyncReconfirmsAVanishedLiquidRow(t *testing.T) {
	f := newLiquidityFixture(t)
	liquid := f.syncedHolding(t, f.mkr, entity.LiquidityLiquid, 284_583)
	staked := f.syncedHolding(t, f.mkr, entity.LiquidityStaked, 1_000)

	f.sync(t, &liquidSyncer{
		err: errors.New("unscoped provider hiccup"),
		balances: []entity.WalletBalance{{
			Symbol: "USDC", Amount: "1000000", Decimals: 6, ContractAddress: liqUSDC,
			Chain: "eth", Liquidity: entity.LiquidityLiquid,
		}},
		confirmed: map[string]string{liqMKR: "0"},
	})

	byID := map[string]*entity.Holding{}
	for _, h := range f.holdings(t) {
		byID[h.ID] = h
	}
	require.Contains(t, byID, liquid.ID)
	assert.True(t, byID[liquid.ID].Amount.IsZero(), "a liquid row the chain says is empty is zeroed: got %s", byID[liquid.ID].Amount)
	require.Contains(t, byID, staked.ID)
	assert.True(t, byID[staked.ID].Amount.Equal(decimal.NewFromInt(1_000)), "a staked pool is not reconfirmed by a balance read")
}

// TestSyncConfirmedAmountStopsDatingTheTotal: a token the listing refuses, with
// no decimals, is read by contract at the recorded amount. The row keeps its
// amount and stops holding the total's date at the last listing that could read
// it.
func TestSyncConfirmedAmountStopsDatingTheTotal(t *testing.T) {
	f := newLiquidityFixture(t)
	ctx := context.Background()
	row := f.syncedHolding(t, f.mkr, entity.LiquidityUnknown, 1_000)
	old := time.Now().Add(-100 * 24 * time.Hour)
	_, err := f.ps.pool.Exec(ctx, `UPDATE holdings SET updated_at = $2, synced_at = NULL WHERE id = $1`, row.ID, old)
	require.NoError(t, err)
	started := time.Now().Add(-time.Minute)

	f.sync(t, &liquidSyncer{
		err: &entity.EntryError{Chain: "eth", Ref: liqMKR, Err: errors.New("no decimals reported")},
		balances: []entity.WalletBalance{{
			Symbol: "USDC", Amount: "1000000", Decimals: 6, ContractAddress: liqUSDC,
			Chain: "eth", Liquidity: entity.LiquidityLiquid,
		}},
		confirmed: map[string]string{liqMKR: "1000"},
	})

	got, err := f.ps.GetHolding(ctx, row.ID)
	require.NoError(t, err)
	assert.True(t, got.Amount.Equal(decimal.NewFromInt(1_000)))
	require.NotNil(t, got.SyncedAt)
	assert.True(t, got.SyncedAt.After(started))
	assert.True(t, got.DatesAmounts(), "still a swept position; only its date moved")
	assert.True(t, got.UpdatedAt.After(started), "updated_at is what dates the total")
}
