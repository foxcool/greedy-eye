package postgres

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ledgerExternalRefIndex is the unique index on (account_id, source,
// external_ref) — schema.hcl. Hitting it means the event is already recorded.
const ledgerExternalRefIndex = "ledger_events_external_ref"

// CreateLedgerEvent writes the event and its legs in one transaction: an
// event without its legs, or with half of them, would misstate what moved.
func (s *PortfolioStore) CreateLedgerEvent(ctx context.Context, e *entity.LedgerEvent) (*entity.LedgerEvent, error) {
	if e == nil {
		return nil, fmt.Errorf("%w: ledger event is required", store.ErrInvalidArgument)
	}
	if err := e.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", store.ErrInvalidArgument, err)
	}
	if !isValidUUID(e.AccountID) {
		return nil, fmt.Errorf("%w: invalid account ID format", store.ErrInvalidArgument)
	}

	id, err := uuid.NewV7()
	if err != nil {
		return nil, fmt.Errorf("failed to generate ID: %w", err)
	}
	e.ID = id.String()
	raw := e.Raw
	if len(raw) == 0 {
		raw = []byte("{}")
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op once committed

	err = tx.QueryRow(ctx, `
		INSERT INTO ledger_events (id, account_id, kind, income_kind, payer_asset_id, executed_at, external_ref, source, import_id, raw, counterparty, expense_kind, category_id, payee, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, NOW(), NOW())
		RETURNING created_at, updated_at`,
		e.ID, e.AccountID, string(e.Kind), nullableString(string(e.IncomeKind)), nullableString(e.PayerAssetID), e.ExecutedAt,
		nullableString(e.ExternalRef), e.Source, nullableString(e.ImportID), raw,
		nullableString(e.Counterparty), nullableString(string(e.ExpenseKind)), nullableString(e.CategoryID),
		nullableString(e.Payee),
	).Scan(&e.CreatedAt, &e.UpdatedAt)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == uniqueViolation && pgErr.ConstraintName == ledgerExternalRefIndex {
			return nil, fmt.Errorf("%w: ledger event %q from %s", store.ErrAlreadyExists, e.ExternalRef, e.Source)
		}
		if cerr := constraintErrorf(err, "%v", err); cerr != nil {
			return nil, cerr
		}
		return nil, fmt.Errorf("failed to create ledger event: %w", err)
	}

	for i := range e.Legs {
		leg := &e.Legs[i]
		legID, err := uuid.NewV7()
		if err != nil {
			return nil, fmt.Errorf("failed to generate ID: %w", err)
		}
		leg.ID, leg.EventID = legID.String(), e.ID
		if _, err := tx.Exec(ctx, `
			INSERT INTO ledger_legs (id, event_id, asset_id, direction, role, amount, decimals, chain)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			leg.ID, leg.EventID, leg.AssetID, string(leg.Direction), string(leg.Role), leg.Amount, leg.Decimals,
			nullableString(leg.Chain),
		); err != nil {
			if cerr := constraintErrorf(err, "leg %d: %v", i, err); cerr != nil {
				return nil, cerr
			}
			return nil, fmt.Errorf("failed to create ledger leg %d: %w", i, err)
		}
	}

	if e.ExternalRef != "" {
		if err := replaceSkippedOutflows(ctx, tx, e.AccountID, e.Source, e.ExternalRef, e.SkippedOutflows); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}
	return e, nil
}

// replaceSkippedOutflows makes skipped the whole of what is recorded as skipped
// for one transaction, so a repeated read counts nothing twice.
func replaceSkippedOutflows(ctx context.Context, tx pgx.Tx, accountID, source, externalRef string, skipped []entity.SkippedOutflow) error {
	if _, err := tx.Exec(ctx, `
		DELETE FROM ledger_skipped_outflows
		WHERE account_id = $1 AND source = $2 AND external_ref = $3`, accountID, source, externalRef); err != nil {
		return fmt.Errorf("failed to clear skipped outflows: %w", err)
	}
	return insertSkippedOutflows(ctx, tx, accountID, source, externalRef, skipped)
}

// insertSkippedOutflows adds what is not recorded yet.
func insertSkippedOutflows(ctx context.Context, tx pgx.Tx, accountID, source, externalRef string, skipped []entity.SkippedOutflow) error {
	for _, o := range skipped {
		if _, err := tx.Exec(ctx, `
			INSERT INTO ledger_skipped_outflows (account_id, source, external_ref, movement_id, chain, executed_at, counterparty)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT DO NOTHING`,
			accountID, source, externalRef, o.MovementID, o.Chain, nullableTime(o.ExecutedAt), nullableString(o.Counterparty),
		); err != nil {
			if cerr := constraintErrorf(err, "%v", err); cerr != nil {
				return cerr
			}
			return fmt.Errorf("failed to record skipped outflow %s: %w", o.MovementID, err)
		}
	}
	return nil
}

// SaveSkippedOutflows records what was skipped of a transaction that has no
// event. One that has an event is left alone: what its event lacks was written
// with it.
func (s *PortfolioStore) SaveSkippedOutflows(ctx context.Context, accountID, source, externalRef string, skipped []entity.SkippedOutflow) error {
	if !isValidUUID(accountID) || !entity.ValidLedgerSource(source) || externalRef == "" {
		return fmt.Errorf("%w: skipped outflows need an account, a source and a ref", store.ErrInvalidArgument)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op once committed

	var recorded bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM ledger_events WHERE account_id = $1 AND source = $2 AND external_ref = $3)`,
		accountID, source, externalRef).Scan(&recorded); err != nil {
		return fmt.Errorf("failed to look up ledger event ref: %w", err)
	}
	if recorded {
		return fmt.Errorf("%w: ledger event %q from %s", store.ErrAlreadyExists, externalRef, source)
	}
	if err := replaceSkippedOutflows(ctx, tx, accountID, source, externalRef, skipped); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// AddSkippedOutflows records movements the account's recorded event lacks.
func (s *PortfolioStore) AddSkippedOutflows(ctx context.Context, accountID, source, externalRef string, skipped []entity.SkippedOutflow) error {
	if !isValidUUID(accountID) || !entity.ValidLedgerSource(source) || externalRef == "" {
		return fmt.Errorf("%w: skipped outflows need an account, a source and a ref", store.ErrInvalidArgument)
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		return insertSkippedOutflows(ctx, tx, accountID, source, externalRef, skipped)
	})
}

// LedgerEventRaw reads the raw of one event by its ref.
func (s *PortfolioStore) LedgerEventRaw(ctx context.Context, accountID, source, externalRef string) (json.RawMessage, error) {
	if !isValidUUID(accountID) {
		return nil, fmt.Errorf("%w: invalid account ID format", store.ErrInvalidArgument)
	}
	var raw []byte
	err := s.pool.QueryRow(ctx, `
		SELECT raw FROM ledger_events WHERE account_id = $1 AND source = $2 AND external_ref = $3`,
		accountID, source, externalRef).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: ledger event %q from %s", store.ErrNotFound, externalRef, source)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read ledger event raw: %w", err)
	}
	return raw, nil
}

