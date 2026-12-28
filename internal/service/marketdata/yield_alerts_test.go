package marketdata

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"testing"
	"time"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var checkDay = time.Date(2027, 2, 10, 0, 0, 0, 0, time.UTC)

// record is a pool's row the given days before checkDay, written at 01:10.
func record(back int, p entity.YieldPool) entity.YieldSnapshot {
	day := checkDay.AddDate(0, 0, -back)
	return entity.YieldSnapshot{YieldPool: p, Day: day, RecordedAt: day.Add(70 * time.Minute)}
}

// rates is a history of base rates, oldest first and ending on checkDay; "-" is
// a day with no record.
func rates(values ...string) poolHistory {
	h := poolHistory{}
	for i, v := range values {
		if v != "-" {
			s := record(len(values)-1-i, stablePool("p", "100", v))
			h[s.Day] = s
		}
	}
	return h
}

func flat(days int, v string) []string { return slices.Repeat([]string{v}, days) }

func edit(h poolHistory, back int, change func(*entity.YieldSnapshot)) poolHistory {
	day := checkDay.AddDate(0, 0, -back)
	s := h[day]
	change(&s)
	h[day] = s
	return h
}

func TestCheckRate_TwoDaysInARow(t *testing.T) {
	month := flat(30, "4")
	for name, tc := range map[string]struct {
		history poolHistory
		want    alertVerdict
	}{
		"ordinary":                {rates(append(month, "4.1", "4.2")...), verdictClear},
		"one day is silent":       {rates(append(month, "4", "6")...), verdictHold},
		"two days alert":          {rates(append(month, "6", "6")...), verdictOver},
		"two days down alert":     {rates(append(month, "2", "2")...), verdictOver},
		"back for one day":        {rates(append(month, "6", "4")...), verdictHold},
		"up and then down":        {rates(append(month, "6", "2")...), verdictHold},
		"the day before missing":  {rates(append(month, "-", "6")...), verdictUnknown},
		"missing but ordinary":    {rates(append(month, "-", "4")...), verdictHold},
		"exactly the limit":       {rates(append(month, "5.5", "5.55")...), verdictOver}, // means 4 and 4.05
		"just below on one of it": {rates(append(month, "5.4999", "6")...), verdictHold},
	} {
		t.Run(name, func(t *testing.T) {
			got := tc.history.checkRate(checkDay, nil, dec("1.5"))
			assert.Equal(t, tc.want, got.verdict)
			assert.Equal(t, tc.want == verdictUnknown, got.reason != "")
		})
	}
}

// TestCheckRate_ShortHistory: nothing is judged until 25 days before the checked
// one are on record, whatever mean the publisher states.
func TestCheckRate_ShortHistory(t *testing.T) {
	jump := func(days int) alertCheck {
		h := rates(append(flat(days, "4"), "9", "9")...)
		for d, s := range h {
			s.MeanRate30d = decPtr("4")
			h[d] = s
		}
		return h.checkRate(checkDay, nil, dec("1.5"))
	}
	for _, days := range []int{0, 1, 7, 23} {
		got := jump(days)
		assert.Equal(t, verdictUnknown, got.verdict, "%d days", days)
		assert.Contains(t, got.reason, "fewer than 25 days", "%d days", days)
		assert.Nil(t, got.alert.MeanRate)
	}
	assert.Equal(t, verdictUnknown, jump(24).verdict, "today can be measured, the day before cannot")
	got := jump(25)
	assert.Equal(t, verdictOver, got.verdict)
	assert.False(t, got.alert.MeanFromPublisher)
}

// TestCheckRate_RewardsThatEndedBeforeTheRecord is a real pool of 2026-12-23: a
// reward of about 4 points ended the day before the record began. The publisher's
// mean of 8.23 still held it, while the base rate had been near 3 all along.
func TestCheckRate_RewardsThatEndedBeforeTheRecord(t *testing.T) {
	h := rates("3.1981", "3.18818", "3.18776")
	for d, s := range h {
		s.MeanRate30d = decPtr("8.22681")
		h[d] = s
	}
	got := h.checkRate(checkDay, nil, dec("1.5"))
	assert.Equal(t, verdictUnknown, got.verdict)
	assert.Contains(t, got.reason, "fewer than 25 days")
}

func TestCheckRate_MissingBaseRateIsNotZero(t *testing.T) {
	h := edit(rates(flat(32, "4")...), 0, func(s *entity.YieldSnapshot) { s.BaseRate = nil })
	got := h.checkRate(checkDay, nil, dec("1.5"))
	assert.Equal(t, verdictUnknown, got.verdict)
	assert.Contains(t, got.reason, "no base rate")

	h = edit(rates(flat(32, "4")...), 10, func(s *entity.YieldSnapshot) { s.BaseRate = nil })
	assert.Equal(t, "4", h.checkRate(checkDay, nil, dec("1.5")).alert.MeanRate.String(), "nor does it pull the mean down")

	h = edit(edit(rates(flat(32, "4")...), 0, func(s *entity.YieldSnapshot) { s.BaseRate = decPtr("0") }), 1,
		func(s *entity.YieldSnapshot) { s.BaseRate = decPtr("0") })
	assert.Equal(t, verdictOver, h.checkRate(checkDay, nil, dec("1.5")).verdict, "a stated zero is a rate that fell")
}

// sizes is a history of pool sizes in millions, oldest first, ending on checkDay.
func sizes(values ...string) poolHistory {
	h := poolHistory{}
	for i, v := range values {
		if v != "-" {
			s := record(len(values)-1-i, stablePool("p", v, "4"))
			h[s.Day] = s
		}
	}
	return h
}

