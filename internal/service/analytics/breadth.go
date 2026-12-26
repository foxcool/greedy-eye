package analytics

import (
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/shopspring/decimal"
)

// breadthTally builds HeatmapBreadth from the holdings and leaves the heatmap
// draws, so the strip cannot drift from the tiles.
type breadthTally struct {
	up, noHistory uint32
	total         move
	best, worst   *extremeCandidate
}

// move is what a set of holdings was worth at the start of the window and is
// worth now, over those whose change is known. The change of the set comes from
// the two sums: an average of percentages weighted by the value now would count
// what doubled twice.
type move struct {
	then, now decimal.Decimal
}

func (m *move) add(o move) {
	m.then, m.now = m.then.Add(o.then), m.now.Add(o.now)
}

// pct is the change of the set, nil when it was worth nothing at the start. A
// stored negative amount, which nothing writes any more, can take the sum below
// zero, where a percentage has no meaning either.
func (m move) pct() *float64 {
	if !m.then.IsPositive() {
		return nil
	}
	pct := changePct(m.now, m.then)
	return &pct
}

// extremeCandidate is a drawn leaf considered for best or worst.
type extremeCandidate struct {
	node      *apiv1.HeatmapNode
	changePct float64
	stale     bool
}

// addHolding counts one priced holding, m being its move.
func (b *breadthTally) addHolding(ap *assetPricing, m move) {
	if !ap.hasHistory {
		b.noHistory++
		return
	}
	if ap.changePct > 0 {
		b.up++
	}
	b.total.add(m)
}

// addLeaf considers one drawn leaf for best and worst. changePct is the leaf's
// own color metric — for a grouped leaf the change of its rows together —
// and hasHistory says whether any row had a move to measure. On equal change the
// larger leaf wins, then the smaller id: leaves come out of a map, so the order
// they arrive in must not pick the extreme.
func (b *breadthTally) addLeaf(node *apiv1.HeatmapNode, changePct float64, stale, hasHistory bool) {
	if !hasHistory {
		return
	}
	c := &extremeCandidate{node: node, changePct: changePct, stale: stale}
	if b.best == nil || c.beats(b.best, 1) {
		b.best = c
	}
	if b.worst == nil || c.beats(b.worst, -1) {
		b.worst = c
	}
}

// beats reports whether c displaces held as the extreme in direction dir:
// 1 for the highest change, -1 for the lowest.
func (c *extremeCandidate) beats(held *extremeCandidate, dir float64) bool {
	if c.changePct != held.changePct {
		return dir*c.changePct > dir*held.changePct
	}
	if c.node.Size != held.node.Size {
		return c.node.Size > held.node.Size
	}
	return c.node.Id < held.node.Id
}

func (c *extremeCandidate) leaf() *apiv1.HeatmapBreadthLeaf {
	if c == nil {
		return nil
	}
	return &apiv1.HeatmapBreadthLeaf{
		NodeId: c.node.Id, AssetId: c.node.AssetId, Label: c.node.Label,
		ChangePct: c.changePct, Stale: c.stale,
	}
}

// result takes the priced, unpriced and stale counts from coverage: they are
// the same holdings, so they are counted once.
func (b *breadthTally) result(coverage *apiv1.ValuationCoverage) *apiv1.HeatmapBreadth {
	return &apiv1.HeatmapBreadth{
		UpCount:           b.up,
		PricedCount:       coverage.PricedCount,
		UnpricedCount:     coverage.UnpricedCount,
		NoHistoryCount:    b.noHistory,
		StaleCount:        coverage.StaleCount,
		WeightedChangePct: b.total.pct(),
		Best:              b.best.leaf(),
		Worst:             b.worst.leaf(),
	}
}