// LedgerEventLegs reads the legs of one event by its ref. Every event has one.
func (s *PortfolioStore) LedgerEventLegs(ctx context.Context, accountID, source, externalRef string) ([]entity.LedgerLeg, error) {
	if !isValidUUID(accountID) {
		return nil, fmt.Errorf("%w: invalid account ID format", store.ErrInvalidArgument)
	}
	rows, err := s.pool.Query(ctx, `
		SELECT l.asset_id::text, l.direction, l.amount, l.decimals
		FROM ledger_legs l JOIN ledger_events e ON e.id = l.event_id
		WHERE e.account_id = $1 AND e.source = $2 AND e.external_ref = $3
		ORDER BY l.id`, accountID, source, externalRef)
	if err != nil {
		return nil, fmt.Errorf("failed to read ledger event legs: %w", err)
	}
	legs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (entity.LedgerLeg, error) {
		var l entity.LedgerLeg
		var dir string
		err := row.Scan(&l.AssetID, &dir, &l.Amount, &l.Decimals)
		l.Direction = entity.LedgerDirection(dir)
		return l, err
	})
	if err != nil {
		return nil, fmt.Errorf("failed to read ledger event legs: %w", err)
	}
	if len(legs) == 0 {
		return nil, fmt.Errorf("%w: ledger event %q from %s", store.ErrNotFound, externalRef, source)
	}
	return legs, nil
}