func outflow(h poolHistory) alertCheck { return h.checkOutflow(checkDay, testYieldConfig) }

func TestCheckOutflow_BothLimits(t *testing.T) {
	for name, tc := range map[string]struct {
		sizes []string
		want  alertVerdict
	}{
		"steady":                      {[]string{"100", "100", "100", "100", "100", "100", "100", "100"}, verdictClear},
		"ten percent in a day":        {[]string{"100", "100", "100", "100", "100", "100", "100", "90"}, verdictOver},
		"just under in a day":         {[]string{"100", "100", "100", "100", "100", "100", "100", "90.0001"}, verdictClear},
		"twenty in seven":             {[]string{"100", "97", "94", "91", "88", "85", "82", "80"}, verdictOver},
		"just under in seven":         {[]string{"100", "97", "94", "91", "88", "85", "82", "80.0001"}, verdictClear},
		"twenty in eight is not":      {[]string{"100", "95", "93", "91", "89", "87", "85", "83", "80"}, verdictClear},
		"growth":                      {[]string{"100", "100", "100", "100", "100", "100", "100", "300"}, verdictClear},
		"six days on record":          {[]string{"100", "100", "100", "100", "100", "100", "50"}, verdictUnknown},
		"yesterday missing, fell":     {[]string{"100", "100", "100", "100", "100", "100", "-", "80"}, verdictOver},
		"yesterday missing, steady":   {[]string{"100", "100", "100", "100", "100", "100", "-", "100"}, verdictUnknown},
		"a younger day stands in":     {[]string{"100", "-", "100", "95", "92", "90", "88", "85", "80"}, verdictOver},
		"an older day does not":       {[]string{"100", "-", "-", "-", "90", "88", "85", "83", "80"}, verdictUnknown},
		"the pool returned to record": {[]string{"100", "-", "-", "-", "-", "-", "-", "-", "50"}, verdictUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			got := outflow(sizes(tc.sizes...))
			assert.Equal(t, tc.want, got.verdict)
			assert.Equal(t, tc.want == verdictUnknown, got.reason != "")
		})
	}
	got := outflow(sizes("100", "97", "94", "91", "88", "85", "82", "75"))
	assert.Equal(t, "-8.54", got.alert.Change1d.String())
	assert.Equal(t, "-25", got.alert.Change7d.String())
	assert.Contains(t, outflow(sizes("100", "50")).reason, "fewer than 7 days")
}

// TestCheckOutflow_LateRowIsNotADay: yesterday's first run wrote its row at
// 01:10 and today's failed until 19:10, so 42 hours lie between them.
func TestCheckOutflow_LateRowIsNotADay(t *testing.T) {
	late := func(hours int) alertCheck {
		return outflow(edit(sizes("100", "100", "100", "100", "100", "100", "100", "88"), 0,
			func(s *entity.YieldSnapshot) { s.RecordedAt = s.RecordedAt.Add(time.Duration(hours) * time.Hour) }))
	}
	assert.Equal(t, verdictOver, late(6).verdict)
	got := late(18)
	assert.Equal(t, verdictUnknown, got.verdict)
	assert.Nil(t, got.alert.Change1d)
	assert.Equal(t, "-12", got.alert.Change7d.String(), "measured from the day after, 6 days and 18 hours")
}

// staked is a history of a staking pool: coins in thousands and the coin's
// price, one pair a day, ending on checkDay.
func staked(pairs ...[2]string) poolHistory {
	h := poolHistory{}
	for i, p := range pairs {
		price := dec(p[1])
		s := record(len(pairs)-1-i, stakingPool("p", "0", "3", "coingecko:ethereum"))
		s.SizeUSD, s.CoinPriceUSD = dec(p[0]).Shift(3).Mul(price), &price
		h[s.Day] = s
	}
	return h
}

func TestCheckOutflow_StakingIsCountedInCoins(t *testing.T) {
	week := slices.Repeat([][2]string{{"100", "2000"}}, 7)
	got := outflow(staked(append(week, [2]string{"100", "1600"})...))
	assert.Equal(t, verdictClear, got.verdict, "the coin fell 20 percent and nobody left")
	assert.Equal(t, "0", got.alert.Change1d.String())
	assert.Equal(t, entity.OutflowInCoins, got.alert.Measure)

	got = outflow(staked(append(week, [2]string{"80", "2400"})...))
	assert.Equal(t, verdictOver, got.verdict, "a fifth left while the price hid it in dollars")
	assert.Equal(t, "-20", got.alert.Change7d.String())

	got = outflow(edit(staked(append(week, [2]string{"50", "2000"})...), 0, func(s *entity.YieldSnapshot) { s.CoinPriceUSD = nil }))
	assert.Equal(t, verdictUnknown, got.verdict)
	assert.Contains(t, got.reason, "no price")

	other := staked(append(week, [2]string{"50", "2000"})...)
	for back := 1; back <= 7; back++ {
		edit(other, back, func(s *entity.YieldSnapshot) { s.Coin = "solana:x" })
	}
	assert.Equal(t, verdictUnknown, outflow(other).verdict, "coins of two kinds do not compare")
}

// TestCheckOutflow_FrozenSize: the source did not refresh the pool while the
// coin's price rose by a quarter.
func TestCheckOutflow_FrozenSize(t *testing.T) {
	week := slices.Repeat([][2]string{{"100", "2000"}}, 7)
	h := edit(staked(append(week, [2]string{"100", "2500"})...), 0, func(s *entity.YieldSnapshot) { s.SizeUSD = dec("200000000") })
	got := outflow(h)
	assert.Equal(t, verdictUnknown, got.verdict)
	assert.Contains(t, got.reason, "not refreshed")

	assert.Equal(t, verdictClear, outflow(sizes("100", "100", "100", "100", "100", "100", "100", "100")).verdict,
		"an unchanged number of dollars is an ordinary day for a stablecoin")
}

