package entity

import "time"

// Household is people who share some of their portfolios. It owns none of them.
type Household struct {
	ID        string
	CreatedAt time.Time
	// Members are ordered by when they joined, the first one first.
	Members []HouseholdMember
	// InvitationExpiresAt is when its open invitation stops working; zero when
	// there is none.
	InvitationExpiresAt time.Time
}

// HouseholdMember is one person of a household.
type HouseholdMember struct {
	UserID   string
	Name     string
	JoinedAt time.Time
}

// ManagerID is the member who invites and removes: the one who has been there
// longest. It is derived rather than stored, so a household whose manager left
// has the next one at once.
func (h *Household) ManagerID() string {
	if len(h.Members) == 0 {
		return ""
	}
	return h.Members[0].UserID
}
