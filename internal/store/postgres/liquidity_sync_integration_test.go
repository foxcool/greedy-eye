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
	at := time.Now().Add(-time.Hour)
	h, err := f.ps.CreateHolding(context.Background(), entitytest.Holding(entity.Holding{
		AssetID: asset.ID, AccountID: f.account.ID, PortfolioID: f.account.PortfolioID,
		Amount: decimal.NewFromInt(raw), Decimals: 6, Chain: "eth", Liquidity: liquidity, SyncedAt: &at,
	}, entitytest.HoldingState{Source: entity.SourceSync}))
	require.NoError(t, err)
	return h
}

func (f *liquidityFixture) sync(t *testing.T, syncer *liquidSyncer) {
	t.Helper()
	h := portfolio.NewHandler(f.ps, slog.New(slog.DiscardHandler)).
		WithMarketDataClient(f.md).WithWalletSyncer(syncer)
	ctx := middleware.ContextWithUser(context.Background(), f.user)
	_, err := h.SyncAccount(ctx, connect.NewRequest(&apiv1.SyncAccountRequest{AccountId: f.account.ID}))
	require.NoError(t, err)
}

func (f *liquidityFixture) holdings(t *testing.T) []*entity.Holding {
	t.Helper()
	hs, _, err := f.ps.ListHoldings(context.Background(), portfolio.ListHoldingsOpts{AccountID: f.account.ID})
	require.NoError(t, err)
	return hs
}

// TestSyncStampingLiquidityKeepsOnePositionPerRow: a wallet synced before its
// reader stamped liquidity holds USDC with liquidity unset. The next sync reports
// the same USDC as liquid. The account must end with one USDC row carrying
// the amount once, even when the snapshot is partial and cannot zero by
// inference: an old row left beside the new one doubles the position.
func TestSyncStampingLiquidityKeepsOnePositionPerRow(t *testing.T) {
	for name, syncErr := range map[string]error{
		"complete snapshot": nil,
		"partial snapshot":  errors.New("unscoped provider hiccup"),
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
