package postgres

import (
	"context"
	"fmt"
	"strings"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// MergeAssets folds a duplicate asset into the one it duplicates. What the
// caller gets is stated on the RPC in marketdata.proto; why each step and
// refusal is shaped the way it is lives here, next to it.
//
// A dry run executes the same statements and rolls them back, so the plan is
// the commit's own count rather than a second query that could drift from it.
//
// shortcut: one transaction across catalogue, portfolio (holdings, ledger legs
// and payers, planned expenses) and automation (rules) tables, valid while every domain lives in
// one database; it has to become a cross-service protocol when per-domain schemas
// land (Debt 7 in docs/architecture.md).
func (s *MarketDataStore) MergeAssets(ctx context.Context, opts marketdata.MergeAssetsOpts) (*marketdata.MergeAssetsResult, error) {
	src, errSrc := uuid.Parse(opts.SourceID)
	tgt, errTgt := uuid.Parse(opts.TargetID)
	if errSrc != nil || errTgt != nil {
		return nil, fmt.Errorf("%w: source and target must be asset IDs", store.ErrInvalidArgument)
	}
	if src == tgt {
		return nil, fmt.Errorf("%w: source and target are the same asset", store.ErrInvalidArgument)
	}
	m := mergePair{source: src.String(), target: tgt.String()}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op once committed

	// Rules have no foreign key to an asset, so no row lock can keep a rule
	// write from naming source while the merge runs; the whole table is held
	// against writes instead. Taken before the asset rows: a rule execution
	// that holds a rule row and then writes a ledger leg on an asset waits here
	// rather than deadlocking with the merge.
	if _, err := tx.Exec(ctx, "LOCK TABLE rules IN SHARE ROW EXCLUSIVE MODE"); err != nil {
		return nil, fmt.Errorf("lock rules: %w", err)
	}
	locked, err := lockMergePair(ctx, tx, m, opts)
	if err != nil {
		return nil, err
	}
	for _, refuse := range []func(context.Context, pgx.Tx, mergePair) error{
		refuseRefConflict, refuseHoldingOverlap, refuseRuleNamingBoth, refuseLinkChain,
	} {
		if err := refuse(ctx, tx, m); err != nil {
			return nil, err
		}
	}
	if err := refuseMembersUnderQuarantine(ctx, tx, locked, m, opts.RefusedVerdicts); err != nil {
		return nil, err
	}
	inherit, err := sourceLinkToCarry(ctx, tx, locked, m, opts.RefusedVerdicts)
	if err != nil {
		return nil, err
	}

	var res marketdata.MergeAssetsResult
	if err := runMergeSteps(ctx, tx, m, mergeSteps(&res)); err != nil {
		return nil, err
	}
	if u := locked[m.source].UnderlyingAssetID; u != m.target {
		res.CarriedUnderlyingID = u
	}
	if inherit != "" {
		if _, err := tx.Exec(ctx,
			"UPDATE assets SET underlying_asset_id = $2, updated_at = NOW() WHERE id = $1",
			m.target, inherit); err != nil {
			return nil, mergeError("merge source link", err)
		}
	}
	if res.RulesRewritten, err = rewriteRules(ctx, tx, m); err != nil {
		return nil, err
	}

	// Attempt log and unasked deferrals go with the source (ON DELETE CASCADE):
	// they schedule the sweep, they are not a record of money.
	if _, err := tx.Exec(ctx, "DELETE FROM assets WHERE id = $1", m.source); err != nil {
		return nil, mergeError("delete merged asset", err)
	}

	if !opts.DryRun {
		if err := tx.Commit(ctx); err != nil {
			return nil, fmt.Errorf("commit: %w", err)
		}
	}
	return &res, nil
}

// mergePair holds both ids in canonical form, the form Postgres prints a uuid
// in, so they compare equal to what the database returns.
type mergePair struct{ source, target string }

// lockMergePair locks both rows for the transaction and checks they are the
// ones the caller saw. FOR UPDATE also blocks any concurrent insert that
// references either row (a sync writing a holding takes KEY SHARE on the
// asset), so nothing can attach to the source between the checks and its
// deletion.
//
// The lock takes source, target, the members of either and the asset source
// is linked to in one ORDER BY id FOR UPDATE, so all the rows a merge later
// rewrites or links to (the members step, the carried link) are held in the
// same id order LinkAsset locks its pair in. Locking source and target first
// and the rest later would let a LinkAsset that holds a member and waits for
// the source deadlock against a merge that holds the source and waits for the
// member.
func lockMergePair(ctx context.Context, tx pgx.Tx, m mergePair, opts marketdata.MergeAssetsOpts) (map[string]*entity.Asset, error) {
	rows, err := tx.Query(ctx, `
		SELECT `+assetColumns+` FROM assets
		WHERE id IN ($1, $2) OR underlying_asset_id IN ($1, $2)
		   OR id = (SELECT underlying_asset_id FROM assets WHERE id = $1)
		ORDER BY id FOR UPDATE`,
		m.source, m.target)
	if err != nil {
		return nil, fmt.Errorf("lock assets: %w", err)
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*entity.Asset, error) { return scanAsset(r) })
	if err != nil {
		return nil, fmt.Errorf("lock assets: %w", err)
	}
	locked := make(map[string]*entity.Asset, len(list))
	for _, a := range list {
		locked[a.ID] = a
	}

	for _, side := range []struct{ role, id, expected string }{
		{"source", m.source, opts.ExpectedSourceSymbol},
		{"target", m.target, opts.ExpectedTargetSymbol},
	} {
		a, ok := locked[side.id]
		if !ok {
			return nil, fmt.Errorf("%w: %s asset %s", store.ErrNotFound, side.role, side.id)
		}
		if a.Symbol != side.expected {
			return nil, fmt.Errorf("%w: %s asset is %q, not the expected %q",
				store.ErrConstraint, side.role, a.Symbol, side.expected)
		}
	}
	// The subquery naming source's canonical asset reads the snapshot before
	// the lock; a link written in between leaves the new one unlocked.
	if u := locked[m.source].UnderlyingAssetID; u != "" && locked[u] == nil {
		return nil, fmt.Errorf("%w: source's link changed while the merge started; retry", store.ErrConstraint)
	}
	return locked, nil
}

