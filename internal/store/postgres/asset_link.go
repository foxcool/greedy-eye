package postgres

import (
	"context"
	"fmt"
	"slices"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// LinkAsset links a member to its canonical asset, or unlinks it. What the
// caller gets is stated on the RPCs in marketdata.proto; why each refusal is
// shaped the way it is lives here.
//
// A dry run executes the same statements and rolls them back, as MergeAssets
// does, so the plan cannot drift from the commit.
func (s *MarketDataStore) LinkAsset(ctx context.Context, opts marketdata.LinkAssetOpts) (*marketdata.LinkAssetResult, error) {
	member, err := uuid.Parse(opts.AssetID)
	if err != nil {
		return nil, fmt.Errorf("%w: asset_id must be an asset ID", store.ErrInvalidArgument)
	}
	ids := []string{member.String()}
	unlink := opts.UnderlyingID == ""
	if !unlink {
		canonical, err := uuid.Parse(opts.UnderlyingID)
		if err != nil {
			return nil, fmt.Errorf("%w: underlying_asset_id must be an asset ID", store.ErrInvalidArgument)
		}
		if canonical == member {
			return nil, fmt.Errorf("%w: an asset cannot be linked to itself", store.ErrInvalidArgument)
		}
		ids = append(ids, canonical.String())
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op once committed

	// Both rows are locked for the transaction, in id order so two crossing
	// links cannot deadlock, and a merge takes the same rows (source, target
	// and their members) in the same id order, so a link and a merge cannot
	// either. Every check of the star shape reads one of these two rows' links
	// or the links pointing at them, and every link write locks both of its
	// rows, so no concurrent link can slip between a check and the write.
	rows, err := tx.Query(ctx,
		"SELECT "+assetColumns+" FROM assets WHERE id = ANY($1::uuid[]) ORDER BY id FOR UPDATE", ids)
	if err != nil {
		return nil, fmt.Errorf("lock assets: %w", err)
	}
	locked, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*entity.Asset, error) { return scanAsset(r) })
	if err != nil {
		return nil, fmt.Errorf("lock assets: %w", err)
	}
	byID := map[string]*entity.Asset{}
	for _, a := range locked {
		byID[a.ID] = a
	}
	res := &marketdata.LinkAssetResult{Asset: byID[ids[0]]}
	if res.Asset == nil {
		return nil, fmt.Errorf("%w: asset %s", store.ErrNotFound, ids[0])
	}
	res.PreviousUnderlying = res.Asset.UnderlyingAssetID

	if unlink {
		if res.PreviousUnderlying == "" {
			return res, nil
		}
	} else {
		res.Underlying = byID[ids[1]]
		if res.Underlying == nil {
			return nil, fmt.Errorf("%w: underlying asset %s", store.ErrNotFound, ids[1])
		}
		if res.PreviousUnderlying == res.Underlying.ID {
			return res, nil
		}
		if err := refuseLink(ctx, tx, res.Asset, res.Underlying, opts.RefusedVerdicts); err != nil {
			return nil, err
		}
	}

	var target *string
	if !unlink {
		target = &res.Underlying.ID
	}
	updated, err := scanAsset(tx.QueryRow(ctx, `
		UPDATE assets SET underlying_asset_id = $2, updated_at = NOW()
		WHERE id = $1
		RETURNING `+assetColumns, res.Asset.ID, target))
	if err != nil {
		return nil, mergeError("write asset link", err)
	}
	res.Asset, res.Changed = updated, true

	if !opts.DryRun {
		if err := tx.Commit(ctx); err != nil {
			return nil, fmt.Errorf("commit: %w", err)
		}
	}
	return res, nil
}

// quarantineRefusal reports the refusal for an asset carrying a refused
// verdict, or "" when its verdict is allowed. It is the one place the reason
// a quarantined row joins no group is worded, shared by link and merge.
func quarantineRefusal(role, assetID, verdict string, refused []string) string {
	if !slices.Contains(refused, verdict) {
		return ""
	}
	return fmt.Sprintf("the %s %s carries the verdict %s; a quarantined asset joins no group",
		role, assetID, verdict)
}

// refuseLink keeps the links a one-level star and keeps a quarantined row out
// of any group.
//
// One level is what lets every reader group by coalesce(underlying, id)
// without walking a graph, so a chain is refused from both ends. Relinking a
// member that already points elsewhere is refused rather than done in place:
// moving a row from one group to another is a decision worth a separate,
// visible step. A scam or impersonation verdict on either row refuses the
// link because a link to a fake reads as a confirmation that it is the real
// thing; suspect is allowed, since most of the catalogue carries it.
func refuseLink(ctx context.Context, tx pgx.Tx, member, canonical *entity.Asset, refused []string) error {
	for _, side := range []struct {
		role  string
		asset *entity.Asset
	}{{"asset", member}, {"underlying asset", canonical}} {
		if refusal := quarantineRefusal(side.role, side.asset.ID, side.asset.IdentityVerdict, refused); refusal != "" {
			return fmt.Errorf("%w: %s", store.ErrConstraint, refusal)
		}
	}
	if member.UnderlyingAssetID != "" {
		return fmt.Errorf("%w: asset %s is already linked to %s; unlink it first",
			store.ErrConstraint, member.ID, member.UnderlyingAssetID)
	}
	if canonical.UnderlyingAssetID != "" {
		return fmt.Errorf("%w: underlying asset %s is itself linked to %s; link to that asset instead",
			store.ErrConstraint, canonical.ID, canonical.UnderlyingAssetID)
	}
	members, err := collectStrings(ctx, tx,
		"SELECT id::text FROM assets WHERE underlying_asset_id = $1 ORDER BY id", member.ID)
	if err != nil {
		return fmt.Errorf("check members: %w", err)
	}
	if len(members) > 0 {
		return fmt.Errorf("%w: asset %s is the underlying asset of others (%s); a member cannot have members",
			store.ErrConstraint, member.ID, namedList(members))
	}
	return nil
}

// ListLinkedAssets returns the asset's canonical asset and its members.
func (s *MarketDataStore) ListLinkedAssets(ctx context.Context, assetID string) ([]*entity.Asset, error) {
	if !isValidUUID(assetID) {
		return nil, fmt.Errorf("%w: invalid asset ID format", store.ErrInvalidArgument)
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+assetColumns+`
		FROM assets
		WHERE underlying_asset_id = $1
		   OR id = (SELECT underlying_asset_id FROM assets WHERE id = $1)
		ORDER BY symbol, id`, assetID)
	if err != nil {
		return nil, fmt.Errorf("list linked assets: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*entity.Asset, error) { return scanAsset(r) })
	if err != nil {
		return nil, fmt.Errorf("list linked assets: %w", err)
	}
	return out, nil
}
