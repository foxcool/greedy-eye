//go:build integration

package postgres

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/entity/entitytest"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func linkAdminCtx() context.Context {
	return middleware.ContextWithUser(context.Background(), &entity.User{ID: "admin-1", Roles: []string{"admin"}})
}

func linkHandler() *marketdata.Handler {
	return marketdata.NewHandler(NewMarketDataStore(testDB.Pool), slog.New(slog.DiscardHandler))
}

func link(ctx context.Context, h *marketdata.Handler, member, canonical string, dryRun bool) (*apiv1.LinkAssetResponse, error) {
	resp, err := h.LinkAsset(ctx, connect.NewRequest(&apiv1.LinkAssetRequest{
		AssetId: member, UnderlyingAssetId: canonical, DryRun: &dryRun,
	}))
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

func unlink(t *testing.T, h *marketdata.Handler, member string, dryRun bool) *apiv1.UnlinkAssetResponse {
	t.Helper()
	resp, err := h.UnlinkAsset(linkAdminCtx(), connect.NewRequest(&apiv1.UnlinkAssetRequest{AssetId: member, DryRun: &dryRun}))
	require.NoError(t, err)
	return resp.Msg
}

func underlyingOf(t *testing.T, id string) string {
	t.Helper()
	var u *string
	require.NoError(t, testDB.Pool.QueryRow(context.Background(),
		"SELECT underlying_asset_id::text FROM assets WHERE id = $1", id).Scan(&u))
	if u == nil {
		return ""
	}
	return *u
}

func getAsset(t *testing.T, h *marketdata.Handler, id string) *apiv1.Asset {
	t.Helper()
	resp, err := h.GetAsset(context.Background(), connect.NewRequest(&apiv1.GetAssetRequest{Id: id}))
	require.NoError(t, err)
	return resp.Msg
}

func linkedIDs(list []*apiv1.LinkedAsset) []string {
	out := make([]string, 0, len(list))
	for _, a := range list {
		out = append(out, a.Id)
	}
	return out
}

// TestLinkAsset_DryRunCommitRepeat: a dry run reports the link and writes
// nothing, the commit writes it, a repeat writes nothing, and GetAsset shows
// both sides of it until UnlinkAsset clears it.
func TestLinkAsset_DryRunCommitRepeat(t *testing.T) {
	md := NewMarketDataStore(testDB.Pool)
	h := linkHandler()
	canon := createTestAsset(t, md, "Link Canon")
	member := createTestAsset(t, md, "Link Member")
	other := createTestAsset(t, md, "Link Member Two")

	plan, err := link(linkAdminCtx(), h, member.ID, canon.ID, true)
	require.NoError(t, err)
	assert.True(t, plan.DryRun)
	assert.True(t, plan.Changed)
	assert.Equal(t, canon.ID, plan.Underlying.Id)
	assert.Empty(t, underlyingOf(t, member.ID), "a dry run writes nothing")

	done, err := link(linkAdminCtx(), h, member.ID, canon.ID, false)
	require.NoError(t, err)
	assert.False(t, done.DryRun)
	assert.True(t, done.Changed)
	assert.Equal(t, canon.ID, underlyingOf(t, member.ID))

	var updatedAt time.Time
	require.NoError(t, testDB.Pool.QueryRow(context.Background(),
		"SELECT updated_at FROM assets WHERE id = $1", member.ID).Scan(&updatedAt))
	again, err := link(linkAdminCtx(), h, member.ID, canon.ID, false)
	require.NoError(t, err)
	assert.False(t, again.Changed, "repeating a link changes nothing")
	var updatedAgain time.Time
	require.NoError(t, testDB.Pool.QueryRow(context.Background(),
		"SELECT updated_at FROM assets WHERE id = $1", member.ID).Scan(&updatedAgain))
	assert.Equal(t, updatedAt, updatedAgain, "repeating a link writes no row")

	_, err = link(linkAdminCtx(), h, other.ID, canon.ID, false)
	require.NoError(t, err)

	gotMember := getAsset(t, h, member.ID)
	assert.Equal(t, canon.ID, gotMember.GetUnderlyingAssetId())
	require.NotNil(t, gotMember.Underlying)
	assert.Equal(t, canon.Symbol, gotMember.Underlying.Symbol)
	assert.Empty(t, gotMember.Members)

	gotCanon := getAsset(t, h, canon.ID)
	assert.Nil(t, gotCanon.UnderlyingAssetId)
	assert.Nil(t, gotCanon.Underlying)
	assert.ElementsMatch(t, []string{member.ID, other.ID}, linkedIDs(gotCanon.Members))

	plannedUnlink := unlink(t, h, member.ID, true)
	assert.True(t, plannedUnlink.Changed)
	assert.Equal(t, canon.ID, plannedUnlink.GetPreviousUnderlyingAssetId())
	assert.Equal(t, canon.ID, underlyingOf(t, member.ID), "a dry run unlink writes nothing")

	unlinked := unlink(t, h, member.ID, false)
	assert.True(t, unlinked.Changed)
	assert.Empty(t, underlyingOf(t, member.ID))
	assert.False(t, unlink(t, h, member.ID, false).Changed, "unlinking an unlinked asset changes nothing")
	assert.Equal(t, []string{other.ID}, linkedIDs(getAsset(t, h, canon.ID).Members))
	assert.Nil(t, getAsset(t, h, member.ID).Underlying)
}

// TestLinkAsset_Refusals: each refusal names its reason and writes nothing.
func TestLinkAsset_Refusals(t *testing.T) {
	md := NewMarketDataStore(testDB.Pool)
	h := linkHandler()
	canon := createTestAsset(t, md, "Refuse Canon")
	member := createTestAsset(t, md, "Refuse Member")
	free := createTestAsset(t, md, "Refuse Free")
	elsewhere := createTestAsset(t, md, "Refuse Elsewhere")
	_, err := link(linkAdminCtx(), h, member.ID, canon.ID, false)
	require.NoError(t, err)

	assertRefused := func(t *testing.T, asset, underlying string, code connect.Code, reason string) {
		t.Helper()
		before := map[string]string{}
		for _, a := range []*entity.Asset{canon, member, free, elsewhere} {
			before[a.ID] = underlyingOf(t, a.ID)
		}
		_, err := link(linkAdminCtx(), h, asset, underlying, false)
		require.Error(t, err)
		assert.Equal(t, code, connect.CodeOf(err))
		assert.ErrorContains(t, err, reason)
		for id, u := range before {
			assert.Equal(t, u, underlyingOf(t, id), "a refused link writes nothing")
		}
	}

	t.Run("target is itself a member", func(t *testing.T) {
		assertRefused(t, free.ID, member.ID, connect.CodeFailedPrecondition, "is itself linked to "+canon.ID)
	})
	t.Run("asset already has members", func(t *testing.T) {
		assertRefused(t, canon.ID, free.ID, connect.CodeFailedPrecondition, "a member cannot have members")
	})
	t.Run("relink without unlink", func(t *testing.T) {
		assertRefused(t, member.ID, elsewhere.ID, connect.CodeFailedPrecondition, "unlink it first")
	})
	t.Run("link to itself", func(t *testing.T) {
		assertRefused(t, free.ID, free.ID, connect.CodeInvalidArgument, "itself")
	})
	t.Run("missing underlying", func(t *testing.T) {
		assertRefused(t, free.ID, uuid.NewString(), connect.CodeNotFound, "underlying asset")
	})
	t.Run("non-admin", func(t *testing.T) {
		plain := middleware.ContextWithUser(context.Background(), &entity.User{ID: "user-1"})
		_, err := link(plain, h, free.ID, canon.ID, false)
		assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
		_, err = h.UnlinkAsset(plain, connect.NewRequest(&apiv1.UnlinkAssetRequest{AssetId: member.ID, DryRun: new(false)}))
		assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
		assert.Empty(t, underlyingOf(t, free.ID))
		assert.Equal(t, canon.ID, underlyingOf(t, member.ID), "a non-admin cannot unlink")
	})
}

// TestLinkAsset_Verdicts: scam and impersonation on either side refuse the
// link; suspect does not.
func TestLinkAsset_Verdicts(t *testing.T) {
	md := NewMarketDataStore(testDB.Pool)
	h := linkHandler()
	ctx := context.Background()

	for _, tc := range []struct {
		verdict string
		refused bool
	}{
		{"scam", true},
		{"impersonation", true},
		{"suspect", false},
	} {
		for _, side := range []string{"member", "underlying"} {
			t.Run(tc.verdict+" on "+side, func(t *testing.T) {
				canon := createTestAsset(t, md, "Verdict Canon "+tc.verdict+side)
				member := createTestAsset(t, md, "Verdict Member "+tc.verdict+side)
				marked := member
				if side == "underlying" {
					marked = canon
				}
				wrote, err := md.SetAssetVerdict(ctx, marked.ID, tc.verdict, nil, nil, "user:admin-1")
				require.NoError(t, err)
				require.True(t, wrote)

				_, err = link(linkAdminCtx(), h, member.ID, canon.ID, false)
				if tc.refused {
					require.Error(t, err)
					assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
					assert.ErrorContains(t, err, tc.verdict)
					assert.Empty(t, underlyingOf(t, member.ID))
					return
				}
				require.NoError(t, err)
				assert.Equal(t, canon.ID, underlyingOf(t, member.ID))
			})
		}
	}
}

// TestLinkAsset_CarriesNoPrice: linking an unpriced member to a priced
// canonical asset leaves the member unpriced, and the portfolio total and its
// coverage are exactly what they were.
func TestLinkAsset_CarriesNoPrice(t *testing.T) {
	ctx := context.Background()
	pool := getTestPool(t)
	md := NewMarketDataStore(pool)
	ps := NewPortfolioStore(pool)
	user := createTestUser(t, NewUserStore(pool))
	cash := createTestAsset(t, md, "Link Cash")
	canon := createTestAsset(t, md, "Link Priced")
	member := createTestAsset(t, md, "Link Unpriced")

	pf, err := ps.CreatePortfolio(ctx, &entity.Portfolio{UserID: user.ID, Name: "link"})
	require.NoError(t, err)
	account, err := ps.CreateAccount(ctx, &entity.Account{
		UserID: user.ID, Name: "link", Type: entity.AccountTypeManual, PortfolioID: pf.ID,
	})
	require.NoError(t, err)
	for _, assetID := range []string{canon.ID, member.ID} {
		_, err := ps.CreateHolding(ctx, entitytest.Holding(entity.Holding{
			AssetID: assetID, AccountID: account.ID, Amount: decimal.NewFromInt(500), Decimals: 2,
		}, entitytest.HoldingState{Source: entity.SourceManual}))
		require.NoError(t, err)
	}
	mergePrice(t, md, canon.ID, cash.ID, "binance", time.Now().UTC().Truncate(time.Second))

	mdh := linkHandler()
	ph := portfolio.NewHandler(ps, slog.New(slog.DiscardHandler)).WithMarketDataClient(mdh)
	userCtx := middleware.ContextWithUser(ctx, user)
	value := func() *apiv1.PortfolioValueResponse {
		t.Helper()
		resp, err := ph.CalculatePortfolioValue(userCtx, connect.NewRequest(&apiv1.CalculatePortfolioValueRequest{
			PortfolioId: pf.ID, QuoteAssetId: cash.ID,
		}))
		require.NoError(t, err)
		return resp.Msg
	}

	before := value()
	require.NotNil(t, before.Coverage)
	require.EqualValues(t, 1, before.Coverage.PricedCount, "the canonical asset is priced")
	require.EqualValues(t, 1, before.Coverage.UnpricedCount, "the member is not")

	_, err = link(linkAdminCtx(), mdh, member.ID, canon.ID, false)
	require.NoError(t, err)

	after := value()
	assert.Equal(t, before.TotalValueAmount, after.TotalValueAmount)
	assert.Equal(t, before.Decimals, after.Decimals)
	assert.True(t, proto.Equal(before.Coverage, after.Coverage), "coverage before %v, after %v", before.Coverage, after.Coverage)

	_, err = mdh.GetLatestPrice(ctx, connect.NewRequest(&apiv1.GetLatestPriceRequest{AssetId: member.ID, BaseAssetId: cash.ID}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "the member has no price of its own")
}

// TestMergeAssets_RepointsLinks: the members of source follow it to target,
// and a link between the two is dropped rather than left pointing at a
// deleted row or at target itself.
func TestMergeAssets_RepointsLinks(t *testing.T) {
	md := NewMarketDataStore(testDB.Pool)
	h := linkHandler()
	ctx := context.Background()

	t.Run("members repointed, source to target link dropped", func(t *testing.T) {
		src := createTestAsset(t, md, "Merge Link Source")
		tgt := createTestAsset(t, md, "Merge Link Target")
		memberA := createTestAsset(t, md, "Merge Link Member A")
		memberB := createTestAsset(t, md, "Merge Link Member B")
		peer := createTestAsset(t, md, "Merge Link Peer")
		for _, m := range []*entity.Asset{memberA, memberB} {
			_, err := link(linkAdminCtx(), h, m.ID, src.ID, false)
			require.NoError(t, err)
		}
		_, err := link(linkAdminCtx(), h, peer.ID, tgt.ID, false)
		require.NoError(t, err)

		plan, err := md.MergeAssets(ctx, mergeOpts(src, tgt, true))
		require.NoError(t, err)
		assert.EqualValues(t, 2, plan.MembersRepointed)
		assert.Equal(t, src.ID, underlyingOf(t, memberA.ID), "a dry run writes nothing")

		done, err := md.MergeAssets(ctx, mergeOpts(src, tgt, false))
		require.NoError(t, err)
		assert.Equal(t, plan, done)
		assert.ElementsMatch(t, []string{memberA.ID, memberB.ID, peer.ID}, linkedIDs(getAsset(t, h, tgt.ID).Members))
	})

	t.Run("source linked to target", func(t *testing.T) {
		src := createTestAsset(t, md, "Merge Src Member")
		tgt := createTestAsset(t, md, "Merge Tgt Canon")
		_, err := link(linkAdminCtx(), h, src.ID, tgt.ID, false)
		require.NoError(t, err)

		done, err := md.MergeAssets(ctx, mergeOpts(src, tgt, false))
		require.NoError(t, err)
		assert.EqualValues(t, 1, done.LinksDropped)
		assert.EqualValues(t, 0, done.MembersRepointed)
		got := getAsset(t, h, tgt.ID)
		assert.Empty(t, got.Members)
		assert.Nil(t, got.UnderlyingAssetId)
	})

	t.Run("target linked to source becomes canonical", func(t *testing.T) {
		src := createTestAsset(t, md, "Merge Src Canon")
		tgt := createTestAsset(t, md, "Merge Tgt Member")
		sibling := createTestAsset(t, md, "Merge Sibling")
		for _, m := range []*entity.Asset{tgt, sibling} {
			_, err := link(linkAdminCtx(), h, m.ID, src.ID, false)
			require.NoError(t, err)
		}

		done, err := md.MergeAssets(ctx, mergeOpts(src, tgt, false))
		require.NoError(t, err)
		assert.EqualValues(t, 1, done.LinksDropped)
		assert.EqualValues(t, 1, done.MembersRepointed)
		assert.Empty(t, underlyingOf(t, tgt.ID), "target never points at itself")
		assert.Equal(t, tgt.ID, underlyingOf(t, sibling.ID))
	})

	t.Run("target is a member elsewhere and source has members", func(t *testing.T) {
		src := createTestAsset(t, md, "Merge Chain Src")
		tgt := createTestAsset(t, md, "Merge Chain Tgt")
		third := createTestAsset(t, md, "Merge Chain Third")
		member := createTestAsset(t, md, "Merge Chain Member")
		_, err := link(linkAdminCtx(), h, tgt.ID, third.ID, false)
		require.NoError(t, err)
		_, err = link(linkAdminCtx(), h, member.ID, src.ID, false)
		require.NoError(t, err)

		_, err = md.MergeAssets(ctx, mergeOpts(src, tgt, false))
		require.ErrorIs(t, err, store.ErrConstraint)
		assert.ErrorContains(t, err, member.ID)
		assert.Equal(t, src.ID, underlyingOf(t, member.ID), "a refused merge writes nothing")
		_, err = md.GetAsset(ctx, src.ID)
		require.NoError(t, err)
	})
}

// TestMergeAssets_RefusesMembersUnderQuarantine: repointing source's members
// to a target LinkAsset would refuse puts them under a quarantined row, so the
// merge refuses, dry run and commit alike, and writes nothing. A source
// without members repoints nobody and still merges into a quarantined target.
func TestMergeAssets_RefusesMembersUnderQuarantine(t *testing.T) {
	md := NewMarketDataStore(testDB.Pool)
	h := linkHandler()
	ctx := context.Background()
	mergeRPC := func(src, tgt *entity.Asset, dryRun bool) (*apiv1.MergeAssetsResponse, error) {
		resp, err := h.MergeAssets(linkAdminCtx(), connect.NewRequest(&apiv1.MergeAssetsRequest{
			SourceId: src.ID, TargetId: tgt.ID,
			ExpectedSourceSymbol: src.Symbol, ExpectedTargetSymbol: tgt.Symbol,
			DryRun: &dryRun,
		}))
		if err != nil {
			return nil, err
		}
		return resp.Msg, nil
	}

	for _, verdict := range []string{"scam", "impersonation"} {
		t.Run("target with "+verdict, func(t *testing.T) {
			src := createTestAsset(t, md, "Quarantine Target Src "+verdict)
			tgt := createTestAsset(t, md, "Quarantine Target Tgt "+verdict)
			member := createTestAsset(t, md, "Quarantine Target Member "+verdict)
			_, err := link(linkAdminCtx(), h, member.ID, src.ID, false)
			require.NoError(t, err)
			wrote, err := md.SetAssetVerdict(ctx, tgt.ID, verdict, nil, nil, "user:admin-1")
			require.NoError(t, err)
			require.True(t, wrote)

			for _, dryRun := range []bool{true, false} {
				_, err := mergeRPC(src, tgt, dryRun)
				require.Error(t, err)
				assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
				assert.ErrorContains(t, err, tgt.ID)
				assert.ErrorContains(t, err, verdict)
				assert.ErrorContains(t, err, member.ID)
				assert.Equal(t, src.ID, underlyingOf(t, member.ID), "dry_run=%v writes nothing", dryRun)
				_, getErr := md.GetAsset(ctx, src.ID)
				require.NoError(t, getErr, "dry_run=%v keeps the source", dryRun)
			}
		})
	}

	t.Run("member carries scam", func(t *testing.T) {
		src := createTestAsset(t, md, "Quarantine Member Src")
		tgt := createTestAsset(t, md, "Quarantine Member Tgt")
		member := createTestAsset(t, md, "Quarantine Member Member")
		_, err := link(linkAdminCtx(), h, member.ID, src.ID, false)
		require.NoError(t, err)
		wrote, err := md.SetAssetVerdict(ctx, member.ID, "scam", nil, nil, "user:admin-1")
		require.NoError(t, err)
		require.True(t, wrote)

		for _, dryRun := range []bool{true, false} {
			_, err := mergeRPC(src, tgt, dryRun)
			require.Error(t, err)
			assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
			assert.ErrorContains(t, err, member.ID)
			assert.ErrorContains(t, err, "scam")
			assert.Equal(t, src.ID, underlyingOf(t, member.ID), "dry_run=%v writes nothing", dryRun)
			_, getErr := md.GetAsset(ctx, src.ID)
			require.NoError(t, getErr, "dry_run=%v keeps the source", dryRun)
		}
	})

	t.Run("source without members merges into quarantined target", func(t *testing.T) {
		src := createTestAsset(t, md, "Quarantine Plain Src")
		tgt := createTestAsset(t, md, "Quarantine Plain Tgt")
		wrote, err := md.SetAssetVerdict(ctx, tgt.ID, "scam", nil, nil, "user:admin-1")
		require.NoError(t, err)
		require.True(t, wrote)

		plan, err := mergeRPC(src, tgt, true)
		require.NoError(t, err)
		assert.True(t, plan.DryRun)
		_, err = md.GetAsset(ctx, src.ID)
		require.NoError(t, err, "a dry run keeps the source")

		done, err := mergeRPC(src, tgt, false)
		require.NoError(t, err)
		assert.False(t, done.DryRun)
		_, err = md.GetAsset(ctx, src.ID)
		require.ErrorIs(t, err, store.ErrNotFound)
	})

	t.Run("quarantined target that is a member of source is dropped, not repointed", func(t *testing.T) {
		src := createTestAsset(t, md, "Quarantine Pair Src")
		tgt := createTestAsset(t, md, "Quarantine Pair Tgt")
		_, err := link(linkAdminCtx(), h, tgt.ID, src.ID, false)
		require.NoError(t, err)
		wrote, err := md.SetAssetVerdict(ctx, tgt.ID, "scam", nil, nil, "user:admin-1")
		require.NoError(t, err)
		require.True(t, wrote)

		plan, err := mergeRPC(src, tgt, true)
		require.NoError(t, err)
		assert.EqualValues(t, 0, plan.MembersRepointed)
		assert.EqualValues(t, 1, plan.LinksDropped)
		assert.Equal(t, src.ID, underlyingOf(t, tgt.ID), "a dry run writes nothing")

		done, err := mergeRPC(src, tgt, false)
		require.NoError(t, err)
		assert.False(t, done.DryRun)
		assert.EqualValues(t, 0, done.MembersRepointed)
		assert.EqualValues(t, 1, done.LinksDropped)
		assert.Empty(t, underlyingOf(t, tgt.ID), "target never points at itself")
		_, err = md.GetAsset(ctx, src.ID)
		require.ErrorIs(t, err, store.ErrNotFound)
	})
}

// TestMergeAssets_CarriesSourceLink: source's own link to a third asset is
// not lost with source. Target inherits it, or already has it; when target
// cannot take it for a reason LinkAsset would refuse, the merge refuses and
// names both links. The plan names the carried link.
func TestMergeAssets_CarriesSourceLink(t *testing.T) {
	md := NewMarketDataStore(testDB.Pool)
	h := linkHandler()
	ctx := context.Background()

	mergeRPC := func(src, tgt *entity.Asset, dryRun bool) (*apiv1.MergeAssetsResponse, error) {
		resp, err := h.MergeAssets(linkAdminCtx(), connect.NewRequest(&apiv1.MergeAssetsRequest{
			SourceId: src.ID, TargetId: tgt.ID,
			ExpectedSourceSymbol: src.Symbol, ExpectedTargetSymbol: tgt.Symbol,
			DryRun: &dryRun,
		}))
		if err != nil {
			return nil, err
		}
		return resp.Msg, nil
	}
	mustLink := func(member, canonical *entity.Asset) {
		t.Helper()
		_, err := link(linkAdminCtx(), h, member.ID, canonical.ID, false)
		require.NoError(t, err)
	}
	assertRefused := func(t *testing.T, src, tgt *entity.Asset, names ...string) {
		t.Helper()
		before := underlyingOf(t, tgt.ID)
		_, err := mergeRPC(src, tgt, false)
		require.Error(t, err)
		assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
		for _, n := range names {
			assert.ErrorContains(t, err, n)
		}
		assert.Equal(t, before, underlyingOf(t, tgt.ID), "a refused merge writes nothing")
		_, err = md.GetAsset(ctx, src.ID)
		require.NoError(t, err, "a refused merge keeps the source")
	}

	t.Run("target without a link inherits it", func(t *testing.T) {
		canon := createTestAsset(t, md, "Carry Canon")
		src := createTestAsset(t, md, "Carry Src")
		tgt := createTestAsset(t, md, "Carry Tgt")
		mustLink(src, canon)

		plan, err := mergeRPC(src, tgt, true)
		require.NoError(t, err)
		assert.Equal(t, canon.ID, plan.CarriedUnderlyingAssetId, "the plan names the link target takes over")
		assert.Zero(t, plan.LinksDropped)
		assert.Empty(t, underlyingOf(t, tgt.ID), "a dry run writes nothing")

		done, err := mergeRPC(src, tgt, false)
		require.NoError(t, err)
		plan.DryRun = false
		assert.True(t, proto.Equal(plan, done), "the commit does what the plan said")
		assert.Equal(t, canon.ID, underlyingOf(t, tgt.ID))
		assert.Equal(t, []string{tgt.ID}, linkedIDs(getAsset(t, h, canon.ID).Members))
	})

	t.Run("target already in the same group", func(t *testing.T) {
		canon := createTestAsset(t, md, "Carry Same Canon")
		src := createTestAsset(t, md, "Carry Same Src")
		tgt := createTestAsset(t, md, "Carry Same Tgt")
		mustLink(src, canon)
		mustLink(tgt, canon)

		done, err := mergeRPC(src, tgt, false)
		require.NoError(t, err)
		assert.Equal(t, canon.ID, done.CarriedUnderlyingAssetId)
		assert.Equal(t, canon.ID, underlyingOf(t, tgt.ID))
		assert.Equal(t, []string{tgt.ID}, linkedIDs(getAsset(t, h, canon.ID).Members))
	})

	t.Run("target linked elsewhere is refused, naming both links", func(t *testing.T) {
		canon := createTestAsset(t, md, "Carry Elsewhere Canon")
		other := createTestAsset(t, md, "Carry Elsewhere Other")
		src := createTestAsset(t, md, "Carry Elsewhere Src")
		tgt := createTestAsset(t, md, "Carry Elsewhere Tgt")
		mustLink(src, canon)
		mustLink(tgt, other)
		assertRefused(t, src, tgt, src.ID, canon.ID, tgt.ID, other.ID)
	})

	t.Run("target with members is refused", func(t *testing.T) {
		canon := createTestAsset(t, md, "Carry Members Canon")
		src := createTestAsset(t, md, "Carry Members Src")
		tgt := createTestAsset(t, md, "Carry Members Tgt")
		member := createTestAsset(t, md, "Carry Members Member")
		mustLink(src, canon)
		mustLink(member, tgt)
		assertRefused(t, src, tgt, src.ID, canon.ID, member.ID)
		assert.Equal(t, tgt.ID, underlyingOf(t, member.ID))
	})

	t.Run("quarantined target is refused", func(t *testing.T) {
		canon := createTestAsset(t, md, "Carry Scam Canon")
		src := createTestAsset(t, md, "Carry Scam Src")
		tgt := createTestAsset(t, md, "Carry Scam Tgt")
		mustLink(src, canon)
		wrote, err := md.SetAssetVerdict(ctx, tgt.ID, "scam", nil, nil, "user:admin-1")
		require.NoError(t, err)
		require.True(t, wrote)
		assertRefused(t, src, tgt, src.ID, canon.ID, "scam")
	})
}

// TestDeleteAsset_ClearsLinks: deleting a canonical asset outright leaves its
// members unlinked (ON DELETE SET NULL) rather than refusing the delete.
func TestDeleteAsset_ClearsLinks(t *testing.T) {
	md := NewMarketDataStore(testDB.Pool)
	h := linkHandler()
	canon := createTestAsset(t, md, "Delete Link Canon")
	member := createTestAsset(t, md, "Delete Link Member")
	_, err := link(linkAdminCtx(), h, member.ID, canon.ID, false)
	require.NoError(t, err)

	require.NoError(t, md.DeleteAsset(context.Background(), canon.ID))
	assert.Empty(t, underlyingOf(t, member.ID))
}

// insertAssetWithID creates a catalogue row under a chosen id, so a test can
// control the id order two rows are locked in.
func insertAssetWithID(t *testing.T, id, symbol string) *entity.Asset {
	t.Helper()
	row := testDB.Pool.QueryRow(context.Background(), `
		INSERT INTO assets (id, symbol, name, type, market, tags, created_at, updated_at)
		VALUES ($1, $2, $2, 'crypto', 'crypto', '[]'::jsonb, NOW(), NOW())
		RETURNING `+assetColumns, id, symbol)
	a, err := scanAsset(row)
	require.NoError(t, err)
	return a
}

// TestMergeAndLinkDoNotDeadlock: a merge locks source, target and their members
// in one id-ordered FOR UPDATE, so it never holds the source lock while waiting
// for a member row a concurrent LinkAsset already holds. This pins that order:
// with a member id below the source id, a merge blocked on the member's lock
// must not yet hold the source, so a second writer takes the source freely.
// If the merge locked the source first (the pre-fix order), the source would be
// held and this second lock would wait — the deadlock the fix removes.
func TestMergeAndLinkDoNotDeadlock(t *testing.T) {
	getTestPool(t)
	md := NewMarketDataStore(testDB.Pool)
	ctx := context.Background()

	// member < source < target by id, so the member sorts first in the lock.
	member := insertAssetWithID(t, "00000000-0000-0000-0000-000000000001", "LOCKMEMBER")
	src := insertAssetWithID(t, "00000000-0000-0000-0000-000000000002", "LOCKSRC")
	tgt := insertAssetWithID(t, "00000000-0000-0000-0000-000000000003", "LOCKTGT")
	_, err := link(linkAdminCtx(), linkHandler(), member.ID, src.ID, false)
	require.NoError(t, err)

	// Hold the member row, so the merge must wait on it.
	hold, err := testDB.Pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = hold.Rollback(ctx) }()
	_, err = hold.Exec(ctx, "SELECT 1 FROM assets WHERE id = $1 FOR UPDATE", member.ID)
	require.NoError(t, err)

	mergeDone, mergeErr := goResult(func() error {
		_, err := md.MergeAssets(ctx, mergeOpts(src, tgt, false))
		return err
	})
	waitOnLockOrDone(t, mergeDone)

	// The merge waits on the member. It must not hold the source: another
	// writer can take it without waiting for the merge.
	tx, err := testDB.Pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, "SET LOCAL lock_timeout = '2s'")
	require.NoError(t, err)
	_, err = tx.Exec(ctx, "SELECT 1 FROM assets WHERE id = $1 FOR UPDATE", src.ID)
	require.NoError(t, err, "the merge holds the source while waiting on the member")
	require.NoError(t, tx.Rollback(ctx))

	require.NoError(t, hold.Rollback(ctx))
	waitFor(t, mergeDone, "the merge")
	require.NoError(t, mergeErr())
}

