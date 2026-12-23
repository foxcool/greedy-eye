package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/jackc/pgx/v5"
)

var _ marketdata.MarketSnapshotStore = (*MarketDataStore)(nil)

// marketSnapshotPayload is market_ranking_snapshots.payload.
type marketSnapshotPayload struct {
	Members []string            `json:"members"`
	Coins   []marketSnapshotRow `json:"coins"`
}

type marketSnapshotRow struct {
	CoinID    string   `json:"coin_id"`
	Symbol    string   `json:"symbol"`
	Name      string   `json:"name"`
	Rank      int      `json:"rank"`
	Price     float64  `json:"price"`
	MarketCap float64  `json:"market_cap"`
	Volume24h float64  `json:"volume_24h"`
	Change24h *float64 `json:"change_24h,omitempty"`
	Change7d  *float64 `json:"change_7d,omitempty"`
	Change30d *float64 `json:"change_30d,omitempty"`

	ReadAt time.Time `json:"read_at,omitzero"`
}

// GetMarketSnapshot reads the source's snapshot, checked: a reader draws it
// without looking again, so anything off is ErrCorrupt rather than a part of it.
func (s *MarketDataStore) GetMarketSnapshot(ctx context.Context, source string) (*entity.MarketSnapshot, error) {
	var rankedAt, readAt *time.Time
	var raw []byte
	var failure *string
	err := s.pool.QueryRow(ctx, `
		SELECT ranked_at, read_at, payload, failure FROM market_ranking_snapshots WHERE source = $1`, source,
	).Scan(&rankedAt, &readAt, &raw, &failure)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, &entity.NoRankingError{Source: source}
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read market snapshot: %w", err)
	}
	if raw == nil || rankedAt == nil || readAt == nil { // set together by the table's check
		none := &entity.NoRankingError{Source: source}
		if failure != nil {
			none.Failure = entity.RankingFailure(*failure)
		}
		return nil, none
	}
	var payload marketSnapshotPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("%w: market snapshot of %s: %w", store.ErrCorrupt, source, err)
	}
	if len(payload.Members) == 0 || len(payload.Coins) == 0 {
		return nil, fmt.Errorf("%w: market snapshot of %s is empty", store.ErrCorrupt, source)
	}
	out := &entity.MarketSnapshot{
		MarketRanking: entity.MarketRanking{Source: source, ReadAt: *readAt, Coins: make([]entity.RankedCoin, 0, len(payload.Coins))},
		Members:       payload.Members,
		RankedAt:      *rankedAt,
	}
	for _, c := range payload.Coins {
		if c.CoinID == "" || c.Rank < 1 || c.Rank > math.MaxInt32 {
			return nil, fmt.Errorf("%w: market snapshot of %s has coin %q at rank %d", store.ErrCorrupt, source, c.CoinID, c.Rank)
		}
		out.Coins = append(out.Coins, entity.RankedCoin(c))
	}
	return out, nil
}

// SaveMarketSnapshot overwrites the source's one row. The guard keeps a sweep
// that began before the daily job from putting the old membership back.
func (s *MarketDataStore) SaveMarketSnapshot(ctx context.Context, in entity.MarketSnapshot) error {
	if in.Source == "" || len(in.Members) == 0 || len(in.Coins) == 0 || in.ReadAt.IsZero() || in.RankedAt.IsZero() {
		return fmt.Errorf("%w: incomplete market snapshot", store.ErrInvalidArgument)
	}
	payload := marketSnapshotPayload{Members: in.Members, Coins: make([]marketSnapshotRow, 0, len(in.Coins))}
	for _, c := range in.Coins {
		payload.Coins = append(payload.Coins, marketSnapshotRow(c))
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode market snapshot: %w", err)
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO market_ranking_snapshots AS m (source, ranked_at, read_at, payload)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (source) DO UPDATE
			SET ranked_at = EXCLUDED.ranked_at, read_at = EXCLUDED.read_at, payload = EXCLUDED.payload, failure = NULL
			WHERE m.payload IS NULL OR (m.ranked_at <= EXCLUDED.ranked_at AND m.read_at <= EXCLUDED.read_at)`,
		in.Source, in.RankedAt, in.ReadAt, raw)
	if err != nil {
		return fmt.Errorf("failed to save market snapshot: %w", err)
	}
	return nil
}

// ClaimFirstRanking takes the right to ask for a source's first ranking: false
// when there is a snapshot, damaged or not, or someone asked after notAfter. The
// claim is written before the request, so a crash or a restart cannot repeat it.
func (s *MarketDataStore) ClaimFirstRanking(ctx context.Context, source string, at, notAfter time.Time) (bool, error) {
	tag, err := s.pool.Exec(ctx, `
		INSERT INTO market_ranking_snapshots AS m (source, asked_at) VALUES ($1, $2)
		ON CONFLICT (source) DO UPDATE SET asked_at = EXCLUDED.asked_at, failure = NULL
			WHERE m.payload IS NULL AND (m.asked_at IS NULL OR m.asked_at <= $3)`, source, at, notAfter)
	if err != nil {
		return false, fmt.Errorf("failed to claim the first ranking: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// RecordRankingFailure says how the claimed ask failed.
func (s *MarketDataStore) RecordRankingFailure(ctx context.Context, source string, failure entity.RankingFailure) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE market_ranking_snapshots SET failure = $2 WHERE source = $1 AND payload IS NULL`, source, string(failure))
	if err != nil {
		return fmt.Errorf("failed to record the ranking failure: %w", err)
	}
	return nil
}

// ListCoinRows returns the global crypto rows bound to these coin ids.
func (s *MarketDataStore) ListCoinRows(ctx context.Context, source string, coinIDs []string) ([]*entity.Asset, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT a.id, a.symbol
		FROM asset_external_refs r JOIN assets a ON a.id = r.asset_id
		WHERE r.source = $1 AND r.ref = ANY($2) AND r.released_at IS NULL
		  AND lower(trim(a.market)) = $3`, source, nonNil(coinIDs), entity.MarketCrypto)
	if err != nil {
		return nil, fmt.Errorf("failed to list coin rows: %w", err)
	}
	defer rows.Close()
	var out []*entity.Asset
	for rows.Next() {
		var a entity.Asset
		if err := rows.Scan(&a.ID, &a.Symbol); err != nil {
			return nil, fmt.Errorf("failed to scan coin row: %w", err)
		}
		out = append(out, &a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate coin rows: %w", err)
	}
	return out, nil
}
