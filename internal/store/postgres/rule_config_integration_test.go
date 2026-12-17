//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dcaConfig is a DCA configuration with the ids spelled as given.
func dcaConfig(t *testing.T, accountID, assetID, quoteID string) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(map[string]string{
		"account_id": accountID, "asset_id": assetID, "quote_asset_id": quoteID, "quote_amount": "10",
	})
	require.NoError(t, err)
	return raw
}

func storedConfig(t *testing.T, ruleID string) map[string]string {
	t.Helper()
	var raw []byte
	require.NoError(t, testDB.Pool.QueryRow(context.Background(),
		"SELECT configuration FROM rules WHERE id = $1", ruleID).Scan(&raw))
	var cfg map[string]string
	require.NoError(t, json.Unmarshal(raw, &cfg))
	return cfg
}

// A rule configuration is stored with its ids canonical, whatever spelling
// uuid.Parse accepted on the way in.
func TestRuleConfigurationStoredCanonical(t *testing.T) {
	f := newLedgerFixture(t)
	s := NewAutomationStore(testDB.Pool)
	portfolioID := insertTestPortfolio(t, testDB.Pool, f.user.ID)
	want := map[string]string{
		"account_id": f.account.ID, "asset_id": f.btc.ID, "quote_asset_id": f.usdt.ID, "quote_amount": "10",
	}

	created, err := s.CreateRule(f.ctx, &entity.Rule{
		Name: "dca", RuleType: "dca", PortfolioID: portfolioID, UserID: f.user.ID, Status: entity.RuleStatusActive,
		Configuration: dcaConfig(t, strings.ToUpper(f.account.ID), strings.ToUpper(f.btc.ID), "{"+strings.ToUpper(f.usdt.ID)+"}"),
	})
	require.NoError(t, err)
	assert.Equal(t, want, storedConfig(t, created.ID), "create")
	var returned map[string]string
	require.NoError(t, json.Unmarshal(created.Configuration, &returned))
	assert.Equal(t, want, returned, "the written rule is returned as stored")

	updated, err := s.UpdateRule(f.ctx, &entity.Rule{
		ID:            created.ID,
		Configuration: dcaConfig(t, f.account.ID, strings.ReplaceAll(strings.ToUpper(f.usdt.ID), "-", ""), "urn:uuid:"+f.btc.ID),
	}, []string{"configuration"})
	require.NoError(t, err)
	want["asset_id"], want["quote_asset_id"] = f.usdt.ID, f.btc.ID
	var read map[string]string
	require.NoError(t, json.Unmarshal(updated.Configuration, &read))
	assert.Equal(t, want, read, "update")
}

// A configuration naming an asset that does not exist is refused, on create
// and on update; a client still showing an asset MergeAssets deleted cannot
// save it back.
func TestRuleConfigurationRefusesMissingAsset(t *testing.T) {
	f := newLedgerFixture(t)
	s := NewAutomationStore(testDB.Pool)
	md := NewMarketDataStore(testDB.Pool)
	portfolioID := insertTestPortfolio(t, testDB.Pool, f.user.ID)
	merged := createTestAsset(t, md, "Rule Config Merged")
	_, err := md.MergeAssets(f.ctx, mergeOpts(merged, f.btc, false))
	require.NoError(t, err)

	rule := func(cfg json.RawMessage) *entity.Rule {
		return &entity.Rule{
			Name: "dca", RuleType: "dca", PortfolioID: portfolioID, UserID: f.user.ID,
			Status: entity.RuleStatusActive, Configuration: cfg,
		}
	}

	t.Run("create", func(t *testing.T) {
		_, err := s.CreateRule(f.ctx, rule(dcaConfig(t, f.account.ID, strings.ToUpper(merged.ID), f.usdt.ID)))
		require.ErrorIs(t, err, store.ErrInvalidArgument)
		assert.ErrorContains(t, err, merged.ID)
		_, err = s.CreateRule(f.ctx, rule(json.RawMessage(`{"target_asset_id": "`+uuid.NewString()+`"}`)))
		require.ErrorIs(t, err, store.ErrInvalidArgument, "any rule type, any *_asset_id key")
	})

	t.Run("update", func(t *testing.T) {
		live, err := s.CreateRule(f.ctx, rule(dcaConfig(t, f.account.ID, f.btc.ID, f.usdt.ID)))
		require.NoError(t, err)
		_, err = s.UpdateRule(f.ctx, &entity.Rule{
			ID: live.ID, Configuration: dcaConfig(t, f.account.ID, f.btc.ID, merged.ID),
		}, []string{"configuration"})
		require.ErrorIs(t, err, store.ErrInvalidArgument)
		assert.Equal(t, f.usdt.ID, storedConfig(t, live.ID)["quote_asset_id"], "the rule is left as it was")
	})
}

// TestRuleWriteWaitsForAMerge: a rule write that starts while a merge holds
// the rules table checks its assets only after the merge commits, so it sees
// the source gone instead of saving a rule that names it.
func TestRuleWriteWaitsForAMerge(t *testing.T) {
	f := newLedgerFixture(t)
	s := NewAutomationStore(testDB.Pool)
	portfolioID := insertTestPortfolio(t, testDB.Pool, f.user.ID)
	src := createTestAsset(t, NewMarketDataStore(testDB.Pool), "Rule Config Racing")

	// The merge's own locks and its delete of the source, held open.
	merge, err := testDB.Pool.Begin(f.ctx)
	require.NoError(t, err)
	defer func() { _ = merge.Rollback(f.ctx) }()
	_, err = merge.Exec(f.ctx, "LOCK TABLE rules IN SHARE ROW EXCLUSIVE MODE")
	require.NoError(t, err)
	_, err = merge.Exec(f.ctx, "DELETE FROM assets WHERE id = $1", src.ID)
	require.NoError(t, err)

	stale := dcaConfig(t, f.account.ID, src.ID, f.usdt.ID)
	done, result := goResult(func() error {
		_, err := s.CreateRule(context.Background(), &entity.Rule{
			Name: "stale dca", RuleType: "dca", PortfolioID: portfolioID, UserID: f.user.ID,
			Status: entity.RuleStatusActive, Configuration: stale,
		})
		return err
	})
	waitOnLockOrDone(t, done)
	requireStillRunning(t, done, "the rule write did not wait for the merge")

	require.NoError(t, merge.Commit(f.ctx))
	require.ErrorIs(t, result(), store.ErrInvalidArgument)
	var n int
	require.NoError(t, testDB.Pool.QueryRow(f.ctx,
		"SELECT count(*) FROM rules WHERE configuration->>'asset_id' = $1", src.ID).Scan(&n))
	assert.Zero(t, n, "no rule names the deleted asset")
}
