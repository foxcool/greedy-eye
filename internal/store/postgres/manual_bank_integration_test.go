//go:build integration

package postgres

import (
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/store"
)

// importPosition commits one position of the manual account; an empty mark is
// one the item does not have.
func (f *expenseFixture) importPosition(t *testing.T, assetID, units, mark string, dryRun bool) *apiv1.ImportPositionResult {
	t.Helper()
	item := &apiv1.ImportPositionItem{AssetId: &assetID, Amount: units, Decimals: new(uint32(2))}
	if mark != "" {
		item.Liquidity = &mark
	}
	resp, err := f.handler.ImportPositions(f.owner(), connect.NewRequest(&apiv1.ImportPositionsRequest{
		AccountId: f.manual.ID, Positions: []*apiv1.ImportPositionItem{item}, DryRun: dryRun,
	}))
	require.NoError(t, err)
	require.Len(t, resp.Msg.Items, 1)
	return resp.Msg.Items[0]
}

func (f *expenseFixture) positions(t *testing.T, assetID string) []*apiv1.Holding {
	t.Helper()
	resp, err := f.handler.ListHoldings(f.owner(), connect.NewRequest(&apiv1.ListHoldingsRequest{AccountId: &f.manual.ID, AssetId: &assetID}))
	require.NoError(t, err)
	return resp.Msg.Holdings
}

// TestImportPositions_Liquidity: money on a manual account is in the runway when
// its owner says it can be spent, in its stable part when it is a currency, and
// where it was when nobody said.
func TestImportPositions_Liquidity(t *testing.T) {
	f := newRunwayFixture(t)
	baht, err := f.assets.CreateAsset(f.ctx, &entity.Asset{Symbol: "BNKTHB", Name: "Baht", Type: entity.AssetTypeForex})
	require.NoError(t, err)
	f.price(t, baht.ID, "test", "0.03", time.Now())
	const create, update, skip = apiv1.ImportAction_IMPORT_ACTION_CREATE, apiv1.ImportAction_IMPORT_ACTION_UPDATE, apiv1.ImportAction_IMPORT_ACTION_SKIP

	for _, step := range []struct {
		name, units, mark string
		action            apiv1.ImportAction
		was               *string // the mark the plan says it replaces
		now               string
		// what the runway fixture has without the baht is 12500, 12000, 2000 and 100
		liquid, stable, locked, unflagged string
	}{
		{"nobody said", "10000", "", create, nil, "", "1250000", "1200000", "200000", "40000"},
		{"the mark alone is a change", "10000", "liquid", update, new(""), "liquid", "1280000", "1230000", "200000", "10000"},
		{"the same again", "10000", "liquid", skip, nil, "liquid", "1280000", "1230000", "200000", "10000"},
		{"a new balance keeps the mark", "20000", "", update, nil, "liquid", "1310000", "1260000", "200000", "10000"},
		{"the same balance keeps it too", "20000", "", skip, nil, "liquid", "1310000", "1260000", "200000", "10000"},
		{"put on a deposit", "20000", "locked", update, new("liquid"), "locked", "1250000", "1200000", "260000", "10000"},
	} {
		plan := f.importPosition(t, baht.ID, step.units, step.mark, true)
		done := f.importPosition(t, baht.ID, step.units, step.mark, false)
		for _, got := range []*apiv1.ImportPositionResult{plan, done} {
			require.Nil(t, got.Error, step.name)
			assert.Equal(t, step.action, got.Action, step.name)
			assert.Equal(t, step.was, got.PreviousLiquidity, step.name)
			assert.Equal(t, step.now, got.GetLiquidity(), step.name)
		}
		held := f.positions(t, baht.ID)
		require.Len(t, held, 1, "%s: one position per account and asset", step.name)
		assert.Equal(t, step.now, held[0].Liquidity, step.name)

		runway := f.runway(t, f.user, nil)
		assert.Equal(t, []string{step.liquid, step.stable, step.locked, step.unflagged},
			[]string{runway.LiquidValue, runway.LiquidStableValue, runway.LockedValue, runway.UnflaggedValue}, step.name)
	}

	refused := f.importPosition(t, baht.ID, "1", "staked", false)
	assert.Contains(t, refused.GetError(), "expected liquid or locked")
	assert.Equal(t, "2000000", f.positions(t, baht.ID)[0].Amount)
}

