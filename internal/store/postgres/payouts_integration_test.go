//go:build integration

package postgres

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/service/marketdata"
	"github.com/foxcool/greedy-eye/internal/service/portfolio"
)

// payoutFixture has a share and a bond of the source beside the shared fixture's
// coins; serving is the owner's portfolio service with payouts on.
type payoutFixture struct {
	*sharedFixture
	serving     *portfolio.Handler
	today       time.Time
	share, bond *entity.Asset
}

func newPayoutFixture(t *testing.T) *payoutFixture {
	t.Helper()
	f := &payoutFixture{sharedFixture: newSharedFixture(t), today: time.Now().UTC().Truncate(24 * time.Hour)}
	f.serving = f.handler.WithPayouts(f.store, false)
	f.share = f.paper(t, "SHARE", entity.AssetTypeStock, "FSHARE")
	f.bond = f.paper(t, "BOND", entity.AssetTypeBond, "FBOND")
	return f
}

// paper creates a paper bound to the source's refs.
func (f *payoutFixture) paper(t *testing.T, symbol string, typ entity.AssetType, refs ...string) *entity.Asset {
	t.Helper()
	a, err := f.assets.CreateAsset(f.ctx, &entity.Asset{Symbol: symbol, Name: symbol + " name", Type: typ, Market: "moex"})
	require.NoError(t, err)
	for _, ref := range refs {
		_, err := f.assets.CreateAssetExternalRef(f.ctx, &entity.AssetExternalRef{AssetID: a.ID, Source: entity.PayoutSource, Ref: ref, Origin: entity.RefOriginAuto})
		require.NoError(t, err)
	}
	return a
}

func (f *payoutFixture) day(offset int) time.Time { return f.today.AddDate(0, 0, offset) }

func (f *payoutFixture) save(t *testing.T, ref string, readAt time.Time, payouts ...entity.Payout) {
	t.Helper()
	require.NoError(t, f.assets.SavePayouts(f.ctx, entity.PayoutSource, ref, readAt, payouts))
}

func (f *payoutFixture) payouts(t *testing.T, u *entity.User, req *apiv1.GetUpcomingPayoutsRequest) *apiv1.GetUpcomingPayoutsResponse {
	t.Helper()
	resp, err := f.serving.GetUpcomingPayouts(f.as(u), connect.NewRequest(req))
	require.NoError(t, err)
	return resp.Msg
}

func roubles(s string) *decimal.Decimal { return new(decimal.RequireFromString(s)) }

func (f *payoutFixture) dividend(due, record int, amount string) entity.Payout {
	return entity.Payout{Kind: entity.PayoutDividend, DueOn: f.day(due), RecordOn: f.day(record), LastBuyOn: f.day(record - 1),
		DeclaredOn: f.day(-60), Amount: roubles(amount), Currency: "RUB", SourceType: "Regular Cash"}
}

func (f *payoutFixture) due(t *testing.T) []entity.PaperRef {
	t.Helper()
	got, err := f.assets.PapersDueForPayouts(f.ctx, entity.PayoutSource, time.Now().Add(-20*time.Hour), []string{"scam"})
	require.NoError(t, err)
	return got
}

func TestPayouts_WhatIsDue(t *testing.T) {
	f := newPayoutFixture(t)
	twice := f.paper(t, "TWICE", entity.AssetTypeFund, "FTWICE1", "FTWICE2")
	scam := f.paper(t, "SCAM", entity.AssetTypeStock, "FSCAM")
	unbound := f.paper(t, "UNBOUND", entity.AssetTypeStock)
	f.paper(t, "NOTHELD", entity.AssetTypeStock, "FNOTHELD")
	assert.Empty(t, f.due(t))

	f.hold(t, f.hot, f.share, "10", entity.LiquidityLiquid)
	f.hold(t, f.cold, f.share, "10", entity.LiquidityLiquid)
	for _, a := range []*entity.Asset{f.bond, twice, scam, unbound} {
		f.hold(t, f.hot, a, "1", entity.LiquidityLiquid)
	}
	_, err := testDB.Pool.Exec(f.ctx, "UPDATE assets SET identity_verdict = 'scam' WHERE id = $1", scam.ID)
	require.NoError(t, err)
	assert.Equal(t, []entity.PaperRef{{Ref: "FBOND", Bond: true}, {Ref: "FSHARE"}, {Ref: "FTWICE1"}}, f.due(t),
		"each paper once, whoever holds it and however often it is bound")

	now := time.Now()
	fail := func(ref string, at time.Time, problem entity.PayoutProblem) {
		t.Helper()
		require.NoError(t, f.assets.PayoutsFailed(f.ctx, entity.PayoutSource, []string{ref}, at, problem))
	}
	f.save(t, "FBOND", now.Add(-19*time.Hour))
	fail("FSHARE", now, entity.PayoutUnreadable)
	fail("FTWICE1", now, entity.PayoutUnknownPaper)
	fail("FTWICE2", now, entity.PayoutUnknownPaper)
	assert.Equal(t, []entity.PaperRef{{Ref: "FSHARE"}}, f.due(t), "a failure is asked about again at once, a paper not known the next day")

	f.save(t, "FBOND", now.Add(-21*time.Hour))
	fail("FBOND", now.Add(-time.Hour), entity.PayoutUnreadable)
	fail("FTWICE1", now.Add(-21*time.Hour), entity.PayoutUnknownPaper)
	fail("FTWICE2", now.Add(-21*time.Hour), entity.PayoutUnknownPaper)
	assert.Len(t, f.due(t), 3)
}

