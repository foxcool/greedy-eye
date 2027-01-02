package entity

import "time"

// SkipKind says why the credentials resolver passed over an account that
// claims a capability. Each kind is a different repair for its owner.
type SkipKind string

const (
	// SkipNoAdapter: the account names a provider this build cannot talk to.
	SkipNoAdapter SkipKind = "no_adapter"
	// SkipCannotBuild: a client could not be built from the account's data.
	SkipCannotBuild SkipKind = "cannot_build"
	// SkipNoOperator: users hold keys, and nobody was chosen whose own keys
	// unattended work may use, or the one chosen has none enabled. Not about
	// one account.
	SkipNoOperator SkipKind = "no_operator"
	// SkipNotUnattended: the account serves its owner's requests, and
	// unattended work does not use it.
	SkipNotUnattended SkipKind = "not_unattended"
	// SkipDisabled: the account's owner stood it down.
	SkipDisabled SkipKind = "disabled"
)

// SkippedAccount is one account the resolver could have used and did not.
type SkippedAccount struct {
	Provider  string
	AccountID string
	Kind      SkipKind
	// Reason is a phrase for a log line. For SkipCannotBuild it carries the
	// constructor's error text, which is not safe to show to everyone.
	Reason string
}

// PriceSourceState is one key of a price source the resolver reached for a
// user, and whether its credential can carry unattended work right now. A
// provider with several accounts has one state per key, in the order they are
// tried.
type PriceSourceState struct {
	Provider string
	// AccountID is the account whose credential this key is. Empty for a
	// source that needs no credential.
	AccountID string
	Unusable  bool
	Reason    string
	// Until is when the source may be asked again. Zero when neither unusable nor
	// held.
	Until time.Time
	// Trouble is set when the source's recent requests keep failing. It is
	// still asked, so this is apart from Unusable.
	Trouble *ProviderTrouble
	// Unasked is set when nobody has asked the source anything lately.
	Unasked bool
	// Unanswered is set when it was asked and has answered nothing lately, and
	// its failures are too few for Trouble.
	Unanswered bool
	// Held is set when the rate limiter sends the source nothing until Until,
	// for Reason. Unlike Unusable, the sweep does not move past such a key.
	Held bool
}

// PriceSourceReport is what one resolution of a user's price registry saw.
type PriceSourceReport struct {
	Sources []PriceSourceState
	Skipped []SkippedAccount
}
