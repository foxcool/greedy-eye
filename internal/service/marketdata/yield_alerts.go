package marketdata

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/shopspring/decimal"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// alertHistoryDays is how far back a check looks: the mean of the day before
	// the checked one reaches 30 days behind it.
	alertHistoryDays = alertMeanDays + 1
	alertMeanDays    = 30
	// alertMeanMinDays is how many of those days must be on record for their
	// mean to be called a 30-day one.
	alertMeanMinDays = 25
	outflowDays      = 7
	// outflowGapDays is how many days a missing 7-day-old record may be made up
	// by a younger one. A younger one can hide a fall, never invent it; an older
	// one would call nine days seven.
	outflowGapDays = 2
	// recordSlack is how much longer than the days between them two records may
	// be apart: the first run of a day can fail and a later one write its row.
	recordSlack = 6 * time.Hour
	// rateDayApart is how far apart the records of two days must be to count as two
	// days in a row. A pool's first row can be written in the evening and the next
	// one six hours later, and a rate high for one night is no event.
	rateDayApart = 24*time.Hour - recordSlack
)

// alertVerdict is what one day says about one kind of event.
type alertVerdict int

const (
	// verdictUnknown: it cannot be measured. An open event stays, none is raised.
	verdictUnknown alertVerdict = iota
	// verdictHold: measured, and neither enough to raise an event nor to end one.
	verdictHold
	// verdictClear ends an open event.
	verdictClear
	// verdictOver raises an event unless one is open.
	verdictOver
)

// alertCheck is the result of one check of one pool.
type alertCheck struct {
	verdict alertVerdict
	// reason says why the verdict is unknown.
	reason string
	// alert carries the figures, whatever the verdict.
	alert entity.YieldAlert
}

func unknown(kind entity.YieldAlertKind, reason string) alertCheck {
	return alertCheck{reason: reason, alert: entity.YieldAlert{Kind: kind}}
}

// poolHistory is one pool's records by UTC day.
type poolHistory map[time.Time]entity.YieldSnapshot

func (p poolHistory) back(day time.Time, days int) (entity.YieldSnapshot, bool) {
	s, ok := p[day.AddDate(0, 0, -days)]
	return s, ok
}

// everPaid reports whether the pool stated a rate other than zero on any day of
// the history. One that never did is a collateral-only market, which is not
// listed and not watched.
func (p poolHistory) everPaid() bool {
	for _, s := range p {
		if !paysNothing(s.YieldPool) {
			return true
		}
	}
	return false
}

// historyByPool groups records by pool.
func historyByPool(rows []entity.YieldSnapshot) map[string]poolHistory {
	out := map[string]poolHistory{}
	for _, s := range rows {
		if out[s.ID] == nil {
			out[s.ID] = poolHistory{}
		}
		out[s.ID][s.Day.UTC()] = s
	}
	return out
}

// rateDeviation is how far a day's base rate is from its mean over the 30 days
// before; ok is false, with a reason, when that is not known.
type rateDeviation struct {
	rate, mean, points decimal.Decimal
}

// dailyRates is a pool's base rates by UTC day, as the publisher states them for
// days that are past.
type dailyRates map[time.Time]decimal.Decimal

// deviation measures against the mean of base rates: our own record and, for days
// it does not have, past. The day itself must be on our record.
//
// The publisher states a 30-day mean too, but of the whole rate: rewards that ended
// before our record began are in it, nothing in its answer says so, and the base
// rate then looks fallen when nothing happened.
func (p poolHistory) deviation(day time.Time, past dailyRates) (d rateDeviation, reason string, ok bool) {
	today, recorded := p.back(day, 0)
	if !recorded {
		return d, "no record for the day", false
	}
	if today.BaseRate == nil {
		return d, "the source states no base rate", false
	}
	d.rate = *today.BaseRate

	sum, count := decimal.Zero, int64(0)
	for back := 1; back <= alertMeanDays; back++ {
		if s, held := p.back(day, back); held {
			if s.BaseRate != nil {
				sum, count = sum.Add(*s.BaseRate), count+1
			}
		} else if rate, held := past[day.AddDate(0, 0, -back)]; held {
			sum, count = sum.Add(rate), count+1
		}
	}
	if count < alertMeanMinDays {
		return d, "fewer than 25 days on record", false
	}
	d.mean = sum.Div(decimal.NewFromInt(count))
	d.points = d.rate.Sub(d.mean)
	return d, "", true
}

