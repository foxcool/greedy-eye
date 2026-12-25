//go:build integration

package postgres

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/adapter/cosmos"
	"github.com/foxcool/greedy-eye/internal/adapter/tzkt"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
)

// TestSync_UnreadableBalanceKeepsThePosition: a balance the adapter cannot read
// is a failed read, not an emptied wallet. The stored position stays, account
// health names the chain and the reason, and the next readable answer ends the
// failure.
func TestSync_UnreadableBalanceKeepsThePosition(t *testing.T) {
	cases := []struct {
		name, symbol, address, chain, wantChain string
		body                                    func(amount string) string
		syncer                                  func(url string) entity.WalletSyncer
	}{
		{
			name: "tzkt", symbol: "XTZ", address: "tz1eZwq8b5cvE2bPKokatLkVMzkxz24z3Don",
			chain: "", wantChain: tzkt.Chain, // no chain named: only the adapter can say it answered
			body: func(amount string) string { return `{"balance":` + amount + `}` },
			syncer: func(url string) entity.WalletSyncer {
				return tzkt.NewWalletSyncer(tzkt.NewClient(tzkt.Config{BaseURL: url}))
			},
		},
		{
			name: "cosmos", symbol: "ATOM", address: "cosmos1qypqxpq9qcrsszg2pvxq6rs0zqg3yyc5lzv7xu",
			chain: "cosmos", wantChain: "cosmos",
			body: func(amount string) string { return `{"balances":[{"denom":"uatom","amount":"` + amount + `"}]}` },
			syncer: func(url string) entity.WalletSyncer {
				return cosmos.NewWalletSyncer(cosmos.NewClient(cosmos.Config{BaseURL: url}))
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newLiquidityFixture(t)
			ctx := context.Background()
			f.account.Data = map[string]string{"address": tc.address, "chain": tc.chain}
			_, err := f.ps.UpdateAccount(ctx, f.account, []string{"data"})
			require.NoError(t, err)

			amount := "5000000"
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.name == "cosmos" && !strings.Contains(r.URL.Path, "/bank/") {
					_, _ = w.Write([]byte(`{}`))
					return
				}
				_, _ = w.Write([]byte(tc.body(amount)))
			}))
			t.Cleanup(srv.Close)

			h := portfolio.NewHandler(f.ps, slog.New(slog.DiscardHandler)).
				WithMarketDataClient(&symbolMD{refMD: f.md, bySymbol: map[string]string{tc.symbol: f.usdc.ID}}).
				WithWalletSyncer(tc.syncer(srv.URL))
			admin := *f.user // only an admin is shown the source's own words
			admin.Roles = []string{"admin"}
			uctx := middleware.ContextWithUser(ctx, &admin)
			sync := func() *apiv1.SyncAccountResponse {
				resp, err := h.SyncAccount(uctx, connect.NewRequest(&apiv1.SyncAccountRequest{AccountId: f.account.ID}))
				require.NoError(t, err)
				return resp.Msg
			}
			chainFailure := func() *apiv1.HealthReason {
				resp, err := h.GetAccountHealth(uctx, connect.NewRequest(&apiv1.GetAccountHealthRequest{AccountId: &f.account.ID}))
				require.NoError(t, err)
				require.Len(t, resp.Msg.Accounts, 1)
				for _, r := range resp.Msg.Accounts[0].Reasons {
					if r.Kind == apiv1.HealthReasonKind_HEALTH_REASON_KIND_CHAIN_FAILING {
						return r
					}
				}
				return nil
			}
			held := func() decimal.Decimal {
				rows := f.holdings(t)
				require.Len(t, rows, 1)
				return rows[0].Amount
			}

			require.Empty(t, sync().Errors)
			require.Equal(t, "5000000", held().String())

			// Small enough that a regression fails instead of exhausting memory.
			amount = "1e100000"
			refused := sync()
			assert.NotEmpty(t, refused.Errors)
			assert.Zero(t, refused.HoldingsZeroed)
			assert.Equal(t, "5000000", held().String(), "the stored position stands")
			failure := chainFailure()
			require.NotNil(t, failure, "account health names the failure")
			assert.Equal(t, tc.wantChain, failure.GetChain())
			assert.Contains(t, failure.GetDetail(), "out of bounds")

			amount = "0"
			sync()
			assert.Nil(t, chainFailure(), "an empty account is an answer, and ends the failure")

			amount = "7000000"
			require.Empty(t, sync().Errors)
			assert.Equal(t, "7000000", held().String())
		})
	}
}
