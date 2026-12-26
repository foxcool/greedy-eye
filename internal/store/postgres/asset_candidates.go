package postgres

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/foxcool/greedy-eye/internal/store"
)

// ListAssetCandidates proposes pairs of same-symbol catalogue rows that look
// like the same real thing, for a human to merge (MergeAssets) or link
// (LinkAsset). It decides nothing.
//
// A pair qualifies when it shares its normalised symbol, at least one of the
// two rows is held by a non-zero holding, neither row carries a refused verdict
// (scam, impersonation), and the two are not already linked: neither points at
// the other, and they do not both point at the same canonical asset. A pair
// already in one group is not a question worth asking.
//
// Page order is (symbol, a.id, b.id), a total order over a pair key, so the
// cursor the response carries is stable across calls. The signals are on the
// pair: each row's CoinGecko coin id, its type and market, and whether one
// account holds both.
func (s *MarketDataStore) ListAssetCandidates(ctx context.Context, opts marketdata.ListAssetCandidatesOpts) ([]*marketdata.AssetCandidatePair, string, error) {
	limit := pageLimit(opts.PageSize)

	refused := opts.RefusedVerdicts
	if refused == nil {
		refused = []string{}
	}

	args := []any{refused, entity.SourceCoinGecko}
	cursorClause := ""
	if opts.PageToken != "" {
		cur, err := decodeCandidateCursor(opts.PageToken)
		if err != nil {
			return nil, "", err
		}
		args = append(args, cur.Symbol, cur.A, cur.B)
		cursorClause = "AND (a.symbol, a.id, b.id) > ($3, $4, $5)"
	}

	// The two sides are joined on symbol (stored normalised, so equality is the
	// comparison) with b.id > a.id, which enumerates every unordered pair once.
	// A pair already linked is dropped from both ends: a points at b, b points
	// at a, or both point at the same canonical asset — in every case the
	// question has been answered. A live CoinGecko id is taken per side; the
	// partial unique index keeps it to one. The holding check is the point of
	// the list: a duplicate nobody holds is litter, not a position to fix.
	//
	// The overlap signal uses the key refuseHoldingOverlap (asset_merge.go)
	// refuses a merge on — same account, chain and liquidity (any liquidity on a
	// manual account), whatever the amounts — so it predicts that refusal instead of approximating it: a
	// zero row still collides, and the same account on two chains does not.
	query := fmt.Sprintf(`
		SELECT %s, ar.ref, %s, br.ref,
			EXISTS (
				SELECT 1 FROM holdings ha
				JOIN accounts acc ON acc.id = ha.account_id
				JOIN holdings hb ON hb.account_id = ha.account_id
				  AND hb.chain = ha.chain AND (hb.liquidity = ha.liquidity OR acc.type = 'manual')
				WHERE ha.asset_id = a.id AND hb.asset_id = b.id
			)
		FROM assets a
		JOIN assets b ON b.symbol = a.symbol AND b.id > a.id
		LEFT JOIN asset_external_refs ar
		  ON ar.asset_id = a.id AND ar.source = $2 AND ar.released_at IS NULL
		LEFT JOIN asset_external_refs br
		  ON br.asset_id = b.id AND br.source = $2 AND br.released_at IS NULL
		WHERE a.identity_verdict <> ALL($1::text[])
		  AND b.identity_verdict <> ALL($1::text[])
		  AND (a.underlying_asset_id IS NULL OR a.underlying_asset_id <> b.id)
		  AND (b.underlying_asset_id IS NULL OR b.underlying_asset_id <> a.id)
		  AND (a.underlying_asset_id IS NULL OR b.underlying_asset_id IS NULL
		       OR a.underlying_asset_id <> b.underlying_asset_id)
		  AND EXISTS (SELECT 1 FROM holdings h
		              WHERE h.asset_id IN (a.id, b.id) AND h.amount <> 0)
		  %s
		ORDER BY a.symbol, a.id, b.id
		LIMIT $%d`,
		assetColumnsAs("a"), assetColumnsAs("b"), cursorClause, len(args)+1)
	args = append(args, limit+1)

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, "", fmt.Errorf("failed to list asset candidates: %w", err)
	}
	defer rows.Close()

	pairs := make([]*marketdata.AssetCandidatePair, 0, limit)
	for rows.Next() {
		a, b := &entity.Asset{}, &entity.Asset{}
		var aRef, bRef *string
		var overlap bool

		// Both sides' columns are read in one Scan, so each side's destinations
		// are built together and mapped onto the asset afterwards.
		aTargets, aFinish := assetScanTargets(a)
		bTargets, bFinish := assetScanTargets(b)
		dest := make([]any, 0, len(aTargets)+len(bTargets)+3)
		dest = append(dest, aTargets...)
		dest = append(dest, &aRef)
		dest = append(dest, bTargets...)
		dest = append(dest, &bRef, &overlap)
		if err := rows.Scan(dest...); err != nil {
			return nil, "", fmt.Errorf("failed to scan asset candidate: %w", err)
		}
		if err := aFinish(); err != nil {
			return nil, "", err
		}
		if err := bFinish(); err != nil {
			return nil, "", err
		}

		pairs = append(pairs, &marketdata.AssetCandidatePair{
			A:               &marketdata.AssetCandidate{Asset: a, CoinGeckoID: derefString(aRef)},
			B:               &marketdata.AssetCandidate{Asset: b, CoinGeckoID: derefString(bRef)},
			HoldingsOverlap: overlap,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("failed to iterate asset candidates: %w", err)
	}

	var nextPageToken string
	if len(pairs) > limit {
		last := pairs[limit-1]
		pairs = pairs[:limit]
		nextPageToken = encodeCandidateCursor(candidateCursor{
			Symbol: last.A.Asset.Symbol,
			A:      last.A.Asset.ID,
			B:      last.B.Asset.ID,
		})
	}
	return pairs, nextPageToken, nil
}

// candidateCursor is the pair a page ended on: its symbol and both row ids, the
// triple the page orders by. It is carried as an opaque base64 token.
type candidateCursor struct {
	Symbol string `json:"s"`
	A      string `json:"a"`
	B      string `json:"b"`
}

func encodeCandidateCursor(c candidateCursor) string {
	raw, _ := json.Marshal(c) // a struct of strings cannot fail to marshal
	return base64.StdEncoding.EncodeToString(raw)
}

// decodeCandidateCursor reads the position a page ended on. A malformed token
// is ErrInvalidArgument; a well-formed one is accepted whatever issued it — a
// position, not a credential — so a made-up position only moves the caller's own
// page.
func decodeCandidateCursor(token string) (candidateCursor, error) {
	raw, err := base64.StdEncoding.DecodeString(token)
	if err != nil {
		return candidateCursor{}, fmt.Errorf("%w: page_token is not a cursor", store.ErrInvalidArgument)
	}
	var c candidateCursor
	if err := json.Unmarshal(raw, &c); err != nil || c.Symbol == "" || !isValidUUID(c.A) || !isValidUUID(c.B) {
		return candidateCursor{}, fmt.Errorf("%w: page_token is not a cursor", store.ErrInvalidArgument)
	}
	return c, nil
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