// checkRate looks for a base rate limit points or more away from its 30-day
// mean, on the same side, two days in a row. Two days back within the limit end
// the event: with one, a rate swinging around the limit would raise it anew
// every few days.
func (p poolHistory) checkRate(day time.Time, past dailyRates, limit decimal.Decimal) alertCheck {
	today, reason, ok := p.deviation(day, past)
	if !ok {
		return unknown(entity.YieldAlertRateJump, reason)
	}
	mean := today.mean.Round(4)
	check := alertCheck{verdict: verdictHold, alert: entity.YieldAlert{
		Kind: entity.YieldAlertRateJump, BaseRate: &today.rate, MeanRate: &mean,
	}}
	over := func(d rateDeviation) bool { return d.points.Abs().GreaterThanOrEqual(limit) }
	yesterday, _, ok := p.deviation(day.AddDate(0, 0, -1), past)
	now, _ := p.back(day, 0)
	before, _ := p.back(day, 1)
	switch {
	case ok && now.RecordedAt.Sub(before.RecordedAt) < rateDayApart:
		if over(today) {
			check.verdict, check.reason = verdictUnknown, "the record of the day before is less than 18 hours older"
		}
	case !ok:
		if over(today) {
			check.verdict, check.reason = verdictUnknown, "the day before cannot be measured"
		}
	case over(today) && over(yesterday) && today.points.Sign() == yesterday.points.Sign():
		check.verdict = verdictOver
	case !over(today) && !over(yesterday):
		check.verdict = verdictClear
	}
	return check
}

// holding is what a pool holds, as the amount an outflow is measured in. It is
// kept as a fraction, so that comparing two of them is exact.
type holding struct {
	amount, price decimal.Decimal
	measure       entity.OutflowMeasure
	coin          string
}

// holdingOf states a record in the given measure; ok is false when the record
// does not have it. Two holdings compare only in one measure: a day's deposits
// against another day's size would show the loans as money that left.
func holdingOf(s entity.YieldSnapshot, measure entity.OutflowMeasure) (h holding, ok bool) {
	h = holding{amount: s.SizeUSD, price: decimal.NewFromInt(1), measure: measure}
	switch measure {
	case entity.OutflowInCoins:
		if s.CoinPriceUSD == nil {
			return h, false
		}
		h.price, h.coin = *s.CoinPriceUSD, s.Coin
	case entity.OutflowOfDeposits:
		if s.DepositsUSD == nil {
			return h, false
		}
		h.amount = *s.DepositsUSD
	}
	return h, true
}

// outflowMeasure picks what the pool's outflow is measured in on a day: coins
// for staking, so that a price fall is not an outflow; deposits for a pool that
// lends, so that new loans are not one; else the size as the source states it.
//
// ok is false for a pool known to lend whose deposits are missing that day: its
// size would then be judged as if it did not. After a week without deposits it
// is judged by size again, since a check that stays silent is worse than one
// that takes loans for an outflow.
func (p poolHistory) outflowMeasure(day time.Time, depositsOff bool) (m entity.OutflowMeasure, ok bool) {
	today := p[day]
	switch {
	case today.Kind == entity.YieldKindLiquidStaking:
		return entity.OutflowInCoins, true
	case depositsOff:
		return entity.OutflowOfSize, true
	case today.DepositsUSD != nil:
		return entity.OutflowOfDeposits, true
	}
	for back := 1; back <= outflowDays; back++ {
		if s, held := p.back(day, back); held && s.DepositsUSD != nil {
			return "", false
		}
	}
	return entity.OutflowOfSize, true
}

var hundred = decimal.NewFromInt(100)