// market is a history of a pool that lends: deposits and loans in millions, one
// pair a day, ending on checkDay. No loans stands for a day they were not read,
// when the first figure is the size.
func market(pairs ...[2]string) poolHistory {
	h := poolHistory{}
	for i, p := range pairs {
		s := record(len(pairs)-1-i, stablePool("p", p[0], "4"))
		if p[1] != "" {
			deposits, loans := dec(p[0]).Shift(6), dec(p[1]).Shift(6)
			s.DepositsUSD, s.LoansUSD, s.SizeUSD = &deposits, &loans, deposits.Sub(loans)
		}
		h[s.Day] = s
	}
	return h
}

func TestCheckOutflow_LendingIsMeasuredByDeposits(t *testing.T) {
	week := slices.Repeat([][2]string{{"1000", "600"}}, 7)
	for name, tc := range map[string]struct {
		today [2]string
		want  alertVerdict
		day   string
	}{
		"new loans took half of what was free":     {[2]string{"1000", "800"}, verdictClear, "0"},
		"ten percent of deposits left in a day":    {[2]string{"900", "600"}, verdictOver, "-10"},
		"just under":                               {[2]string{"900.01", "600"}, verdictClear, "-10"},
		"they left while loans were repaid":        {[2]string{"800", "400"}, verdictOver, "-20"},
		"nobody borrows any more, deposits stayed": {[2]string{"1000", "0"}, verdictClear, "0"},
	} {
		t.Run(name, func(t *testing.T) {
			got := outflow(market(append(slices.Clone(week), tc.today)...))
			assert.Equal(t, tc.want, got.verdict)
			assert.Equal(t, entity.OutflowOfDeposits, got.alert.Measure)
			assert.Equal(t, tc.day, got.alert.Change1d.String())
		})
	}
	slow := market([2]string{"1000", "600"}, [2]string{"970", "600"}, [2]string{"940", "600"}, [2]string{"910", "600"},
		[2]string{"880", "600"}, [2]string{"850", "600"}, [2]string{"825", "600"}, [2]string{"800", "600"})
	assert.Equal(t, verdictOver, outflow(slow).verdict, "a fifth in seven days")

	got := outflow(sizes("100", "100", "100", "100", "100", "100", "100", "50"))
	assert.Equal(t, verdictOver, got.verdict, "a pool the source does not list as lending keeps the ordinary rule")
	assert.Equal(t, entity.OutflowOfSize, got.alert.Measure)
}

// TestCheckOutflow_NeverDepositsAgainstSize: in each case the size of one day
// next to the deposits of another would read as a fall of 60 percent.
func TestCheckOutflow_NeverDepositsAgainstSize(t *testing.T) {
	lent, size := [2]string{"1000", "600"}, [2]string{"400", ""}
	days := func(n int, p [2]string) [][2]string { return slices.Repeat([][2]string{p}, n) }

	got := outflow(market(append(days(7, size), lent)...))
	assert.Equal(t, verdictUnknown, got.verdict, "the first day deposits are read")
	assert.Nil(t, got.alert.Change1d)
	assert.Nil(t, got.alert.Change7d)
	assert.Equal(t, entity.OutflowOfDeposits, got.alert.Measure)

	got = outflow(market(append(days(6, size), lent, [2]string{"850", "600"})...))
	assert.Equal(t, verdictOver, got.verdict, "the second day has a day to compare with")
	assert.Equal(t, "-15", got.alert.Change1d.String())
	assert.Nil(t, got.alert.Change7d)

	got = outflow(market(append(days(7, lent), size)...))
	assert.Equal(t, verdictUnknown, got.verdict, "deposits were not read today")
	assert.Contains(t, got.reason, "deposits were not read")
	assert.Empty(t, got.alert.Measure)

	got = outflow(market(append(append(days(1, lent), days(6, size)...), size)...))
	assert.Equal(t, verdictUnknown, got.verdict, "seven days back is still a week")
	got = outflow(market(append(append(days(1, lent), days(7, size)...), [2]string{"200", ""})...))
	assert.Equal(t, verdictOver, got.verdict, "after a week without deposits the size is judged, and only against sizes")
	assert.Equal(t, entity.OutflowOfSize, got.alert.Measure)
	assert.Equal(t, "-50", got.alert.Change7d.String())

	off := testYieldConfig
	off.DepositsOff = true
	got = market(append(days(7, lent), size)...).checkOutflow(checkDay, off)
	assert.Equal(t, verdictClear, got.verdict, "turned off: sizes against sizes, which did not change")
	assert.Equal(t, "0", got.alert.Change7d.String())
	assert.Equal(t, entity.OutflowOfSize, got.alert.Measure)
	got = market(append(days(7, lent), [2]string{"1000", "800"})...).checkOutflow(checkDay, off)
	assert.Equal(t, verdictOver, got.verdict, "and new loans look like an outflow again")
}