// TestMergeLocksSourceCanonicalInOrder: the asset source is linked to, which
// target inherits, is taken in the same id-ordered lock as source and target.
// With its id below source's, a merge waiting on it must not yet hold source;
// locking it later (by the link write's key check) would hold source while
// waiting, the order LinkAsset(target, canonical) could deadlock against.
func TestMergeLocksSourceCanonicalInOrder(t *testing.T) {
	getTestPool(t)
	md := NewMarketDataStore(testDB.Pool)
	ctx := context.Background()

	canon := insertAssetWithID(t, "00000000-0000-0000-0000-000000000011", "LOCKCANON")
	src := insertAssetWithID(t, "00000000-0000-0000-0000-000000000012", "LOCKCSRC")
	tgt := insertAssetWithID(t, "00000000-0000-0000-0000-000000000013", "LOCKCTGT")
	_, err := link(linkAdminCtx(), linkHandler(), src.ID, canon.ID, false)
	require.NoError(t, err)

	hold, err := testDB.Pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = hold.Rollback(ctx) }()
	_, err = hold.Exec(ctx, "SELECT 1 FROM assets WHERE id = $1 FOR UPDATE", canon.ID)
	require.NoError(t, err)

	mergeDone, mergeErr := goResult(func() error {
		_, err := md.MergeAssets(ctx, mergeOpts(src, tgt, false))
		return err
	})
	waitOnLockOrDone(t, mergeDone)

	tx, err := testDB.Pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, "SET LOCAL lock_timeout = '2s'")
	require.NoError(t, err)
	_, err = tx.Exec(ctx, "SELECT 1 FROM assets WHERE id = $1 FOR UPDATE", src.ID)
	require.NoError(t, err, "the merge holds the source while waiting on source's canonical asset")
	require.NoError(t, tx.Rollback(ctx))

	require.NoError(t, hold.Rollback(ctx))
	waitFor(t, mergeDone, "the merge")
	require.NoError(t, mergeErr())
	assert.Equal(t, canon.ID, underlyingOf(t, tgt.ID))
}