// changeSince returns the change in percent and whether it is a fall of limit
// percent or more. ok is false when the two do not compare.
func (h holding) changeSince(before holding, limit decimal.Decimal) (percent decimal.Decimal, fell, ok bool) {
	was, now := before.amount.Mul(h.price), h.amount.Mul(before.price)
	if h.measure != before.measure || h.coin != before.coin || !was.IsPositive() {
		return percent, false, false
	}
	percent = now.Sub(was).Mul(hundred).Div(was).Round(2)
	return percent, now.Mul(hundred).LessThanOrEqual(was.Mul(hundred.Sub(limit))), true
}

// checkOutflow looks for a pool that lost AlertOutflow1d percent in a day or
// AlertOutflow7d in seven; a limit of zero is not looked at. Neither is judged
// until the pool has seven days on record.
func (p poolHistory) checkOutflow(day time.Time, c YieldConfig) alertCheck {
	const kind = entity.YieldAlertOutflow
	today, ok := p.back(day, 0)
	if !ok {
		return unknown(kind, "no record for the day")
	}
	measure, ok := p.outflowMeasure(day, c.DepositsOff)
	if !ok {
		return unknown(kind, "the pool lends, and its deposits were not read that day")
	}
	check := alertCheck{alert: entity.YieldAlert{Kind: kind, Measure: measure}}
	// Unknown is the zero verdict; the measure is known whatever stops the check.
	stop := func(reason string) alertCheck {
		check.reason = reason
		return check
	}
	if !slices.ContainsFunc(p.days(), func(d time.Time) bool { return !d.After(day.AddDate(0, 0, -outflowDays)) }) {
		return stop("fewer than 7 days on record")
	}
	now, ok := holdingOf(today, measure)
	if !ok {
		return stop("no price of the staked coin")
	}
	yesterday, held := p.back(day, 1)
	// The source refreshes sizes on its own schedule. An unchanged size divided
	// by a new price would read as coins that came or went.
	if held && measure == entity.OutflowInCoins && today.SizeUSD.Equal(yesterday.SizeUSD) {
		return stop("the source has not refreshed the pool's size")
	}

	// since compares with the record of back days ago, unless more time than the
	// period lies between the two.
	since := func(back, period int, limit decimal.Decimal) (*decimal.Decimal, bool) {
		s, held := p.back(day, back)
		if !held || today.RecordedAt.Sub(s.RecordedAt) > time.Duration(period)*24*time.Hour+recordSlack {
			return nil, false
		}
		before, ok := holdingOf(s, measure)
		if !ok {
			return nil, false
		}
		percent, fell, ok := now.changeSince(before, limit)
		if !ok {
			return nil, false
		}
		return &percent, fell
	}
	var fell1d, fell7d bool
	if isOn(c.AlertOutflow1d) {
		check.alert.Change1d, fell1d = since(1, 1, c.AlertOutflow1d)
	}
	if isOn(c.AlertOutflow7d) {
		for back := outflowDays; back >= outflowDays-outflowGapDays && check.alert.Change7d == nil; back-- {
			check.alert.Change7d, fell7d = since(back, outflowDays, c.AlertOutflow7d)
		}
	}
	switch {
	case fell1d || fell7d:
		check.verdict = verdictOver
	case (check.alert.Change1d != nil || !isOn(c.AlertOutflow1d)) && (check.alert.Change7d != nil || !isOn(c.AlertOutflow7d)):
		check.verdict = verdictClear
	default:
		return stop("a day to compare with is missing")
	}
	return check
}

// isOn reports whether a limit is looked at: zero turns its rule off.
func isOn(limit decimal.Decimal) bool { return !limit.IsZero() }

func (p poolHistory) days() []time.Time {
	out := make([]time.Time, 0, len(p))
	for d := range p {
		out = append(out, d)
	}
	return out
}

// watches reports whether any rule of a kind is on.
func (c YieldConfig) watches(kind entity.YieldAlertKind) bool {
	if kind == entity.YieldAlertRateJump {
		return isOn(c.AlertRatePoints)
	}
	return isOn(c.AlertOutflow1d) || isOn(c.AlertOutflow7d)
}

// checkPool runs the checks that are on, of one pool for a day.
func (c YieldConfig) checkPool(p poolHistory, past dailyRates, day time.Time) []alertCheck {
	var out []alertCheck
	if c.watches(entity.YieldAlertRateJump) {
		out = append(out, p.checkRate(day, past, c.AlertRatePoints))
	}
	if c.watches(entity.YieldAlertOutflow) {
		out = append(out, p.checkOutflow(day, c))
	}
	return out
}

