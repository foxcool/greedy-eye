package entity

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// ExpenseKind is how an outflow event is classified. Empty means it is not
// classified yet and belongs to the unclassified list.
//
// The set is mirrored by a CHECK on ledger_events.expense_kind.
type ExpenseKind string

const (
	// ExpenseSpend is ordinary spending: money left the owner's accounts and
	// something was bought with it. It carries a category.
	ExpenseSpend ExpenseKind = "spend"
	// ExpenseOwnTransfer is money moved to another account of the same owner.
	// It is not spending and carries no category.
	ExpenseOwnTransfer ExpenseKind = "own_transfer"
	// ExpenseOneOff is spending that is still spending but must not shape the
	// observed average (a visa fee, a one-time purchase). It carries a category.
	ExpenseOneOff ExpenseKind = "one_off"
	// ExpenseDuplicate is a recorded outflow that a synced event repeats (a
	// manual row and a sync of the same transfer). It carries no category.
	ExpenseDuplicate ExpenseKind = "duplicate"
)

// Valid reports whether k is one of the known kinds.
func (k ExpenseKind) Valid() bool {
	switch k {
	case ExpenseSpend, ExpenseOwnTransfer, ExpenseOneOff, ExpenseDuplicate:
		return true
	}
	return false
}

// IsSpending reports whether a classification counts as spending: an ordinary
// spend or a one-off. An own transfer and a duplicate are not spending.
func (k ExpenseKind) IsSpending() bool { return k == ExpenseSpend || k == ExpenseOneOff }

// RequiresCategory reports whether a classification must name a category.
func (k ExpenseKind) RequiresCategory() bool { return k.IsSpending() }

// ExpenseCategory is one node of the two-level expense category tree. A
// top-level category has an empty ParentID; a subcategory names the top level
// it belongs to. A system category belongs to nobody (UserID empty) and is
// seeded by the migration; a user category is theirs.
type ExpenseCategory struct {
	ID       string
	UserID   string
	ParentID string
	Name     string
	// CreatedAt and UpdatedAt are set by the store.
	CreatedAt time.Time
	UpdatedAt time.Time
}

// IsSystem reports whether the category is one the migration seeded rather
// than one a user created.
func (c *ExpenseCategory) IsSystem() bool { return c.UserID == "" }

// Validate checks what a category must carry before it is written. The store
// owns the two-level shape: a parent must exist and be top level.
func (c *ExpenseCategory) Validate() error {
	if strings.TrimSpace(c.Name) == "" {
		return errors.New("name is required")
	}
	if c.UserID == "" && c.ParentID != "" {
		return errors.New("a system category cannot be a subcategory")
	}
	return nil
}

// PlannedExpense is a one-off expense its owner expects on a day.
type PlannedExpense struct {
	ID     string
	UserID string
	// Date is midnight UTC of the day.
	Date time.Time
	// Amount is in units of the currency, not scaled.
	Amount          decimal.Decimal
	CurrencyAssetID string
	CategoryID      string
	Note            string
	// CreatedAt and UpdatedAt are set by the store.
	CreatedAt time.Time
	UpdatedAt time.Time
}

// IsOutflowCandidate reports whether an event is a candidate outflow: it moved
// assets out and received none. A fee leg rides along and does not stop it; a
// swap or a protocol deposit comes back with an in leg and is not a candidate.
//
// An income event is never one: a tax withheld is an outflow on the ledger and
// is counted by the income report, and counting it as spending too would state
// the same money twice.
func (e *LedgerEvent) IsOutflowCandidate() bool {
	if e.Kind == LedgerKindIncome {
		return false
	}
	var out bool
	for _, l := range e.Legs {
		switch l.Direction {
		case LedgerIn:
			return false
		case LedgerOut:
			out = true
		}
	}
	return out
}

// ValidExpense checks the classification of an event: an unknown kind, a spend
// without a category or a non-spend that names one are all refused. It is
// mirrored by a CHECK on ledger_events.
func ValidExpense(kind ExpenseKind, categoryID string) error {
	switch {
	case kind == "" && categoryID != "":
		return errors.New("a category needs a classification")
	case kind == "":
		return nil
	case !kind.Valid():
		return fmt.Errorf("unknown expense kind %q", kind)
	case kind.RequiresCategory() && categoryID == "":
		return fmt.Errorf("a %s needs a category", kind)
	case !kind.RequiresCategory() && categoryID != "":
		return fmt.Errorf("a %s names no category", kind)
	}
	return nil
}