func TestRulesAreTurnedOffByZero(t *testing.T) {
	fell := sizes("100", "100", "100", "100", "100", "100", "100", "50")
	kinds := func(change func(*YieldConfig)) (out []string) {
		c := testYieldConfig
		change(&c)
		for _, check := range c.checkPool(fell, nil, checkDay) {
			line := string(check.alert.Kind)
			if check.verdict == verdictOver {
				line += " over"
			}
			if check.alert.Change1d != nil {
				line += " 1d"
			}
			if check.alert.Change7d != nil {
				line += " 7d"
			}
			out = append(out, line)
		}
		return out
	}
	zero := decimal.Zero
	assert.Equal(t, []string{"rate_jump", "outflow over 1d 7d"}, kinds(func(*YieldConfig) {}))
	assert.Equal(t, []string{"outflow over 1d 7d"}, kinds(func(c *YieldConfig) { c.AlertRatePoints = zero }))
	assert.Equal(t, []string{"rate_jump", "outflow over 7d"}, kinds(func(c *YieldConfig) { c.AlertOutflow1d = zero }))
	assert.Equal(t, []string{"rate_jump", "outflow over 1d"}, kinds(func(c *YieldConfig) { c.AlertOutflow7d = zero }))
	assert.Equal(t, []string{"rate_jump"}, kinds(func(c *YieldConfig) { c.AlertOutflow1d, c.AlertOutflow7d = zero, zero }))
	assert.Empty(t, kinds(func(c *YieldConfig) { c.AlertRatePoints, c.AlertOutflow1d, c.AlertOutflow7d = zero, zero, zero }))

	c := testYieldConfig
	c.AlertOutflow1d = zero
	steady := sizes("100", "100", "100", "100", "100", "100", "-", "100").checkOutflow(checkDay, c)
	assert.Equal(t, verdictClear, steady.verdict, "a rule that is off is not waited for")
}

// memoryYields is a store that behaves as the database does.
type memoryYields struct {
	// past is the history read, with a key for every pool read.
	past map[string][]entity.DailyRate
	// failed holds the times of failed reads.
	failed    map[string][]time.Time
	failedErr error
	rows      map[string]map[time.Time]entity.YieldSnapshot
	alerts    []entity.YieldAlert
	applyErr  error
}

func (*memoryYields) AssetsByRefs(context.Context, []entity.AssetRef, []string) ([]entity.BoundAsset, error) {
	return nil, nil
}

func (m *memoryYields) all() []entity.YieldSnapshot {
	var out []entity.YieldSnapshot
	for _, days := range m.rows {
		for _, s := range days {
			out = append(out, s)
		}
	}
	return out
}

func (m *memoryYields) RecordYieldSnapshots(_ context.Context, rows []entity.YieldSnapshot) (int, error) {
	n := 0
	for _, r := range rows {
		if m.rows[r.ID] == nil {
			m.rows[r.ID] = map[time.Time]entity.YieldSnapshot{}
		}
		if _, held := m.rows[r.ID][r.Day]; !held {
			m.rows[r.ID][r.Day], n = r, n+1
		}
	}
	return n, nil
}

func (m *memoryYields) YieldHistory(_ context.Context, days int) ([]entity.YieldSnapshot, error) {
	all := m.all()
	if len(all) == 0 {
		return nil, nil
	}
	newest := slices.MaxFunc(all, func(a, b entity.YieldSnapshot) int { return a.Day.Compare(b.Day) }).Day
	return slices.DeleteFunc(all, func(s entity.YieldSnapshot) bool { return s.Day.Before(newest.AddDate(0, 0, -days)) }), nil
}

func (m *memoryYields) PoolsWithoutRateHistory(_ context.Context, before time.Time, attempts int) ([]string, error) {
	var out []string
	for _, id := range slices.Sorted(maps.Keys(m.rows)) {
		if _, read := m.past[id]; !read && len(m.failed[id]) < attempts && !m.lastFailed(id).After(before) {
			out = append(out, id)
		}
	}
	slices.SortStableFunc(out, func(a, b string) int { return m.lastFailed(a).Compare(m.lastFailed(b)) })
	return out, nil
}

func (m *memoryYields) lastFailed(id string) time.Time {
	if tries := m.failed[id]; len(tries) > 0 {
		return tries[len(tries)-1]
	}
	return time.Time{}
}

func (m *memoryYields) RateHistoryFailed(_ context.Context, id string, at time.Time) error {
	if m.failed == nil {
		m.failed = map[string][]time.Time{}
	}
	m.failed[id] = append(m.failed[id], at)
	return m.failedErr
}

func (m *memoryYields) SaveRateHistory(_ context.Context, id, _ string, _ time.Time, rates []entity.DailyRate) error {
	if m.past == nil {
		m.past = map[string][]entity.DailyRate{}
	}
	m.past[id] = rates
	return nil
}

func (m *memoryYields) RateHistory(context.Context, time.Time) (map[string][]entity.DailyRate, error) {
	return m.past, nil
}

func (m *memoryYields) LatestYieldSnapshots(ctx context.Context, days int) ([]entity.YieldSnapshot, error) {
	rows, err := m.YieldHistory(ctx, days)
	latest := map[string]entity.YieldSnapshot{}
	for _, s := range rows {
		if s.Day.After(latest[s.ID].Day) {
			latest[s.ID] = s
		}
	}
	return slices.Collect(maps.Values(latest)), err
}

func (m *memoryYields) YieldPoolsAtLeast(context.Context, time.Time, decimal.Decimal) ([]string, error) {
	return nil, nil
}

func (m *memoryYields) ListYieldAlerts(_ context.Context, o ListYieldAlertsOpts) ([]entity.YieldAlert, error) {
	var out []entity.YieldAlert
	for _, a := range m.alerts {
		if (o.IncludeEnded || a.EndedOn == nil) && !a.RaisedAt.Before(o.Since) {
			out = append(out, a)
		}
	}
	return out, nil
}