// brokerWith answers for every paper but those it refuses, and counts.
type brokerWith struct {
	silentProvider
	refuses map[string]error
	asked   map[string]int
}

func (b *brokerWith) Payouts(_ context.Context, paper entity.PaperRef, _, _ time.Time) ([]entity.Payout, error) {
	b.asked[paper.Ref]++
	return nil, b.refuses[paper.Ref]
}

func (b *brokerWith) PriceProvidersFor(context.Context, string) (map[string][]marketdata.PriceProvider, error) {
	return map[string][]marketdata.PriceProvider{entity.PayoutSource: {b}}, nil
}

// Papers the source always refuses end a run, and must not end the next one before
// the others had their turn. This holds for one never read and for one that was.
func TestPayouts_RefusedPapersDoNotHoldTheRest(t *testing.T) {
	for name, readBefore := range map[string]bool{"never read": false, "read before": true} {
		t.Run(name, func(t *testing.T) {
			f := newPayoutFixture(t)
			broker := &brokerWith{refuses: map[string]error{}, asked: map[string]int{}}
			long := time.Now().Add(-48 * time.Hour)
			for _, ref := range []string{"FA1", "FA2", "FA3"} {
				f.hold(t, f.hot, f.paper(t, ref, entity.AssetTypeStock, ref), "1", entity.LiquidityLiquid)
				broker.refuses[ref] = errors.New("status 400")
				if readBefore {
					f.save(t, ref, long.Add(-time.Hour))
				}
			}
			f.hold(t, f.hot, f.share, "1", entity.LiquidityLiquid)
			if readBefore {
				f.save(t, "FSHARE", long)
			}
			md := marketdata.NewHandler(f.assets, slog.New(slog.DiscardHandler)).WithProviderSource(broker).WithPayouts(f.assets)
			for range 3 {
				_, err := md.ReadPayouts(f.ctx)
				require.ErrorContains(t, err, "400")
			}
			assert.Equal(t, 1, broker.asked["FSHARE"])
		})
	}
}

// A paper bound twice is asked about by its other id once the source does not know
// the first.
func TestPayouts_SecondBinding(t *testing.T) {
	f := newPayoutFixture(t)
	twice := f.paper(t, "TWICE", entity.AssetTypeFund, "FOLD", "FNEW")
	f.hold(t, f.hot, twice, "1", entity.LiquidityLiquid)
	require.NoError(t, f.assets.PayoutsFailed(f.ctx, entity.PayoutSource, []string{"FOLD"}, time.Now(), entity.PayoutUnknownPaper))
	assert.Equal(t, []entity.PaperRef{{Ref: "FNEW"}}, f.due(t))
	f.save(t, "FNEW", time.Now(), f.dividend(10, 5, "2"))
	got := f.payouts(t, f.user, &apiv1.GetUpcomingPayoutsRequest{})
	require.Len(t, got.Payouts, 1)
	assert.Equal(t, apiv1.PayoutGap_PAYOUT_GAP_UNSPECIFIED, got.Papers[0].Gap)
}