// refuseRefConflict refuses when a provider namespace gives the two assets
// different ids: a provider lists one id per instrument, so that is a provider
// saying they are two things. On-chain namespaces are exempt — one coin lives
// at many contracts, and collecting them on the survivor is the point. A
// released binding is no longer anyone's word about the asset, so it conflicts
// with nothing.
func refuseRefConflict(ctx context.Context, tx pgx.Tx, m mergePair) error {
	conflicts, err := collectStrings(ctx, tx, `
		SELECT s.source || ': ' || s.ref || ' vs ' || t.ref
		FROM asset_external_refs s
		JOIN asset_external_refs t ON t.source = s.source AND t.ref <> s.ref AND t.released_at IS NULL
		WHERE s.asset_id = $1 AND t.asset_id = $2 AND s.source NOT LIKE $3 AND s.released_at IS NULL
		ORDER BY 1`,
		m.source, m.target, entity.OnchainPrefix+"%")
	if err != nil {
		return fmt.Errorf("check ref conflicts: %w", err)
	}
	if len(conflicts) > 0 {
		return fmt.Errorf("%w: providers name these as different instruments (%s)",
			store.ErrConstraint, namedList(conflicts))
	}
	return nil
}

// refuseHoldingOverlap refuses when both assets hold a position under the same
// sync key. Moving the source's row would leave two positions the sync reads
// as one; which amount is right is the admin's call, made by deleting one.
// A manual account holds one position per asset whatever its liquidity, a mark a
// person puts on it, so there two rows collide on any.
// The holdings of both are locked first, so a concurrent change of chain or
// liquidity cannot create an overlap after this check.
func refuseHoldingOverlap(ctx context.Context, tx pgx.Tx, m mergePair) error {
	if _, err := tx.Exec(ctx,
		"SELECT 1 FROM holdings WHERE asset_id IN ($1, $2) ORDER BY id FOR NO KEY UPDATE",
		m.source, m.target); err != nil {
		return fmt.Errorf("lock holdings: %w", err)
	}
	pairs, err := collectStrings(ctx, tx, `
		SELECT s.id::text || ' vs ' || t.id::text
		FROM holdings s
		JOIN accounts a ON a.id = s.account_id
		JOIN holdings t ON t.account_id = s.account_id AND t.chain = s.chain
			AND (t.liquidity = s.liquidity OR a.type = 'manual')
		WHERE s.asset_id = $1 AND t.asset_id = $2
		ORDER BY 1`,
		m.source, m.target)
	if err != nil {
		return fmt.Errorf("check holding overlap: %w", err)
	}
	if len(pairs) > 0 {
		return fmt.Errorf("%w: both assets hold a position under the same account, chain and liquidity; delete one of each pair first (source vs target holding: %s)",
			store.ErrConstraint, namedList(pairs))
	}
	return nil
}