// TestMergeRefusesWhenSourceLinkMovesBeforeTheLock: the lock statement names
// source's canonical asset from its snapshot. A link committed while the merge
// waits for source moves source to a row that snapshot did not name, so it is
// not locked; the merge must refuse and write nothing rather than link target
// to an unlocked row.
func TestMergeRefusesWhenSourceLinkMovesBeforeTheLock(t *testing.T) {
	md := NewMarketDataStore(testDB.Pool)
	h := linkHandler()
	ctx := context.Background()

	before := createTestAsset(t, md, "Moved Link Before")
	after := createTestAsset(t, md, "Moved Link After")
	src := createTestAsset(t, md, "Moved Link Src")
	tgt := createTestAsset(t, md, "Moved Link Tgt")
	_, err := link(linkAdminCtx(), h, src.ID, before.ID, false)
	require.NoError(t, err)

	move, err := testDB.Pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = move.Rollback(ctx) }()
	_, err = move.Exec(ctx, "UPDATE assets SET underlying_asset_id = $2 WHERE id = $1", src.ID, after.ID)
	require.NoError(t, err)

	mergeDone, mergeErr := goResult(func() error {
		_, err := md.MergeAssets(ctx, mergeOpts(src, tgt, false))
		return err
	})
	waitOnLockOrDone(t, mergeDone)
	require.NoError(t, move.Commit(ctx))

	waitFor(t, mergeDone, "the merge")
	err = mergeErr()
	require.ErrorIs(t, err, store.ErrConstraint)
	assert.ErrorContains(t, err, "retry")
	assert.Empty(t, underlyingOf(t, tgt.ID), "a refused merge writes nothing")
	assert.Equal(t, after.ID, underlyingOf(t, src.ID))
}