// CountSkippedOutflows counts skipped outflows per UTC month, under the rules
// ListLedgerEvents picks the outflows of a spending report by.
func (s *PortfolioStore) CountSkippedOutflows(ctx context.Context, opts portfolio.SkippedOutflowOpts) (map[time.Time]int, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT date_trunc('month', o.executed_at AT TIME ZONE 'UTC') AT TIME ZONE 'UTC', count(*)
		FROM ledger_skipped_outflows o
		JOIN accounts a ON a.id = o.account_id
		WHERE (a.portfolio_id = ANY($1::uuid[]) OR (a.portfolio_id IS NULL AND a.user_id::text = $2))
		  AND (o.counterparty IS NULL OR o.counterparty <> ALL(COALESCE($3::text[], '{}')))
		  AND (o.executed_at IS NULL OR (o.executed_at >= $4 AND o.executed_at < $5))
		GROUP BY 1`,
		opts.In.PortfolioIDs, opts.In.WithoutPortfolioOf, opts.ExcludeCounterparties, opts.ExecutedFrom, opts.ExecutedTo)
	if err != nil {
		return nil, fmt.Errorf("failed to count skipped outflows: %w", err)
	}
	defer rows.Close()
	out := map[time.Time]int{}
	for rows.Next() {
		var month *time.Time
		var n int
		if err := rows.Scan(&month, &n); err != nil {
			return nil, fmt.Errorf("failed to scan skipped outflows: %w", err)
		}
		if month == nil {
			out[time.Time{}] = n
			continue
		}
		out[month.UTC()] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate skipped outflows: %w", err)
	}
	return out, nil
}

// ledgerPageToken is the keyset position after the last event of a page:
// events are ordered by (executed_at, id), and executed_at is not unique.
func ledgerPageToken(e *entity.LedgerEvent) string {
	return base64.StdEncoding.EncodeToString([]byte(e.ExecutedAt.UTC().Format(time.RFC3339Nano) + "|" + e.ID))
}

func parseLedgerPageToken(token string) (time.Time, string, error) {
	decoded, err := base64.StdEncoding.DecodeString(token)
	if err != nil {
		return time.Time{}, "", fmt.Errorf("%w: invalid page token", store.ErrInvalidArgument)
	}
	at, id, ok := strings.Cut(string(decoded), "|")
	if !ok || !isValidUUID(id) {
		return time.Time{}, "", fmt.Errorf("%w: invalid page token", store.ErrInvalidArgument)
	}
	t, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return time.Time{}, "", fmt.Errorf("%w: invalid page token", store.ErrInvalidArgument)
	}
	return t, id, nil
}

// ListLedgerEvents pages events oldest executed_at first, each with all its
// legs — an asset filter selects events, it does not cut legs off them.
func (s *PortfolioStore) ListLedgerEvents(ctx context.Context, opts portfolio.ListLedgerOpts) ([]*entity.LedgerEvent, string, error) {
	limit := pageLimit(opts.PageSize)

	var where []string
	var args []any
	arg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	// Scope by account owner, as holdings are.
	if opts.UserID != "" {
		where = append(where, "e.account_id IN (SELECT id FROM accounts WHERE user_id = "+arg(opts.UserID)+")")
	}
	if opts.SharedWith != "" {
		where = append(where, "e.account_id IN (SELECT a.id FROM accounts a JOIN portfolio_access x ON x.portfolio_id = a.portfolio_id WHERE x.user_id = "+arg(opts.SharedWith)+")")
	}
	if opts.AccountID != "" {
		if !isValidUUID(opts.AccountID) {
			return nil, "", fmt.Errorf("%w: invalid account ID format", store.ErrInvalidArgument)
		}
		where = append(where, "e.account_id = "+arg(opts.AccountID))
	}
	if opts.PortfolioID != "" {
		if !isValidUUID(opts.PortfolioID) {
			return nil, "", fmt.Errorf("%w: invalid portfolio ID format", store.ErrInvalidArgument)
		}
		where = append(where, "e.account_id IN (SELECT id FROM accounts WHERE portfolio_id = "+arg(opts.PortfolioID)+")")
	}
	if opts.In != nil {
		where = append(where, "e.account_id IN (SELECT id FROM accounts WHERE portfolio_id = ANY("+arg(opts.In.PortfolioIDs)+"::uuid[]) OR (portfolio_id IS NULL AND user_id::text = "+arg(opts.In.WithoutPortfolioOf)+"))")
	}
	if opts.Kind != "" {
		where = append(where, "e.kind = "+arg(string(opts.Kind)))
	}
	if opts.AssetID != "" {
		if !isValidUUID(opts.AssetID) {
			return nil, "", fmt.Errorf("%w: invalid asset ID format", store.ErrInvalidArgument)
		}
		where = append(where, "EXISTS (SELECT 1 FROM ledger_legs l WHERE l.event_id = e.id AND l.asset_id = "+arg(opts.AssetID)+")")
	}
	if opts.PayerAssetID != "" {
		if !isValidUUID(opts.PayerAssetID) {
			return nil, "", fmt.Errorf("%w: invalid payer asset ID format", store.ErrInvalidArgument)
		}
		where = append(where, "e.payer_asset_id = "+arg(opts.PayerAssetID))
	}
	if opts.PayerMissing {
		// The negation of the ledger_events_payer CHECK's right side.
		where = append(where, "e.payer_asset_id IS NULL AND e.kind = 'income' AND e.income_kind IS DISTINCT FROM 'tax'")
	}
	if opts.CounterpartyMissing {
		where = append(where, "e.counterparty IS NULL AND e.kind IN ('transfer_in', 'transfer_out')")
	}
	if opts.Payee != "" {
		// The collation is named because lower() folds only ASCII in a database
		// created with the C locale, and payees come in any script.
		where = append(where, `strpos(lower(e.payee COLLATE "und-x-icu"), lower(`+arg(opts.Payee)+`::text COLLATE "und-x-icu")) > 0`)
	}
	if len(opts.IDs) > 0 {
		for _, id := range opts.IDs {
			if !isValidUUID(id) {
				return nil, "", fmt.Errorf("%w: invalid event ID format", store.ErrInvalidArgument)
			}
		}
		where = append(where, "e.id = ANY("+arg(opts.IDs)+"::uuid[])")
	}
	if opts.UnclassifiedOutflows {
		where = append(where, "e.expense_kind IS NULL")
	}
	if opts.Outflows || opts.UnclassifiedOutflows {
		// Candidate outflows: no leg came in, so a swap or a protocol deposit is
		// not one, and an income event never is (a tax withheld is an outflow
		// counted by the income report). Mirrors
		// entity.LedgerEvent.IsOutflowCandidate.
		where = append(where,
			"e.kind <> 'income'",
			"NOT EXISTS (SELECT 1 FROM ledger_legs li WHERE li.event_id = e.id AND li.direction = 'in')",
		)
	}
	if len(opts.ExcludeCounterparties) > 0 {
		// A wallet transfer to an address the owner already holds is a transfer
		// to self, not a candidate. The addresses come from accounts.data
		// (encrypted), so they are handed in as a list rather than read here;
		// filtering in SQL keeps the page full, which a post-filter cannot.
		where = append(where, "(e.counterparty IS NULL OR e.counterparty <> ALL("+arg(opts.ExcludeCounterparties)+"::text[]))")
	}
	if len(opts.ExcludeUnclassifiedTo) > 0 {
		where = append(where, "(e.expense_kind IS NOT NULL OR e.counterparty IS NULL OR e.counterparty <> ALL("+arg(opts.ExcludeUnclassifiedTo)+"::text[]))")
	}
	if !opts.ExecutedFrom.IsZero() {
		where = append(where, "e.executed_at >= "+arg(opts.ExecutedFrom))
	}
	if !opts.ExecutedTo.IsZero() {
		where = append(where, "e.executed_at < "+arg(opts.ExecutedTo))
	}
	if opts.PageToken != "" {
		at, id, err := parseLedgerPageToken(opts.PageToken)
		if err != nil {
			return nil, "", err
		}
		where = append(where, fmt.Sprintf("(e.executed_at, e.id) > (%s, %s)", arg(at), arg(id)))
	}

	whereClause := ""
	if len(where) > 0 {
		whereClause = "WHERE " + strings.Join(where, " AND ")
	}
	query := fmt.Sprintf(`
		SELECT e.id, e.account_id, e.kind, e.income_kind, e.payer_asset_id, e.executed_at, e.external_ref, e.source, e.import_id, e.raw,
		       e.counterparty, e.expense_kind, e.category_id, e.arrival_event_id, e.arrival_confirmed_at, e.payee, e.created_at, e.updated_at
		FROM ledger_events e
		%s
		ORDER BY e.executed_at, e.id
		LIMIT %s`, whereClause, arg(limit+1))

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, "", fmt.Errorf("failed to list ledger events: %w", err)
	}
	defer rows.Close()

	events := make([]*entity.LedgerEvent, 0, limit)
	byID := map[string]*entity.LedgerEvent{}
	for rows.Next() {
		var e entity.LedgerEvent
		var kind string
		var externalRef, importID, incomeKind, payer, counterparty, expenseKind, categoryID, arrival, payee *string
		var arrivalConfirmed *time.Time
		if err := rows.Scan(&e.ID, &e.AccountID, &kind, &incomeKind, &payer, &e.ExecutedAt, &externalRef, &e.Source, &importID,
			&e.Raw, &counterparty, &expenseKind, &categoryID, &arrival, &arrivalConfirmed, &payee, &e.CreatedAt, &e.UpdatedAt); err != nil {
			return nil, "", fmt.Errorf("failed to scan ledger event: %w", err)
		}
		e.Kind = entity.LedgerEventKind(kind)
		if incomeKind != nil {
			e.IncomeKind = entity.IncomeKind(*incomeKind)
		}
		if payer != nil {
			e.PayerAssetID = *payer
		}
		if externalRef != nil {
			e.ExternalRef = *externalRef
		}
		if importID != nil {
			e.ImportID = *importID
		}
		if counterparty != nil {
			e.Counterparty = *counterparty
		}
		if payee != nil {
			e.Payee = *payee
		}
		if expenseKind != nil {
			e.ExpenseKind = entity.ExpenseKind(*expenseKind)
		}
		if categoryID != nil {
			e.CategoryID = *categoryID
		}
		if arrival != nil {
			e.ArrivalEventID = *arrival
		}
		if arrivalConfirmed != nil {
			e.ArrivalConfirmedAt = *arrivalConfirmed
		}
		events = append(events, &e)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("failed to iterate ledger events: %w", err)
	}

	var nextPageToken string
	if len(events) > limit {
		events = events[:limit]
		nextPageToken = ledgerPageToken(events[limit-1])
	}
	if len(events) == 0 {
		return events, "", nil
	}

	ids := make([]string, len(events))
	for i, e := range events {
		ids[i] = e.ID
		byID[e.ID] = e
	}
	legRows, err := s.pool.Query(ctx, `
		SELECT id, event_id, asset_id, direction, role, amount, decimals, chain
		FROM ledger_legs
		WHERE event_id = ANY($1::uuid[])
		ORDER BY event_id, id`, ids)
	if err != nil {
		return nil, "", fmt.Errorf("failed to list ledger legs: %w", err)
	}
	defer legRows.Close()
	for legRows.Next() {
		var l entity.LedgerLeg
		var direction, role string
		var chain *string
		if err := legRows.Scan(&l.ID, &l.EventID, &l.AssetID, &direction, &role, &l.Amount, &l.Decimals, &chain); err != nil {
			return nil, "", fmt.Errorf("failed to scan ledger leg: %w", err)
		}
		l.Direction, l.Role = entity.LedgerDirection(direction), entity.LedgerRole(role)
		if chain != nil {
			l.Chain = *chain
		}
		e := byID[l.EventID]
		e.Legs = append(e.Legs, l)
	}
	if err := legRows.Err(); err != nil {
		return nil, "", fmt.Errorf("failed to iterate ledger legs: %w", err)
	}
	return events, nextPageToken, nil
}

// SetLedgerEventExpense writes an event's expense classification and reports
// whether anything changed: false when the event already carried exactly this,
// so a recommitted plan writes nothing. The ledger_events_expense CHECK refuses
// a spend without a category and a non-spend that names one. The same
// classification still clears the mark of a confirmed arrival that is gone.
//
// keepArrival is part of the UPDATE: the owner may confirm an arrival after the
// caller read the event.
func (s *PortfolioStore) SetLedgerEventExpense(ctx context.Context, eventID string, kind entity.ExpenseKind, categoryID string, keepArrival bool) (bool, error) {
	if !isValidUUID(eventID) {
		return false, fmt.Errorf("%w: invalid event ID format", store.ErrInvalidArgument)
	}
	if categoryID != "" && !isValidUUID(categoryID) {
		return false, fmt.Errorf("%w: invalid category ID format", store.ErrInvalidArgument)
	}
	if err := entity.ValidExpense(kind, categoryID); err != nil {
		return false, fmt.Errorf("%w: %v", store.ErrInvalidArgument, err)
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE ledger_events SET expense_kind = $2, category_id = $3,
			arrival_event_id = NULL, arrival_confirmed_at = NULL, updated_at = NOW()
		WHERE id = $1 AND (expense_kind IS DISTINCT FROM $2 OR category_id IS DISTINCT FROM $3
			OR (arrival_confirmed_at IS NOT NULL AND arrival_event_id IS NULL))
			AND NOT ($4 AND arrival_event_id IS NOT NULL)`,
		eventID, nullableString(string(kind)), nullableString(categoryID), keepArrival)
	if err != nil {
		if cerr := constraintErrorf(err, "%v", err); cerr != nil {
			return false, cerr
		}
		return false, fmt.Errorf("failed to set ledger event expense: %w", err)
	}
	if keepArrival && tag.RowsAffected() == 0 {
		var confirmed bool
		if err := s.pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM ledger_events WHERE id = $1 AND arrival_event_id IS NOT NULL)", eventID).Scan(&confirmed); err != nil {
			return false, fmt.Errorf("failed to read ledger event arrival: %w", err)
		}
		if confirmed {
			return false, store.ErrArrivalConfirmed
		}
	}
	return tag.RowsAffected() == 1, nil
}