// configIDPattern matches an id inside a rule configuration in any spelling
// uuid.Parse accepts (any case, braced, urn:uuid:, with or without hyphens):
// configurations are free-form JSON with no foreign key, and while the store
// writes them canonical, a row written before that or by hand may hold any
// spelling, so the id is found as text. Every such spelling
// carries the 32 hex digits in order; a UUID's digits do not turn up inside an
// unrelated value by accident. Used with the case-insensitive operators.
func configIDPattern(canonical string) string {
	return strings.ReplaceAll(canonical, "-", "-?")
}

// refuseRuleNamingBoth refuses when one rule names both assets: repointing it
// would make a pair of one asset with itself (a DCA buying target with target)
// or list target twice (a rebalancing allocation), and which the owner meant
// is theirs to decide.
func refuseRuleNamingBoth(ctx context.Context, tx pgx.Tx, m mergePair) error {
	src, tgt := configIDPattern(m.source), configIDPattern(m.target)
	ids, err := collectStrings(ctx, tx,
		"SELECT id::text FROM rules WHERE configuration::text ~* $1 AND configuration::text ~* $2 ORDER BY 1",
		src, tgt)
	if err != nil {
		return fmt.Errorf("check rules: %w", err)
	}
	if len(ids) > 0 {
		return fmt.Errorf("%w: rules name both assets; edit them first (%s)", store.ErrConstraint, namedList(ids))
	}
	return nil
}

// refuseLinkChain refuses when target is a member of a third asset and source
// has members: repointing them to target would make a two-level chain, and
// the links are a one-level star (see refuseLink). A target that is a member
// of source becomes canonical instead, so that case merges.
func refuseLinkChain(ctx context.Context, tx pgx.Tx, m mergePair) error {
	members, err := collectStrings(ctx, tx, `
		SELECT mem.id::text
		FROM assets t
		JOIN assets mem ON mem.underlying_asset_id = $1 AND mem.id <> t.id
		WHERE t.id = $2 AND t.underlying_asset_id IS NOT NULL AND t.underlying_asset_id <> $1
		ORDER BY 1`,
		m.source, m.target)
	if err != nil {
		return fmt.Errorf("check asset links: %w", err)
	}
	if len(members) > 0 {
		return fmt.Errorf("%w: target is linked to another asset and source has members (%s); unlink one side first",
			store.ErrConstraint, namedList(members))
	}
	return nil
}