// ListYieldAlertsOpts selects alerts, newest raised first.
type ListYieldAlertsOpts struct {
	// IncludeEnded adds events that are over; without it only open ones return.
	IncludeEnded bool
	// Since keeps alerts raised at that time or later. Zero keeps all.
	Since time.Time
}

// YieldAlertChanges is what one check of the day does to the stored alerts.
type YieldAlertChanges struct {
	Day    time.Time
	Raised []entity.YieldAlert
	// Checked are ids of open alerts measured on Day that go on.
	Checked []string
	// Ended are open alerts that are over, by id.
	Ended map[string]entity.YieldAlertEnd
}

// YieldAlertStore keeps the alerts and gives the record they are made from.
type YieldAlertStore interface {
	// YieldHistory returns every record of the newest recorded day and the given
	// number of days before it.
	YieldHistory(ctx context.Context, days int) ([]entity.YieldSnapshot, error)
	// RateHistory returns what SaveRateHistory kept for since and later, by pool.
	RateHistory(ctx context.Context, since time.Time) (map[string][]entity.DailyRate, error)
	ListYieldAlerts(ctx context.Context, opts ListYieldAlertsOpts) ([]entity.YieldAlert, error)
	// ApplyYieldAlerts writes the changes at once and returns how many alerts it
	// added. An event that is open already, or was raised that day, is not added.
	ApplyYieldAlerts(ctx context.Context, changes YieldAlertChanges) (int, error)
}

// checkedDay is every watched pool of the newest recorded day with its checks.
type checkedDay struct {
	day    time.Time
	pools  map[string]poolHistory
	checks map[string][]alertCheck
}

// checkNewestDay checks the pools recorded on the newest day. ok is false when
// nothing is on record.
func (y *yieldService) checkNewestDay(ctx context.Context) (out checkedDay, ok bool, err error) {
	rows, err := y.store.YieldHistory(ctx, alertHistoryDays)
	if err != nil {
		return out, false, fmt.Errorf("read the record of yields: %w", err)
	}
	if len(rows) == 0 {
		return out, false, nil
	}
	newest := slices.MaxFunc(rows, func(a, b entity.YieldSnapshot) int { return a.Day.Compare(b.Day) }).Day.UTC()
	past, err := y.store.RateHistory(ctx, newest.AddDate(0, 0, -alertHistoryDays))
	if err != nil {
		return out, false, fmt.Errorf("read past rates of pools: %w", err)
	}
	out = checkedDay{day: newest, pools: historyByPool(rows), checks: map[string][]alertCheck{}}
	for id, p := range out.pools {
		if _, held := p.back(newest, 0); held && p.everPaid() {
			out.checks[id] = y.cfg.checkPool(p, ratesByDay(past[id]), newest)
		}
	}
	return out, true, nil
}

func ratesByDay(rates []entity.DailyRate) dailyRates {
	out := make(dailyRates, len(rates))
	for _, r := range rates {
		out[r.Day.UTC()] = r.BaseRate
	}
	return out
}

