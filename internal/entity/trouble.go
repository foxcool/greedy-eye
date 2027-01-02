package entity

import "time"

// ProviderTrouble is a provider's recent requests failing often enough that
// what depends on it cannot be trusted to be current.
type ProviderTrouble struct {
	// Failed of the last Total requests were not answered or were refused.
	Failed, Total int
	// Asked is whether anything was asked of the provider lately, including what
	// neither counts: a reply that proves nothing about its health.
	Asked bool
	// Since is the oldest of those failures.
	Since time.Time
	// LastError is upstream text, not safe to show to everyone.
	LastError string
	// Hint is what would repair it, in the server's own words, when the adapter
	// knows. Safe to show to everyone.
	Hint string
}

// TroubleReporter is a client that watches its own requests. ok is false when
// too few of them failed to call it trouble. The rest is filled either way: a
// Total equal to Failed means nothing has been answered lately, so a client that
// is not in trouble is not known to work either.
type TroubleReporter interface {
	Trouble() (trouble ProviderTrouble, ok bool)
}
