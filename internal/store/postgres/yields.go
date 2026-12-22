package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"
)

var _ marketdata.YieldStore = (*MarketDataStore)(nil)

// RecordYieldSnapshots implements marketdata.YieldStore.
//
// The first row of a day stands so that days stay evenly spaced. The one
// exception is replaced whole, never filled in: a coin price of noon beside a
// size of midnight would state an amount of coins nobody held.
func (s *MarketDataStore) RecordYieldSnapshots(ctx context.Context, rows []entity.YieldSnapshot) (int, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	batch := &pgx.Batch{}
	for _, r := range rows {
		batch.Queue(`
			INSERT INTO yield_pool_snapshots AS held
				(pool_id, day, kind, chain, protocol, symbol, note, currency, size_usd,
				 rate, base_rate, reward_rate, mean_rate_30d, coin, coin_price_usd, recorded_at)
			VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, ''), NULLIF($8, ''), $9, $10, $11, $12, $13, NULLIF($14, ''), $15, $16)
			ON CONFLICT (pool_id, day) DO UPDATE SET
				kind = EXCLUDED.kind, chain = EXCLUDED.chain, protocol = EXCLUDED.protocol,
				symbol = EXCLUDED.symbol, note = EXCLUDED.note, currency = EXCLUDED.currency,
				size_usd = EXCLUDED.size_usd, rate = EXCLUDED.rate, base_rate = EXCLUDED.base_rate,
				reward_rate = EXCLUDED.reward_rate, mean_rate_30d = EXCLUDED.mean_rate_30d,
				coin = EXCLUDED.coin, coin_price_usd = EXCLUDED.coin_price_usd,
				recorded_at = EXCLUDED.recorded_at
			WHERE held.coin_price_usd IS NULL AND EXCLUDED.coin_price_usd IS NOT NULL`,
			r.ID, r.Day, string(r.Kind), r.Chain, r.Protocol, r.Symbol, r.Note, r.Currency, r.SizeUSD,
			r.Rate, r.BaseRate, r.RewardRate, r.MeanRate30d, r.Coin, r.CoinPriceUSD, r.RecordedAt)
	}

	// One transaction: a day half written would read as pools that disappeared.
	var written int
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		results := tx.SendBatch(ctx, batch)
		for range rows {
			tag, err := results.Exec()
			if err != nil {
				_ = results.Close()
				return err
			}
			written += int(tag.RowsAffected())
		}
		return results.Close()
	})
	if err != nil {
		return 0, fmt.Errorf("failed to record yield snapshots: %w", err)
	}
	return written, nil
}

// LatestYieldSnapshots implements marketdata.YieldStore.
func (s *MarketDataStore) LatestYieldSnapshots(ctx context.Context, days int) ([]entity.YieldSnapshot, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT ON (pool_id)
			pool_id, day, kind, chain, protocol, symbol, COALESCE(note, ''), COALESCE(currency, ''), size_usd,
			rate, base_rate, reward_rate, mean_rate_30d, COALESCE(coin, ''), coin_price_usd, recorded_at
		FROM yield_pool_snapshots
		WHERE day >= (SELECT MAX(day) FROM yield_pool_snapshots) - $1::int
		ORDER BY pool_id, day DESC`, days)
	if err != nil {
		return nil, fmt.Errorf("failed to list yield snapshots: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (entity.YieldSnapshot, error) {
		var r entity.YieldSnapshot
		err := row.Scan(&r.ID, &r.Day, &r.Kind, &r.Chain, &r.Protocol, &r.Symbol, &r.Note, &r.Currency, &r.SizeUSD,
			&r.Rate, &r.BaseRate, &r.RewardRate, &r.MeanRate30d, &r.Coin, &r.CoinPriceUSD, &r.RecordedAt)
		return r, err
	})
	if err != nil {
		return nil, fmt.Errorf("failed to scan yield snapshots: %w", err)
	}
	return out, nil
}

// YieldPoolsAtLeast implements marketdata.YieldStore.
func (s *MarketDataStore) YieldPoolsAtLeast(ctx context.Context, since time.Time, size decimal.Decimal) ([]string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT pool_id FROM yield_pool_snapshots WHERE day >= $1 AND size_usd >= $2`, since, size)
	if err != nil {
		return nil, fmt.Errorf("failed to list large yield pools: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("failed to scan large yield pools: %w", err)
	}
	return ids, nil
}