func (m *memoryYields) ApplyYieldAlerts(_ context.Context, c YieldAlertChanges) (int, error) {
	if m.applyErr != nil {
		return 0, m.applyErr
	}
	for i := range m.alerts {
		a := &m.alerts[i]
		switch {
		case c.Ended[a.ID] != "":
			a.EndedOn, a.EndedBecause = &c.Day, c.Ended[a.ID]
			if a.EndedBecause == entity.YieldAlertEndOrdinary {
				a.LastCheckedOn = c.Day
			}
		case slices.Contains(c.Checked, a.ID):
			a.LastCheckedOn = c.Day
		}
	}
	for _, a := range c.Raised {
		a.ID = strconv.Itoa(len(m.alerts) + 1)
		m.alerts = append(m.alerts, a)
	}
	return len(c.Raised), nil
}

// simulation runs the daily job on a moving clock.
type simulation struct {
	t   *testing.T
	h   *Handler
	src *fakeYieldSource
	st  *memoryYields
	now time.Time
}

func newSimulation(t *testing.T) *simulation {
	s := &simulation{t: t, src: &fakeYieldSource{}, st: &memoryYields{rows: map[string]map[time.Time]entity.YieldSnapshot{}},
		now: time.Date(2026, 12, 22, 1, 10, 0, 0, time.UTC)}
	s.h = yieldHandler(s.src, s.st)
	s.h.yields.cache.now = func() time.Time { return s.now }
	return s
}

// day runs the job for the given pools and moves on to the next day.
func (s *simulation) day(pools ...entity.YieldPool) YieldSnapshotReport {
	s.t.Helper()
	s.src.pools = pools
	report, err := s.h.SnapshotYields(s.t.Context())
	require.NoError(s.t, err)
	s.now = s.now.AddDate(0, 0, 1)
	return report
}

func (s *simulation) open() int {
	open, err := s.st.ListYieldAlerts(s.t.Context(), ListYieldAlertsOpts{})
	require.NoError(s.t, err)
	return len(open)
}

func TestAlerts_OneEventIsOneAlertUntilItEnds(t *testing.T) {
	s := newSimulation(t)
	pool := func(size, rate string) entity.YieldPool { return stablePool("p", size, rate) }
	for range 30 {
		assert.Zero(t, s.day(pool("100", "4")).Raised)
	}

	assert.Zero(t, s.day(pool("100", "9")).Raised, "one day is silent")
	assert.Equal(t, 1, s.day(pool("100", "9")).Raised)
	for range 5 {
		assert.Zero(t, s.day(pool("100", "9")).Raised, "the same event")
	}
	assert.Equal(t, 1, s.open())
	assert.Zero(t, s.day(pool("100", "4")).Ended, "one day back does not end it")
	assert.Equal(t, 1, s.day(pool("100", "4")).Ended)
	require.Len(t, s.st.alerts, 1)
	first := s.st.alerts[0]
	assert.Equal(t, entity.YieldAlertRateJump, first.Kind)
	assert.Equal(t, "2027-01-22", first.StartedOn.Format(time.DateOnly))
	assert.Equal(t, "2027-01-29", first.EndedOn.Format(time.DateOnly))
	assert.Equal(t, entity.YieldAlertEndOrdinary, first.EndedBecause)

	assert.Equal(t, 1, s.day(pool("70", "4")).Raised, "both outflow limits, one alert")
	raised := 0
	for range 7 {
		raised += s.day(pool("70", "4")).Raised
	}
	assert.Zero(t, raised, "still less than a week ago, and still one event")
	assert.Zero(t, s.open(), "a week later the pool is steady again")
	require.Len(t, s.st.alerts, 2)
	assert.Equal(t, entity.YieldAlertOutflow, s.st.alerts[1].Kind)
	assert.Equal(t, 1, s.day(pool("50", "4")).Raised, "a new event after the first ended")
}

func TestAlerts_SecondRunOfTheDayAddsNothing(t *testing.T) {
	s := newSimulation(t)
	for range 7 {
		s.day(stablePool("p", "1000", "4"))
	}
	assert.Equal(t, 1, s.day(stablePool("p", "500", "4")).Raised)
	s.now = s.now.AddDate(0, 0, -1).Add(6 * time.Hour)
	assert.Equal(t, YieldSnapshotReport{Pools: 1}, s.day(stablePool("p", "400", "4")))
	assert.Len(t, s.st.alerts, 1)
}

// TestAlerts_NewDatabase is what production goes through: no outflow is judged
// for seven days and no rate for twenty-six, however large, and both say so.
func TestAlerts_NewDatabase(t *testing.T) {
	s := newSimulation(t)
	for day := 1; day <= 26; day++ {
		rate := "4"
		if day >= 26 {
			rate = "9"
		}
		jumpy := stablePool("rate", "100", rate)
		jumpy.MeanRate30d = decPtr("20")
		report := s.day(stablePool("size", strconv.Itoa(max(1000-100*day, 300)), "4"), jumpy)
		if day == 8 {
			assert.Equal(t, 1, report.Raised, "the eighth day has one a week before it")
		} else {
			assert.Zero(t, report.Raised, "day %d", day)
		}
		if day == 25 {
			for _, c := range getAlerts(t, s.h, &apiv1.GetYieldAlertsRequest{}).Checks {
				if c.Kind == apiv1.YieldAlertKind_YIELD_ALERT_KIND_RATE_JUMP {
					assert.Equal(t, apiv1.YieldAlertState_YIELD_ALERT_STATE_NOT_ENOUGH_DATA, c.State)
					assert.Equal(t, "fewer than 25 days on record", c.GetReason())
				}
			}
		}
	}
	jumpy := stablePool("rate", "100", "9")
	assert.Equal(t, 1, s.day(stablePool("size", "300", "4"), jumpy).Raised, "the second day of the jump, the 27th on record")
}

