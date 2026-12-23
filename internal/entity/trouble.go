package entity

import "time"

// ProviderTrouble is a provider's recent requests failing often enough that
// what depends on it cannot be trusted to be current.
type ProviderTrouble struct {
	// Failed of the last Total requests were not answered or were refused.
	Failed, Total int
	// Since is the oldest of those failures.
	Since time.Time
	// LastError is upstream text, not safe to show to everyone.
	LastError string
}

// TroubleReporter is a client that watches its own requests. ok is false when
// too few of them failed to say anything.
type TroubleReporter interface {
	Trouble() (trouble ProviderTrouble, ok bool)
}