// TestManualHolding_Liquidity: the same mark by hand. An edit that does not name
// it leaves it, and one that names it can take it off.
func TestManualHolding_Liquidity(t *testing.T) {
	f := newExpenseFixture(t)
	created, err := f.handler.CreateHolding(f.owner(), connect.NewRequest(&apiv1.CreateHoldingRequest{Holding: &apiv1.Holding{
		AccountId: f.manual.ID, AssetId: f.usdt.ID, Amount: "100", Decimals: 2, Liquidity: "liquid"}}))
	require.NoError(t, err)
	assert.Equal(t, "liquid", created.Msg.Liquidity)
	edit := func(mark string, mask ...string) *apiv1.Holding {
		t.Helper()
		_, err := f.handler.UpdateHolding(f.owner(), connect.NewRequest(&apiv1.UpdateHoldingRequest{
			Holding:    &apiv1.Holding{Id: created.Msg.Id, Amount: "200", Decimals: 2, Liquidity: mark},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: mask},
		}))
		require.NoError(t, err)
		return f.positions(t, f.usdt.ID)[0]
	}
	assert.Equal(t, "liquid", edit("", "amount").Liquidity)
	assert.Equal(t, "locked", edit("locked", "liquidity").Liquidity)
	assert.Empty(t, edit("", "liquidity").Liquidity)
}

// TestMergeAssets_ManualPositionsCollideWhateverTheirLiquidity: a merge would
// leave a manual account with two positions in one asset, of which an import
// sees one. The list of candidates says beforehand what the merge then does.
func TestMergeAssets_ManualPositionsCollideWhateverTheirLiquidity(t *testing.T) {
	f := newLedgerFixture(t)
	md := NewMarketDataStore(testDB.Pool)
	source := createSymbolAsset(t, md, "CANDMARK", "Mark A", entity.MarketCrypto)
	target := createSymbolAsset(t, md, "CANDMARK", "Mark B", entity.ContractMarket("eth", "0xmark"))
	src, tgt := mergeHolding(t, f, f.account.ID, source.ID), mergeHolding(t, f, f.account.ID, target.ID)
	_, err := testDB.Pool.Exec(f.ctx, "UPDATE holdings SET amount = 1, liquidity = CASE WHEN id = $1 THEN 'liquid' ELSE '' END WHERE id IN ($1, $2)", src, tgt)
	require.NoError(t, err)
	overlaps := func(accountType string) bool {
		t.Helper()
		_, err := testDB.Pool.Exec(f.ctx, "UPDATE accounts SET type = $1 WHERE id = $2", accountType, f.account.ID)
		require.NoError(t, err)
		pairs := listCandidates(t, linkHandler(), linkAdminCtx(), 10, "").Pairs
		require.Len(t, pairs, 1)
		return pairs[0].HoldingsOverlap
	}

	assert.True(t, overlaps("manual"))
	_, err = md.MergeAssets(f.ctx, mergeOpts(source, target, false))
	require.ErrorIs(t, err, store.ErrConstraint)
	assert.ErrorContains(t, err, src+" vs "+tgt)

	assert.False(t, overlaps("wallet"), "a synced account keeps a row per liquidity")
	_, err = md.MergeAssets(f.ctx, mergeOpts(source, target, false))
	require.NoError(t, err)
}

// purchase is one line of a bank statement.
func (f *expenseFixture) purchase(ref, payee, units string, at time.Time) *apiv1.ImportTransactionItem {
	item := &apiv1.ImportTransactionItem{
		Kind: apiv1.LedgerEventKind_LEDGER_EVENT_KIND_WITHDRAWAL, ExecutedAt: timestamppb.New(at),
		Legs: []*apiv1.ImportLedgerLeg{{
			AssetId: &f.usdt.ID, Direction: apiv1.LedgerLegDirection_LEDGER_LEG_DIRECTION_OUT,
			Role: apiv1.LedgerLegRole_LEDGER_LEG_ROLE_PRINCIPAL, Amount: units, Decimals: new(uint32(2)),
		}},
	}
	if ref != "" {
		item.ExternalRef = &ref
	}
	if payee != "" {
		item.Payee = &payee
	}
	return item
}

func (f *expenseFixture) importStatement(t *testing.T, items ...*apiv1.ImportTransactionItem) *apiv1.ImportTransactionsResponse {
	t.Helper()
	resp, err := f.handler.ImportTransactions(f.owner(), connect.NewRequest(&apiv1.ImportTransactionsRequest{AccountId: f.manual.ID, Transactions: items}))
	require.NoError(t, err)
	return resp.Msg
}

