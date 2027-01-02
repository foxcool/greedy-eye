package postgres

import (
	"context"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"
	"golang.org/x/crypto/sha3"
)

var _ marketdata.YieldStore = (*MarketDataStore)(nil)

// RecordYieldSnapshots implements marketdata.YieldStore.
//
// The first row of a day stands so that days stay evenly spaced. The one
// exception is replaced whole, never filled in: a coin price of noon beside a
// size of midnight would state an amount of coins nobody held. Nor is it replaced
// by a reading that lacks a value it has.
func (s *MarketDataStore) RecordYieldSnapshots(ctx context.Context, rows []entity.YieldSnapshot) (int, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	batch := &pgx.Batch{}
	for _, r := range rows {
		batch.Queue(`
			INSERT INTO yield_pool_snapshots AS held
				(pool_id, day, kind, chain, protocol, symbol, note, currency, size_usd,
				 rate, base_rate, reward_rate, mean_rate_30d, coin, coin_price_usd, recorded_at, deposits_usd, loans_usd)
			VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, ''), NULLIF($8, ''), $9, $10, $11, $12, $13, NULLIF($14, ''), $15, $16, $17, $18)
			ON CONFLICT (pool_id, day) DO UPDATE SET
				kind = EXCLUDED.kind, chain = EXCLUDED.chain, protocol = EXCLUDED.protocol,
				symbol = EXCLUDED.symbol, note = EXCLUDED.note, currency = EXCLUDED.currency,
				size_usd = EXCLUDED.size_usd, rate = EXCLUDED.rate, base_rate = EXCLUDED.base_rate,
				reward_rate = EXCLUDED.reward_rate, mean_rate_30d = EXCLUDED.mean_rate_30d,
				coin = EXCLUDED.coin, coin_price_usd = EXCLUDED.coin_price_usd,
				recorded_at = EXCLUDED.recorded_at,
				deposits_usd = EXCLUDED.deposits_usd, loans_usd = EXCLUDED.loans_usd
			WHERE ((held.coin_price_usd IS NULL AND EXCLUDED.coin_price_usd IS NOT NULL)
					OR (held.deposits_usd IS NULL AND EXCLUDED.deposits_usd IS NOT NULL))
				AND (held.coin_price_usd IS NULL OR EXCLUDED.coin_price_usd IS NOT NULL)
				AND (held.deposits_usd IS NULL OR EXCLUDED.deposits_usd IS NOT NULL)`,
			r.ID, r.Day, string(r.Kind), r.Chain, r.Protocol, r.Symbol, r.Note, r.Currency, r.SizeUSD,
			r.Rate, r.BaseRate, r.RewardRate, r.MeanRate30d, r.Coin, r.CoinPriceUSD, r.RecordedAt,
			r.DepositsUSD, r.LoansUSD)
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

// assetsByRefsSQL looks a ref up by equality in each of its spellings, which the
// unique index on (source, ref) answers; a lower() on the column would read them all.
// A canonical row judged a scam lends its member no identity, as on the heatmap.
const assetsByRefsSQL = `
	SELECT DISTINCT ON (asked.source, asked.ref) asked.source, asked.ref, a.id, COALESCE(c.id, a.id)
	FROM unnest($1::text[], $2::text[], $3::text[]) AS asked(source, ref, spelling)
	JOIN asset_external_refs r ON r.released_at IS NULL AND r.source = asked.source AND r.ref = asked.spelling
	JOIN assets a ON a.id = r.asset_id AND a.identity_verdict <> ALL($4::text[])
	LEFT JOIN assets c ON c.id = a.underlying_asset_id AND c.identity_verdict <> ALL($4::text[])
	ORDER BY asked.source, asked.ref, r.created_at, r.id`

// AssetsByRefs implements marketdata.YieldStore.
func (s *MarketDataStore) AssetsByRefs(ctx context.Context, refs []entity.AssetRef, excludeVerdicts []string) ([]entity.BoundAsset, error) {
	var sources, ids, spellings []string
	for _, r := range refs {
		for _, spelling := range refSpellings(r.Ref) {
			sources, ids, spellings = append(sources, r.Source), append(ids, r.Ref), append(spellings, spelling)
		}
	}
	rows, err := s.pool.Query(ctx, assetsByRefsSQL, sources, ids, spellings, excludeVerdicts)
	if err != nil {
		return nil, fmt.Errorf("failed to find assets by refs: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (entity.BoundAsset, error) {
		var b entity.BoundAsset
		err := row.Scan(&b.Ref.Source, &b.Ref.Ref, &b.AssetID, &b.CanonicalID)
		return b, err
	})
	if err != nil {
		return nil, fmt.Errorf("failed to scan assets by refs: %w", err)
	}
	return out, nil
}

var evmAddress = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)

// refSpellings are the forms a ref can be stored in. An EVM address is written as it
// came, in lower case, or in the mixed case of EIP-55, whose capitals are a checksum.
// In any other ref the case is part of the identity.
func refSpellings(ref string) []string {
	if !evmAddress.MatchString(ref) {
		return []string{ref}
	}
	lower := strings.ToLower(ref)
	hash := sha3.NewLegacyKeccak256()
	hash.Write([]byte(lower[2:]))
	digest := hex.EncodeToString(hash.Sum(nil))
	mixed := []byte(lower)
	for i := 2; i < len(mixed); i++ {
		if digest[i-2] >= '8' && mixed[i] >= 'a' {
			mixed[i] -= 'a' - 'A'
		}
	}
	out := []string{ref}
	for _, spelling := range []string{lower, string(mixed)} {
		if !slices.Contains(out, spelling) {
			out = append(out, spelling)
		}
	}
	return out
}

// LatestYieldSnapshots implements marketdata.YieldStore.
func (s *MarketDataStore) LatestYieldSnapshots(ctx context.Context, days int) ([]entity.YieldSnapshot, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT ON (pool_id) `+snapshotColumns+`
		FROM yield_pool_snapshots
		WHERE day >= (SELECT MAX(day) FROM yield_pool_snapshots) - $1::int
		ORDER BY pool_id, day DESC`, days)
	if err != nil {
		return nil, fmt.Errorf("failed to list yield snapshots: %w", err)
	}
	return collectSnapshots(rows)
}

// YieldHistory implements marketdata.YieldAlertStore.
func (s *MarketDataStore) YieldHistory(ctx context.Context, days int) ([]entity.YieldSnapshot, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+snapshotColumns+`
		FROM yield_pool_snapshots
		WHERE day >= (SELECT MAX(day) FROM yield_pool_snapshots) - $1::int`, days)
	if err != nil {
		return nil, fmt.Errorf("failed to read yield history: %w", err)
	}
	return collectSnapshots(rows)
}

// PoolsWithoutRateHistory implements marketdata.YieldStore.
func (s *MarketDataStore) PoolsWithoutRateHistory(ctx context.Context, triedBefore time.Time, maxAttempts int) ([]string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT p.pool_id
		FROM yield_pool_snapshots p
		LEFT JOIN yield_history_reads r ON r.pool_id = p.pool_id
		WHERE p.day = (SELECT MAX(day) FROM yield_pool_snapshots)
			AND p.rate IS DISTINCT FROM 0
			AND (r.pool_id IS NULL OR (r.read_at IS NULL AND r.tried_at <= $1 AND r.attempts < $2))
		ORDER BY r.tried_at NULLS FIRST, p.size_usd DESC, p.pool_id`, triedBefore, maxAttempts)
	if err != nil {
		return nil, fmt.Errorf("failed to list yield pools without history: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("failed to scan yield pools without history: %w", err)
	}
	return ids, nil
}

// RateHistoryFailed implements marketdata.YieldStore.
func (s *MarketDataStore) RateHistoryFailed(ctx context.Context, poolID string, at time.Time) error {
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO yield_history_reads AS r (pool_id, attempts, tried_at) VALUES ($1, 1, $2)
		ON CONFLICT (pool_id) DO UPDATE SET attempts = r.attempts + 1, tried_at = EXCLUDED.tried_at`,
		poolID, at); err != nil {
		return fmt.Errorf("failed to note a failed read of yield history: %w", err)
	}
	return nil
}

// SaveRateHistory implements marketdata.YieldStore. The rates and the mark that the
// pool was read are one transaction: a mark alone would lose the history for good.
func (s *MarketDataStore) SaveRateHistory(ctx context.Context, poolID, source string, readAt time.Time, rates []entity.DailyRate) error {
	days, values := make([]time.Time, len(rates)), make([]decimal.Decimal, len(rates))
	for i, r := range rates {
		days[i], values[i] = r.Day, r.BaseRate
	}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO yield_rate_history (pool_id, day, base_rate, source, read_at)
			SELECT $1, d.day, d.rate, $4, $5 FROM unnest($2::date[], $3::numeric[]) AS d(day, rate)
			ON CONFLICT (pool_id, day) DO NOTHING`, poolID, days, values, source, readAt); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO yield_history_reads AS r (pool_id, attempts, tried_at, read_at) VALUES ($1, 1, $2, $2)
			ON CONFLICT (pool_id) DO UPDATE SET
				attempts = r.attempts + 1, tried_at = EXCLUDED.tried_at, read_at = EXCLUDED.read_at`, poolID, readAt)
		return err
	})
	if err != nil {
		return fmt.Errorf("failed to save yield rate history: %w", err)
	}
	return nil
}

// RateHistory implements marketdata.YieldAlertStore.
func (s *MarketDataStore) RateHistory(ctx context.Context, since time.Time) (map[string][]entity.DailyRate, error) {
	rows, err := s.pool.Query(ctx, `SELECT pool_id, day, base_rate FROM yield_rate_history WHERE day >= $1`, since) //nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
	if err != nil {
		return nil, fmt.Errorf("failed to read yield rate history: %w", err)
	}
	out := map[string][]entity.DailyRate{}
	var id string
	var r entity.DailyRate
	if _, err := pgx.ForEachRow(rows, []any{&id, &r.Day, &r.BaseRate}, func() error {
		out[id] = append(out[id], r)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("failed to scan yield rate history: %w", err)
	}
	return out, nil
}

const snapshotColumns = `pool_id, day, kind, chain, protocol, symbol, COALESCE(note, ''), COALESCE(currency, ''), size_usd,
	rate, base_rate, reward_rate, mean_rate_30d, COALESCE(coin, ''), coin_price_usd, recorded_at,
	deposits_usd, loans_usd`

func collectSnapshots(rows pgx.Rows) ([]entity.YieldSnapshot, error) {
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (entity.YieldSnapshot, error) {
		var r entity.YieldSnapshot
		err := row.Scan(&r.ID, &r.Day, &r.Kind, &r.Chain, &r.Protocol, &r.Symbol, &r.Note, &r.Currency, &r.SizeUSD,
			&r.Rate, &r.BaseRate, &r.RewardRate, &r.MeanRate30d, &r.Coin, &r.CoinPriceUSD, &r.RecordedAt,
			&r.DepositsUSD, &r.LoansUSD)
		// A stablecoin pool's coin is recorded only when it is the one; a staking
		// pool's may be the first of several.
		r.OnlyCoin = r.Kind == entity.YieldKindStablecoin && r.Coin != ""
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

// ListYieldAlerts implements marketdata.YieldAlertStore. The pool is described by
// its record of the day the alert started on, which is never deleted.
func (s *MarketDataStore) ListYieldAlerts(ctx context.Context, opts marketdata.ListYieldAlertsOpts) ([]entity.YieldAlert, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT a.id, a.pool_id, a.kind, a.started_on, a.last_checked_on, a.ended_on, a.raised_at,
			a.base_rate, a.mean_rate, a.mean_from_publisher, a.change_1d, a.change_7d, 
			COALESCE(a.measure, CASE WHEN a.kind <> 'outflow' THEN '' WHEN a.in_coins THEN 'coins' ELSE 'size' END),
			COALESCE(a.end_reason, ''),
			p.kind, p.chain, p.protocol, p.symbol, COALESCE(p.note, '')
		FROM yield_alerts a
		JOIN yield_pool_snapshots p ON p.pool_id = a.pool_id AND p.day = a.started_on
		WHERE ($1 OR a.ended_on IS NULL) AND ($2::timestamptz IS NULL OR a.raised_at >= $2)
		ORDER BY a.raised_at DESC, a.pool_id, a.kind`,
		opts.IncludeEnded, nullableTime(opts.Since))
	if err != nil {
		return nil, fmt.Errorf("failed to list yield alerts: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (entity.YieldAlert, error) {
		var a entity.YieldAlert
		err := row.Scan(&a.ID, &a.PoolID, &a.Kind, &a.StartedOn, &a.LastCheckedOn, &a.EndedOn, &a.RaisedAt,
			&a.BaseRate, &a.MeanRate, &a.MeanFromPublisher, &a.Change1d, &a.Change7d, &a.Measure, &a.EndedBecause,
			&a.Pool.Kind, &a.Pool.Chain, &a.Pool.Protocol, &a.Pool.Symbol, &a.Pool.Note)
		return a, err
	})
	if err != nil {
		return nil, fmt.Errorf("failed to scan yield alerts: %w", err)
	}
	return out, nil
}

