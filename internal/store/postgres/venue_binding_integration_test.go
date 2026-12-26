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
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// venueProvider lists every asset as a pair and prices the bound ones. It notes
// the user whose key was asked.
type venueProvider struct {
	silentProvider
	owner              string
	discovered, priced *[]string
}

func (venueProvider) Binding() entity.PriceBinding {
	return entity.PriceBinding{Markets: []string{entity.MarketCrypto}, RefSource: "venue"}
}

func (p venueProvider) DiscoverRefs(_ context.Context, assets []*entity.Asset) ([]entity.AssetExternalRef, error) {
	*p.discovered = append(*p.discovered, p.owner)
	var out []entity.AssetExternalRef
	for _, a := range assets {
		out = append(out, entity.AssetExternalRef{AssetID: a.ID, Source: "venue", Ref: a.Symbol + "-PAIR", Origin: entity.RefOriginAuto})
	}
	return out, nil
}

func (p venueProvider) FetchPrices(_ context.Context, assets []*entity.Asset) ([]entity.StoredPrice, error) {
	*p.priced = append(*p.priced, p.owner)
	var out []entity.StoredPrice
	for _, a := range assets {
		out = append(out, entity.StoredPrice{AssetID: a.ID, SourceID: "venue", Last: decimal.NewFromInt(1)})
	}
	return out, nil
}

// TestVenueBindingDoesNotDependOnWhoFetchesFirst: two people fetch prices of one
// asset, in either order, and the row ends up bound the same.
func TestVenueBindingDoesNotDependOnWhoFetchesFirst(t *testing.T) {
	for name, tc := range map[string]struct {
		firstHasKey, secondHasKey, firstIsOperator bool
		bound                                      bool
	}{
		"the operator's key binds for both":         {firstHasKey: true, secondHasKey: true, firstIsOperator: true, bound: true},
		"a personal key binds for nobody":           {secondHasKey: true, firstIsOperator: true},
		"with no operator chosen a key is personal": {firstHasKey: true, secondHasKey: true},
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
				assets := NewMarketDataStore(pool)
				first, second := createTestUser(t, users), createTestUser(t, users)
				operator := ""
				if tc.firstIsOperator {
					operator = first.ID
				}
				_, err := accounts.SetUnattendedOperator(ctx, operator)
				require.NoError(t, err)
				hasKey := map[string]bool{first.ID: tc.firstHasKey, second.ID: tc.secondHasKey}
				for user, has := range hasKey {
					if has {
						account := priceKeyAccount(user, "k-"+user)
						account.Data[credentials.DataProviderKey] = "venue"
						_, err := accounts.CreateAccount(ctx, account)
						require.NoError(t, err)
					}
				}
				asset, err := assets.CreateAsset(ctx, &entity.Asset{
					Symbol: "REAL", Name: "Real", Market: entity.MarketCrypto, Type: entity.AssetTypeCryptocurrency,
				})
				require.NoError(t, err)

				var discovered, priced []string
				h := marketdata.NewHandler(assets, slog.New(slog.DiscardHandler)).
					WithProviderSource(credentials.NewResolver(credentials.Config{
						Source: accounts,
						PriceProviders: map[string]credentials.PriceProviderFactory{
							"venue": func(a *entity.Account) (marketdata.PriceProvider, error) {
								return venueProvider{owner: a.UserID, discovered: &discovered, priced: &priced}, nil
							},
						},
						// Keeps the registry of a user without a key from being empty.
						KeylessPriceProviders: map[string]marketdata.PriceProvider{"silent": silentProvider{}},
					}))

				fetchers := []*entity.User{first, second}
				if reversed {
					slices.Reverse(fetchers)
				}
				var wantPriced []string
				for _, u := range fetchers {
					_, err := h.FetchExternalPrices(middleware.WithSyncAuthority(middleware.ContextWithUser(ctx, u)),
						connect.NewRequest(&apiv1.FetchExternalPricesRequest{AssetIds: []string{asset.ID}}))
					require.NoError(t, err)
					if tc.bound && hasKey[u.ID] {
						wantPriced = append(wantPriced, u.ID)
					}
				}

				refs, err := assets.ListAssetExternalRefs(ctx, []string{asset.ID})
				require.NoError(t, err)
				assert.Equal(t, tc.bound, len(refs) == 1, "%v", refs)
				for _, owner := range discovered {
					assert.Equal(t, operator, owner, "only the operator's key binds")
				}
				assert.Equal(t, wantPriced, priced, "prices go by the caller's own key")
			})
		}
	}
}