// updateAlerts brings the stored alerts in line with the day's record. It is
// called only after the source was read and the day written, so nothing is ever
// raised from old data. A pool the answer could not state is not taken for gone.
func (y *yieldService) updateAlerts(ctx context.Context, day, now time.Time, read entity.YieldAnswer) (raised, ended int, err error) {
	checked, ok, err := y.checkNewestDay(ctx)
	if err != nil {
		return 0, 0, err
	}
	if !ok || !checked.day.Equal(day) {
		return 0, 0, nil
	}
	open, err := y.store.ListYieldAlerts(ctx, ListYieldAlertsOpts{})
	if err != nil {
		return 0, 0, fmt.Errorf("list open yield alerts: %w", err)
	}
	type event struct {
		pool string
		kind entity.YieldAlertKind
	}
	changes := YieldAlertChanges{Day: day, Ended: map[string]entity.YieldAlertEnd{}}
	going := make(map[event]entity.YieldAlert, len(open))
	for _, a := range open {
		switch {
		case !y.cfg.watches(a.Kind):
			changes.Ended[a.ID] = entity.YieldAlertEndRuleOff
		case a.MeanFromPublisher:
			// Raised against the publisher's mean, which is no longer measured by.
			changes.Ended[a.ID] = entity.YieldAlertEndMeasureChanged
		case !recordedSince(checked.pools[a.PoolID], day.AddDate(0, 0, -yieldMemoryDays)) && !read.MayHold(a.PoolID):
			changes.Ended[a.ID] = entity.YieldAlertEndPoolGone
		default:
			going[event{a.PoolID, a.Kind}] = a
		}
	}
	for _, id := range slices.Sorted(maps.Keys(checked.checks)) {
		for _, c := range checked.checks[id] {
			a, isOpen := going[event{id, c.alert.Kind}]
			// What an event was raised on is no longer what is measured, so it
			// can be neither confirmed nor refuted. The new measure may raise its own.
			if isOpen && c.alert.Measure != "" && c.alert.Measure != a.Measure {
				changes.Ended[a.ID], isOpen = entity.YieldAlertEndMeasureChanged, false
			}
			switch {
			case c.verdict == verdictOver && !isOpen:
				raised := c.alert
				raised.PoolID, raised.StartedOn, raised.LastCheckedOn, raised.RaisedAt = id, day, day, now
				changes.Raised = append(changes.Raised, raised)
			case !isOpen || c.verdict == verdictUnknown:
			case c.verdict == verdictClear:
				changes.Ended[a.ID] = entity.YieldAlertEndOrdinary
			default:
				changes.Checked = append(changes.Checked, a.ID)
			}
		}
	}
	raised, err = y.store.ApplyYieldAlerts(ctx, changes)
	if err != nil {
		return 0, 0, fmt.Errorf("store yield alerts: %w", err)
	}
	return raised, len(changes.Ended), nil
}

func recordedSince(p poolHistory, since time.Time) bool {
	return slices.ContainsFunc(p.days(), func(d time.Time) bool { return !d.Before(since) })
}

// endedAlertsWindow bounds a request for ended alerts that names no time.
const endedAlertsWindow = 30 * 24 * time.Hour

// GetYieldAlerts lists events at DeFi pools, newest first, with what every
// watched pool's last check said.
func (h *Handler) GetYieldAlerts(ctx context.Context, req *connect.Request[apiv1.GetYieldAlertsRequest]) (*connect.Response[apiv1.GetYieldAlertsResponse], error) {
	if h.yields == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("yield rates are not configured"))
	}
	if _, ok := middleware.UserFromContext(ctx); !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authentication required"))
	}
	now := h.yields.cache.now().UTC()
	opts := ListYieldAlertsOpts{IncludeEnded: req.Msg.GetIncludeEnded()}
	switch {
	case req.Msg.RaisedSince != nil:
		if err := req.Msg.RaisedSince.CheckValid(); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("raised_since: %w", err))
		}
		opts.Since = req.Msg.RaisedSince.AsTime()
	case opts.IncludeEnded:
		opts.Since = now.Add(-endedAlertsWindow)
	}

	alerts, err := h.yields.store.ListYieldAlerts(ctx, opts)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("list yield alerts: %w", err))
	}
	checked, ok, err := h.yields.checkNewestDay(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}

	resp := &apiv1.GetYieldAlertsResponse{}
	for _, a := range alerts {
		resp.Alerts = append(resp.Alerts, alertToProto(a))
	}
	if !ok {
		resp.Stale = true
		return connect.NewResponse(resp), nil
	}
	resp.CheckedOn = dateString(checked.day)
	// Today's record is written some hours into the day, so yesterday's is current.
	resp.Stale = daysBetween(checked.day, now) > 1
	for _, id := range slices.Sorted(maps.Keys(checked.checks)) {
		for _, c := range checked.checks[id] {
			resp.Checks = append(resp.Checks, checkToProto(id, c))
		}
	}
	return connect.NewResponse(resp), nil
}

