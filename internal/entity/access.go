package entity

import "time"

// AccessLevel is what a person may do with somebody else's portfolio. Empty is
// no access given: the owner's portfolio, or a stranger's.
type AccessLevel string

const (
	AccessView AccessLevel = "view"
	// AccessEdit is AccessView and also changes target shares, the budget and how
	// spending is classified. It reaches no account, key, access or trading rule.
	AccessEdit AccessLevel = "edit"
)

// Valid says whether the level may be given.
func (l AccessLevel) Valid() bool { return l == AccessView || l == AccessEdit }

// PortfolioGuest is a person the owner of a portfolio gave access to it.
type PortfolioGuest struct {
	UserID     string
	Name       string
	Level      AccessLevel
	AcceptedAt time.Time
}

// PortfolioInvitation is a one-time code nobody has used yet, without the code.
type PortfolioInvitation struct {
	PortfolioName string
	OwnerName     string
	Level         AccessLevel
	ExpiresAt     time.Time
}

// SharedAccount says through which portfolio, and how far, an account of
// somebody else is open to a person.
type SharedAccount struct {
	OwnerID     string
	PortfolioID string
	Level       AccessLevel
}
