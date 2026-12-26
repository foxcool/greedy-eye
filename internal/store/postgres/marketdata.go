package postgres

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"
)

const defaultPageSize = 20

// maxPageSize bounds a list page: page_size comes from the client and sizes the
// result slice. 1000 is the largest page an internal caller asks for.
const maxPageSize = 1000

// pageLimit turns a requested page size into the one a list query runs with.
func pageLimit(requested int) int {
	if requested <= 0 {
		return defaultPageSize
	}
	return min(requested, maxPageSize)
}

// idPageToken is the position after the row a page ended on, for a list
// ordered by id.
func idPageToken(id string) string {
	return base64.StdEncoding.EncodeToString([]byte(id))
}

// parseIDPageToken reads the id a page ended on, in the form the database
// reads. Anything else is ErrInvalidArgument: ignored, it would answer the
// first page again and a client walking pages would never end.
func parseIDPageToken(token string) (string, error) {
	decoded, err := base64.StdEncoding.DecodeString(token)
	if err != nil {
		return "", fmt.Errorf("%w: invalid page token", store.ErrInvalidArgument)
	}
	id, err := uuid.Parse(string(decoded))
	if err != nil {
		return "", fmt.Errorf("%w: invalid page token", store.ErrInvalidArgument)
	}
	return id.String(), nil
}

// MarketDataStore implements marketdata.Store using PostgreSQL.
type MarketDataStore struct {
	pool *pgxpool.Pool
	log  *slog.Logger
}

// Compile-time interface implementation check.
var _ marketdata.Store = (*MarketDataStore)(nil)

func NewMarketDataStore(pool *pgxpool.Pool) *MarketDataStore {
	return &MarketDataStore{pool: pool, log: slog.Default()}
}

// assetColumnNames is the canonical column list, one name each, in scan order.
var assetColumnNames = []string{
	"id", "symbol", "name", "type", "market", "quote", "tags",
	"created_at", "updated_at", "identity_verdict", "identity_score",
	"identity_signals", "verdict_source", "verdict_set_at", "underlying_asset_id",
}

// assetColumns is the canonical column list scanned by scanAsset.
var assetColumns = strings.Join(assetColumnNames, ", ")

// prefixedAssetColumns is assetColumns for queries that join assets as "a".
var prefixedAssetColumns = assetColumnsAs("a")

// assetColumnsAs qualifies every asset column with an alias, for a query that
// joins assets more than once (the candidate-pair read).
func assetColumnsAs(alias string) string {
	return alias + "." + strings.Join(assetColumnNames, ", "+alias+".")
}

type rowScanner interface {
	Scan(dest ...any) error
}

// scanAsset scans one assetColumns row. Callers map pgx.ErrNoRows themselves.
func scanAsset(row rowScanner) (*entity.Asset, error) {
	asset := &entity.Asset{}
	targets, finish := assetScanTargets(asset)
	if err := row.Scan(targets...); err != nil {
		return nil, err
	}
	if err := finish(); err != nil {
		return nil, err
	}
	return asset, nil
}

// assetScanTargets returns the Scan destinations for one assetColumns row,
// paired with a finish that maps them onto the asset. A query that returns two
// assets in one row (the candidate-pair read) needs both sides' destinations in
// one Scan call, which is why the mapping is a separate step: pgx scans a row
// once.
func assetScanTargets(asset *entity.Asset) (targets []any, finish func() error) {
	var typeStr string
	var quote, verdictSource, underlying *string
	var tagsJSON, signalsJSON []byte

	targets = []any{
		&asset.ID,
		&asset.Symbol,
		&asset.Name,
		&typeStr,
		&asset.Market,
		&quote,
		&tagsJSON,
		&asset.CreatedAt,
		&asset.UpdatedAt,
		&asset.IdentityVerdict,
		&asset.IdentityScore,
		&signalsJSON,
		&verdictSource,
		&asset.VerdictSetAt,
		&underlying,
	}
	finish = func() error {
		asset.Type = stringToAssetType(typeStr)
		if quote != nil {
			asset.Quote = *quote
		}
		if verdictSource != nil {
			asset.VerdictSource = *verdictSource
		}
		if underlying != nil {
			asset.UnderlyingAssetID = *underlying
		}
		if err := json.Unmarshal(tagsJSON, &asset.Tags); err != nil {
			return fmt.Errorf("failed to unmarshal tags: %w", err)
		}
		if len(signalsJSON) > 0 {
			if err := json.Unmarshal(signalsJSON, &asset.IdentitySignals); err != nil {
				return fmt.Errorf("failed to unmarshal identity signals: %w", err)
			}
		}
		return nil
	}
	return targets, finish
}

// nullIfEmpty maps "" to SQL NULL so unique constraints ignore absent values.
func nullIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// provenanceValue writes an unstated provenance as NULL rather than as an empty
// string. "The source said nothing" and "the source said empty" would be the same
// row otherwise, and the first is the honest reading of every row written before
// the column existed.
func provenanceValue(p entity.PriceProvenance) *string {
	if p == entity.PriceProvenanceUnknown {
		return nil
	}
	s := string(p)
	return &s
}

// readProvenance maps a NULL provenance back to the unknown value. Reading NULL
// as "traded" would be the system inventing a claim the source never made.
func readProvenance(s *string) entity.PriceProvenance {
	if s == nil {
		return entity.PriceProvenanceUnknown
	}
	return entity.PriceProvenance(*s)
}

// CreateAsset creates a new asset in the database.
func (s *MarketDataStore) CreateAsset(ctx context.Context, asset *entity.Asset) (*entity.Asset, error) {
	if asset == nil {
		return nil, fmt.Errorf("%w: asset is required", store.ErrInvalidArgument)
	}
	if asset.Name == "" {
		return nil, fmt.Errorf("%w: asset name is required", store.ErrInvalidArgument)
	}
	if asset.Type == entity.AssetTypeUnspecified {
		return nil, fmt.Errorf("%w: asset type is required", store.ErrInvalidArgument)
	}

	asset.Symbol = entity.NormalizeSymbol(asset.Symbol)
	asset.Market = entity.NormalizeMarket(asset.Market)
	if asset.Market == "" {
		asset.Market = entity.DefaultMarket(asset.Type)
	}
	if asset.Market == "" {
		return nil, fmt.Errorf("%w: asset market is required for type %s", store.ErrInvalidArgument, assetTypeToString(asset.Type))
	}

	id, err := uuid.NewV7()
	if err != nil {
		return nil, fmt.Errorf("failed to generate ID: %w", err)
	}
	asset.ID = id.String()

	tagsJSON, err := json.Marshal(asset.Tags)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal tags: %w", err)
	}

	query := `
		INSERT INTO assets (id, symbol, name, type, market, quote, tags, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NOW(), NOW())
		RETURNING created_at, updated_at`

	err = s.pool.QueryRow(ctx, query,
		asset.ID,
		asset.Symbol,
		asset.Name,
		assetTypeToString(asset.Type),
		asset.Market,
		nullIfEmpty(asset.Quote),
		tagsJSON,
	).Scan(&asset.CreatedAt, &asset.UpdatedAt)
	if err != nil {
		if cerr := constraintErrorf(err, "%v", err); cerr != nil {
			return nil, cerr
		}
		return nil, fmt.Errorf("failed to create asset: %w", err)
	}

	return asset, nil
}

// GetAsset retrieves an asset by ID.
func (s *MarketDataStore) GetAsset(ctx context.Context, id string) (*entity.Asset, error) {
	if id == "" {
		return nil, fmt.Errorf("%w: asset ID is required", store.ErrInvalidArgument)
	}
	if !isValidUUID(id) {
		return nil, fmt.Errorf("%w: invalid asset ID format", store.ErrInvalidArgument)
	}

	query := `
		SELECT ` + assetColumns + `
		FROM assets
		WHERE id = $1`

	asset, err := scanAsset(s.pool.QueryRow(ctx, query, id))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%w: asset with ID %s", store.ErrNotFound, id)
		}
		return nil, fmt.Errorf("failed to get asset: %w", err)
	}

	return asset, nil
}

// GetOrCreateAssetBySymbol returns the asset a caller means by a bare ticker of
// a known kind, creating it when it does not exist yet. nameIfNew is used only
// when creating. Safe under concurrent inserts: if a concurrent write wins the
// race, the existing row is returned.
//
// The exact identity (symbol, market, type) is asked first, with the market
// implied by the type exactly as CreateAsset implies it. On a miss the ticker is
// looked up in crypto and forex under any type before a row is minted: type is
// a classification, and a provider that reclassifies its base (Binance's USDT,
// forex to cryptocurrency, 2026-06-04) must land on the row every stored price
// points at instead of minting a twin (ADR-006).
func (s *MarketDataStore) GetOrCreateAssetBySymbol(ctx context.Context, symbol, nameIfNew string, typ entity.AssetType) (*entity.Asset, error) {
	market := entity.DefaultMarket(typ)
	if market == "" {
		return nil, fmt.Errorf("%w: asset type %v has no default market to resolve %s in", store.ErrInvalidArgument, typ, symbol)
	}

	a, err := s.FindAssetByIdentity(ctx, symbol, market, typ)
	if err == nil {
		return a, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	others, err := s.FindAssetsInNamespace(ctx, symbol, entity.SymbolNamespace(market, typ))
	if err != nil {
		return nil, err
	}
	if len(others) > 0 {
		warnClassMismatch(s.log, symbol, market, typ, others)
		return others[0], nil
	}
	created, err := s.CreateAsset(ctx, &entity.Asset{
		Symbol: symbol,
		Name:   nameIfNew,
		Type:   typ,
		Tags:   []string{},
	})
	if err != nil {
		// Concurrent insert: another process created it first — read back.
		if errors.Is(err, store.ErrConstraint) {
			return s.FindAssetByIdentity(ctx, symbol, market, typ)
		}
		return nil, err
	}
	return created, nil
}

// warnClassMismatch names a resolution that took an existing row declared
// differently from the request: the row's type stays, and correcting it is
// UpdateAsset. The service layer logs the same event for FindOrCreateAsset.
func warnClassMismatch(log *slog.Logger, symbol, market string, typ entity.AssetType, candidates []*entity.Asset) {
	ids := make([]string, len(candidates))
	for i, c := range candidates {
		ids[i] = c.ID + " (" + c.Market + ", " + assetTypeToString(c.Type) + ")"
	}
	log.Warn("asset resolved to an existing row of another type or market; the row keeps its own",
		"symbol", entity.NormalizeSymbol(symbol),
		"requested_market", market, "requested_type", assetTypeToString(typ),
		"asset_id", candidates[0].ID, "asset_market", candidates[0].Market,
		"asset_type", assetTypeToString(candidates[0].Type),
		"candidates", ids)
}

// GetAssetBySymbol returns an asset by its symbol. The symbol is normalized
// (trim + uppercase) so lookups are case-insensitive. Identity is composite
// (symbol, market, type): a symbol-only lookup succeeds only while the symbol
// is unambiguous; with matches on several markets it fails explicitly rather
// than silently picking one.
//
// Assets isolated on their own contract market do not take part in that
// ambiguity. A contract is minted by whoever pays the gas, so letting one
// contend for a ticker hands anybody a switch for every lookup that resolves by
// symbol — and the quote currency is resolved on every valuation. Dev
// 2026-08-04 is the proof: syncing a whale wallet pulled in "US Dollar
// Shitcoin" (base) and a counterfeit "Tether" (bsc), both calling themselves
// USD, and the portfolio total went to an error — $0 on screen — for the whole
// instance. The isolation that keeps such a token out of the sum
// (marketForContract) has to keep it out of the name resolution too.
//
// The contract market is not ignored, only outranked: a symbol that ONLY an
// isolated contract carries still resolves, and two of them still collide.
func (s *MarketDataStore) GetAssetBySymbol(ctx context.Context, symbol string) (*entity.Asset, error) {
	return s.findAssetBySymbol(ctx, symbol, entity.AssetTypeUnspecified)
}

// findAssetBySymbol is GetAssetBySymbol with an optional type filter;
// entity.AssetTypeUnspecified means "any kind", which is the symbol-only
// question GetAssetBySymbol asks. The tiering is shared rather than copied:
// which rows may contend for a ticker is one rule, and a second copy of it is
// how the contract market would start shadowing a ticker again in one caller
// and not the other.
func (s *MarketDataStore) findAssetBySymbol(ctx context.Context, symbol string, typ entity.AssetType) (*entity.Asset, error) {
	symbol = entity.NormalizeSymbol(symbol)
	if symbol == "" {
		return nil, fmt.Errorf("%w: symbol is required", store.ErrInvalidArgument)
	}

	args := []any{symbol}
	typeFilter := ""
	if typ != entity.AssetTypeUnspecified {
		args = append(args, assetTypeToString(typ))
		typeFilter = fmt.Sprintf(" AND type = $%d", len(args))
	}

	// Ordered so the preferred tier comes first; the cap is a sanity bound, the
	// tiers are counted in Go.
	query := `
		SELECT ` + assetColumns + `
		FROM assets
		WHERE symbol = $1` + typeFilter + `
		ORDER BY ` + onchainSQL("market") + ` ASC, created_at ASC
		LIMIT 50`

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to get asset by symbol: %w", err)
	}
	defer rows.Close()

	var named, isolated []*entity.Asset
	for rows.Next() {
		asset, err := scanAsset(rows)
		if err != nil {
			return nil, fmt.Errorf("failed to scan asset: %w", err)
		}
		if strings.HasPrefix(asset.Market, entity.OnchainPrefix) {
			isolated = append(isolated, asset)
			continue
		}
		named = append(named, asset)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to get asset by symbol: %w", err)
	}

	candidates := named
	if len(candidates) == 0 {
		candidates = isolated
	}
	switch len(candidates) {
	case 0:
		return nil, fmt.Errorf("%w: asset with symbol %s", store.ErrNotFound, symbol)
	case 1:
		return candidates[0], nil
	default:
		return nil, fmt.Errorf("%w: symbol %s is ambiguous across markets, look up by ID or specify market", store.ErrInvalidArgument, symbol)
	}
}