var alertKindToProto = map[entity.YieldAlertKind]apiv1.YieldAlertKind{
	entity.YieldAlertRateJump: apiv1.YieldAlertKind_YIELD_ALERT_KIND_RATE_JUMP,
	entity.YieldAlertOutflow:  apiv1.YieldAlertKind_YIELD_ALERT_KIND_OUTFLOW,
}

var alertEndToProto = map[entity.YieldAlertEnd]apiv1.YieldAlertEnd{
	entity.YieldAlertEndOrdinary:       apiv1.YieldAlertEnd_YIELD_ALERT_END_ORDINARY,
	entity.YieldAlertEndPoolGone:       apiv1.YieldAlertEnd_YIELD_ALERT_END_POOL_GONE,
	entity.YieldAlertEndRuleOff:        apiv1.YieldAlertEnd_YIELD_ALERT_END_RULE_OFF,
	entity.YieldAlertEndMeasureChanged: apiv1.YieldAlertEnd_YIELD_ALERT_END_MEASURE_CHANGED,
}

var outflowMeasureToProto = map[entity.OutflowMeasure]apiv1.OutflowMeasure{
	entity.OutflowOfSize:     apiv1.OutflowMeasure_OUTFLOW_MEASURE_SIZE,
	entity.OutflowInCoins:    apiv1.OutflowMeasure_OUTFLOW_MEASURE_COINS,
	entity.OutflowOfDeposits: apiv1.OutflowMeasure_OUTFLOW_MEASURE_DEPOSITS,
}

func alertToProto(a entity.YieldAlert) *apiv1.YieldAlert {
	out := &apiv1.YieldAlert{
		Id:            a.ID,
		Kind:          alertKindToProto[a.Kind],
		PoolId:        a.PoolID,
		PoolKind:      yieldKindToProto[a.Pool.Kind],
		Name:          a.Pool.Symbol,
		Chain:         a.Pool.Chain,
		Protocol:      a.Pool.Protocol,
		Note:          nonEmpty(a.Pool.Note),
		StartedOn:     a.StartedOn.Format(time.DateOnly),
		LastCheckedOn: a.LastCheckedOn.Format(time.DateOnly),
		RaisedAt:      timestamppb.New(a.RaisedAt),
		Measure:       measureToProto(a),
	}
	if a.EndedOn != nil {
		out.EndedOn = dateString(*a.EndedOn)
		out.EndedBecause = alertEndToProto[a.EndedBecause]
	}
	return out
}

func checkToProto(poolID string, c alertCheck) *apiv1.YieldAlertCheck {
	out := &apiv1.YieldAlertCheck{
		PoolId:  poolID,
		Kind:    alertKindToProto[c.alert.Kind],
		State:   apiv1.YieldAlertState_YIELD_ALERT_STATE_ORDINARY,
		Reason:  nonEmpty(c.reason),
		Measure: measureToProto(c.alert),
	}
	switch c.verdict {
	case verdictUnknown:
		out.State = apiv1.YieldAlertState_YIELD_ALERT_STATE_NOT_ENOUGH_DATA
	case verdictOver:
		out.State = apiv1.YieldAlertState_YIELD_ALERT_STATE_OVER_LIMIT
	}
	return out
}

// measureToProto returns nil when nothing could be measured.
func measureToProto(a entity.YieldAlert) *apiv1.YieldAlertMeasure {
	switch {
	case a.BaseRate != nil && a.MeanRate != nil:
		return &apiv1.YieldAlertMeasure{Figures: &apiv1.YieldAlertMeasure_Rate{Rate: &apiv1.PoolRateJump{
			BaseRate: a.BaseRate.String(), MeanRate: a.MeanRate.String(),
			Points: a.BaseRate.Sub(*a.MeanRate).String(), MeanFromPublisher: a.MeanFromPublisher,
		}}}
	case a.Change1d != nil || a.Change7d != nil:
		return &apiv1.YieldAlertMeasure{Figures: &apiv1.YieldAlertMeasure_Outflow{Outflow: &apiv1.PoolOutflow{
			Change_1DPercent: decimalString(a.Change1d), Change_7DPercent: decimalString(a.Change7d), InCoins: a.Measure == entity.OutflowInCoins,
			Measured: outflowMeasureToProto[a.Measure],
		}}}
	}
	return nil
}