// TestPayee: whom a statement line paid is kept as written, returned by both
// lists and found by a part of it, and is no part of what makes a duplicate.
func TestPayee(t *testing.T) {
	f := newExpenseFixture(t)
	at := time.Now().UTC().AddDate(0, 0, -10)
	names := []string{"Кофейня «Ёлка»", "ร้านกาแฟ สยาม", "100% Juice_Bar", "ELKA Market"}
	var lines []*apiv1.ImportTransactionItem
	for i, name := range names {
		lines = append(lines, f.purchase("bank-"+uuid.NewString(), "  "+name+" ", "5", at.Add(time.Duration(i)*time.Hour)))
	}
	lines = append(lines, f.purchase("", "", "7", at.Add(5*time.Hour)))
	require.Equal(t, int32(5), f.importStatement(t, lines...).Created)

	found := func(part string) (ledger, unclassified []string) {
		t.Helper()
		events, err := f.handler.ListLedger(f.owner(), connect.NewRequest(&apiv1.ListLedgerRequest{AccountId: f.manual.ID, Payee: &part}))
		require.NoError(t, err)
		for _, e := range events.Msg.Events {
			ledger = append(ledger, e.GetPayee())
		}
		outflows, err := f.handler.ListUnclassifiedOutflows(f.owner(), connect.NewRequest(&apiv1.ListUnclassifiedOutflowsRequest{Payee: &part}))
		require.NoError(t, err)
		for _, o := range outflows.Msg.Outflows {
			unclassified = append(unclassified, o.GetEvent().GetPayee())
		}
		return ledger, unclassified
	}
	for part, want := range map[string][]string{
		"":       append(append([]string{}, names...), ""),
		"  ":     append(append([]string{}, names...), ""),
		"ёЛКА":   names[:1],
		"กาแฟ":   names[1:2],
		"%":      names[2:3],
		"_bar":   names[2:3],
		"elka":   names[3:],
		"absent": nil,
	} {
		ledger, unclassified := found(part)
		assert.Equal(t, want, ledger, "ledger by %q", part)
		assert.Equal(t, want, unclassified, "unclassified by %q", part)
	}

	// The same lines under another name are the same lines, with a ref or without.
	lines[0].Payee, lines[4].Payee = new("Renamed"), new("Named later")
	assert.Equal(t, int32(5), f.importStatement(t, lines...).Skipped)
	ledger, _ := found("named")
	assert.Empty(t, ledger, "a repeated import changes no recorded event")

	_, err := f.handler.ImportOutflow(f.owner(), connect.NewRequest(&apiv1.ImportOutflowRequest{
		AccountId: f.manual.ID, AssetId: &f.usdt.ID, Amount: "3", ExecutedAt: timestamppb.New(at), CategoryId: f.food,
		Payee: new(" Night Market "), DryRun: new(false),
	}))
	require.NoError(t, err)
	ledger, unclassified := found("night")
	assert.Equal(t, []string{"Night Market"}, ledger)
	assert.Empty(t, unclassified, "it was classified as it was recorded")
}

// TestPayee_Refused: what the database cannot hold, or nobody is called, is the
// caller's mistake wherever a payee is taken, and nothing is written.
func TestPayee_Refused(t *testing.T) {
	f := newExpenseFixture(t)
	at := time.Now().UTC().AddDate(0, 0, -10)
	for payee, want := range map[string]string{
		"Corner\x00Shop":                     "zero byte",
		strings.Repeat("ё", 513):             "longer than 512",
		strings.Repeat("ё", 512):             "",
		" " + strings.Repeat("s", 512) + " ": "",
	} {
		check := func(where string, err error) {
			t.Helper()
			if want == "" {
				assert.NoError(t, err, where)
				return
			}
			assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), where)
			assert.ErrorContains(t, err, want, where)
		}
		_, err := f.handler.ListLedger(f.owner(), connect.NewRequest(&apiv1.ListLedgerRequest{AccountId: f.manual.ID, Payee: &payee}))
		check("ledger", err)
		_, err = f.handler.ListUnclassifiedOutflows(f.owner(), connect.NewRequest(&apiv1.ListUnclassifiedOutflowsRequest{Payee: &payee}))
		check("unclassified", err)
		before := f.countRows(t, "ledger_events")
		_, err = f.handler.ImportOutflow(f.owner(), connect.NewRequest(&apiv1.ImportOutflowRequest{
			AccountId: f.manual.ID, AssetId: &f.usdt.ID, Amount: "3", ExecutedAt: timestamppb.New(at), CategoryId: f.food,
			Payee: &payee, DryRun: new(false),
		}))
		check("outflow", err)
		item := f.importStatement(t, f.purchase(uuid.NewString(), payee, "1", at)).Items[0]
		written := f.countRows(t, "ledger_events") - before
		if want == "" {
			assert.Nil(t, item.Error)
			assert.Equal(t, 2, written)
			continue
		}
		assert.Contains(t, item.GetError(), want)
		assert.Zero(t, written)
	}
}