// ApplyYieldAlerts implements marketdata.YieldAlertStore. Endings go first, so
// that an event ended and begun anew on one day does not meet its own open row.
func (s *MarketDataStore) ApplyYieldAlerts(ctx context.Context, c marketdata.YieldAlertChanges) (int, error) {
	var added int
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		for id, reason := range c.Ended {
			// Only an event back to ordinary was measured on the day it ended.
			if _, err := tx.Exec(ctx, `
				UPDATE yield_alerts SET ended_on = $1, end_reason = $3,
					last_checked_on = CASE WHEN $3 = 'ordinary' THEN $1 ELSE last_checked_on END
				WHERE ended_on IS NULL AND id = $2`, c.Day, id, string(reason)); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `
			UPDATE yield_alerts SET last_checked_on = $1 WHERE ended_on IS NULL AND id = ANY($2::uuid[])`,
			c.Day, c.Checked); err != nil {
			return err
		}
		for _, a := range c.Raised {
			id, err := uuid.NewV7()
			if err != nil {
				return fmt.Errorf("generate id: %w", err)
			}
			tag, err := tx.Exec(ctx, `
				INSERT INTO yield_alerts (id, pool_id, kind, started_on, last_checked_on, raised_at,
					base_rate, mean_rate, mean_from_publisher, change_1d, change_7d, measure, in_coins)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, NULLIF($12, ''), $13)
				ON CONFLICT DO NOTHING`,
				id, a.PoolID, string(a.Kind), a.StartedOn, a.LastCheckedOn, a.RaisedAt,
				a.BaseRate, a.MeanRate, a.MeanFromPublisher, a.Change1d, a.Change7d, string(a.Measure), a.Measure == entity.OutflowInCoins)
			if err != nil {
				return err
			}
			added += int(tag.RowsAffected())
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("failed to store yield alerts: %w", err)
	}
	return added, nil
}
