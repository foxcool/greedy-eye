package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/shopspring/decimal"
)

var (
	_ marketdata.PayoutStore = (*MarketDataStore)(nil)
	_ portfolio.PayoutStore  = (*PortfolioStore)(nil)
)

// shortcut: the portfolio store reads tables of market data here, and the market
// data store reads holdings; it holds while both use one database role. With a role
// per domain, serve the schedules by a market data RPC closed to users: open, it
// would tell what others hold.

// paperRefSQL is the one ref of asset a that its schedule is read and shown by, in
// the namespace $1. A paper traded on two boards may be bound to both, and both
// have the same payouts. One the source does not know, as after a change of FIGI,
// gives way to another.
const paperRefSQL = `
	SELECT r.ref FROM asset_external_refs r
	WHERE r.asset_id = a.id AND r.source = $1 AND r.released_at IS NULL
	ORDER BY EXISTS (SELECT 1 FROM payout_schedules u WHERE u.source = r.source AND u.ref = r.ref AND u.problem = 'unknown_paper'),
		r.created_at, r.id LIMIT 1`

// PapersDueForPayouts implements marketdata.PayoutStore.
func (s *MarketDataStore) PapersDueForPayouts(ctx context.Context, source string, before time.Time, excludeVerdicts []string) ([]entity.PaperRef, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT held.ref, bool_or(held.bond)
		FROM (
			SELECT a.type = 'bond' AS bond, (`+paperRefSQL+`) AS ref
			FROM assets a
			WHERE a.type IN ('stock', 'fund', 'bond') AND a.identity_verdict <> ALL($3::text[])
				AND EXISTS (SELECT 1 FROM holdings h WHERE h.asset_id = a.id AND h.amount > 0 AND NOT h.excluded)
		) held
		LEFT JOIN payout_schedules p ON p.source = $1 AND p.ref = held.ref
		WHERE held.ref IS NOT NULL AND (p.ref IS NULL
			OR (p.read_at IS NULL OR p.read_at < $2) AND (p.problem IS DISTINCT FROM $4 OR p.attempted_at < $2))
		GROUP BY held.ref
		ORDER BY min(p.attempted_at) NULLS FIRST, held.ref`, source, before, excludeVerdicts, string(entity.PayoutUnknownPaper))
	if err != nil {
		return nil, fmt.Errorf("failed to list papers due for payouts: %w", err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[entity.PaperRef])
	if err != nil {
		return nil, fmt.Errorf("failed to scan papers due for payouts: %w", err)
	}
	return out, nil
}

// SavePayouts implements marketdata.PayoutStore.
func (s *MarketDataStore) SavePayouts(ctx context.Context, source, ref string, readAt time.Time, payouts []entity.Payout) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO payout_schedules (source, ref, read_at, attempted_at) VALUES ($1, $2, $3, $3)
			ON CONFLICT (source, ref) DO UPDATE SET read_at = $3, attempted_at = $3, problem = NULL`, source, ref, readAt); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "DELETE FROM payout_events WHERE source = $1 AND ref = $2", source, ref); err != nil {
			return err
		}
		batch := &pgx.Batch{}
		for _, p := range payouts {
			batch.Queue(`
				INSERT INTO payout_events (source, ref, kind, due_on, record_on, last_buy_on, declared_on, amount, currency, source_type, cancelled)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NULLIF($9, ''), NULLIF($10, ''), $11)`,
				source, ref, string(p.Kind), dateOrNull(p.DueOn), dateOrNull(p.RecordOn), dateOrNull(p.LastBuyOn), dateOrNull(p.DeclaredOn),
				p.Amount, p.Currency, p.SourceType, p.Cancelled)
		}
		return tx.SendBatch(ctx, batch).Close()
	})
	if err != nil {
		return fmt.Errorf("failed to save payouts: %w", err)
	}
	return nil
}

// PayoutsFailed implements marketdata.PayoutStore.
func (s *MarketDataStore) PayoutsFailed(ctx context.Context, source string, refs []string, at time.Time, problem entity.PayoutProblem) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO payout_schedules (source, ref, attempted_at, problem) SELECT $1, ref, $3, $4 FROM unnest($2::text[]) AS ref
		ON CONFLICT (source, ref) DO UPDATE SET attempted_at = $3, problem = $4`, source, refs, at, string(problem))
	if err != nil {
		return fmt.Errorf("failed to note a failed read of payouts: %w", err)
	}
	return nil
}

// PayoutSchedules implements portfolio.PayoutStore.
func (s *PortfolioStore) PayoutSchedules(ctx context.Context, source string, assetIDs []string) (map[string]*entity.PayoutSchedule, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT bound.id, p.read_at, COALESCE(p.problem, ''),
			e.kind, e.due_on, e.record_on, e.last_buy_on, e.declared_on, e.amount, COALESCE(e.currency, ''),
			COALESCE(e.source_type, ''), COALESCE(e.cancelled, false)
		FROM (SELECT a.id, (`+paperRefSQL+`) AS ref FROM assets a WHERE a.id = ANY($2::uuid[])) bound
		LEFT JOIN payout_schedules p ON p.source = $1 AND p.ref = bound.ref
		LEFT JOIN payout_events e ON e.source = p.source AND e.ref = p.ref
		WHERE bound.ref IS NOT NULL
		ORDER BY bound.id, e.id`, source, assetIDs)
	if err != nil {
		return nil, fmt.Errorf("failed to read payout schedules: %w", err)
	}
	defer rows.Close()
	out := map[string]*entity.PayoutSchedule{}
	for rows.Next() {
		var (
			id, problem, currency, sourceType string
			cancelled                         bool
			readAt                            *time.Time
			kind                              *string
			due, record, lastBuy, declared    pgtype.Date
			amount                            *decimal.Decimal
		)
		if err := rows.Scan(&id, &readAt, &problem, &kind, &due, &record, &lastBuy, &declared, &amount, &currency, &sourceType, &cancelled); err != nil {
			return nil, fmt.Errorf("failed to scan payout schedule: %w", err)
		}
		schedule := out[id]
		if schedule == nil {
			schedule = &entity.PayoutSchedule{Problem: entity.PayoutProblem(problem)}
			if readAt != nil {
				schedule.ReadAt = *readAt
			}
			out[id] = schedule
		}
		if kind != nil {
			schedule.Payouts = append(schedule.Payouts, entity.Payout{
				Kind: entity.PayoutKind(*kind), DueOn: due.Time, RecordOn: record.Time, LastBuyOn: lastBuy.Time, DeclaredOn: declared.Time,
				Amount: amount, Currency: currency, SourceType: sourceType, Cancelled: cancelled,
			})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate payout schedules: %w", err)
	}
	return out, nil
}

func dateOrNull(t time.Time) pgtype.Date {
	return pgtype.Date{Time: t, Valid: !t.IsZero()}
}