// onchainSQL is the SQL form of entity.IsContractMarket on a market column, and
// of entity.ChainFromOnchainSource on a ref source column: both are the
// entity.OnchainPrefix rule. On a ref source the exact match holds because
// every writer of an onchain source builds it with entity.OnchainSource:
// FindOrCreateAsset rewrites a caller's spelling and refuses a chainless one,
// wallet sync builds it from the chain, and discovered refs use provider
// namespaces only. The prefix is a constant with no LIKE wildcards, so it is safe
// to inline.
func onchainSQL(column string) string {
	return "(" + column + " LIKE '" + entity.OnchainPrefix + "%')"
}

// FindAssetByIdentity looks up an asset by its exact composite identity
// (symbol, market, type). Inputs are normalized the same way CreateAsset
// normalizes them, so a find-then-create sequence targets the same row.
func (s *MarketDataStore) FindAssetByIdentity(ctx context.Context, symbol, market string, typ entity.AssetType) (*entity.Asset, error) {
	symbol = entity.NormalizeSymbol(symbol)
	market = entity.NormalizeMarket(market)
	if symbol == "" {
		return nil, fmt.Errorf("%w: symbol is required", store.ErrInvalidArgument)
	}
	if market == "" {
		return nil, fmt.Errorf("%w: market is required", store.ErrInvalidArgument)
	}
	if typ == entity.AssetTypeUnspecified {
		return nil, fmt.Errorf("%w: asset type is required", store.ErrInvalidArgument)
	}

	query := `
		SELECT ` + assetColumns + `
		FROM assets
		WHERE symbol = $1 AND market = $2 AND type = $3`

	asset, err := scanAsset(s.pool.QueryRow(ctx, query, symbol, market, assetTypeToString(typ)))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%w: asset %s on market %s", store.ErrNotFound, symbol, market)
		}
		return nil, fmt.Errorf("failed to find asset by identity: %w", err)
	}

	return asset, nil
}

// FindAssetsInNamespace returns every asset with symbol on any of markets,
// whatever its type, oldest first: the rows a creation path takes instead of
// minting a neighbour that differs only in classification.
func (s *MarketDataStore) FindAssetsInNamespace(ctx context.Context, symbol string, markets []string) ([]*entity.Asset, error) {
	symbol = entity.NormalizeSymbol(symbol)
	if symbol == "" {
		return nil, fmt.Errorf("%w: symbol is required", store.ErrInvalidArgument)
	}
	normalized := make([]string, 0, len(markets))
	for _, m := range markets {
		if m = entity.NormalizeMarket(m); m != "" {
			normalized = append(normalized, m)
		}
	}
	if len(normalized) == 0 {
		return nil, fmt.Errorf("%w: market is required", store.ErrInvalidArgument)
	}

	rows, err := s.pool.Query(ctx, `
		SELECT `+assetColumns+`
		FROM assets
		WHERE symbol = $1 AND market = ANY($2)
		ORDER BY created_at ASC, id ASC`, symbol, normalized)
	if err != nil {
		return nil, fmt.Errorf("failed to find assets in namespace: %w", err)
	}
	defer rows.Close()

	var out []*entity.Asset
	for rows.Next() {
		a, err := scanAsset(rows)
		if err != nil {
			return nil, fmt.Errorf("failed to scan asset: %w", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to find assets in namespace: %w", err)
	}
	return out, nil
}

// FillPlaceholderAssetName replaces a name that is still only the symbol. The
// condition is in the UPDATE itself, so a name chosen between the caller's
// read and this write is never overwritten: that case returns held=true and
// changes nothing.
func (s *MarketDataStore) FillPlaceholderAssetName(ctx context.Context, id, name string) (*entity.Asset, bool, error) {
	if !isValidUUID(id) {
		return nil, false, fmt.Errorf("%w: invalid asset ID format", store.ErrInvalidArgument)
	}
	result, err := scanAsset(s.pool.QueryRow(ctx, `
		UPDATE assets
		SET name = $2, updated_at = NOW()
		WHERE id = $1 AND name = symbol
		RETURNING `+assetColumns, id, name))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("failed to fill asset name: %w", err)
	}
	return result, false, nil
}

// UpdateAsset updates an asset with the specified fields.
func (s *MarketDataStore) UpdateAsset(ctx context.Context, asset *entity.Asset, fields []string) (*entity.Asset, error) {
	if asset == nil || asset.ID == "" {
		return nil, fmt.Errorf("%w: asset with ID is required", store.ErrInvalidArgument)
	}
	if !isValidUUID(asset.ID) {
		return nil, fmt.Errorf("%w: invalid asset ID format", store.ErrInvalidArgument)
	}

	setClauses := []string{"updated_at = NOW()"}
	args := []any{asset.ID}
	argIdx := 2

	for _, field := range fields {
		switch field {
		case "symbol":
			setClauses = append(setClauses, fmt.Sprintf("symbol = $%d", argIdx))
			args = append(args, entity.NormalizeSymbol(asset.Symbol))
			argIdx++
		case "name":
			setClauses = append(setClauses, fmt.Sprintf("name = $%d", argIdx))
			args = append(args, asset.Name)
			argIdx++
		case "type":
			setClauses = append(setClauses, fmt.Sprintf("type = $%d", argIdx))
			args = append(args, assetTypeToString(asset.Type))
			argIdx++
		case "market":
			market := entity.NormalizeMarket(asset.Market)
			if market == "" {
				return nil, fmt.Errorf("%w: market cannot be empty", store.ErrInvalidArgument)
			}
			setClauses = append(setClauses, fmt.Sprintf("market = $%d", argIdx))
			args = append(args, market)
			argIdx++
		case "quote":
			setClauses = append(setClauses, fmt.Sprintf("quote = $%d", argIdx))
			args = append(args, nullIfEmpty(asset.Quote))
			argIdx++
		case "tags":
			tagsJSON, err := json.Marshal(asset.Tags)
			if err != nil {
				return nil, fmt.Errorf("failed to marshal tags: %w", err)
			}
			setClauses = append(setClauses, fmt.Sprintf("tags = $%d", argIdx))
			args = append(args, tagsJSON)
			argIdx++
		}
	}

	query := fmt.Sprintf(`
		UPDATE assets
		SET %s
		WHERE id = $1
		RETURNING `+assetColumns,
		strings.Join(setClauses, ", "))

	result, err := scanAsset(s.pool.QueryRow(ctx, query, args...))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%w: asset with ID %s", store.ErrNotFound, asset.ID)
		}
		if cerr := constraintErrorf(err, "%v", err); cerr != nil {
			return nil, cerr
		}
		return nil, fmt.Errorf("failed to update asset: %w", err)
	}

	return result, nil
}