// TestMergeRefusesWhenAMemberJoinsBeforeTheLock: a member linked while the
// merge waits for source is absent from the lock statement's snapshot. The
// members step would repoint it to target unwatched, so the merge reads the
// members after the lock, sees one not locked, and refuses without writing.
func TestMergeRefusesWhenAMemberJoinsBeforeTheLock(t *testing.T) {
	getTestPool(t)
	md := NewMarketDataStore(testDB.Pool)
	h := linkHandler()
	ctx := context.Background()

	src := createTestAsset(t, md, "Moved Member Src")
	tgt := createTestAsset(t, md, "Moved Member Tgt")
	member := createTestAsset(t, md, "Moved Member Member")
	wrote, err := md.SetAssetVerdict(ctx, tgt.ID, "scam", nil, nil, "user:admin-1")
	require.NoError(t, err)
	require.True(t, wrote)

	move, err := testDB.Pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = move.Rollback(ctx) }()
	_, err = move.Exec(ctx, "UPDATE assets SET underlying_asset_id = $2 WHERE id = $1", member.ID, src.ID)
	require.NoError(t, err)

	mergeDone, mergeErr := goResult(func() error {
		_, err := h.MergeAssets(linkAdminCtx(), connect.NewRequest(&apiv1.MergeAssetsRequest{
			SourceId: src.ID, TargetId: tgt.ID,
			ExpectedSourceSymbol: src.Symbol, ExpectedTargetSymbol: tgt.Symbol,
			DryRun: new(false),
		}))
		return err
	})
	waitOnLockOrDone(t, mergeDone)
	requireStillRunning(t, mergeDone, "the merge did not wait for the member link in flight")
	require.NoError(t, move.Commit(ctx))

	waitFor(t, mergeDone, "the merge")
	err = mergeErr()
	require.ErrorIs(t, err, store.ErrConstraint)
	assert.ErrorContains(t, err, "retry")
	assert.Equal(t, src.ID, underlyingOf(t, member.ID), "a refused merge writes nothing")
	assert.Empty(t, underlyingOf(t, tgt.ID), "a refused merge writes nothing")
	_, err = md.GetAsset(ctx, src.ID)
	require.NoError(t, err, "a refused merge keeps the source")
}