// refuseMembersUnderQuarantine refuses when source has members and target or
// any of them carries a refused verdict: the members step repoints them to
// target, a link refuseLink refuses for either side. Source with no members
// repoints nobody, so target's verdict does not stop the merge. A target that
// is itself a member of source is unlinked, not repointed, so it is excluded.
//
// Members are read after the lock rather than taken from its snapshot: under
// READ COMMITTED a member linked while the merge waited for source is not in
// the locked rows, and the members step would repoint it under target
// unwatched.
func refuseMembersUnderQuarantine(ctx context.Context, tx pgx.Tx, locked map[string]*entity.Asset, m mergePair, refused []string) error {
	rows, err := tx.Query(ctx, `
		SELECT id::text, identity_verdict FROM assets
		WHERE underlying_asset_id = $1 AND id <> $2
		ORDER BY 1`,
		m.source, m.target)
	if err != nil {
		return fmt.Errorf("check source members: %w", err)
	}
	type sourceMember struct{ id, verdict string }
	members, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (sourceMember, error) {
		var mem sourceMember
		err := r.Scan(&mem.id, &mem.verdict)
		return mem, err
	})
	if err != nil {
		return fmt.Errorf("check source members: %w", err)
	}
	for _, mem := range members {
		if locked[mem.id] == nil {
			return fmt.Errorf("%w: source's members changed while the merge started; retry", store.ErrConstraint)
		}
	}
	if len(members) == 0 {
		return nil
	}
	ids := make([]string, 0, len(members))
	var quarantined []string
	if tgt := locked[m.target]; tgt != nil {
		if refusal := quarantineRefusal("target", tgt.ID, tgt.IdentityVerdict, refused); refusal != "" {
			quarantined = append(quarantined, refusal)
		}
	}
	for _, mem := range members {
		ids = append(ids, mem.id)
		if refusal := quarantineRefusal("member", mem.id, mem.verdict, refused); refusal != "" {
			quarantined = append(quarantined, refusal)
		}
	}
	if len(quarantined) > 0 {
		return fmt.Errorf("%w: %s (source members: %s)",
			store.ErrConstraint, strings.Join(quarantined, "; "), namedList(ids))
	}
	return nil
}

// sourceLinkToCarry decides what happens to source's own link to a third
// asset: target inherits it, so the merge never takes a row out of its group
// silently. Target already in that group needs no write. Any other case is
// the link LinkAsset would refuse (target linked elsewhere, target with
// members, a quarantined row), so the merge refuses with refuseLink's reason
// and names source's link; relinking is a separate, visible step there and
// stays one here. It returns the canonical asset id target is to be linked
// to, or "" when there is nothing to write.
func sourceLinkToCarry(ctx context.Context, tx pgx.Tx, locked map[string]*entity.Asset, m mergePair, refused []string) (string, error) {
	src, tgt := locked[m.source], locked[m.target]
	canonical := src.UnderlyingAssetID
	if canonical == "" || canonical == m.target || canonical == tgt.UnderlyingAssetID {
		return "", nil
	}
	if err := refuseLink(ctx, tx, tgt, locked[canonical], refused); err != nil {
		return "", fmt.Errorf("source %s is linked to %s and target cannot inherit that link: %w",
			src.ID, canonical, err)
	}
	return canonical, nil
}

// mergeStep is one statement of a merge over ($1 source, $2 target), counted
// into the result field it affects.
type mergeStep struct {
	what string
	dst  *int64
	sql  string
}