// ledgerArrivalIndex is the unique index that keeps an arrival to one outflow.
const ledgerArrivalIndex = "ledger_events_arrival"

// ConfirmLedgerArrival classifies an outflow as an own transfer and names the
// event that answered it. That both are one owner's is checked here as well: the
// column would take any event.
func (s *PortfolioStore) ConfirmLedgerArrival(ctx context.Context, outflowID, arrivalID string) (bool, error) {
	if !isValidUUID(outflowID) || !isValidUUID(arrivalID) {
		return false, fmt.Errorf("%w: invalid event ID format", store.ErrInvalidArgument)
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE ledger_events o
		SET expense_kind = 'own_transfer', category_id = NULL, arrival_event_id = $2, arrival_confirmed_at = NOW(), updated_at = NOW()
		WHERE o.id = $1 AND (o.expense_kind IS NULL OR o.expense_kind = 'own_transfer')
		  AND o.arrival_event_id IS DISTINCT FROM $2
		  AND EXISTS (
			SELECT 1 FROM ledger_events i
			JOIN accounts ia ON ia.id = i.account_id
			JOIN accounts oa ON oa.id = o.account_id
			WHERE i.id = $2 AND ia.user_id = oa.user_id)`, outflowID, arrivalID)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == uniqueViolation && pgErr.ConstraintName == ledgerArrivalIndex {
			return false, fmt.Errorf("%w: the arrival is confirmed for another outflow", store.ErrAlreadyExists)
		}
		if cerr := constraintErrorf(err, "%v", err); cerr != nil {
			return false, cerr
		}
		return false, fmt.Errorf("failed to confirm ledger arrival: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// SetLedgerEventPayer names the payer of an event that names none. The
// ledger_events_payer CHECK refuses one on an event that cannot have a payer.
func (s *PortfolioStore) SetLedgerEventPayer(ctx context.Context, eventID, payerAssetID string) (bool, error) {
	if !isValidUUID(eventID) || !isValidUUID(payerAssetID) {
		return false, fmt.Errorf("%w: invalid event or asset ID format", store.ErrInvalidArgument)
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE ledger_events SET payer_asset_id = $2, updated_at = NOW()
		WHERE id = $1 AND payer_asset_id IS NULL`, eventID, payerAssetID)
	if err != nil {
		if cerr := constraintErrorf(err, "%v", err); cerr != nil {
			return false, cerr
		}
		return false, fmt.Errorf("failed to set ledger event payer: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// SetLedgerEventCounterparty names the counterparty of an event that names
// none. One already set stays: the sync that wrote it knew the account's
// addresses at the time.
func (s *PortfolioStore) SetLedgerEventCounterparty(ctx context.Context, eventID, counterparty string) (bool, error) {
	if !isValidUUID(eventID) {
		return false, fmt.Errorf("%w: invalid event ID format", store.ErrInvalidArgument)
	}
	if counterparty == "" {
		return false, fmt.Errorf("%w: counterparty is required", store.ErrInvalidArgument)
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE ledger_events SET counterparty = $2, updated_at = NOW()
		WHERE id = $1 AND counterparty IS NULL`, eventID, counterparty)
	if err != nil {
		return false, fmt.Errorf("failed to set ledger event counterparty: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// LedgerEventExpense reads the expense classification of the account's event
// from this source with this ref: its kind and category, and whether it exists.
// The unique index (account, source, external_ref) is what a repeated manual
// import hits, and the classification is what the skipped answer reports.
func (s *PortfolioStore) LedgerEventExpense(ctx context.Context, accountID, source, externalRef string) (entity.ExpenseKind, string, bool, error) {
	if !isValidUUID(accountID) {
		return "", "", false, fmt.Errorf("%w: invalid account ID format", store.ErrInvalidArgument)
	}
	if externalRef == "" {
		return "", "", false, nil
	}
	var kind, categoryID *string
	err := s.pool.QueryRow(ctx, `
		SELECT expense_kind, category_id FROM ledger_events
		WHERE account_id = $1 AND source = $2 AND external_ref = $3
		LIMIT 1`, accountID, source, externalRef).Scan(&kind, &categoryID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, fmt.Errorf("failed to read ledger event ref: %w", err)
	}
	expense := entity.ExpenseKind("")
	if kind != nil {
		expense = entity.ExpenseKind(*kind)
	}
	category := ""
	if categoryID != nil {
		category = *categoryID
	}
	return expense, category, true, nil
}

// ListLedgerCursors returns the account's history cursors, one per chain.
func (s *PortfolioStore) ListLedgerCursors(ctx context.Context, accountID string) ([]*entity.LedgerCursor, error) {
	if !isValidUUID(accountID) {
		return nil, fmt.Errorf("%w: invalid account ID format", store.ErrInvalidArgument)
	}
	rows, err := s.pool.Query(ctx, `
		SELECT chain, source, next_block, addresses, covered_until, incomplete, last_error, checked_at, advanced_at
		FROM ledger_cursors
		WHERE account_id = $1
		ORDER BY chain`, accountID)
	if err != nil {
		return nil, fmt.Errorf("failed to list ledger cursors: %w", err)
	}
	defer rows.Close()

	var out []*entity.LedgerCursor
	for rows.Next() {
		c := &entity.LedgerCursor{AccountID: accountID}
		var next int64
		var addresses string
		var incomplete, lastError *string
		var coveredUntil *time.Time
		if err := rows.Scan(&c.Chain, &c.Source, &next, &addresses, &coveredUntil, &incomplete, &lastError, &c.CheckedAt, &c.AdvancedAt); err != nil {
			return nil, fmt.Errorf("failed to scan ledger cursor: %w", err)
		}
		c.NextBlock = uint64(next) // #nosec G115 -- a CHECK keeps next_block non-negative
		if addresses != "" {
			c.Addresses = strings.Split(addresses, ",")
		}
		if coveredUntil != nil {
			c.CoveredUntil = *coveredUntil
		}
		if incomplete != nil {
			c.Incomplete = *incomplete
		}
		if lastError != nil {
			c.LastError = *lastError
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate ledger cursors: %w", err)
	}
	return out, nil
}

// SaveLedgerCursor writes the cursor of one (account, chain), replacing it.
// The chain is empty for a history that is the account's whole, not a chain's.
func (s *PortfolioStore) SaveLedgerCursor(ctx context.Context, c *entity.LedgerCursor) error {
	if c == nil || !isValidUUID(c.AccountID) || !entity.ValidLedgerSource(c.Source) {
		return fmt.Errorf("%w: ledger cursor needs an account and a source", store.ErrInvalidArgument)
	}
	if c.NextBlock > math.MaxInt64 {
		return fmt.Errorf("%w: block %d is out of range", store.ErrInvalidArgument, c.NextBlock)
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO ledger_cursors (account_id, chain, source, next_block, addresses, incomplete, last_error, checked_at, advanced_at, covered_until)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (account_id, chain) DO UPDATE
		SET source      = EXCLUDED.source,
		    next_block  = EXCLUDED.next_block,
		    addresses   = EXCLUDED.addresses,
		    incomplete  = EXCLUDED.incomplete,
		    last_error  = EXCLUDED.last_error,
		    checked_at  = EXCLUDED.checked_at,
		    advanced_at = EXCLUDED.advanced_at,
		    covered_until = EXCLUDED.covered_until`,
		c.AccountID, c.Chain, c.Source, int64(c.NextBlock), // #nosec G115 -- checked against MaxInt64 above
		strings.Join(c.Addresses, ","), nullableString(c.Incomplete), nullableString(truncateRunes(c.LastError, maxChainErrorLen)),
		c.CheckedAt, c.AdvancedAt, nullableTime(c.CoveredUntil))
	if err != nil {
		if cerr := constraintErrorf(err, "%v", err); cerr != nil {
			return cerr
		}
		return fmt.Errorf("failed to save ledger cursor: %w", err)
	}
	return nil
}