// SetAssetVerdict writes an identity verdict (scam-filtering axis 1) with its
// score, signals and provenance. Sources rank user:* > provider:* > anything
// else (heuristic, curated), and a write lands only over a verdict of its own
// rank or lower: a person's judgement is terminal, and a provider's explicit
// word outranks a guess from the text, so the nightly rescore cannot undo it.
// A provider verdict comes down through RetractAssetVerdict, never through a
// heuristic write, and lands only on an asset that is one contract: at most one
// live on-chain ref and no coin id. That is checked in the same statement as
// the write, so a contract bound by a concurrent sync after the caller's own
// check cannot let one contract's flag condemn the whole coin. The bool reports whether the row was actually written, so
// a rescoring pass can count what it changed versus what it left standing.
func (s *MarketDataStore) SetAssetVerdict(ctx context.Context, assetID, verdict string, score *float64, signals map[string]float64, source string) (bool, error) {
	if !isValidUUID(assetID) {
		return false, fmt.Errorf("%w: invalid asset ID format", store.ErrInvalidArgument)
	}
	if verdict == "" || source == "" {
		return false, fmt.Errorf("%w: verdict and source are required", store.ErrInvalidArgument)
	}

	var signalsJSON []byte
	if signals != nil {
		var err error
		if signalsJSON, err = json.Marshal(signals); err != nil {
			return false, fmt.Errorf("failed to marshal identity signals: %w", err)
		}
	}

	// The rank of the incoming source against the stored one; a NULL source
	// (never judged) ranks with the heuristic.
	const query = `
		UPDATE assets
		SET identity_verdict = $2, identity_score = $3, identity_signals = $4,
		    verdict_source = $5, verdict_set_at = NOW(), updated_at = NOW()
		WHERE id = $1
		  AND (CASE WHEN $5 LIKE 'user:%' THEN 2 WHEN $5 LIKE 'provider:%' THEN 1 ELSE 0 END)
		   >= (CASE WHEN verdict_source LIKE 'user:%' THEN 2 WHEN verdict_source LIKE 'provider:%' THEN 1 ELSE 0 END)
		  AND ($5 NOT LIKE 'provider:%' OR (
		        (SELECT count(*) FROM asset_external_refs r
		         WHERE r.asset_id = $1 AND r.released_at IS NULL AND r.source LIKE $6 || '%') <= 1
		    AND NOT EXISTS (SELECT 1 FROM asset_external_refs r
		         WHERE r.asset_id = $1 AND r.released_at IS NULL AND r.source = ANY($7::text[]))))`

	tag, err := s.pool.Exec(ctx, query, assetID, verdict, score, signalsJSON, source,
		entity.OnchainPrefix, entity.CoinIDSources)
	if err != nil {
		return false, fmt.Errorf("failed to set asset verdict: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// RetractAssetVerdict replaces the verdict written by retracted (a
// "provider:<name>" source) with one from source, and writes nothing when the
// row carries any other source by now. It is how a provider's verdict comes
// down when that provider stops flagging the asset, or when the asset is no
// longer the one contract the provider judged: the heuristic may not overwrite
// it (SetAssetVerdict).
func (s *MarketDataStore) RetractAssetVerdict(ctx context.Context, assetID, retracted, verdict string, score *float64, signals map[string]float64, source string) (bool, error) {
	if !isValidUUID(assetID) {
		return false, fmt.Errorf("%w: invalid asset ID format", store.ErrInvalidArgument)
	}
	if retracted == "" || verdict == "" || source == "" {
		return false, fmt.Errorf("%w: retracted source, verdict and source are required", store.ErrInvalidArgument)
	}

	var signalsJSON []byte
	if signals != nil {
		var err error
		if signalsJSON, err = json.Marshal(signals); err != nil {
			return false, fmt.Errorf("failed to marshal identity signals: %w", err)
		}
	}

	tag, err := s.pool.Exec(ctx, `
		UPDATE assets
		SET identity_verdict = $3, identity_score = $4, identity_signals = $5,
		    verdict_source = $6, verdict_set_at = NOW(), updated_at = NOW()
		WHERE id = $1 AND verdict_source = $2`,
		assetID, retracted, verdict, score, signalsJSON, source)
	if err != nil {
		return false, fmt.Errorf("failed to retract asset verdict: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// FindAssetIDByExternalRef resolves an asset by its identifier in an external
// namespace (a contract on a chain, a provider coin id). This is the
// contract-identity lookup the sync path uses so a scam clone of a real ticker
// resolves to its own asset, not the real one. Returns ErrNotFound when the ref
// is unmapped or its binding was released.
func (s *MarketDataStore) FindAssetIDByExternalRef(ctx context.Context, source, ref string) (string, error) {
	if source == "" || ref == "" {
		return "", fmt.Errorf("%w: source and ref are required", store.ErrInvalidArgument)
	}
	var assetID string
	err := s.pool.QueryRow(ctx,
		`SELECT asset_id FROM asset_external_refs WHERE source = $1 AND ref = $2 AND released_at IS NULL`,
		source, ref,
	).Scan(&assetID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", fmt.Errorf("%w: external ref %s/%s", store.ErrNotFound, source, ref)
		}
		return "", fmt.Errorf("failed to find asset by external ref: %w", err)
	}
	return assetID, nil
}

// CreateAssetExternalRef maps an asset to an external identifier. A conflicting
// (source, ref) is left untouched — identity is stable once bound, and a manual
// link must never be silently replaced by an auto one. ErrConstraint signals the
// caller a mapping already exists.
func (s *MarketDataStore) CreateAssetExternalRef(ctx context.Context, ref *entity.AssetExternalRef) (*entity.AssetExternalRef, error) {
	if ref == nil || ref.AssetID == "" || ref.Source == "" || ref.Ref == "" {
		return nil, fmt.Errorf("%w: asset_id, source and ref are required", store.ErrInvalidArgument)
	}
	if !isValidUUID(ref.AssetID) {
		return nil, fmt.Errorf("%w: invalid asset ID format", store.ErrInvalidArgument)
	}
	if ref.Origin == "" {
		ref.Origin = entity.RefOriginAuto
	}

	id, err := uuid.NewV7()
	if err != nil {
		return nil, fmt.Errorf("failed to generate ID: %w", err)
	}
	ref.ID = id.String()

	err = s.pool.QueryRow(ctx,
		`INSERT INTO asset_external_refs (id, asset_id, source, ref, origin, created_at)
		 VALUES ($1, $2, $3, $4, $5, NOW())
		 RETURNING created_at`,
		ref.ID, ref.AssetID, ref.Source, ref.Ref, ref.Origin,
	).Scan(&ref.CreatedAt)
	if err != nil {
		if cerr := constraintErrorf(err, "%v", err); cerr != nil {
			return nil, cerr
		}
		return nil, fmt.Errorf("failed to create asset external ref: %w", err)
	}
	return ref, nil
}

// DeleteAssetExternalRef removes one binding, refusing to touch a ref that
// belongs to a different asset.
//
// A coin-id binding (entity.IsCoinIDSource) is released rather than deleted:
// the row stays with released_at and releasedBy, so the curated seed reads the
// admin's removal as the author's word and does not write the id back
// (ADR-014). Every read skips a released row and the unique indexes cover live
// rows only, so binding the same or another id again inserts a new row. Other
// namespaces are deleted: discovery re-binding them is the intended repair.
//
// The asset id is part of the WHERE clause rather than checked beforehand: a
// read-then-delete would let a concurrent rebind slip between the two, and the
// whole point of this call is that identity does not move by accident.
// ErrNotFound covers both "no such ref" and "not this asset's ref" — the caller
// is repairing one known binding, and telling the two apart would only confirm
// the existence of somebody else's row.
func (s *MarketDataStore) DeleteAssetExternalRef(ctx context.Context, assetID, id, releasedBy string) error {
	if !isValidUUID(assetID) {
		return fmt.Errorf("%w: invalid asset ID format", store.ErrInvalidArgument)
	}
	if !isValidUUID(id) {
		return fmt.Errorf("%w: invalid external ref ID format", store.ErrInvalidArgument)
	}

	// One statement, the two branches split by source, so no read of the
	// row's namespace can race the write.
	var removed int
	err := s.pool.QueryRow(ctx, `
		WITH released AS (
			UPDATE asset_external_refs
			SET released_at = NOW(), released_by = $3
			WHERE id = $1 AND asset_id = $2 AND released_at IS NULL AND source = ANY($4::text[])
			RETURNING 1
		), deleted AS (
			DELETE FROM asset_external_refs
			WHERE id = $1 AND asset_id = $2 AND released_at IS NULL AND NOT (source = ANY($4::text[]))
			RETURNING 1
		)
		SELECT (SELECT count(*) FROM released) + (SELECT count(*) FROM deleted)`,
		id, assetID, releasedBy, entity.CoinIDSources).Scan(&removed)
	if err != nil {
		return fmt.Errorf("failed to delete asset external ref: %w", err)
	}
	if removed == 0 {
		return fmt.Errorf("%w: external ref %s on asset %s", store.ErrNotFound, id, assetID)
	}
	return nil
}

// ListAssetExternalRefs returns the live external refs of several assets at
// once; a released binding is not one.
// The pricing path needs the reverse of FindAssetIDByExternalRef — which chain
// a contract lives on — for every asset in a sweep, and asking per asset would
// be hundreds of round trips.
//
// Oldest first, with id breaking a tie: pricing routes by the oldest on-chain
// binding, and two refs written in the same instant must not trade places
// between sweeps.
func (s *MarketDataStore) ListAssetExternalRefs(ctx context.Context, assetIDs []string) ([]*entity.AssetExternalRef, error) {
	return s.listAssetExternalRefs(ctx, assetIDs, nil)
}

// ListAssetExternalRefsIn is ListAssetExternalRefs narrowed to the namespaces
// in sources, matched exactly: a list page asks for the namespaces its caller
// links to, in one read for the whole page. No sources reads nothing.
func (s *MarketDataStore) ListAssetExternalRefsIn(ctx context.Context, assetIDs, sources []string) ([]*entity.AssetExternalRef, error) {
	if len(sources) == 0 {
		return nil, nil
	}
	return s.listAssetExternalRefs(ctx, assetIDs, sources)
}

// listAssetExternalRefs reads every namespace when sources is nil.
func (s *MarketDataStore) listAssetExternalRefs(ctx context.Context, assetIDs, sources []string) ([]*entity.AssetExternalRef, error) {
	if len(assetIDs) == 0 {
		return nil, nil
	}

	rows, err := s.pool.Query(ctx, `
		SELECT id, asset_id, source, ref, origin, created_at
		FROM asset_external_refs
		WHERE asset_id = ANY($1::uuid[]) AND released_at IS NULL
		  AND ($2::text[] IS NULL OR source = ANY($2::text[]))
		ORDER BY asset_id, created_at, id`, assetIDs, sources)
	if err != nil {
		return nil, fmt.Errorf("failed to list asset external refs: %w", err)
	}
	defer rows.Close()

	var out []*entity.AssetExternalRef
	for rows.Next() {
		var ref entity.AssetExternalRef
		if err := rows.Scan(&ref.ID, &ref.AssetID, &ref.Source, &ref.Ref, &ref.Origin, &ref.CreatedAt); err != nil {
			return nil, fmt.Errorf("failed to scan asset external ref: %w", err)
		}
		out = append(out, &ref)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate asset external refs: %w", err)
	}
	return out, nil
}

// AssetHasOrHadRef reports whether the asset carries a ref in source or once
// did and an admin released it. The curated seed asks this rather than
// ListAssetExternalRefs: a released row is the author's word (ADR-014).
func (s *MarketDataStore) AssetHasOrHadRef(ctx context.Context, assetID, source string) (bool, error) {
	if !isValidUUID(assetID) {
		return false, fmt.Errorf("%w: invalid asset ID format", store.ErrInvalidArgument)
	}
	var found bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM asset_external_refs WHERE asset_id = $1 AND source = $2)`,
		assetID, source).Scan(&found)
	if err != nil {
		return false, fmt.Errorf("failed to look up asset external refs: %w", err)
	}
	return found, nil
}

// CreateAssetRiskFlag records a situational risk on an asset (risk-model axis
// 2). ReviewAt is required by the caller, not by the column: the schema allows
// NULL because rows predate the rule, while nothing written from here may hang
// without a date to revisit it.
//
// Flags accumulate rather than replace. Two exploits a year apart are two
// events, and collapsing them would erase the first one's history the moment
// the second is filed.
func (s *MarketDataStore) CreateAssetRiskFlag(ctx context.Context, flag *entity.AssetRiskFlag) (*entity.AssetRiskFlag, error) {
	if flag == nil || flag.AssetID == "" || flag.Kind == "" {
		return nil, fmt.Errorf("%w: asset_id and kind are required", store.ErrInvalidArgument)
	}
	if !isValidUUID(flag.AssetID) {
		return nil, fmt.Errorf("%w: invalid asset ID format", store.ErrInvalidArgument)
	}
	if flag.ReviewAt == nil {
		return nil, fmt.Errorf("%w: review_at is required", store.ErrInvalidArgument)
	}

	id, err := uuid.NewV7()
	if err != nil {
		return nil, fmt.Errorf("failed to generate ID: %w", err)
	}
	flag.ID = id.String()

	err = s.pool.QueryRow(ctx,
		`INSERT INTO asset_risk_flags (id, asset_id, kind, note, action_hint, review_at, set_by, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, NOW())
		 RETURNING created_at`,
		flag.ID, flag.AssetID, flag.Kind,
		nullIfEmpty(flag.Note), nullIfEmpty(flag.ActionHint), flag.ReviewAt, nullIfEmpty(flag.SetBy),
	).Scan(&flag.CreatedAt)
	if err != nil {
		if cerr := constraintErrorf(err, "%v", err); cerr != nil {
			return nil, cerr
		}
		return nil, fmt.Errorf("failed to create asset risk flag: %w", err)
	}
	return flag, nil
}

// ListAssetRiskFlags returns one asset's risk flags, newest first: the card
// shows the current situation, and the oldest flag is the least likely to still
// describe it.
//
// Single-asset by design. Unlike external refs, which the pricing sweep needs
// for every asset it touches, flags have exactly one consumer — the asset card
// — and batching them would invite the catalogue list to carry them too.
func (s *MarketDataStore) ListAssetRiskFlags(ctx context.Context, assetID string) ([]*entity.AssetRiskFlag, error) {
	if !isValidUUID(assetID) {
		return nil, fmt.Errorf("%w: invalid asset ID format", store.ErrInvalidArgument)
	}

	rows, err := s.pool.Query(ctx, `
		SELECT id, asset_id, kind, COALESCE(note, ''), COALESCE(action_hint, ''),
		       review_at, COALESCE(set_by, ''), created_at
		FROM asset_risk_flags
		WHERE asset_id = $1
		ORDER BY created_at DESC`, assetID)
	if err != nil {
		return nil, fmt.Errorf("failed to list asset risk flags: %w", err)
	}
	defer rows.Close()

	var out []*entity.AssetRiskFlag
	for rows.Next() {
		var flag entity.AssetRiskFlag
		if err := rows.Scan(&flag.ID, &flag.AssetID, &flag.Kind, &flag.Note, &flag.ActionHint,
			&flag.ReviewAt, &flag.SetBy, &flag.CreatedAt); err != nil {
			return nil, fmt.Errorf("failed to scan asset risk flag: %w", err)
		}
		out = append(out, &flag)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate asset risk flags: %w", err)
	}
	return out, nil
}

// DeleteAssetRiskFlag removes one flag, refusing one that belongs to a
// different asset — the asset id is in the WHERE clause for the same reason it
// is in DeleteAssetExternalRef: a mistyped id must not reach somebody else's
// row, and ErrNotFound deliberately does not distinguish "no such flag" from
// "not this asset's flag".
func (s *MarketDataStore) DeleteAssetRiskFlag(ctx context.Context, assetID, id string) error {
	if !isValidUUID(assetID) {
		return fmt.Errorf("%w: invalid asset ID format", store.ErrInvalidArgument)
	}
	if !isValidUUID(id) {
		return fmt.Errorf("%w: invalid risk flag ID format", store.ErrInvalidArgument)
	}

	tag, err := s.pool.Exec(ctx, `
		DELETE FROM asset_risk_flags
		WHERE id = $1 AND asset_id = $2`, id, assetID)
	if err != nil {
		return fmt.Errorf("failed to delete asset risk flag: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: risk flag %s on asset %s", store.ErrNotFound, id, assetID)
	}
	return nil
}

// FindTickerIncumbent reports whether this asset's ticker is already held, on
// one of its own chains, by an older asset bound to a different contract.
//
// The shape it looks for is the one thing a lookalike cannot fake away: a chain
// cannot carry two contracts of the same asset. Symbol, name and amount are all
// copyable, so "two assets share a ticker" says nothing on its own — cross-chain
// instances and catalogue duplicates share tickers constantly. What does not
// happen by accident is a second contract on the SAME chain claiming a ticker
// that an established asset already binds there.
//
// Seniority is deliberate and asymmetric, so the newcomer is judged and the
// incumbent is not: the incumbent must be older AND carry a price history, which
// is the catalogue's cheapest proof that the outside world agrees this ticker
// belongs to it. Without the price condition, two unlisted duplicates would
// condemn each other; without the age condition, the real asset would be
// condemned by its own impostor on a rescore.
//
// Known false positive, accepted: LP tokens (UNI-V2, SLP, CAKE-LP) give every
// pool the same ticker on one chain by construction, so a listed pool makes the
// next pool look like an impostor.
func (s *MarketDataStore) FindTickerIncumbent(ctx context.Context, assetID string) (string, error) {
	if assetID == "" {
		return "", fmt.Errorf("%w: asset ID is required", store.ErrInvalidArgument)
	}
	if !isValidUUID(assetID) {
		return "", fmt.Errorf("%w: invalid asset ID format", store.ErrInvalidArgument)
	}

	var incumbentID string
	err := s.pool.QueryRow(ctx, `
		SELECT inc.id
		FROM assets claim
		JOIN asset_external_refs cr
		  ON cr.asset_id = claim.id AND `+onchainSQL("cr.source")+` AND cr.released_at IS NULL
		JOIN asset_external_refs ir
		  ON ir.source = cr.source AND lower(ir.ref) <> lower(cr.ref) AND ir.released_at IS NULL
		JOIN assets inc
		  ON inc.id = ir.asset_id
		WHERE claim.id = $1
		  AND inc.id <> claim.id
		  AND upper(inc.symbol) = upper(claim.symbol)
		  AND inc.created_at < claim.created_at
		  AND EXISTS (SELECT 1 FROM prices p WHERE p.asset_id = inc.id)
		ORDER BY inc.created_at
		LIMIT 1`, assetID).Scan(&incumbentID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", fmt.Errorf("%w: no ticker incumbent for asset %s", store.ErrNotFound, assetID)
		}
		return "", fmt.Errorf("failed to find ticker incumbent: %w", err)
	}
	return incumbentID, nil
}

// DeleteAsset deletes an asset by ID.
func (s *MarketDataStore) DeleteAsset(ctx context.Context, id string) error {
	if id == "" {
		return fmt.Errorf("%w: asset ID is required", store.ErrInvalidArgument)
	}
	if !isValidUUID(id) {
		return fmt.Errorf("%w: invalid asset ID format", store.ErrInvalidArgument)
	}

	result, err := s.pool.Exec(ctx, "DELETE FROM assets WHERE id = $1", id)
	if err != nil {
		if cerr := constraintErrorf(err, "cannot delete asset due to existing dependencies"); cerr != nil {
			return cerr
		}
		return fmt.Errorf("failed to delete asset: %w", err)
	}

	if result.RowsAffected() == 0 {
		return fmt.Errorf("%w: asset with ID %s", store.ErrNotFound, id)
	}

	return nil
}

// ListAssets returns a paginated list of assets, optionally filtered by tags.
func (s *MarketDataStore) ListAssets(ctx context.Context, opts marketdata.ListAssetsOpts) ([]*entity.Asset, string, error) {
	limit := pageLimit(opts.PageSize)

	args := []any{}
	argIdx := 1
	whereClauses := []string{}

	if opts.PageToken != "" {
		after, err := parseIDPageToken(opts.PageToken)
		if err != nil {
			return nil, "", err
		}
		whereClauses = append(whereClauses, fmt.Sprintf("id > $%d", argIdx))
		args = append(args, after)
		argIdx++
	}

	if len(opts.Tags) > 0 {
		tagsJSON, err := json.Marshal(opts.Tags)
		if err != nil {
			return nil, "", fmt.Errorf("failed to marshal tags filter: %w", err)
		}
		whereClauses = append(whereClauses, fmt.Sprintf("tags @> $%d::jsonb", argIdx))
		args = append(args, string(tagsJSON))
		argIdx++
	}

	if opts.IdentityVerdict != "" {
		whereClauses = append(whereClauses, fmt.Sprintf("identity_verdict = $%d", argIdx))
		args = append(args, opts.IdentityVerdict)
		argIdx++
	}

	if len(opts.IDs) > 0 {
		// An id that is not a uuid names no asset; casting it would fail the
		// whole read instead of leaving that one id unmatched for the caller.
		// Parsed ids are passed in canonical form: uuid.Parse accepts the urn
		// form, which the uuid cast does not.
		ids := make([]string, 0, len(opts.IDs))
		for _, id := range opts.IDs {
			if u, err := uuid.Parse(id); err == nil {
				ids = append(ids, u.String())
			}
		}
		if len(ids) == 0 {
			return []*entity.Asset{}, "", nil
		}
		whereClauses = append(whereClauses, fmt.Sprintf("id = ANY($%d::uuid[])", argIdx))
		args = append(args, ids)
		argIdx++
	}

	// Search is what lets a reader find one asset without the catalogue in the
	// browser (personal-1asm): over seven thousand rows on prod, most of them
	// airdropped litter, grow by ~400 a month. A contract address or a FIGI is
	// matched exactly through the refs, because pasting one is how a person
	// asks "is THIS the token I hold". Exactly means case too: a Solana mint
	// and a FIGI are case-sensitive, and two different tokens may differ only
	// in case. Only a 0x-prefixed hex ref ignores it (EVM and EVM-style
	// chains): hex does not change value with case, and on EVM case is a
	// checksum, not part of the identity.
	if q := strings.TrimSpace(opts.Query); q != "" {
		like := escapeLike(q)
		whereClauses = append(whereClauses, fmt.Sprintf(`(
			symbol ILIKE $%[1]d || '%%' ESCAPE '\'
			OR name ILIKE '%%' || $%[1]d || '%%' ESCAPE '\'
			OR id::text = lower($%[2]d)
			OR EXISTS (SELECT 1 FROM asset_external_refs r
			           WHERE r.asset_id = assets.id AND r.released_at IS NULL
			             AND (r.ref = $%[2]d
			                  OR (r.ref ILIKE '0x%%' AND lower(r.ref) = lower($%[2]d)))))`, argIdx, argIdx+1))
		args = append(args, like, q)
		argIdx += 2
	}

	whereClause := ""
	if len(whereClauses) > 0 {
		whereClause = "WHERE " + strings.Join(whereClauses, " AND ")
	}

	query := fmt.Sprintf(`
		SELECT `+assetColumns+`
		FROM assets
		%s
		ORDER BY id
		LIMIT $%d`,
		whereClause, argIdx)
	args = append(args, limit+1)

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, "", fmt.Errorf("failed to list assets: %w", err)
	}
	defer rows.Close()

	assets := make([]*entity.Asset, 0, limit)
	for rows.Next() {
		asset, err := scanAsset(rows)
		if err != nil {
			return nil, "", fmt.Errorf("failed to scan asset: %w", err)
		}
		assets = append(assets, asset)
	}

	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("failed to iterate assets: %w", err)
	}

	var nextPageToken string
	if len(assets) > limit {
		lastAsset := assets[limit-1]
		assets = assets[:limit]
		nextPageToken = idPageToken(lastAsset.ID)
	}

	return assets, nextPageToken, nil
}

// ListStalePricingTargets returns assets whose next price attempt for this
// source is due, oldest deadline first.
//
// The join is against price_fetch_attempts rather than prices because an asset
// the provider does not list never gets a price row: ordering on price age
// would park it at the head of the queue permanently and spend every sweep's
// budget re-asking for it. NULLS FIRST puts never-attempted assets ahead of
// everything else, so a freshly synced token is priced on the next sweep, and
// the id tie-break keeps the rotation deterministic.
func (s *MarketDataStore) ListStalePricingTargets(ctx context.Context, opts marketdata.StalePricingOpts) ([]*entity.Asset, error) {
	where, args, err := stalePricingWhere(opts, scopeDue)
	if err != nil {
		return nil, err
	}

	limitClause := ""
	if opts.Limit > 0 {
		args = append(args, opts.Limit)
		limitClause = fmt.Sprintf("LIMIT $%d", len(args))
	}

	query := fmt.Sprintf(`
		SELECT `+prefixedAssetColumns+`
		FROM `+stalePricingFrom+`
		WHERE %s
		ORDER BY f.next_attempt_at ASC NULLS FIRST, a.id
		%s`, where, limitClause)

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to list stale pricing targets: %w", err)
	}
	defer rows.Close()

	var assets []*entity.Asset
	for rows.Next() {
		asset, err := scanAsset(rows)
		if err != nil {
			return nil, fmt.Errorf("failed to scan asset: %w", err)
		}
		assets = append(assets, asset)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate stale pricing targets: %w", err)
	}

	return assets, nil
}

// CountCoveredTargets counts what the Covered filter removes from the
// selection: the same predicate, with the coverage condition inverted.
func (s *MarketDataStore) CountCoveredTargets(ctx context.Context, opts marketdata.StalePricingOpts) (int, error) {
	if len(opts.Covered) == 0 {
		return 0, nil
	}
	where, args, err := stalePricingWhere(opts, scopeCovered)
	if err != nil {
		return 0, err
	}
	var n int
	err = s.pool.QueryRow(ctx, `
		SELECT count(*)
		FROM `+stalePricingFrom+`
		WHERE `+where, args...).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("failed to count covered pricing targets: %w", err)
	}
	return n, nil
}

// stalePricingFrom joins an asset to one source's ($1) attempt row and unasked
// deferral. Every reader of stalePricingWhere selects from it.
const stalePricingFrom = `assets a
		LEFT JOIN price_fetch_attempts f
			ON f.asset_id = a.id AND f.source_id = $1
		LEFT JOIN price_unasked_deferrals u
			ON u.asset_id = a.id AND u.source_id = $1`

// unaskedHeld is true while an asset's unasked deferral outlasts $2. It takes
// precedence over the attempt row in the schedule: the selection skips the
// asset until the deferral ends, whatever the attempt row says.
const unaskedHeld = "COALESCE(u.reconsider_at > $2, false)"

// pricingScope is which part of a source's population stalePricingWhere keeps.
type pricingScope int

const (
	// scopeAdmitted is every asset the source may be asked about, due or not:
	// the population SweepSchedule partitions.
	scopeAdmitted pricingScope = iota
	// scopeDue is what ListStalePricingTargets returns.
	scopeDue
	// scopeCovered is what Covered keeps out of scopeDue.
	scopeCovered
)

// stalePricingWhere builds the selection predicate shared by the list, the
// covered count and the schedule, so the three cannot disagree about which
// assets a source is asked about. $1 is the source and $2 the deadline.
func stalePricingWhere(opts marketdata.StalePricingOpts, scope pricingScope) (string, []any, error) {
	if opts.SourceID == "" {
		return "", nil, fmt.Errorf("%w: source_id is required", store.ErrInvalidArgument)
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}

	args := []any{opts.SourceID, now}
	next := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	where := []string{"TRUE"}
	if scope != scopeAdmitted {
		where = append(where, "(f.next_attempt_at IS NULL OR f.next_attempt_at <= $2)", "NOT "+unaskedHeld)
	}

	if b := opts.Binding; b != nil {
		// The SQL form of entity.PriceBinding.Admits, market normalised the
		// same way.
		market := "lower(trim(a.market))"
		admit := market + " = ANY(" + next(nonNil(b.Markets)) + ")"
		if b.ContractMarkets {
			admit = "(" + admit + " OR " + onchainSQL(market) + ")"
		}
		where = append(where, admit)
	}
	exempt := func(set *marketdata.BudgetExemptSet) string {
		cond := "(a.symbol = ANY(" + next(nonNil(set.Symbols)) + ") AND NOT " + onchainSQL("lower(trim(a.market))") + ")"
		if set.CoinIDSource != "" {
			// The global market only, as the price path reads the id
			// (coingecko.assetCoinID): a contract row is priced by address.
			cond += " OR (lower(trim(a.market)) = " + next(entity.MarketCrypto) + ` AND EXISTS (
				SELECT 1 FROM asset_external_refs r
				WHERE r.asset_id = a.id AND r.source = ` + next(set.CoinIDSource) + " AND r.released_at IS NULL))"
		}
		return "(" + cond + ")"
	}
	if opts.Exempt != nil {
		where = append(where, exempt(opts.Exempt))
	}
	if opts.ExcludeExempt != nil {
		where = append(where, "NOT "+exempt(opts.ExcludeExempt))
	}
	if len(opts.ExcludeVerdicts) > 0 {
		where = append(where, "a.identity_verdict <> ALL("+next(opts.ExcludeVerdicts)+")")
	}
	if len(opts.IDs) > 0 {
		where = append(where, "a.id = ANY("+next(opts.IDs)+"::uuid[])")
	}
	if len(opts.ExcludeIDs) > 0 {
		where = append(where, "a.id <> ALL("+next(opts.ExcludeIDs)+"::uuid[])")
	}
	if opts.ExcludeContested {
		where = append(where, "NOT "+contestedWhere(next(nonNil(opts.ExcludeVerdicts))))
	}
	if len(opts.Covered) > 0 && scope != scopeAdmitted {
		// Never asked counts as asked long ago: the first time is not overlap.
		covered := fmt.Sprintf("(a.id = ANY(%s::uuid[]) AND COALESCE(f.attempted_at >= %s, false))",
			next(opts.Covered), next(opts.CoveredRecheckBefore))
		if scope == scopeCovered {
			where = append(where, covered)
		} else {
			where = append(where, "NOT "+covered)
		}
	}

	return strings.Join(where, " AND "), args, nil
}

// FreshTradedQuotes reads each (asset, source)'s newest quote since `since`,
// from every source but one, and keeps it only if it is traded with a volume:
// an older traded row must not cover for a newer one that claims no trade.
//
// shortcut: no index leads with prices.timestamp, so this scans the table once
// per budgeted source per sweep; add one if prices grows past a few million rows (personal-psu.6).
func (s *MarketDataStore) FreshTradedQuotes(ctx context.Context, excludeSource string, since time.Time) ([]*entity.StoredPrice, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT asset_id, source_id, base_asset_id, decimals, last, volume, timestamp
		FROM (
			SELECT DISTINCT ON (asset_id, source_id)
			       asset_id, source_id, base_asset_id, decimals, last, volume, timestamp, provenance
			FROM prices
			WHERE source_id <> $1 AND timestamp >= $2
			ORDER BY asset_id, source_id, timestamp DESC
		) newest
		WHERE provenance = $3 AND volume IS NOT NULL`,
		excludeSource, since, string(entity.PriceProvenanceTraded))
	if err != nil {
		return nil, fmt.Errorf("failed to read fresh traded quotes: %w", err)
	}
	defer rows.Close()

	var out []*entity.StoredPrice
	for rows.Next() {
		p := entity.StoredPrice{Provenance: entity.PriceProvenanceTraded}
		if err := rows.Scan(&p.AssetID, &p.SourceID, &p.BaseAssetID, &p.Decimals, &p.Last, &p.Volume, &p.Timestamp); err != nil {
			return nil, fmt.Errorf("failed to scan fresh traded quote: %w", err)
		}
		out = append(out, &p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate fresh traded quotes: %w", err)
	}
	return out, nil
}

// SweepSchedule partitions each source's admitted population into the queue
// the next sweep would find.
//
// One query per source, over the population stalePricingWhere admits rather
// than over the attempt log: an asset with no row for this source produces no
// row to group, and an attempt row says nothing about whether the source may
// still be asked about the asset. Reading the selection's own predicate is
// what keeps due_now + never_attempted equal to what the selection returns
// before its budget is applied.
func (s *MarketDataStore) SweepSchedule(ctx context.Context, opts marketdata.SweepScheduleOpts) ([]*entity.SourceSchedule, error) {
	out := make([]*entity.SourceSchedule, 0, len(opts.Sources))
	for _, src := range opts.Sources {
		sched, err := s.sourceSchedule(ctx, src)
		if err != nil {
			return nil, err
		}
		out = append(out, sched)
	}
	return out, nil
}

// sourceSchedule counts one source's queue. A source never asked about
// anything still gets an entry: "this source has never been asked" is the most
// important thing the schedule can say, and omitting it would report silence
// as absence.
func (s *MarketDataStore) sourceSchedule(ctx context.Context, opts marketdata.StalePricingOpts) (*entity.SourceSchedule, error) {
	where, args, err := stalePricingWhere(opts, scopeAdmitted)
	if err != nil {
		return nil, err
	}

	query := `
		SELECT count(*) FILTER (WHERE NOT held AND next_attempt_at <= $2)             AS due_now,
		       count(*) FILTER (WHERE NOT held AND next_attempt_at > $2)              AS deferred,
		       count(*) FILTER (WHERE NOT held AND next_attempt_at IS NULL)           AS never_attempted,
		       count(*) FILTER (WHERE held)                                           AS unaskable,
		       min(next_attempt_at) FILTER (WHERE NOT held AND next_attempt_at > $2)  AS soonest_due,
		       max(next_attempt_at) FILTER (WHERE NOT held AND next_attempt_at > $2)  AS latest_deferred,
		       min(reconsider_at) FILTER (WHERE held)                                 AS soonest_reconsider,
		       coalesce(max(misses), 0)                                               AS max_misses
		FROM (
			SELECT f.next_attempt_at, f.misses, u.reconsider_at, ` + unaskedHeld + ` AS held
			FROM ` + stalePricingFrom + `
			WHERE ` + where + `
		) admitted`

	sched := &entity.SourceSchedule{SourceID: opts.SourceID}
	var due, deferred, never, unaskable, misses int64
	var soonest, latest, reconsider *time.Time
	if err := s.pool.QueryRow(ctx, query, args...).Scan(
		&due, &deferred, &never, &unaskable, &soonest, &latest, &reconsider, &misses); err != nil {
		return nil, fmt.Errorf("failed to read sweep schedule: %w", err)
	}
	sched.DueNow = uint32(due)           // #nosec G115 -- bounded by the catalogue
	sched.Deferred = uint32(deferred)    // #nosec G115 -- bounded by the catalogue
	sched.NeverAttempted = uint32(never) // #nosec G115 -- bounded by the catalogue
	sched.Unaskable = uint32(unaskable)  // #nosec G115 -- bounded by the catalogue
	sched.MaxMisses = uint32(misses)     // #nosec G115 -- bounded by the back-off cap
	if soonest != nil {
		sched.SoonestDue = *soonest
	}
	if latest != nil {
		sched.LatestDeferred = *latest
	}
	if reconsider != nil {
		sched.SoonestReconsider = *reconsider
	}
	return sched, nil
}

// RecordPriceAttempts records one sweep's outcome for a source.
//
// A hit resets the miss counter and schedules the next attempt one TTL out. A
// miss doubles the interval per consecutive miss up to MaxBackoff, which is
// what drains permanently unlistable assets out of the rotation without ever
// dropping them: a token listed later is still retried, just rarely.
func (s *MarketDataStore) RecordPriceAttempts(ctx context.Context, opts marketdata.RecordAttemptsOpts) error {
	if opts.SourceID == "" {
		return fmt.Errorf("%w: source_id is required", store.ErrInvalidArgument)
	}
	if len(opts.Priced) == 0 && len(opts.Missed) == 0 {
		return nil
	}
	at := opts.At
	if at.IsZero() {
		at = time.Now()
	}
	ttl := opts.TTL
	if ttl <= 0 {
		ttl = time.Hour
	}
	maxBackoff := opts.MaxBackoff
	if maxBackoff < ttl {
		maxBackoff = ttl
	}

	batch := &pgx.Batch{}
	if len(opts.Priced) > 0 {
		batch.Queue(`
			INSERT INTO price_fetch_attempts
				(asset_id, source_id, attempted_at, succeeded_at, misses, next_attempt_at)
			SELECT id, $2, $3::timestamptz, $3::timestamptz, 0,
			       $3::timestamptz + make_interval(secs => $4::float8)
			FROM unnest($1::uuid[]) AS id
			ON CONFLICT (asset_id, source_id) DO UPDATE SET
				attempted_at    = EXCLUDED.attempted_at,
				succeeded_at    = EXCLUDED.succeeded_at,
				misses          = 0,
				next_attempt_at = EXCLUDED.next_attempt_at`,
			opts.Priced, opts.SourceID, at, ttl.Seconds())
	}
	if len(opts.Missed) > 0 {
		// power(2, misses) uses the pre-update value, so the first miss waits
		// one TTL, the second two, and so on until the cap.
		batch.Queue(`
			INSERT INTO price_fetch_attempts
				(asset_id, source_id, attempted_at, succeeded_at, misses, next_attempt_at)
			SELECT id, $2, $3::timestamptz, NULL, 1,
			       $3::timestamptz + make_interval(secs => $4::float8)
			FROM unnest($1::uuid[]) AS id
			ON CONFLICT (asset_id, source_id) DO UPDATE SET
				attempted_at    = EXCLUDED.attempted_at,
				misses          = price_fetch_attempts.misses + 1,
				next_attempt_at = EXCLUDED.attempted_at + make_interval(
					secs => LEAST($4::float8 * power(2, price_fetch_attempts.misses), $5::float8))`,
			opts.Missed, opts.SourceID, at, ttl.Seconds(), maxBackoff.Seconds())
	}

	results := s.pool.SendBatch(ctx, batch)
	defer func() { _ = results.Close() }()
	for range batch.Len() {
		if _, err := results.Exec(); err != nil {
			return fmt.Errorf("failed to record price attempts: %w", err)
		}
	}
	return nil
}

// DeferUnaskedPricing records that one sweep selected these assets for a
// source and did not ask about them, and keeps them out of that source's
// selection until At+Retry.
//
// Without it such an asset never moves: it gets no attempt row, so its place
// in the queue stays NULLS FIRST, and a budgeted selection spends its LIMIT on
// it every sweep. An upsert from At, so a repeated sweep moves the deadline
// rather than stacking anything.
func (s *MarketDataStore) DeferUnaskedPricing(ctx context.Context, opts marketdata.DeferUnaskedOpts) error {
	if opts.SourceID == "" {
		return fmt.Errorf("%w: source_id is required", store.ErrInvalidArgument)
	}
	if opts.Retry <= 0 {
		return fmt.Errorf("%w: retry must be positive", store.ErrInvalidArgument)
	}
	if len(opts.AssetIDs) == 0 {
		return nil
	}
	at := opts.At
	if at.IsZero() {
		at = time.Now()
	}

	_, err := s.pool.Exec(ctx, `
		INSERT INTO price_unasked_deferrals (asset_id, source_id, considered_at, reconsider_at)
		SELECT DISTINCT id, $2, $3::timestamptz, $3::timestamptz + make_interval(secs => $4::float8)
		FROM unnest($1::uuid[]) AS id
		ON CONFLICT (asset_id, source_id) DO UPDATE SET
			considered_at = EXCLUDED.considered_at,
			reconsider_at = EXCLUDED.reconsider_at`,
		opts.AssetIDs, opts.SourceID, at, opts.Retry.Seconds())
	if err != nil {
		return fmt.Errorf("failed to defer unasked pricing targets: %w", err)
	}
	return nil
}

// ResetPriceAttempts forgives the back-off accrued against one source.
//
// The miss counter is the schedule's whole memory: next_attempt_at is derived
// from it, so zeroing the counter without also moving the deadline would leave
// the assets deferred until a date computed from a history just disclaimed.
// Both move together, and the attempt timestamps are deliberately left alone —
// what was asked and when is a fact; only the conclusion drawn from it is
// being withdrawn. Unasked deferrals end at the same instant: a reset means
// "ask now", and the operator resetting after fixing a binding should not wait
// a day for it. An asset held by both is freed once.
func (s *MarketDataStore) ResetPriceAttempts(ctx context.Context, sourceID string, at time.Time) (int64, error) {
	if sourceID == "" {
		return 0, fmt.Errorf("%w: source_id is required", store.ErrInvalidArgument)
	}
	if at.IsZero() {
		at = time.Now()
	}

	var freed int64
	err := s.pool.QueryRow(ctx, `
		WITH attempts AS (
			UPDATE price_fetch_attempts
			SET misses = 0, next_attempt_at = $2::timestamptz
			WHERE source_id = $1 AND (misses > 0 OR next_attempt_at > $2::timestamptz)
			RETURNING asset_id
		), unasked AS (
			UPDATE price_unasked_deferrals
			SET reconsider_at = $2::timestamptz
			WHERE source_id = $1 AND reconsider_at > $2::timestamptz
			RETURNING asset_id
		)
		SELECT count(*) FROM (SELECT asset_id FROM attempts UNION SELECT asset_id FROM unasked) freed`,
		sourceID, at).Scan(&freed)
	if err != nil {
		return 0, fmt.Errorf("failed to reset price attempts: %w", err)
	}
	return freed, nil
}

// CreatePrice creates a new price record. A row already held unchanged is
// returned as if written; CreatePrices is the call that tells the two apart.
func (s *MarketDataStore) CreatePrice(ctx context.Context, price *entity.StoredPrice) (*entity.StoredPrice, error) {
	stored, _, err := s.createPrice(ctx, price)
	return stored, err
}

// createPrice writes one price and reports whether this call inserted the row
// (false: it was already held, see priceAlreadyHeld). The answer comes from the
// INSERT itself, so concurrent writers of one row see exactly one true.
func (s *MarketDataStore) createPrice(ctx context.Context, price *entity.StoredPrice) (stored *entity.StoredPrice, inserted bool, err error) {
	if price == nil {
		return nil, false, fmt.Errorf("%w: price is required", store.ErrInvalidArgument)
	}
	if price.AssetID == "" || price.BaseAssetID == "" || price.SourceID == "" {
		return nil, false, fmt.Errorf("%w: asset_id, base_asset_id, and source_id are required", store.ErrInvalidArgument)
	}
	if !isValidUUID(price.AssetID) {
		return nil, false, fmt.Errorf("%w: invalid asset_id format", store.ErrInvalidArgument)
	}
	if !isValidUUID(price.BaseAssetID) {
		return nil, false, fmt.Errorf("%w: invalid base_asset_id format", store.ErrInvalidArgument)
	}

	id, err := uuid.NewV7()
	if err != nil {
		return nil, false, fmt.Errorf("failed to generate ID: %w", err)
	}
	price.ID = id.String()

	if price.Timestamp.IsZero() {
		price.Timestamp = time.Now()
	}

	query := `
		INSERT INTO prices (id, source_id, asset_id, base_asset_id, interval, decimals, last, open, high, low, close, volume, market_cap, timestamp, provenance)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
		ON CONFLICT (asset_id, source_id, timestamp, base_asset_id) DO NOTHING
		RETURNING timestamp`

	err = s.pool.QueryRow(ctx, query,
		price.ID,
		price.SourceID,
		price.AssetID,
		price.BaseAssetID,
		price.Interval,
		price.Decimals,
		price.Last,
		price.Open,
		price.High,
		price.Low,
		price.Close,
		price.Volume,
		price.MarketCap,
		price.Timestamp,
		provenanceValue(price.Provenance),
	).Scan(&price.Timestamp)
	if errors.Is(err, pgx.ErrNoRows) {
		held, err := s.priceAlreadyHeld(ctx, price)
		return held, false, err
	}
	if err != nil {
		if cerr := constraintErrorf(err, "price constraint failed: %v", err); cerr != nil {
			return nil, false, cerr
		}
		return nil, false, fmt.Errorf("failed to create price: %w", err)
	}

	return price, true, nil
}

// priceAlreadyHeld settles a write that found its (asset, source, instant, pair)
// taken. Sources whose observation time does not move between sweeps — a daily
// fixing, a quote dated by its trade or session — re-deliver the same row every
// hour, and that is a normal outcome: the held row is returned as if written.
// A held row stating a different price is a contradiction between two readings
// of one instant and stays a constraint error.
func (s *MarketDataStore) priceAlreadyHeld(ctx context.Context, price *entity.StoredPrice) (*entity.StoredPrice, error) {
	held := *price
	err := s.pool.QueryRow(ctx, `
		SELECT id, decimals, last, timestamp
		FROM prices
		WHERE asset_id = $1 AND source_id = $2 AND timestamp = $3 AND base_asset_id = $4`,
		price.AssetID, price.SourceID, price.Timestamp, price.BaseAssetID,
	).Scan(&held.ID, &held.Decimals, &held.Last, &held.Timestamp)
	if err != nil {
		return nil, fmt.Errorf("failed to read the price held for this instant: %w", err)
	}

	if !scaledPrice(&held).Equal(scaledPrice(price)) {
		return nil, fmt.Errorf("%w: %s already holds a different price for %s at %s",
			store.ErrConstraint, price.SourceID, price.AssetID, price.Timestamp.Format(time.RFC3339))
	}
	return &held, nil
}

// scaledPrice compares prices across rows that may carry different decimals.
func scaledPrice(p *entity.StoredPrice) decimal.Decimal {
	return p.Last.Shift(-int32(p.Decimals)) // #nosec G115 -- decimals is a small scale factor
}

// CreatePrices creates multiple prices in bulk and reports how many rows this
// call inserted and how many it found already held unchanged (see
// priceAlreadyHeld). The two are separate so a caller can tell what it added
// from what was there; a sweep re-delivering a daily fixing reports it held.
// Individual failures are counted in neither and returned as a combined error
// so callers can surface partial success instead of silently dropping records.
func (s *MarketDataStore) CreatePrices(ctx context.Context, prices []*entity.StoredPrice) (inserted, held int, err error) {
	var errs []string
	for _, p := range prices {
		_, wrote, werr := s.createPrice(ctx, p)
		switch {
		case werr != nil:
			errs = append(errs, fmt.Sprintf("%s/%s: %v", p.AssetID, p.BaseAssetID, werr))
		case wrote:
			inserted++
		default:
			held++
		}
	}
	if len(errs) > 0 {
		return inserted, held, fmt.Errorf("%d price(s) failed: %s", len(errs), strings.Join(errs, "; "))
	}
	return inserted, held, nil
}

// GetLatestPrice returns the most recent price for asset/base/source. Two rows
// at the same instant (two sources, or two bases with no base filter) are
// settled by id, so the answer is the same on every read and LatestPrices,
// which orders the same way, cannot pick the other one.
func (s *MarketDataStore) GetLatestPrice(ctx context.Context, assetID, baseAssetID, sourceID string) (*entity.StoredPrice, error) {
	if assetID == "" {
		return nil, fmt.Errorf("%w: asset_id is required", store.ErrInvalidArgument)
	}

	// base_asset_id and source_id are optional filters: empty means "any". Omitting
	// base_asset_id yields the asset's latest price in whatever pair it trades against,
	// which portfolio valuation uses to convert via cross rates.
	args := []any{assetID}
	filters := ""
	if baseAssetID != "" {
		args = append(args, baseAssetID)
		filters += fmt.Sprintf(" AND base_asset_id = $%d", len(args))
	}
	if sourceID != "" {
		args = append(args, sourceID)
		filters += fmt.Sprintf(" AND source_id = $%d", len(args))
	}

	query := fmt.Sprintf(`
		SELECT id, source_id, asset_id, base_asset_id, interval, decimals, last, open, high, low, close, volume, market_cap, timestamp, provenance
		FROM prices
		WHERE asset_id = $1%s
		ORDER BY timestamp DESC, id DESC
		LIMIT 1`, filters)

	var price entity.StoredPrice
	var provenance *string
	err := s.pool.QueryRow(ctx, query, args...).Scan(
		&price.ID,
		&price.SourceID,
		&price.AssetID,
		&price.BaseAssetID,
		&price.Interval,
		&price.Decimals,
		&price.Last,
		&price.Open,
		&price.High,
		&price.Low,
		&price.Close,
		&price.Volume,
		&price.MarketCap,
		&price.Timestamp,
		&provenance,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%w: price not found", store.ErrNotFound)
		}
		return nil, fmt.Errorf("failed to get latest price: %w", err)
	}
	price.Provenance = readProvenance(provenance)

	return &price, nil
}

// LatestPrices answers GetLatestPrice (any source) for a set of pairs in one
// round trip. Each pair runs the same predicate, order and limit as the
// single-pair query, as a lateral subquery, so a pair cannot get a different
// row from the set than it gets alone; a batch of hundreds of pairs costs one
// query instead of one each.
func (s *MarketDataStore) LatestPrices(ctx context.Context, pairs []marketdata.PricePair) ([]*entity.StoredPrice, error) {
	out := make([]*entity.StoredPrice, len(pairs))
	if len(pairs) == 0 {
		return out, nil
	}
	assets := make([]string, len(pairs))
	bases := make([]*string, len(pairs)) // NULL: any base
	for i, p := range pairs {
		if p.AssetID == "" {
			return nil, fmt.Errorf("%w: pair %d: asset_id is required", store.ErrInvalidArgument, i)
		}
		assets[i] = p.AssetID
		if p.BaseAssetID != "" {
			bases[i] = &pairs[i].BaseAssetID
		}
	}

	rows, err := s.pool.Query(ctx, `
		SELECT w.ord, p.id, p.source_id, p.asset_id, p.base_asset_id, p.interval, p.decimals, p.last,
			p.open, p.high, p.low, p.close, p.volume, p.market_cap, p.timestamp, p.provenance
		FROM unnest($1::uuid[], $2::uuid[]) WITH ORDINALITY AS w(asset_id, base_asset_id, ord)
		CROSS JOIN LATERAL (
			SELECT id, source_id, asset_id, base_asset_id, interval, decimals, last, open, high, low, close, volume, market_cap, timestamp, provenance
			FROM prices
			WHERE asset_id = w.asset_id AND (w.base_asset_id IS NULL OR base_asset_id = w.base_asset_id)
			ORDER BY timestamp DESC, id DESC
			LIMIT 1
		) p`, assets, bases)
	if err != nil {
		return nil, fmt.Errorf("failed to get latest prices: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			ord        int64
			price      entity.StoredPrice
			provenance *string
		)
		if err := rows.Scan(
			&ord,
			&price.ID,
			&price.SourceID,
			&price.AssetID,
			&price.BaseAssetID,
			&price.Interval,
			&price.Decimals,
			&price.Last,
			&price.Open,
			&price.High,
			&price.Low,
			&price.Close,
			&price.Volume,
			&price.MarketCap,
			&price.Timestamp,
			&provenance,
		); err != nil {
			return nil, fmt.Errorf("failed to scan latest price: %w", err)
		}
		if ord < 1 || ord > int64(len(out)) {
			return nil, fmt.Errorf("latest prices: ordinal %d outside %d pairs", ord, len(out))
		}
		price.Provenance = readProvenance(provenance)
		out[ord-1] = &price
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to get latest prices: %w", err)
	}
	return out, nil
}

// GetPriceInForce returns the pair's last price at or before at, from any source,
// that is not older than notBefore. Two rows at the same instant are settled by
// id, as GetLatestPrice settles them.
//
// It asks each source of the asset by itself: the index leads with (asset_id,
// source_id), so without a source the time range is a filter over every price the
// asset ever had, and with one it is a seek.
func (s *MarketDataStore) GetPriceInForce(ctx context.Context, assetID, baseAssetID string, at, notBefore time.Time) (*entity.StoredPrice, error) {
	if assetID == "" || baseAssetID == "" {
		return nil, fmt.Errorf("%w: asset_id and base_asset_id are required", store.ErrInvalidArgument)
	}

	var price entity.StoredPrice
	var provenance *string
	err := s.pool.QueryRow(ctx, `
		WITH RECURSIVE sources AS (
			(SELECT source_id FROM prices WHERE asset_id = $1 ORDER BY source_id LIMIT 1)
			UNION ALL
			SELECT (SELECT n.source_id FROM prices n WHERE n.asset_id = $1 AND n.source_id > sources.source_id ORDER BY n.source_id LIMIT 1)
			FROM sources
			WHERE sources.source_id IS NOT NULL
		)
		SELECT p.id, p.source_id, p.asset_id, p.base_asset_id, p.interval, p.decimals, p.last,
			p.open, p.high, p.low, p.close, p.volume, p.market_cap, p.timestamp, p.provenance
		FROM sources
		CROSS JOIN LATERAL (
			SELECT id, source_id, asset_id, base_asset_id, interval, decimals, last, open, high, low, close, volume, market_cap, timestamp, provenance
			FROM prices
			WHERE asset_id = $1 AND source_id = sources.source_id AND base_asset_id = $2 AND timestamp <= $3 AND timestamp >= $4
			ORDER BY timestamp DESC, id DESC
			LIMIT 1
		) p
		ORDER BY p.timestamp DESC, p.id DESC
		LIMIT 1`, assetID, baseAssetID, at, notBefore).Scan(
		&price.ID,
		&price.SourceID,
		&price.AssetID,
		&price.BaseAssetID,
		&price.Interval,
		&price.Decimals,
		&price.Last,
		&price.Open,
		&price.High,
		&price.Low,
		&price.Close,
		&price.Volume,
		&price.MarketCap,
		&price.Timestamp,
		&provenance,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%w: no price in force at %s", store.ErrNotFound, at)
		}
		return nil, fmt.Errorf("failed to get price in force: %w", err)
	}
	price.Provenance = readProvenance(provenance)

	return &price, nil
}

// GetFirstPriceAfter returns the earliest stored price for assetID/baseAssetID at or after `after`.
func (s *MarketDataStore) GetFirstPriceAfter(ctx context.Context, assetID, baseAssetID string, after time.Time) (*entity.StoredPrice, error) {
	if assetID == "" || baseAssetID == "" {
		return nil, fmt.Errorf("%w: asset_id and base_asset_id are required", store.ErrInvalidArgument)
	}

	query := `
		SELECT id, source_id, asset_id, base_asset_id, interval, decimals, last, open, high, low, close, volume, market_cap, timestamp, provenance
		FROM prices
		WHERE asset_id = $1 AND base_asset_id = $2 AND timestamp >= $3
		ORDER BY timestamp ASC
		LIMIT 1`

	var price entity.StoredPrice
	var provenance *string
	err := s.pool.QueryRow(ctx, query, assetID, baseAssetID, after).Scan(
		&price.ID,
		&price.SourceID,
		&price.AssetID,
		&price.BaseAssetID,
		&price.Interval,
		&price.Decimals,
		&price.Last,
		&price.Open,
		&price.High,
		&price.Low,
		&price.Close,
		&price.Volume,
		&price.MarketCap,
		&price.Timestamp,
		&provenance,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%w: price not found after %s", store.ErrNotFound, after)
		}
		return nil, fmt.Errorf("failed to get first price after: %w", err)
	}
	price.Provenance = readProvenance(provenance)

	return &price, nil
}

// ListPriceHistory returns prices for an asset/base in a time range with pagination.
func (s *MarketDataStore) ListPriceHistory(ctx context.Context, opts marketdata.ListPriceHistoryOpts) ([]*entity.StoredPrice, string, error) {
	if opts.AssetID == "" || opts.BaseAssetID == "" {
		return nil, "", fmt.Errorf("%w: asset_id and base_asset_id are required", store.ErrInvalidArgument)
	}

	limit := pageLimit(opts.PageSize)

	args := []any{opts.AssetID, opts.BaseAssetID}
	argIdx := 3
	whereClauses := []string{"asset_id = $1", "base_asset_id = $2"}

	if opts.SourceID != "" {
		whereClauses = append(whereClauses, fmt.Sprintf("source_id = $%d", argIdx))
		args = append(args, opts.SourceID)
		argIdx++
	}

	if opts.From != nil {
		whereClauses = append(whereClauses, fmt.Sprintf("timestamp >= $%d", argIdx))
		args = append(args, *opts.From)
		argIdx++
	}

	if opts.To != nil {
		whereClauses = append(whereClauses, fmt.Sprintf("timestamp <= $%d", argIdx))
		args = append(args, *opts.To)
		argIdx++
	}

	if opts.PageToken != "" {
		cursor, err := decodePriceCursor(opts.PageToken)
		if err != nil {
			return nil, "", err
		}
		whereClauses = append(whereClauses, fmt.Sprintf("(timestamp, id) > ($%d, $%d::uuid)", argIdx, argIdx+1))
		args = append(args, cursor.Timestamp, cursor.ID)
		argIdx += 2
	}

	query := fmt.Sprintf(`
		SELECT id, source_id, asset_id, base_asset_id, interval, decimals, last, open, high, low, close, volume, market_cap, timestamp, provenance
		FROM prices
		WHERE %s
		ORDER BY timestamp, id
		LIMIT $%d`,
		strings.Join(whereClauses, " AND "), argIdx)
	args = append(args, limit+1)

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, "", fmt.Errorf("failed to list price history: %w", err)
	}
	defer rows.Close()

	prices := make([]*entity.StoredPrice, 0, limit)
	for rows.Next() {
		var price entity.StoredPrice
		var provenance *string
		if err := rows.Scan(
			&price.ID,
			&price.SourceID,
			&price.AssetID,
			&price.BaseAssetID,
			&price.Interval,
			&price.Decimals,
			&price.Last,
			&price.Open,
			&price.High,
			&price.Low,
			&price.Close,
			&price.Volume,
			&price.MarketCap,
			&price.Timestamp,
			&provenance,
		); err != nil {
			return nil, "", fmt.Errorf("failed to scan price: %w", err)
		}
		price.Provenance = readProvenance(provenance)
		prices = append(prices, &price)
	}

	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("failed to iterate prices: %w", err)
	}

	var nextPageToken string
	if len(prices) > limit {
		lastPrice := prices[limit-1]
		prices = prices[:limit]
		nextPageToken = encodePriceCursor(priceCursor{Timestamp: lastPrice.Timestamp, ID: lastPrice.ID})
	}

	return prices, nextPageToken, nil
}