// TestAlerts_RaisedAgainstThePublishersMeanEnd: such an alert may be false and
// cannot be checked, so the next run ends it and says why. One raised against our
// own record stays.
func TestAlerts_RaisedAgainstThePublishersMeanEnd(t *testing.T) {
	s := newSimulation(t)
	s.day(stablePool("p", "100", "3"), stablePool("own", "100", "9"))
	started := s.now.Truncate(24*time.Hour).AddDate(0, 0, -1)
	s.st.alerts = []entity.YieldAlert{
		{ID: "publisher", PoolID: "p", Kind: entity.YieldAlertRateJump, StartedOn: started, LastCheckedOn: started, MeanFromPublisher: true},
		{ID: "record", PoolID: "own", Kind: entity.YieldAlertRateJump, StartedOn: started, LastCheckedOn: started},
	}
	report := s.day(stablePool("p", "100", "3"), stablePool("own", "100", "9"))
	assert.Equal(t, 1, report.Ended)
	assert.Zero(t, report.Raised)
	assert.Equal(t, entity.YieldAlertEndMeasureChanged, s.st.alerts[0].EndedBecause)
	assert.Equal(t, started, s.st.alerts[0].LastCheckedOn, "it was not measured when it ended")
	assert.Nil(t, s.st.alerts[1].EndedOn)

	s.day(stablePool("p", "100", "3"), stablePool("own", "100", "9"))
	assert.Len(t, s.st.alerts, 2, "and it is not raised again")
}

func TestAlerts_NothingFromASourceThatIsDown(t *testing.T) {
	s := newSimulation(t)
	for range 8 {
		s.day(stablePool("p", "100", "4"))
	}
	s.src.err = errors.New("down")
	_, err := s.h.SnapshotYields(t.Context())
	require.Error(t, err)
	assert.Empty(t, s.st.alerts)
}

// TestAlerts_PoolGone: absence is not an outflow. An open event waits a week for
// the pool and is then ended, never measured again.
func TestAlerts_PoolGone(t *testing.T) {
	s := newSimulation(t)
	other := stablePool("other", "500", "4")
	for range 7 {
		s.day(stablePool("p", "100", "4"), other)
	}
	assert.Equal(t, 1, s.day(stablePool("p", "50", "4"), other).Raised)
	for day := 1; day <= 7; day++ {
		assert.Equal(t, 0, s.day(other).Raised+s.st.countEnded(), "day %d without the pool", day)
	}
	assert.Equal(t, 1, s.day(other).Ended)
	assert.Equal(t, entity.YieldAlertEndPoolGone, s.st.alerts[0].EndedBecause)
	assert.Equal(t, s.st.alerts[0].StartedOn, s.st.alerts[0].LastCheckedOn)
	assert.Len(t, s.st.alerts, 1)
}

func (m *memoryYields) countEnded() (n int) {
	for _, a := range m.alerts {
		if a.EndedOn != nil {
			n++
		}
	}
	return n
}

// TestAlerts_UnpaidPoolsAreNotWatched: a collateral-only market is not listed,
// but a pool whose rate fell to zero still is an event.
func TestAlerts_UnpaidPoolsAreNotWatched(t *testing.T) {
	s := newSimulation(t)
	for range 30 {
		s.day(stablePool("collateral", "100", "0"), stablePool("paid", "100", "4"))
	}
	s.day(stablePool("collateral", "50", "0"), stablePool("paid", "100", "0"))
	s.day(stablePool("collateral", "50", "0"), stablePool("paid", "100", "0"))
	require.Len(t, s.st.alerts, 1)
	assert.Equal(t, "paid", s.st.alerts[0].PoolID)
}

func getAlerts(t *testing.T, h *Handler, req *apiv1.GetYieldAlertsRequest) *apiv1.GetYieldAlertsResponse {
	t.Helper()
	resp, err := h.GetYieldAlerts(yieldUser(t), connect.NewRequest(req))
	require.NoError(t, err)
	return resp.Msg
}

func TestGetYieldAlerts(t *testing.T) {
	s := newSimulation(t)
	resp := getAlerts(t, s.h, &apiv1.GetYieldAlertsRequest{})
	assert.Empty(t, resp.Alerts)
	assert.Nil(t, resp.CheckedOn, "nothing on record is not a day of calm")
	assert.True(t, resp.Stale)

	s.day(stablePool("p", "100", "4"))
	resp = getAlerts(t, s.h, &apiv1.GetYieldAlertsRequest{})
	require.Len(t, resp.Checks, 2)
	for _, c := range resp.Checks {
		assert.Equal(t, apiv1.YieldAlertState_YIELD_ALERT_STATE_NOT_ENOUGH_DATA, c.State)
		assert.NotEmpty(t, c.GetReason())
		assert.Nil(t, c.Measure)
	}

	for range 7 {
		s.day(stablePool("p", "100", "4"))
	}
	s.day(stablePool("p", "50", "4"))
	resp = getAlerts(t, s.h, &apiv1.GetYieldAlertsRequest{})
	assert.Equal(t, "2026-12-30", resp.GetCheckedOn())
	assert.False(t, resp.Stale, "yesterday's record is current until today's is written")
	require.Len(t, resp.Alerts, 1)
	a := resp.Alerts[0]
	assert.Equal(t, apiv1.YieldAlertKind_YIELD_ALERT_KIND_OUTFLOW, a.Kind)
	assert.Equal(t, "-50", a.Measure.GetOutflow().GetChange_1DPercent())
	assert.Equal(t, "2026-12-30", a.StartedOn)
	assert.Nil(t, a.EndedOn)
	assert.Equal(t, apiv1.YieldAlertState_YIELD_ALERT_STATE_OVER_LIMIT, resp.Checks[1].State)

	s.now = s.now.AddDate(0, 0, 1)
	assert.True(t, getAlerts(t, s.h, &apiv1.GetYieldAlertsRequest{}).Stale, "two days without a record")
}

