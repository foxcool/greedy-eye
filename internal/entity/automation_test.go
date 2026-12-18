package entity

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCanonicalRuleConfiguration(t *testing.T) {
	const (
		asset   = "0190a3a0-0000-7000-8000-0000000000ab"
		quote   = "0190a3a0-0000-7000-8000-0000000000cd"
		account = "0190a3a0-0000-7000-8000-0000000000ef"
	)
	upper := strings.ToUpper

	t.Run("every spelling uuid.Parse accepts reads back canonical", func(t *testing.T) {
		in := `{
			"asset_id": "` + upper(asset) + `",
			"quote_asset_id": "{` + upper(quote) + `}",
			"account_id": "URN:UUID:` + account + `",
			"allocations": [{"to_asset_id": "` + strings.ReplaceAll(asset, "-", "") + `", "weight": 0.10000000000000000001}],
			"by_asset": {"` + upper(quote) + `": 1},
			"note": "keep ` + upper(asset) + ` inside text",
			"label": "BTC",
			"wrapped": "(` + asset + `)"
		}`
		out, assets, err := CanonicalRuleConfiguration(json.RawMessage(in))
		require.NoError(t, err)
		assert.JSONEq(t, `{
			"asset_id": "`+asset+`",
			"quote_asset_id": "`+quote+`",
			"account_id": "`+account+`",
			"allocations": [{"to_asset_id": "`+asset+`", "weight": 0.10000000000000000001}],
			"by_asset": {"`+quote+`": 1},
			"note": "keep `+upper(asset)+` inside text",
			"label": "BTC",
			"wrapped": "(`+asset+`)"
		}`, string(out))
		assert.Contains(t, string(out), "0.10000000000000000001", "a number is not rounded")
		assert.Equal(t, []string{asset, quote}, assets, "asset ids, once each; account_id is not one")
	})

	t.Run("empty stays empty", func(t *testing.T) {
		out, assets, err := CanonicalRuleConfiguration(nil)
		require.NoError(t, err)
		assert.Empty(t, out)
		assert.Empty(t, assets)
	})

	t.Run("an unset asset key names no asset", func(t *testing.T) {
		_, assets, err := CanonicalRuleConfiguration(json.RawMessage(`{"asset_id": null}`))
		require.NoError(t, err)
		assert.Empty(t, assets)
	})

	for name, in := range map[string]string{
		"asset key holding a symbol":        `{"asset_id": "BTC"}`,
		"asset key holding a number":        `{"base_asset_id": 42}`,
		"asset key holding a wrapped id":    `{"asset_id": "(` + asset + `)"}`,
		"nested asset key holding a symbol": `{"legs": [{"quote_asset_id": "USD"}]}`,
		"two keys naming one id":            `{"m": {"` + asset + `": 1, "` + upper(asset) + `": 2}}`,
		"not JSON":                          `{`,
		"two JSON values":                   `{} {}`,
	} {
		t.Run("refused: "+name, func(t *testing.T) {
			_, _, err := CanonicalRuleConfiguration(json.RawMessage(in))
			assert.Error(t, err)
		})
	}
}