// priceCursor is the row a page ended on. The id is part of it because two
// sources may price a pair at the same instant.
type priceCursor struct {
	Timestamp time.Time `json:"t"`
	ID        string    `json:"id"`
}

func encodePriceCursor(c priceCursor) string {
	raw, _ := json.Marshal(c) // a stored timestamp and a string cannot fail to marshal
	return base64.StdEncoding.EncodeToString(raw)
}

// decodePriceCursor reads the position a page ended on. Anything else is
// ErrInvalidArgument, including the older token that held only a timestamp: it
// cannot say which rows of that instant were already sent, so continuing from
// it would lose rows or repeat them without a word.
func decodePriceCursor(token string) (priceCursor, error) {
	raw, err := base64.StdEncoding.DecodeString(token)
	if err != nil {
		return priceCursor{}, fmt.Errorf("%w: page_token is not a cursor, start from the first page", store.ErrInvalidArgument)
	}
	var c priceCursor
	if err := json.Unmarshal(raw, &c); err != nil || c.Timestamp.IsZero() {
		return priceCursor{}, fmt.Errorf("%w: page_token is not a cursor, start from the first page", store.ErrInvalidArgument)
	}
	id, err := uuid.Parse(c.ID)
	if err != nil {
		return priceCursor{}, fmt.Errorf("%w: page_token is not a cursor, start from the first page", store.ErrInvalidArgument)
	}
	c.ID = id.String() // the parser also takes spellings the database's cast refuses
	return c, nil
}

