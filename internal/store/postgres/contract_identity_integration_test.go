//go:build integration

package postgres

import (
	"context"
	"log/slog"
	"slices"
	"testing"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/service/credentials"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// listingProvider lists every contract as one coin.
type listingProvider struct{ silentProvider }

func (listingProvider) ResolveContract(context.Context, string, string) (string, string, bool, error) {
	return "real-coin", "REAL", true, nil
}

// TestContractIdentityDoesNotDependOnWhoSyncsFirst: two people bring one new
// contract, in either order, and the catalogue row is the same.
func TestContractIdentityDoesNotDependOnWhoSyncsFirst(t *testing.T) {
	const contract = "0x00000000000000000000000000000000000000aa"
	source := entity.OnchainSource("eth")
	isolated := entity.ContractMarket("eth", contract)

	for name, tc := range map[string]struct {
		firstHasKey, secondHasKey, firstIsOperator bool
		want                                       string
	}{
		"the operator's key confirms for both":      {firstHasKey: true, firstIsOperator: true, want: entity.MarketCrypto},
		"a personal key confirms for nobody":        {secondHasKey: true, firstIsOperator: true, want: isolated},
		"with no operator chosen a key is personal": {firstHasKey: true, want: isolated},
	} {
		for _, reversed := range []bool{false, true} {
			order := "first then second"
			if reversed {
				order = "second then first"
			}
			t.Run(name+"/"+order, func(t *testing.T) {
				ctx := context.Background()
				pool := getTestPool(t)
				users := NewUserStore(pool)
				accounts := NewPortfolioStore(pool)
				first, second := createTestUser(t, users), createTestUser(t, users)
				operator := ""
				if tc.firstIsOperator {
					operator = first.ID
				}
				_, err := accounts.SetUnattendedOperator(ctx, operator)
				require.NoError(t, err)
				for user, hasKey := range map[string]bool{first.ID: tc.firstHasKey, second.ID: tc.secondHasKey} {
					if hasKey {
						_, err := accounts.CreateAccount(ctx, priceKeyAccount(user, "k-"+user))
						require.NoError(t, err)
					}
				}

				h := marketdata.NewHandler(NewMarketDataStore(pool), slog.New(slog.DiscardHandler)).
					WithProviderSource(credentials.NewResolver(credentials.Config{
						Source: accounts,
						PriceProviders: map[string]credentials.PriceProviderFactory{
							"coingecko": func(*entity.Account) (marketdata.PriceProvider, error) { return listingProvider{}, nil },
						},
					}))

				syncers := []*entity.User{first, second}
				if reversed {
					slices.Reverse(syncers)
				}
				var ids []string
				for _, u := range syncers {
					ref := contract
					resp, err := h.FindOrCreateAsset(middleware.WithSyncAuthority(middleware.ContextWithUser(ctx, u)),
						connect.NewRequest(&apiv1.FindOrCreateAssetRequest{
							Symbol: "REAL", Type: apiv1.AssetType_ASSET_TYPE_CRYPTOCURRENCY,
							ExternalRefSource: &source, ExternalRef: &ref,
						}))
					require.NoError(t, err)
					assert.Equal(t, tc.want, resp.Msg.Asset.GetMarket())
					ids = append(ids, resp.Msg.Asset.Id)
				}
				assert.Equal(t, ids[0], ids[1], "both hold one row")
			})
		}
	}
}