// A position its owner left out of the sums is neither read nor shown.
func TestPayouts_ExcludedPosition(t *testing.T) {
	f := newPayoutFixture(t)
	f.hold(t, f.hot, f.share, "10", entity.LiquidityLiquid)
	f.save(t, "FSHARE", time.Now().Add(-48*time.Hour), f.dividend(10, 5, "2"))
	require.Len(t, f.due(t), 1)
	require.Len(t, f.payouts(t, f.user, &apiv1.GetUpcomingPayoutsRequest{}).Payouts, 1)
	_, err := testDB.Pool.Exec(f.ctx, "UPDATE holdings SET excluded = true, excluded_source = 'user' WHERE asset_id = $1", f.share.ID)
	require.NoError(t, err)
	assert.Empty(t, f.due(t))
	got := f.payouts(t, f.user, &apiv1.GetUpcomingPayoutsRequest{})
	assert.Empty(t, got.Payouts)
	assert.Empty(t, got.Papers)
}

// The record date and the last day to buy count to their end.
func TestGetUpcomingPayouts_DayPasses(t *testing.T) {
	f := newPayoutFixture(t)
	f.hold(t, f.hot, f.share, "10", entity.LiquidityLiquid)
	f.save(t, "FSHARE", time.Now(), f.dividend(10, 0, "2"), f.dividend(11, 1, "2"))
	got := f.payouts(t, f.user, &apiv1.GetUpcomingPayoutsRequest{}).Payouts
	require.Len(t, got, 2)
	assert.False(t, got[0].GetRecordDatePassed(), "today is the record date")
	assert.True(t, got[0].GetLastBuyDatePassed(), "and yesterday was the last day to buy")
	assert.False(t, got[1].GetLastBuyDatePassed(), "one can still buy today")
}

// A read replaces the paper's whole schedule, and a failure leaves it. Two
// dividends of one record date are two.
func TestPayouts_Stored(t *testing.T) {
	f := newPayoutFixture(t)
	read := func() *entity.PayoutSchedule {
		t.Helper()
		got, err := f.store.PayoutSchedules(f.ctx, entity.PayoutSource, []string{f.share.ID, f.usdt.ID})
		require.NoError(t, err)
		require.Len(t, got, 1, "a coin is not bound to the source")
		return got[f.share.ID]
	}
	assert.Equal(t, &entity.PayoutSchedule{}, read())

	at := time.Now().Truncate(time.Millisecond)
	f.save(t, "FBOND", at, entity.Payout{Kind: entity.PayoutOffer, DueOn: f.day(3)})
	f.save(t, "FSHARE", at, f.dividend(9, 1, "1"))
	special := entity.Payout{Kind: entity.PayoutDividend, RecordOn: f.day(5), SourceType: "Special", Cancelled: true}
	want := []entity.Payout{f.dividend(20, 5, "35.123456789"), f.dividend(20, 5, "35.123456789"), special}
	f.save(t, "FSHARE", at, want...)
	require.NoError(t, f.assets.PayoutsFailed(f.ctx, entity.PayoutSource, []string{"FSHARE"}, at.Add(time.Hour), entity.PayoutUnreadable))

	got := read()
	assert.True(t, got.ReadAt.Equal(at))
	assert.Equal(t, entity.PayoutUnreadable, got.Problem)
	require.Len(t, got.Payouts, len(want))
	for i, p := range got.Payouts {
		if want[i].Amount != nil {
			require.NotNil(t, p.Amount)
			assert.Equal(t, want[i].Amount.String(), p.Amount.String())
			p.Amount = want[i].Amount
		}
		assert.Equal(t, want[i], p)
	}

	f.save(t, "FSHARE", at)
	assert.Equal(t, entity.PayoutProblemNone, read().Problem)
	assert.Empty(t, read().Payouts)
}