// DeletePrice deletes a price record by ID.
func (s *MarketDataStore) DeletePrice(ctx context.Context, id string) error {
	if id == "" {
		return fmt.Errorf("%w: price ID is required", store.ErrInvalidArgument)
	}
	if !isValidUUID(id) {
		return fmt.Errorf("%w: invalid price ID format", store.ErrInvalidArgument)
	}

	result, err := s.pool.Exec(ctx, "DELETE FROM prices WHERE id = $1", id)
	if err != nil {
		return fmt.Errorf("failed to delete price: %w", err)
	}

	if result.RowsAffected() == 0 {
		return fmt.Errorf("%w: price with ID %s", store.ErrNotFound, id)
	}

	return nil
}

// DeletePrices deletes price records by criteria.
func (s *MarketDataStore) DeletePrices(ctx context.Context, opts marketdata.DeletePricesOpts) error {
	args := []any{}
	argIdx := 1
	whereClauses := []string{}

	if opts.AssetID != "" {
		if !isValidUUID(opts.AssetID) {
			return fmt.Errorf("%w: invalid asset_id format", store.ErrInvalidArgument)
		}
		whereClauses = append(whereClauses, fmt.Sprintf("asset_id = $%d", argIdx))
		args = append(args, opts.AssetID)
		argIdx++
	}

	if opts.BaseAssetID != "" {
		whereClauses = append(whereClauses, fmt.Sprintf("base_asset_id = $%d", argIdx))
		args = append(args, opts.BaseAssetID)
		argIdx++
	}

	if opts.SourceID != "" {
		whereClauses = append(whereClauses, fmt.Sprintf("source_id = $%d", argIdx))
		args = append(args, opts.SourceID)
		argIdx++
	}

	if opts.From != nil {
		whereClauses = append(whereClauses, fmt.Sprintf("timestamp >= $%d", argIdx))
		args = append(args, *opts.From)
		argIdx++
	}

	if opts.To != nil {
		whereClauses = append(whereClauses, fmt.Sprintf("timestamp <= $%d", argIdx))
		args = append(args, *opts.To)
	}

	if len(whereClauses) == 0 {
		return fmt.Errorf("%w: at least one filter criteria is required", store.ErrInvalidArgument)
	}

	result, err := s.pool.Exec(ctx, fmt.Sprintf(`DELETE FROM prices WHERE %s`, strings.Join(whereClauses, " AND ")), args...)
	if err != nil {
		return fmt.Errorf("failed to delete prices: %w", err)
	}

	if result.RowsAffected() == 0 {
		return fmt.Errorf("%w: no prices matching criteria found", store.ErrNotFound)
	}

	return nil
}