// TestPayee_NotForAGuest: a person who reads the portfolio is not told whom its
// owner paid, and cannot ask by name either.
func TestPayee_NotForAGuest(t *testing.T) {
	f := newRunwayFixture(t)
	_, err := testDB.Pool.Exec(f.ctx, "UPDATE accounts SET portfolio_id = $1 WHERE id = $2", f.main.ID, f.manual.ID)
	require.NoError(t, err)
	require.Equal(t, int32(1), f.importStatement(t, f.purchase("bank-1", "Clinic", "5", time.Now().Add(-time.Hour))).Created)
	for _, level := range []string{"view", "edit"} {
		guest := createTestUser(t, NewUserStore(testDB.Pool))
		_, err := testDB.Pool.Exec(f.ctx, `INSERT INTO portfolio_access (id, portfolio_id, owner_id, user_id, level, created_at, accepted_at)
			VALUES (gen_random_uuid(), $1, $2, $3, $4, now(), now())`, f.main.ID, f.user.ID, guest.ID, level)
		require.NoError(t, err)
		ctx := middleware.ContextWithUser(f.ctx, guest)

		events, err := f.handler.ListLedger(ctx, connect.NewRequest(&apiv1.ListLedgerRequest{AccountId: f.manual.ID}))
		require.NoError(t, err)
		require.Len(t, events.Msg.Events, 1)
		assert.Nil(t, events.Msg.Events[0].Payee)
		outflows, err := f.handler.ListUnclassifiedOutflows(ctx, connect.NewRequest(&apiv1.ListUnclassifiedOutflowsRequest{AccountId: &f.manual.ID}))
		require.NoError(t, err)
		require.Len(t, outflows.Msg.Outflows, 1)
		assert.Nil(t, outflows.Msg.Outflows[0].Event.Payee)

		for _, part := range []string{"clinic", "absent"} {
			_, err = f.handler.ListLedger(ctx, connect.NewRequest(&apiv1.ListLedgerRequest{AccountId: f.manual.ID, Payee: &part}))
			assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
			_, err = f.handler.ListUnclassifiedOutflows(ctx, connect.NewRequest(&apiv1.ListUnclassifiedOutflowsRequest{AccountId: &f.manual.ID, Payee: &part}))
			assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
		}
	}
}

// currency adds a currency worth the given units of the display one from the
// ninth of each of the months.
func (f *spendingFixture) currency(t *testing.T, symbol string, months []time.Time, units ...string) *entity.Asset {
	t.Helper()
	a, err := f.assets.CreateAsset(f.ctx, &entity.Asset{Symbol: symbol, Name: symbol, Type: entity.AssetTypeForex})
	require.NoError(t, err)
	for i, m := range months {
		f.price(t, a.ID, "cbr", units[i%len(units)], m.AddDate(0, 0, 8))
	}
	return a
}

// bankSpend records a classified line of a statement on the manual account, on
// the tenth of the month.
func (f *spendingFixture) bankSpend(t *testing.T, asset *entity.Asset, units string, month time.Time) {
	t.Helper()
	_, err := f.store.CreateLedgerEvent(f.ctx, &entity.LedgerEvent{
		AccountID: f.manual.ID, Kind: entity.LedgerKindWithdrawal, ExecutedAt: month.AddDate(0, 0, 9),
		Source: string(entity.SourceLLMImport), ExpenseKind: entity.ExpenseSpend, CategoryID: f.food,
		Legs: []entity.LedgerLeg{{
			AssetID: asset.ID, Direction: entity.LedgerOut, Role: entity.LedgerRolePrincipal,
			Amount: decimal.RequireFromString(units).Shift(2), Decimals: 2,
		}},
	})
	require.NoError(t, err)
}

