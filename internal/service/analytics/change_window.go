package analytics

import (
	"time"

	"github.com/foxcool/greedy-eye/internal/pricefresh"
)

// changeWindow is the period a price change is shown for, and the one place that
// says which quote the change may be measured from: the last at or before the
// start of the window (oldestBase), else the first inside it (covered).
type changeWindow struct {
	from   time.Time
	length time.Duration
}

func newChangeWindow(now time.Time, length time.Duration) changeWindow {
	return changeWindow{from: now.Add(-length), length: length}
}

// oldestBase is the earliest a quote before the window may be and still be the
// price the change is measured from.
//
// A market that shuts keeps its last price over a weekend or a holiday. One that
// never shuts has no such pause, so a gap is ours, and a change across it is not
// of this window: its two quotes may be one and a half windows apart at most. The
// distance is counted from the current quote, not from the start of the window: a
// token asked once a day has its two last quotes a day apart, but the older one is
// anything up to a day older than the window. The spare half is for a late sweep;
// for 24h it is less than one missed day.
func (w changeWindow) oldestBase(current time.Time, neverShuts bool) time.Time {
	if !neverShuts {
		return w.from.Add(-pricefresh.MarketPause)
	}
	oldest := current.Add(-w.length * 3 / 2)
	if oldest.After(w.from) { // a quote dated ahead of our clock
		return w.from
	}
	return oldest
}

// covered says whether the time since base is at least half of the window. Less,
// as for an asset quoted since an hour ago, says nothing about the whole of it.
func (w changeWindow) covered(base time.Time) bool {
	return !base.After(w.from.Add(w.length / 2))
}