func TestGetYieldAlerts_WhatIsNew(t *testing.T) {
	s := newSimulation(t)
	ended := s.now
	old, recent := s.now.Add(-40*24*time.Hour), s.now.Add(-time.Hour)
	s.st.alerts = []entity.YieldAlert{
		{ID: "old-open", RaisedAt: old}, {ID: "old-ended", RaisedAt: old, EndedOn: &ended},
		{ID: "new-ended", RaisedAt: recent, EndedOn: &ended},
	}
	ids := func(req *apiv1.GetYieldAlertsRequest) (out []string) {
		for _, a := range getAlerts(t, s.h, req).Alerts {
			out = append(out, a.Id)
		}
		return out
	}
	assert.Equal(t, []string{"old-open"}, ids(&apiv1.GetYieldAlertsRequest{}), "an open event does not age out")
	assert.Equal(t, []string{"new-ended"}, ids(&apiv1.GetYieldAlertsRequest{IncludeEnded: true}))
	assert.Equal(t, []string{"new-ended"}, ids(&apiv1.GetYieldAlertsRequest{IncludeEnded: true, RaisedSince: timestamppb.New(recent)}))
	assert.Len(t, ids(&apiv1.GetYieldAlertsRequest{IncludeEnded: true, RaisedSince: timestamppb.New(old)}), 3)
	assert.Empty(t, ids(&apiv1.GetYieldAlertsRequest{RaisedSince: timestamppb.New(recent)}))
}