func TestGetUpcomingPayouts(t *testing.T) {
	f := newPayoutFixture(t)
	unbound := f.paper(t, "UNBOUND", entity.AssetTypeStock)
	f.hold(t, f.hot, f.share, "10", entity.LiquidityLiquid)
	f.hold(t, f.manual, f.share, "2.5", entity.LiquidityLiquid) // in no portfolio
	f.hold(t, f.cold, f.share, "1000", entity.LiquidityLiquid)  // in one excluded from totals
	f.hold(t, f.hot, f.bond, "3", entity.LiquidityLiquid)
	f.hold(t, f.hot, unbound, "1", entity.LiquidityLiquid)

	undated := func(record int) entity.Payout { p := f.dividend(0, record, "1"); p.DueOn = time.Time{}; return p }
	unconfirmed, cancelled := f.dividend(40, 30, "7"), f.dividend(50, 45, "8")
	unconfirmed.DeclaredOn, cancelled.Cancelled = time.Time{}, true
	f.save(t, "FSHARE", time.Now(),
		cancelled, unconfirmed,
		f.dividend(12, -3, "35.5"), // the record date has passed, the money has not come
		undated(-50), undated(-51), // no payment date: kept for 50 days
		f.dividend(-1, -20, "2"), f.dividend(90, 60, "3"))
	coupon := entity.Payout{Kind: entity.PayoutCoupon, DueOn: f.day(0), Amount: roubles("12.34"), Currency: "RUB", SourceType: "COUPON_TYPE_FLOATING"}
	next := coupon
	next.DueOn, next.Amount, next.Currency = f.day(89), nil, ""
	f.save(t, "FBOND", time.Now().Add(-8*24*time.Hour), coupon, next, entity.Payout{Kind: entity.PayoutOffer, DueOn: f.day(30)})
	require.NoError(t, f.assets.PayoutsFailed(f.ctx, entity.PayoutSource, []string{"FBOND"}, time.Now(), entity.PayoutUnreadable))

	got := f.payouts(t, f.user, &apiv1.GetUpcomingPayoutsRequest{})
	date := func(offset int) string { return f.day(offset).Format(time.DateOnly) }
	type row struct {
		date, amount, ifHeld string
		status               apiv1.PayoutStatus
	}
	var rows []row
	for _, p := range got.Payouts {
		rows = append(rows, row{p.Date, p.GetAmountPerPaper(), p.GetAmountIfHeld(), p.Status})
	}
	assert.Equal(t, []row{
		{date(-50), "1", "12.5", apiv1.PayoutStatus_PAYOUT_STATUS_DECLARED},
		{date(0), "12.34", "37.02", apiv1.PayoutStatus_PAYOUT_STATUS_SCHEDULED},
		{date(12), "35.5", "443.75", apiv1.PayoutStatus_PAYOUT_STATUS_DECLARED},
		{date(40), "7", "87.5", apiv1.PayoutStatus_PAYOUT_STATUS_NOT_CONFIRMED},
		{date(50), "8", "", apiv1.PayoutStatus_PAYOUT_STATUS_CANCELLED},
		{date(89), "", "", apiv1.PayoutStatus_PAYOUT_STATUS_SCHEDULED},
	}, rows)

	first, dividend, last := got.Payouts[0], got.Payouts[2], got.Payouts[5]
	assert.Equal(t, apiv1.PayoutDateBasis_PAYOUT_DATE_BASIS_RECORD, first.DateBasis)
	assert.Nil(t, first.PaymentDate, "the record date does not pass for it")
	assert.Equal(t, apiv1.PayoutDateBasis_PAYOUT_DATE_BASIS_PAYMENT, dividend.DateBasis)
	assert.True(t, dividend.GetRecordDatePassed())
	assert.True(t, dividend.GetLastBuyDatePassed())
	assert.False(t, got.Payouts[3].GetRecordDatePassed())
	assert.NotNil(t, got.Payouts[3].RecordDatePassed)
	assert.Nil(t, last.AmountPerPaper, "not known is not zero")
	assert.Nil(t, last.Currency)
	assert.Nil(t, last.RecordDatePassed)

	require.Len(t, got.Offers, 1)
	assert.Equal(t, date(30), got.Offers[0].Date)
	require.Len(t, got.Papers, 3, "no coins")
	bond, share, other := got.Papers[0], got.Papers[1], got.Papers[2]
	assert.Equal(t, "12.5", share.Quantity)
	assert.Equal(t, "SHARE", share.Symbol)
	assert.False(t, share.Stale)
	assert.Equal(t, apiv1.PayoutGap_PAYOUT_GAP_UNSPECIFIED, share.Gap)
	assert.True(t, bond.Stale)
	assert.Equal(t, apiv1.PayoutGap_PAYOUT_GAP_UNREADABLE, bond.Gap)
	assert.NotNil(t, bond.ReadAt)
	assert.Equal(t, apiv1.PayoutGap_PAYOUT_GAP_NOT_BOUND, other.Gap)

	assert.Len(t, f.payouts(t, f.user, &apiv1.GetUpcomingPayoutsRequest{Days: new(uint32(365))}).Payouts, 7)
	one := f.payouts(t, f.user, &apiv1.GetUpcomingPayoutsRequest{Days: new(uint32(1))})
	assert.Equal(t, one.FromDate, one.ToDate, "one day is today")
	_, err := f.serving.GetUpcomingPayouts(f.as(f.user), connect.NewRequest(&apiv1.GetUpcomingPayoutsRequest{Days: new(uint32(366))}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))

	f.serving = f.handler.WithPayouts(f.store, true)
	off := f.payouts(t, f.user, &apiv1.GetUpcomingPayoutsRequest{})
	assert.True(t, off.TurnedOff)
	assert.Empty(t, off.Payouts)
	assert.Empty(t, off.Papers)
}