// Helper functions

func isValidUUID(s string) bool {
	_, err := uuid.Parse(s)
	return err == nil
}

func assetTypeToString(t entity.AssetType) string {
	switch t {
	case entity.AssetTypeCryptocurrency:
		return "cryptocurrency"
	case entity.AssetTypeStock:
		return "stock"
	case entity.AssetTypeBond:
		return "bond"
	case entity.AssetTypeCommodity:
		return "commodity"
	case entity.AssetTypeForex:
		return "forex"
	case entity.AssetTypeFund:
		return "fund"
	default:
		return "unspecified"
	}
}

func stringToAssetType(s string) entity.AssetType {
	switch s {
	case "cryptocurrency":
		return entity.AssetTypeCryptocurrency
	case "stock":
		return entity.AssetTypeStock
	case "bond":
		return entity.AssetTypeBond
	case "commodity":
		return entity.AssetTypeCommodity
	case "forex":
		return entity.AssetTypeForex
	case "fund":
		return entity.AssetTypeFund
	default:
		return entity.AssetTypeUnspecified
	}
}

// PricingStatus aggregates the attempt log per asset.
//
// The aggregate is what makes the answer meaningful: attempts are recorded per
// (asset, source), so "nothing priced this" is a statement about all of them at
// once, not about the row that happened to be read. bool_or is the whole test —
// one source succeeding anywhere in the history is enough for the asset to have
// a price row, and therefore enough for absence not to be the explanation.
func (s *MarketDataStore) PricingStatus(ctx context.Context, assetIDs []string) ([]*entity.AssetPricingStatus, error) {
	if len(assetIDs) == 0 {
		return nil, nil
	}

	const query = `
		SELECT asset_id,
		       bool_or(succeeded_at IS NOT NULL) AS ever_priced,
		       min(attempted_at) AS first_asked_at,
		       max(attempted_at) AS last_asked_at,
		       count(DISTINCT source_id) AS sources_asked
		FROM price_fetch_attempts
		WHERE asset_id = ANY($1)
		GROUP BY asset_id`

	rows, err := s.pool.Query(ctx, query, assetIDs)
	if err != nil {
		return nil, fmt.Errorf("failed to read pricing status: %w", err)
	}
	defer rows.Close()

	out := make([]*entity.AssetPricingStatus, 0, len(assetIDs))
	for rows.Next() {
		var st entity.AssetPricingStatus
		var sources int64
		if err := rows.Scan(&st.AssetID, &st.EverPriced, &st.FirstAskedAt, &st.LastAskedAt, &sources); err != nil {
			return nil, fmt.Errorf("failed to scan pricing status: %w", err)
		}
		st.SourcesAsked = uint32(sources) // #nosec G115 -- count of sources, bounded by the provider registry
		out = append(out, &st)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate pricing status: %w", err)
	}
	return out, nil
}