// mergeSteps is the merge in the order it must run. The source prices that
// cannot move are dropped first: a price between the two would value target
// in itself, and where target already has the same observation (the unique
// key: asset, source, timestamp, base) target's is kept. Then every row naming
// source is repointed. Holdings keep updated_at: a merge confirms no amount,
// and freshness is read from it.
//
// Released coin-id bindings move too, uncounted: the source row is deleted
// last and would take them along by cascade, and with them the admin's word
// that keeps the seed from writing those ids back (ADR-014). Planned expenses
// and the budgets of portfolios move uncounted as well.
func mergeSteps(res *marketdata.MergeAssetsResult) []mergeStep {
	var releasedRefs, plannedExpenses, budgets int64
	return []mergeStep{
		{"self prices", &res.PricesDropped, `
			DELETE FROM prices
			WHERE (asset_id = $1 AND base_asset_id IN ($1, $2)) OR (asset_id = $2 AND base_asset_id = $1)`},
		{"duplicate prices", &res.PricesDropped, `
			DELETE FROM prices p
			WHERE p.asset_id = $1 AND EXISTS (
				SELECT 1 FROM prices q
				WHERE q.asset_id = $2 AND q.source_id = p.source_id
				  AND q.timestamp = p.timestamp AND q.base_asset_id = p.base_asset_id)`},
		{"duplicate base prices", &res.PricesDropped, `
			DELETE FROM prices p
			WHERE p.base_asset_id = $1 AND EXISTS (
				SELECT 1 FROM prices q
				WHERE q.base_asset_id = $2 AND q.asset_id = p.asset_id
				  AND q.source_id = p.source_id AND q.timestamp = p.timestamp)`},
		{"prices", &res.PricesMoved, `UPDATE prices SET asset_id = $2 WHERE asset_id = $1`},
		{"base prices", &res.PricesMoved, `UPDATE prices SET base_asset_id = $2 WHERE base_asset_id = $1`},
		{"holdings", &res.HoldingsMoved, `UPDATE holdings SET asset_id = $2 WHERE asset_id = $1`},
		{"ledger legs", &res.LedgerLegsMoved, `UPDATE ledger_legs SET asset_id = $2 WHERE asset_id = $1`},
		{"income payers", &res.LedgerPayersMoved, `UPDATE ledger_events SET payer_asset_id = $2 WHERE payer_asset_id = $1`},
		{"planned expenses", &plannedExpenses, `UPDATE planned_expenses SET currency_asset_id = $2 WHERE currency_asset_id = $1`},
		{"budgets", &budgets, `UPDATE portfolios SET budget_currency_asset_id = $2 WHERE budget_currency_asset_id = $1`},
		{"external refs", &res.ExternalRefsMoved, `UPDATE asset_external_refs SET asset_id = $2 WHERE asset_id = $1 AND released_at IS NULL`},
		{"released external refs", &releasedRefs, `UPDATE asset_external_refs SET asset_id = $2 WHERE asset_id = $1 AND released_at IS NOT NULL`},
		{"risk flags", &res.RiskFlagsMoved, `UPDATE asset_risk_flags SET asset_id = $2 WHERE asset_id = $1`},
		// Links: a link between the two would point target at itself or vanish
		// with source, so it is dropped; source's members follow it to target,
		// and source's link to a third asset is carried (sourceLinkToCarry).
		{"link between the pair", &res.LinksDropped, `
			UPDATE assets SET underlying_asset_id = NULL, updated_at = NOW()
			WHERE (id = $2 AND underlying_asset_id = $1) OR (id = $1 AND underlying_asset_id = $2)`},
		{"members", &res.MembersRepointed, `
			UPDATE assets SET underlying_asset_id = $2, updated_at = NOW() WHERE underlying_asset_id = $1`},
	}
}

func runMergeSteps(ctx context.Context, tx pgx.Tx, m mergePair, steps []mergeStep) error {
	for _, st := range steps {
		tag, err := tx.Exec(ctx, st.sql, m.source, m.target)
		if err != nil {
			return mergeError("merge "+st.what, err)
		}
		*st.dst += tag.RowsAffected()
	}
	return nil
}

// rewriteRules repoints the rules naming source, found as text in any
// spelling (see configIDPattern); the rewritten id is the canonical one.
func rewriteRules(ctx context.Context, tx pgx.Tx, m mergePair) (int64, error) {
	tag, err := tx.Exec(ctx, `
		UPDATE rules
		SET configuration = regexp_replace(configuration::text, $1, $2, 'gi')::jsonb, updated_at = NOW()
		WHERE configuration::text ~* $1`,
		configIDPattern(m.source), m.target)
	if err != nil {
		return 0, mergeError("merge rules", err)
	}
	return tag.RowsAffected(), nil
}

// mergeError reports a constraint the merge ran into as a refusal, since the
// transaction rolls back and nothing is written.
func mergeError(what string, err error) error {
	if cerr := constraintErrorf(err, "%s: %v", what, err); cerr != nil {
		return cerr
	}
	return fmt.Errorf("%s: %w", what, err)
}

// maxNamedInRefusal bounds what a refusal lists; the count says how many there
// are in all.
const maxNamedInRefusal = 10

func namedList(items []string) string {
	shown := strings.Join(items[:min(len(items), maxNamedInRefusal)], "; ")
	if len(items) > maxNamedInRefusal {
		return fmt.Sprintf("%s; and %d more", shown, len(items)-maxNamedInRefusal)
	}
	return shown
}

func collectStrings(ctx context.Context, tx pgx.Tx, sql string, args ...any) ([]string, error) {
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