func TestGetYieldAlerts_Refusals(t *testing.T) {
	h := newSimulation(t).h
	req := connect.NewRequest(&apiv1.GetYieldAlertsRequest{})
	_, err := h.GetYieldAlerts(t.Context(), req)
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	_, err = NewHandler(nil, nil).GetYieldAlerts(yieldUser(t), req)
	assert.Equal(t, connect.CodeUnimplemented, connect.CodeOf(err))
	_, err = h.GetYieldAlerts(yieldUser(t), connect.NewRequest(&apiv1.GetYieldAlertsRequest{RaisedSince: &timestamppb.Timestamp{Nanos: -1}}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	_, err = yieldHandler(&fakeYieldSource{}, &fakeYieldStore{err: errors.New("db")}).GetYieldAlerts(yieldUser(t), req)
	assert.Equal(t, connect.CodeInternal, connect.CodeOf(err))
}

// TestAlerts_DayWithoutRecordRaisesNothing: the source answered and no pool was
// large enough to record, so the newest record is an old one, with a fall in it.
func TestAlerts_DayWithoutRecordRaisesNothing(t *testing.T) {
	s := newSimulation(t)
	for range 8 {
		s.day(stablePool("p", "100", "4"))
	}
	newest := s.now.Truncate(24*time.Hour).AddDate(0, 0, -1)
	row := s.st.rows["p"][newest]
	row.SizeUSD = dec("50000000")
	s.st.rows["p"][newest] = row
	assert.Equal(t, YieldSnapshotReport{}, s.day(stablePool("small", "1", "4")))
	assert.Empty(t, s.st.alerts)
}

// TestAlerts_UnmeasuredDayLeavesAnEventOpen and says so by its last checked day.
func TestAlerts_UnmeasuredDayLeavesAnEventOpen(t *testing.T) {
	s := newSimulation(t)
	for range 30 {
		s.day(stablePool("p", "100", "4"))
	}
	s.day(stablePool("p", "100", "9"))
	s.day(stablePool("p", "100", "9"))
	require.Equal(t, 1, s.open())
	noRate := stablePool("p", "100", "9")
	noRate.BaseRate = nil
	s.day(noRate)
	assert.Equal(t, 1, s.open())
	assert.Equal(t, s.st.alerts[0].StartedOn, s.st.alerts[0].LastCheckedOn)
	s.day(stablePool("p", "100", "9")) // its day before is the unmeasured one
	assert.Equal(t, s.st.alerts[0].StartedOn, s.st.alerts[0].LastCheckedOn)
	s.day(stablePool("p", "100", "9"))
	assert.Equal(t, 3, daysBetween(s.st.alerts[0].StartedOn, s.st.alerts[0].LastCheckedOn))
	assert.Len(t, s.st.alerts, 1)
}

// TestAlerts_FailedUpdateIsRepeatedByTheNextRun: the day was recorded and its
// alerts were not stored. The next run of the day has no row to write and still
// raises them.
func TestAlerts_FailedUpdateIsRepeatedByTheNextRun(t *testing.T) {
	s := newSimulation(t)
	for range 7 {
		s.day(stablePool("p", "1000", "4"))
	}
	s.st.applyErr = errors.New("connection lost")
	s.src.pools = []entity.YieldPool{stablePool("p", "500", "4")}
	report, err := s.h.SnapshotYields(t.Context())
	require.ErrorContains(t, err, "connection lost")
	assert.Equal(t, 1, report.Written)

	s.st.applyErr = nil
	s.now = s.now.Add(6 * time.Hour)
	report, err = s.h.SnapshotYields(t.Context())
	require.NoError(t, err)
	assert.Zero(t, report.Written)
	assert.Equal(t, 1, report.Raised)
	assert.Equal(t, s.now.Format(time.DateOnly), s.st.alerts[0].StartedOn.Format(time.DateOnly))
}

// lend makes a pool that lends, with its entry in the list of loans.
func (s *simulation) lend(deposits, loans string) entity.YieldPool {
	d, l := dec(deposits).Shift(6), dec(loans).Shift(6)
	s.src.loans = map[string]entity.PoolLoans{"m": {Deposits: d, Loans: l}}
	return stablePool("m", d.Sub(l).Shift(-6).String(), "4")
}

// TestAlerts_AlertOfTheOldRuleEnds: before deposits were read, new loans raised
// an outflow. The first day with deposits ends it and says why, and raises none.
func TestAlerts_AlertOfTheOldRuleEnds(t *testing.T) {
	s := newSimulation(t)
	s.src.loansErr = errors.New("not there yet")
	for range 7 {
		s.day(s.lend("1000", "600"))
	}
	require.Equal(t, 1, s.day(s.lend("1000", "800")).Raised)
	require.Equal(t, entity.OutflowOfSize, s.st.alerts[0].Measure)

	s.src.loansErr = nil
	report := s.day(s.lend("1000", "800"))
	assert.Equal(t, 1, report.Ended)
	assert.Zero(t, report.Raised)
	a := s.st.alerts[0]
	assert.Equal(t, entity.YieldAlertEndMeasureChanged, a.EndedBecause)
	assert.Equal(t, a.StartedOn, a.LastCheckedOn, "it was not measured on the day it ended")
	for range 9 {
		assert.Zero(t, s.day(s.lend("1000", "800")).Raised)
	}
}

// TestAlerts_DepositsNotReadForADay: the list of loans fails once. Nothing is
// raised that day or the next, and an open event of deposits stays.
func TestAlerts_DepositsNotReadForADay(t *testing.T) {
	s := newSimulation(t)
	for range 8 {
		s.day(s.lend("1000", "600"))
	}
	require.Equal(t, 1, s.day(s.lend("700", "300")).Raised)
	s.src.loansErr = errors.New("status 503")
	report := s.day(s.lend("700", "500"))
	assert.Equal(t, "status 503", report.LoansError)
	assert.Zero(t, report.Raised+report.Ended)
	s.src.loansErr = nil
	assert.Zero(t, s.day(s.lend("700", "500")).Raised)
	assert.Equal(t, 1, s.open())
	assert.Len(t, s.st.alerts, 1)
}

// TestAlerts_SwitchingDeposits off and on again, with the deposits and the size
// both steady: neither switch is an outflow.
func TestAlerts_SwitchingDeposits(t *testing.T) {
	s := newSimulation(t)
	run := func(days int, off bool) {
		s.h.yields.cfg.DepositsOff = off
		for range days {
			report := s.day(s.lend("1000", "600"))
			assert.Zero(t, report.Raised+report.Ended, "%s off=%v", s.now, off)
			if off {
				assert.Zero(t, report.Lending)
			}
		}
	}
	run(10, false)
	run(10, true)
	run(10, false)
	run(2, true)
	run(2, false)
}

func TestAlerts_RuleTurnedOffEndsItsAlerts(t *testing.T) {
	s := newSimulation(t)
	for range 30 {
		s.day(stablePool("p", "100", "4"))
	}
	s.day(stablePool("p", "100", "9"))
	require.Equal(t, 2, s.day(stablePool("p", "50", "9")).Raised)

	s.h.yields.cfg.AlertRatePoints = decimal.Zero
	assert.Equal(t, 1, s.day(stablePool("p", "50", "9")).Ended)
	s.h.yields.cfg.AlertOutflow1d = decimal.Zero
	assert.Zero(t, s.day(stablePool("p", "50", "9")).Ended, "the seven-day limit still holds")
	s.h.yields.cfg.AlertOutflow7d = decimal.Zero
	assert.Equal(t, 1, s.day(stablePool("p", "50", "9")).Ended)
	for _, a := range s.st.alerts {
		assert.Equal(t, entity.YieldAlertEndRuleOff, a.EndedBecause, a.Kind)
	}
	assert.Empty(t, getAlerts(t, s.h, &apiv1.GetYieldAlertsRequest{}).Checks)
}

func TestGetYieldAlerts_SaysWhatWasMeasured(t *testing.T) {
	s := newSimulation(t)
	for range 7 {
		s.day(s.lend("1000", "600"))
	}
	s.day(s.lend("800", "400"))
	a := getAlerts(t, s.h, &apiv1.GetYieldAlertsRequest{}).Alerts[0]
	assert.Equal(t, apiv1.OutflowMeasure_OUTFLOW_MEASURE_DEPOSITS, a.Measure.GetOutflow().Measured)
	assert.False(t, a.Measure.GetOutflow().InCoins)
	assert.Equal(t, apiv1.YieldAlertEnd_YIELD_ALERT_END_UNSPECIFIED, a.EndedBecause)

	s.h.yields.cfg.DepositsOff = true
	s.day(s.lend("800", "400"))
	a = getAlerts(t, s.h, &apiv1.GetYieldAlertsRequest{IncludeEnded: true}).Alerts[0]
	assert.Equal(t, apiv1.YieldAlertEnd_YIELD_ALERT_END_MEASURE_CHANGED, a.EndedBecause)

	proto := measureToProto(entity.YieldAlert{Change1d: decPtr("-1"), Measure: entity.OutflowInCoins}).GetOutflow()
	assert.True(t, proto.InCoins)
	assert.Equal(t, apiv1.OutflowMeasure_OUTFLOW_MEASURE_COINS, proto.Measured)
	assert.Equal(t, apiv1.OutflowMeasure_OUTFLOW_MEASURE_SIZE,
		measureToProto(entity.YieldAlert{Change1d: decPtr("-1"), Measure: entity.OutflowOfSize}).GetOutflow().Measured)
}