// PriceCoverage reads price_fetch_attempts, one row per asset and source, and
// never prices, which grows with every sweep.
func (s *MarketDataStore) PriceCoverage(ctx context.Context, sources, excludeVerdicts []string, freshSince time.Time) (*marketdata.PriceCoverage, error) {
	// The grouping sets give one row per source and one per asset, in one scan;
	// the outer query folds the asset rows into two counts.
	const query = `
		SELECT source_id, max(last), count(*), count(*) FILTER (WHERE last >= $3)
		FROM (
			SELECT f.source_id, f.asset_id, max(f.succeeded_at) AS last
			FROM price_fetch_attempts f
			JOIN assets a ON a.id = f.asset_id
			WHERE f.succeeded_at IS NOT NULL
			  AND f.source_id = ANY($1)
			  AND a.identity_verdict <> ALL($2)
			GROUP BY GROUPING SETS ((f.source_id), (f.asset_id))
		) g
		GROUP BY source_id`

	rows, err := s.pool.Query(ctx, query, nonNil(sources), nonNil(excludeVerdicts), freshSince)
	if err != nil {
		return nil, fmt.Errorf("failed to read price coverage: %w", err)
	}
	defer rows.Close()

	out := &marketdata.PriceCoverage{LastSuccess: map[string]time.Time{}}
	for rows.Next() {
		var source *string // NULL on the row that counts assets
		var last time.Time
		var total, fresh int64
		if err := rows.Scan(&source, &last, &total, &fresh); err != nil {
			return nil, fmt.Errorf("failed to scan price coverage: %w", err)
		}
		if source == nil {
			out.EverPriced, out.Fresh = total, fresh
			continue
		}
		out.LastSuccess[*source] = last
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate price coverage: %w", err)
	}
	return out, nil
}