func monthValues(b *apiv1.GetBurnResponse) (values []string, covered []bool) {
	for _, m := range b.Months {
		values, covered = append(values, m.Value), append(covered, m.Covered)
	}
	return values, covered
}

const nothingRecorded = "nothing is recorded in "

// TestSpending_BankStatement: lines of a statement in two currencies are in the
// burn at the rate of their dates, and the withdrawal that brought the money to
// the bank is not counted beside them once it is marked.
func TestSpending_BankStatement(t *testing.T) {
	f := newSpendingFixture(t)
	f.history(t) // 1000 a month from the wallet
	baht, rouble := f.currency(t, "BNKTHB", f.months, "0.03", "0.02"), f.currency(t, "BNKRUB", f.months, "0.01")
	var sent []*entity.LedgerEvent
	for _, m := range f.months {
		sent = append(sent, f.spend(t, f.hot.ID, "0xotc", "350", m.AddDate(0, 0, 9), "", ""))
		f.bankSpend(t, baht, "10000", m)
		f.bankSpend(t, rouble, "5000", m)
	}
	values, _ := monthValues(f.burn(t, f.user, nil))
	assert.Equal(t, []string{"170000", "160000", "170000", "160000", "170000", "160000"}, values, "counted twice until it is marked")

	for _, e := range sent {
		_, err := testDB.Pool.Exec(f.ctx, "UPDATE ledger_events SET expense_kind = 'own_transfer' WHERE id = $1", e.ID)
		require.NoError(t, err)
	}
	got := f.burn(t, f.user, nil)
	values, covered := monthValues(got)
	assert.Equal(t, []string{"135000", "125000", "135000", "125000", "135000", "125000"}, values)
	assert.NotContains(t, covered, false)
	assert.Equal(t, "130000", got.GetMonthlyValue())
	assert.NotContains(t, strings.Join(got.Warnings, "\n"), nothingRecorded)
}

// TestSpending_MonthWithoutAStatement: such a month stays in the average, and
// the answers say that it may be short; one line per account.
func TestSpending_MonthWithoutAStatement(t *testing.T) {
	f := newSpendingFixture(t)
	f.history(t)
	baht := f.currency(t, "BNKTHB", f.months, "0.03")
	silent := func(warnings []string) (out []string) {
		for _, w := range warnings {
			if strings.Contains(w, nothingRecorded) {
				out = append(out, w)
			}
		}
		return out
	}
	names := func(months ...time.Time) string {
		var out []string
		for _, m := range months {
			out = append(out, m.Format("2006-01"))
		}
		return "ledger: " + nothingRecorded + strings.Join(out, ", ") + "; either"
	}
	assert.Empty(t, silent(f.burn(t, f.user, nil).Warnings), "nobody keeps spending on the account")

	for _, i := range []int{1, 2, 4} {
		f.bankSpend(t, baht, "10000", f.months[i])
	}
	got := f.burn(t, f.user, nil)
	assert.Equal(t, int32(6), got.CoveredMonths, "a warning changes no figure")
	assert.Equal(t, "115000", got.GetMonthlyValue())
	require.Len(t, silent(got.Warnings), 1)
	assert.Contains(t, silent(got.Warnings)[0], names(f.months[0], f.months[3], f.months[5]), "before the first record and after the last as well")

	assert.Empty(t, silent(f.report(t, f.user, f.months[1], f.months[3], nil).Warnings))
	report := silent(f.report(t, f.user, f.months[4], time.Now().AddDate(0, 2, 0), nil).Warnings)
	require.Len(t, report, 1)
	assert.Contains(t, report[0], names(f.months[5]), "a month that is not over is not named")

	// Any record says that somebody looked at the month.
	_, err := f.store.CreateLedgerEvent(f.ctx, &entity.LedgerEvent{
		AccountID: f.manual.ID, Kind: entity.LedgerKindDeposit, ExecutedAt: f.months[3], Source: string(entity.SourceLLMImport),
		Legs: []entity.LedgerLeg{{AssetID: baht.ID, Direction: entity.LedgerIn, Role: entity.LedgerRolePrincipal, Amount: decimal.NewFromInt(1), Decimals: 2}},
	})
	require.NoError(t, err)
	assert.Contains(t, silent(f.burn(t, f.user, nil).Warnings)[0], names(f.months[0], f.months[5]))
}

