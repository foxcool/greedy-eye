//go:build integration

package postgres

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
)

// TestSweep_AbsurdDecimalsShowAsUnconfirmed: the only token of a wallet comes
// back with decimals nothing can carry. The sync writes no row, so no stamp
// moves, and account health has only the recorded attempt to tell by.
func TestSweep_AbsurdDecimalsShowAsUnconfirmed(t *testing.T) {
	f := newLiquidityFixture(t)
	f.syncedHolding(t, f.usdc, entity.LiquidityLiquid, 5_000_000)
	ctx := middleware.ContextWithUser(context.Background(), f.user)

	h := portfolio.NewHandler(f.ps, slog.New(slog.DiscardHandler)).WithMarketDataClient(f.md).
		WithWalletSyncer(&liquidSyncer{balances: []entity.WalletBalance{{
			// Small enough that a regression fails instead of exhausting memory.
			Symbol: "USDC", Amount: "7", Decimals: 5000, ContractAddress: liqUSDC, Chain: "eth", Liquidity: entity.LiquidityLiquid,
		}}})
	unconfirmed := func() *apiv1.HealthReason {
		resp, err := h.GetAccountHealth(ctx, connect.NewRequest(&apiv1.GetAccountHealthRequest{AccountId: &f.account.ID}))
		require.NoError(t, err)
		require.Len(t, resp.Msg.Accounts, 1)
		for _, r := range resp.Msg.Accounts[0].Reasons {
			if r.Kind == apiv1.HealthReasonKind_HEALTH_REASON_KIND_UNCONFIRMED_POSITIONS {
				return r
			}
		}
		return nil
	}
	require.Nil(t, unconfirmed())

	report, err := h.SyncDueAccounts(ctx, portfolio.SweepOpts{Now: time.Now().Add(time.Hour), MaxAge: time.Minute})
	require.NoError(t, err)
	require.Equal(t, 1, report.Synced)
	require.Len(t, report.Notes, 1)
	require.NotEmpty(t, report.Notes[0].Reasons)
	assert.Contains(t, report.Notes[0].Reasons[0], "chain eth, token "+liqUSDC, "the log names the network and the contract")

	rows := f.holdings(t)
	require.Len(t, rows, 1)
	assert.Equal(t, "5000000", rows[0].Amount.String(), "the stored position stands")
	r := unconfirmed()
	require.NotNil(t, r, "and health says it was not confirmed")
	assert.Equal(t, uint32(1), r.Failures)
}