// contestedWhere is the contest predicate over the assets row aliased a, with
// verdicts the placeholder of the quarantine verdicts (personal-avm.1). The one
// definition behind both ContestedAssets and the sweep's selection, so what is
// withheld and what is disclosed as withheld cannot drift apart.
//
// An asset is contested when another live asset claims its (symbol, market)
// outside contract markets, unless it is the incumbent: the oldest claimant
// that has ever been priced. The incumbent keeps its price because the
// catalogue is shared, so a newcomer must not be able to silence a price every
// other holder depends on (who may add a row at all is marketdata's
// mayCreateAsset, personal-a483); a twin cannot grow
// into an incumbent either, since a contested asset is never asked. Symbols are
// stored normalized, so equality is the case-insensitive comparison, and the
// unique (symbol, market, type) index leaves type as all two claimants differ by.
func contestedWhere(verdicts string) string {
	claimant := func(alias string) string {
		return fmt.Sprintf(`%[1]s.symbol = a.symbol AND %[1]s.market = a.market
		    AND %[1]s.id <> a.id AND %[1]s.identity_verdict <> ALL(%[2]s)`, alias, verdicts)
	}
	return fmt.Sprintf(`(NOT %[4]s
		AND a.identity_verdict <> ALL(%[1]s)
		AND EXISTS (SELECT 1 FROM assets b WHERE %[2]s)
		AND NOT (
		    EXISTS (SELECT 1 FROM prices p WHERE p.asset_id = a.id)
		    AND NOT EXISTS (
		        SELECT 1 FROM assets c WHERE %[3]s
		          AND (c.created_at, c.id) < (a.created_at, a.id)
		          AND EXISTS (SELECT 1 FROM prices pc WHERE pc.asset_id = c.id))))`,
		verdicts, claimant("b"), claimant("c"), onchainSQL("a.market"))
}

// nonNil binds an absent verdict list as an empty array: a nil slice binds as
// NULL, and x <> ALL(NULL) is NULL, which would count no claimant at all.
func nonNil(verdicts []string) []string {
	if verdicts == nil {
		return []string{}
	}
	return verdicts
}

// ContestedAssets reports which of the given assets are contested; see
// contestedWhere.
func (s *MarketDataStore) ContestedAssets(ctx context.Context, assetIDs []string, excludeVerdicts []string) (map[string]bool, error) {
	if len(assetIDs) == 0 {
		return nil, nil
	}
	query := `SELECT a.id FROM assets a WHERE a.id = ANY($1::uuid[]) AND ` + contestedWhere("$2")
	rows, err := s.pool.Query(ctx, query, assetIDs, nonNil(excludeVerdicts))
	if err != nil {
		return nil, fmt.Errorf("failed to find contested assets: %w", err)
	}
	defer rows.Close()

	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("failed to scan contested asset: %w", err)
		}
		out[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate contested assets: %w", err)
	}
	return out, nil
}

// escapeLike makes user text literal inside a LIKE pattern: % and _ are
// wildcards there, and a search for "USD_T" must not match "USDXT".
func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}