// TestSpending_CurrencyWithNoRateIsAGap: a currency is never taken for a token
// nobody prices, so a month spent in one we hold no rate for is not covered.
func TestSpending_CurrencyWithNoRateIsAGap(t *testing.T) {
	f := newSpendingFixture(t)
	f.history(t)
	f.bankSpend(t, f.currency(t, "BNKTHB", nil), "10000", f.months[2])
	spam := createTestAsset(t, f.assets, "Never priced")
	f.bankSpend(t, spam, "10000", f.months[3])
	fake := f.currency(t, "BNKFAKE", nil)
	_, err := testDB.Pool.Exec(f.ctx, "UPDATE assets SET identity_verdict = 'scam', verdict_source = 'user' WHERE id = $1", fake.ID)
	require.NoError(t, err)
	f.bankSpend(t, fake, "10000", f.months[4])

	got := f.burn(t, f.user, nil)
	_, covered := monthValues(got)
	assert.Equal(t, []bool{true, true, false, true, true, true}, covered)
	assert.Contains(t, strings.Join(got.Months[2].Gaps, " "), "no price near their date")
	require.Len(t, got.Unvalued, 3)
	for _, u := range got.Unvalued {
		assert.Equal(t, u.Symbol == "BNKTHB", u.PriceGap, u.Symbol)
	}
}

// TestSpending_ReportSinceTheYearOne: the longest period a request can name gives an
// answer of an ordinary size, and one of several years counts every month of it.
func TestSpending_ReportSinceTheYearOne(t *testing.T) {
	f := newSpendingFixture(t)
	f.history(t)
	baht := f.currency(t, "BNKTHB", f.months, "0.03")
	f.bankSpend(t, baht, "10000", f.months[1])

	report := f.report(t, f.user, time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC), time.Now(), nil)
	assert.Less(t, proto.Size(report), 10_000)
	assert.Contains(t, strings.Join(report.Warnings, "\n"),
		nothingRecorded+"0001-01 to "+f.months[0].Format("2006-01")+", "+f.months[2].Format("2006-01")+" to "+f.months[5].Format("2006-01"))
	sums := func(r *apiv1.GetSpendingReportResponse) []string {
		var out []string
		for _, row := range r.Rows {
			out = append(out, row.Value)
		}
		return out
	}
	years := f.report(t, f.user, time.Now().AddDate(-5, 0, 0), time.Now(), nil)
	require.NotEmpty(t, years.Rows)
	assert.Equal(t, sums(years), sums(report))
}

// TestImportPositions_SeveralInOneCurrency: a balance is not written to one of two
// positions, where it would count together with the other; a full snapshot without
// the currency closes both.
func TestImportPositions_SeveralInOneCurrency(t *testing.T) {
	f := newRunwayFixture(t)
	baht, err := f.assets.CreateAsset(f.ctx, &entity.Asset{Symbol: "BNKTHB", Name: "Baht", Type: entity.AssetTypeForex})
	require.NoError(t, err)
	add := func(mark string) string {
		t.Helper()
		resp, err := f.handler.CreateHolding(f.owner(), connect.NewRequest(&apiv1.CreateHoldingRequest{Holding: &apiv1.Holding{
			AccountId: f.manual.ID, AssetId: baht.ID, Amount: "100000", Decimals: 2, Liquidity: mark}}))
		require.NoError(t, err)
		return resp.Msg.Id
	}
	liquid, locked := add("liquid"), add("locked")

	for _, dryRun := range []bool{true, false} {
		for _, mark := range []string{"", "liquid"} {
			got := f.importPosition(t, baht.ID, "1500", mark, dryRun)
			require.NotNil(t, got.Error)
			assert.Contains(t, *got.Error, "1000 (liquid, holding "+liquid+")")
			assert.Contains(t, *got.Error, "1000 (locked, holding "+locked+")")
		}
	}
	rows := f.positions(t, baht.ID)
	require.Len(t, rows, 2)
	for _, r := range rows {
		assert.Equal(t, "100000", r.Amount, "neither was changed")
	}

	resp, err := f.handler.ImportPositions(f.owner(), connect.NewRequest(&apiv1.ImportPositionsRequest{
		AccountId: f.manual.ID, FullSnapshot: true, Positions: []*apiv1.ImportPositionItem{{AssetId: &f.usdt.ID, Amount: "1"}}}))
	require.NoError(t, err)
	assert.Zero(t, resp.Msg.Failed)
	assert.Empty(t, f.positions(t, baht.ID), "both are absent from the snapshot")
}