// Who may read a portfolio reads its payouts, no longer and nobody else. In a
// guest's total it counts while they marked it and it is open to them.
func TestGetUpcomingPayouts_Access(t *testing.T) {
	f := newPayoutFixture(t)
	f.hold(t, f.hot, f.share, "10", entity.LiquidityLiquid)
	f.hold(t, f.cold, f.share, "5", entity.LiquidityLiquid)
	f.save(t, "FSHARE", time.Now(), f.dividend(10, 5, "2"))
	stranger := createTestUser(t, NewUserStore(testDB.Pool))

	ofMain := &apiv1.GetUpcomingPayoutsRequest{PortfolioId: &f.main.ID}
	expected := func(u *entity.User, req *apiv1.GetUpcomingPayoutsRequest) string {
		t.Helper()
		got := f.payouts(t, u, req)
		if len(got.Papers) == 0 {
			assert.Empty(t, got.Payouts)
			return ""
		}
		require.Len(t, got.Payouts, 1, "one row whatever the number of portfolios")
		return got.Payouts[0].GetAmountIfHeld()
	}
	refused := func(u *entity.User, portfolioID string) {
		t.Helper()
		_, err := f.serving.GetUpcomingPayouts(f.as(u), connect.NewRequest(&apiv1.GetUpcomingPayoutsRequest{PortfolioId: &portfolioID}))
		assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	}
	total := &apiv1.GetUpcomingPayoutsRequest{}

	assert.Equal(t, "20", expected(f.user, ofMain))
	assert.Equal(t, "20", expected(f.user, total))
	f.marks(t, f.user, f.aside.ID, new(true), nil)
	assert.Equal(t, "30", expected(f.user, total), "both portfolios in one row")

	assert.True(t, proto.Equal(f.payouts(t, f.user, ofMain), f.payouts(t, f.partner, ofMain)), "a guest is shown what the owner is")
	refused(f.partner, f.aside.ID)
	refused(stranger, f.main.ID)
	assert.Empty(t, expected(stranger, total))
	assert.Empty(t, expected(f.partner, total), "open and not counted")
	f.marks(t, f.partner, f.main.ID, new(true), nil)
	assert.Equal(t, "20", expected(f.partner, total))

	f.shares(t, false)
	refused(f.partner, f.main.ID)
	assert.Empty(t, expected(f.partner, total))
	assert.Equal(t, []string{f.main.ID}, f.payouts(t, f.partner, total).LostPortfolioIds)
}

// A payout to come is no money: nothing that counts money moves with it.
func TestPayouts_AreNotMoney(t *testing.T) {
	f := newPayoutFixture(t)
	f.hold(t, f.hot, f.share, "10", entity.LiquidityLiquid)
	f.price(t, f.share.ID, "test", "100", time.Now())
	income := func() *apiv1.GetIncomeReportResponse {
		t.Helper()
		resp, err := f.handler.GetIncomeReport(f.as(f.user), connect.NewRequest(&apiv1.GetIncomeReportRequest{QuoteAssetId: &f.usd.ID,
			From: timestamppb.New(f.months[0]), To: timestamppb.New(f.day(1))}))
		require.NoError(t, err)
		return resp.Msg
	}
	value, earned, runway := f.value(t, f.user), income(), f.figures(t, f.user)
	require.NotEmpty(t, earned.Rows)

	f.save(t, "FSHARE", time.Now(), f.dividend(0, -10, "50"), f.dividend(10, 5, "50"))
	require.Len(t, f.payouts(t, f.user, &apiv1.GetUpcomingPayoutsRequest{}).Payouts, 2)
	requireEqual(t, value, f.value(t, f.user), "the valuation")
	requireEqual(t, earned, income(), "the income")
	requireEqual(t, runway, f.figures(t, f.user), "the runway")
}
