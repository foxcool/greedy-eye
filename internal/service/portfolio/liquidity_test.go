package portfolio

import (
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
)

// TestIsStable: a currency and a coin bound to a listed id are stable; what only
// calls itself USDT is not, and neither is anything quarantined.
func TestIsStable(t *testing.T) {
	coin := func(ref, verdict string) *apiv1.Asset {
		a := &apiv1.Asset{Type: apiv1.AssetType_ASSET_TYPE_CRYPTOCURRENCY, Symbol: new("USDT"), IdentityVerdict: &verdict}
		if ref != "" {
			a.ExternalRefs = []*apiv1.AssetExternalRef{{Source: entity.SourceCoinGecko, Ref: ref}}
		}
		return a
	}
	currency := func(verdict string) *apiv1.Asset {
		return &apiv1.Asset{Type: apiv1.AssetType_ASSET_TYPE_FOREX, IdentityVerdict: &verdict}
	}
	assert.True(t, isStable(coin("tether", "")))
	assert.True(t, isStable(currency("")))
	assert.False(t, isStable(coin("", "")), "a ticker is a claim")
	assert.False(t, isStable(coin("bitcoin", "")))
	assert.False(t, isStable(coin("tether", "scam")))
	assert.False(t, isStable(currency("impersonation")))
}

// TestSumByLiquidity: values add up per state, a stable one in both sums, and an
// unpriced holding is counted and in neither.
func TestSumByLiquidity(t *testing.T) {
	held := func(assetID string, state entity.Liquidity, value string) countedHolding {
		c := countedHolding{holding: &entity.Holding{AssetID: assetID, Liquidity: state}, priced: value != ""}
		if c.priced {
			c.value = decimal.RequireFromString(value)
		}
		return c
	}
	rows := sumByLiquidity([]countedHolding{
		held("usdt", entity.LiquidityLiquid, "10.004"),
		held("usdt", entity.LiquidityLiquid, "10.004"),
		held("eth", entity.LiquidityLiquid, "100"),
		held("eth", entity.LiquidityLiquid, ""),
		held("usdt", entity.LiquidityLiquid, ""),
		held("eth", entity.LiquidityStaked, "7"),
		held("xmr", entity.LiquidityUnknown, "3"),
	}, map[string]bool{"usdt": true})

	require.Len(t, rows, 3)
	assert.Equal(t, []string{"", "liquid", "staked"}, []string{rows[0].Liquidity, rows[1].Liquidity, rows[2].Liquidity})
	assert.Equal(t, "300", rows[0].Value)
	assert.Equal(t, "12001", rows[1].Value, "rounded once, after the sum")
	assert.Equal(t, "2001", rows[1].StableValue)
	assert.Equal(t, uint32(2), rows[1].UnpricedCount)
	assert.Equal(t, uint32(1), rows[1].UnpricedStableCount)
	assert.Equal(t, "700", rows[2].Value)
	assert.Equal(t, "0", rows[2].StableValue)
}
