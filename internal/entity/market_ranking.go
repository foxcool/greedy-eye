package entity

import (
	"cmp"
	"context"
	"slices"
	"time"
)

// RankedCoin is one coin of a provider's market-capitalisation ranking.
//
// It is not an Asset: only the daily reference job turns ranked coins into
// catalogue rows (marketdata.SyncReferenceCatalogue); a market read adds no
// rows.
// Values are float64 for drawing, not for accounting.
type RankedCoin struct {
	// CoinID is the provider's own id for the coin ("bitcoin").
	CoinID string
	Symbol string
	Name   string
	// Rank is 1-based and fits an int32, the API's rank type.
	Rank      int
	Price     float64
	MarketCap float64
	Volume24h float64
	// Signed price change in percent over each window; nil when the source
	// did not report one.
	Change24h *float64
	Change7d  *float64
	Change30d *float64
	// ReadAt dates the values when they are older than the ranking they are in:
	// a later read left the coin out. Zero otherwise.
	ReadAt time.Time
}

// MarketRanking is one read of a ranking: the coins in rank order and when
// they were read from the source.
type MarketRanking struct {
	Source string
	Coins  []RankedCoin
	ReadAt time.Time
}

// MarketSnapshot is a ranking kept between reads. Its values are read again
// more often than its membership, so the two are dated apart: ReadAt is the
// values', RankedAt the membership's.
type MarketSnapshot struct {
	MarketRanking
	// Members are the coin ids of the ranking, kept apart from Coins so that a
	// coin one read left out is asked about by the next.
	Members  []string
	RankedAt time.Time
}

// RankingFailure is how the first read of a ranking failed.
type RankingFailure string

const (
	RankingRefused RankingFailure = "refused" // the plan is spent or the key rejected
	RankingFailed  RankingFailure = "failed"  // any other failure
)

// NoRankingError means a source's ranking has never been read. Failure is empty
// when nobody has asked, or the ask has not ended.
type NoRankingError struct {
	Source  string
	Failure RankingFailure
}

func (e *NoRankingError) Error() string {
	if e.Failure == "" {
		return "no market ranking of " + e.Source + " yet"
	}
	return "no market ranking of " + e.Source + " yet: last read " + string(e.Failure)
}

// NewMarketSnapshot starts a snapshot from a full read of the ranking.
func NewMarketSnapshot(r MarketRanking) MarketSnapshot {
	members := make([]string, 0, len(r.Coins))
	for _, c := range r.Coins {
		members = append(members, c.CoinID)
	}
	return MarketSnapshot{MarketRanking: r, Members: members, RankedAt: r.ReadAt}
}

// WithValues returns the snapshot with its members' values replaced by a later
// read, in rank order. A member the read left out keeps its values under their
// own time. ok is false when the read holds no member.
func (s MarketSnapshot) WithValues(coins []RankedCoin, readAt time.Time) (_ MarketSnapshot, ok bool) {
	kept := make([]RankedCoin, 0, len(s.Members))
	read := map[string]bool{}
	for _, c := range coins {
		if slices.Contains(s.Members, c.CoinID) {
			kept = append(kept, c)
			read[c.CoinID] = true
		}
	}
	if len(kept) == 0 {
		return s, false
	}
	for _, c := range s.Coins {
		if !read[c.CoinID] {
			if c.ReadAt.IsZero() {
				c.ReadAt = s.ReadAt
			}
			kept = append(kept, c)
		}
	}
	slices.SortStableFunc(kept, func(a, b RankedCoin) int { return cmp.Compare(a.Rank, b.Rank) })
	s.Coins, s.ReadAt = kept, readAt
	return s, true
}

// MarketRanker reads the top of a market by capitalisation.
type MarketRanker interface {
	TopByMarketCap(ctx context.Context, n int) (MarketRanking, error)
	// RankedCoinID reports which ranked coin a catalogue asset is, by the same
	// identity the provider prices it under; ok is false when it prices the
	// asset another way or not at all. It reads the asset's coin-id refs, so
	// they must be loaded.
	RankedCoinID(a *Asset) (coinID string, ok bool)
}
