package entity

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// LedgerEventKind says why an account's assets moved; the legs say what moved.
// The set is mirrored by a CHECK on ledger_events.kind.
type LedgerEventKind string

const (
	LedgerKindTrade       LedgerEventKind = "trade"
	LedgerKindTransferIn  LedgerEventKind = "transfer_in"
	LedgerKindTransferOut LedgerEventKind = "transfer_out"
	LedgerKindDeposit     LedgerEventKind = "deposit"
	LedgerKindWithdrawal  LedgerEventKind = "withdrawal"
	LedgerKindIncome      LedgerEventKind = "income"
	LedgerKindFee         LedgerEventKind = "fee"
	LedgerKindOpening     LedgerEventKind = "opening"
)

// Valid reports whether k is one of the known kinds.
func (k LedgerEventKind) Valid() bool {
	switch k {
	case LedgerKindTrade, LedgerKindTransferIn, LedgerKindTransferOut, LedgerKindDeposit,
		LedgerKindWithdrawal, LedgerKindIncome, LedgerKindFee, LedgerKindOpening:
		return true
	}
	return false
}

// IncomeKind says what an income event paid. Only an income event has one.
// The set is mirrored by a CHECK on ledger_events.income_kind.
type IncomeKind string

const (
	IncomeCoupon        IncomeKind = "coupon"
	IncomeDividend      IncomeKind = "dividend"
	IncomeInterest      IncomeKind = "interest"
	IncomeStakingReward IncomeKind = "staking_reward"
	IncomeOther         IncomeKind = "other"
	// IncomeTax is a tax the source names no income for (a broker's annual
	// withholding and its corrections): it belongs to the net, not to a kind.
	IncomeTax IncomeKind = "tax"
)

// Valid reports whether k is one of the known income kinds.
func (k IncomeKind) Valid() bool {
	switch k {
	case IncomeCoupon, IncomeDividend, IncomeInterest, IncomeStakingReward, IncomeOther, IncomeTax:
		return true
	}
	return false
}

// LedgerDirection is whether the account received a leg's amount or gave it up.
type LedgerDirection string

const (
	LedgerIn  LedgerDirection = "in"
	LedgerOut LedgerDirection = "out"
)

// Valid reports whether d is in or out.
func (d LedgerDirection) Valid() bool { return d == LedgerIn || d == LedgerOut }

// Opposite is the other direction; a trade's counter leg moves against its principal.
func (d LedgerDirection) Opposite() LedgerDirection {
	if d == LedgerIn {
		return LedgerOut
	}
	return LedgerIn
}

// LedgerRole is what a leg is to its event.
type LedgerRole string

const (
	LedgerRolePrincipal LedgerRole = "principal"
	LedgerRoleCounter   LedgerRole = "counter"
	LedgerRoleFee       LedgerRole = "fee"
	LedgerRoleIncome    LedgerRole = "income"
)

// Valid reports whether r is one of the known roles.
func (r LedgerRole) Valid() bool {
	switch r {
	case LedgerRolePrincipal, LedgerRoleCounter, LedgerRoleFee, LedgerRoleIncome:
		return true
	}
	return false
}

// ledgerSyncPrefix starts the source of an event a provider sync wrote; the
// provider slug follows it, so the idempotency key of one provider's refs
// cannot collide with another's.
const ledgerSyncPrefix = "sync:"

// LedgerSyncSource is the source of an event written by the named provider's sync.
func LedgerSyncSource(provider string) string { return ledgerSyncPrefix + provider }

// ValidLedgerSource reports whether s is "manual", "llm_import" or "sync:<provider>".
func ValidLedgerSource(s string) bool {
	switch {
	case s == string(SourceManual), s == string(SourceLLMImport):
		return true
	case strings.HasPrefix(s, ledgerSyncPrefix):
		return len(s) > len(ledgerSyncPrefix)
	}
	return false
}

// LedgerEvent is one thing that happened to an account, with every asset
// movement it made as a leg. An operation that moves several assets (a buy
// paid in one coin with a fee in another) is one event, not several rows.
type LedgerEvent struct {
	ID        string
	AccountID string
	Kind      LedgerEventKind
	// IncomeKind is set on an income event and only there. A tax withheld on a
	// payment is an income event of the same income kind with an out leg.
	IncomeKind IncomeKind
	// PayerAssetID is the asset that paid an income event: the share of a
	// dividend, the bond of a coupon. Empty when no paper paid, when the
	// paper is not in the catalogue, and always on a tax that names no income.
	PayerAssetID string
	// ExecutedAt is when the event happened, not when the row was written.
	ExecutedAt time.Time
	// ExternalRef is the source's id for the event; unique per (account, source).
	ExternalRef string
	Source      string
	ImportID    string
	// Raw is the source payload as received; kept for reprocessing, never returned by the API.
	Raw  json.RawMessage
	Legs []LedgerLeg
	// Counterparty is the other side's address of a transfer of a wallet
	// account (lower case), empty when the source named none or the event moved
	// between two sides (a trade). It is what says whether an outflow went to an
	// address the owner already holds; ListUnclassifiedOutflows returns it as
	// Outflow.counterparty.
	Counterparty string
	// Payee is whom an imported event paid or was paid by, as the statement
	// names them; empty on a synced event.
	Payee string
	// ExpenseKind is how the event is classified as an expense; empty means it
	// is not classified yet. CategoryID is the spend's category, set only when
	// the kind is a spend (see ValidExpense).
	ExpenseKind ExpenseKind
	CategoryID  string
	// ArrivalEventID is the event that brought back what this outflow sent, as
	// its owner confirmed: the other half of a swap across chains. Set only on an
	// own transfer, and an arrival answers one outflow. ArrivalConfirmedAt says
	// when, and outlives an arrival that is deleted.
	ArrivalEventID     string
	ArrivalConfirmedAt time.Time
	// SkippedOutflows are the movements out of the account the event has no leg
	// for. Written with the event; a read of events does not fill it.
	SkippedOutflows []SkippedOutflow
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// SkippedOutflow is one movement out of an account that a history reader saw
// and could not write a leg for: money the ledger may be short of.
type SkippedOutflow struct {
	// MovementID tells it apart from the others of its transaction.
	MovementID string
	Chain      string
	// ExecutedAt is zero when the source named no block time.
	ExecutedAt time.Time
	// Counterparty is the address it went to, lower case, empty when unnamed.
	Counterparty string
}

// ReportedIncomeKind is the income kind a report files the event under. An
// income event written before income kinds existed has none and is filed as
// other; a non-income event has none at all.
func (e *LedgerEvent) ReportedIncomeKind() IncomeKind {
	if e.Kind != LedgerKindIncome {
		return ""
	}
	if e.IncomeKind == "" {
		return IncomeOther
	}
	return e.IncomeKind
}

// CanHavePayer reports whether an event of this kind may name the asset that
// paid it: income only, and not a tax that names no income, which no paper
// paid. Mirrored by a CHECK on ledger_events.payer_asset_id.
func CanHavePayer(kind LedgerEventKind, income IncomeKind) bool {
	return kind == LedgerKindIncome && income != IncomeTax
}

// LedgerLeg is one asset movement of an event. Amount is a raw integer scaled
// by Decimals, as on holdings, and never negative: Direction carries the sign.
type LedgerLeg struct {
	ID        string
	EventID   string
	AssetID   string
	Direction LedgerDirection
	Role      LedgerRole
	Amount    decimal.Decimal
	Decimals  uint32
	// Chain is empty when the movement is not chain-scoped (see Holding.Chain).
	Chain string
}

// Validate checks what an event must carry before it is written.
func (e *LedgerEvent) Validate() error {
	switch {
	case e.AccountID == "":
		return errors.New("account_id is required")
	case !e.Kind.Valid():
		return fmt.Errorf("unknown ledger event kind %q", e.Kind)
	case e.ExecutedAt.IsZero():
		return errors.New("executed_at is required")
	case !ValidLedgerSource(e.Source):
		return fmt.Errorf("unknown ledger source %q", e.Source)
	case len(e.Legs) == 0:
		return errors.New("a ledger event needs at least one leg")
	case e.Kind == LedgerKindIncome && !e.IncomeKind.Valid():
		return fmt.Errorf("an income event needs an income kind, got %q", e.IncomeKind)
	case e.Kind != LedgerKindIncome && e.IncomeKind != "":
		return fmt.Errorf("only an income event has an income kind, %s has %q", e.Kind, e.IncomeKind)
	case e.PayerAssetID != "" && !CanHavePayer(e.Kind, e.IncomeKind):
		return fmt.Errorf("a %s event of income kind %q names no payer", e.Kind, e.IncomeKind)
	}
	if err := ValidExpense(e.ExpenseKind, e.CategoryID); err != nil {
		return err
	}
	for i, l := range e.Legs {
		switch {
		case l.AssetID == "":
			return fmt.Errorf("leg %d: asset is required", i)
		case !l.Direction.Valid():
			return fmt.Errorf("leg %d: unknown direction %q", i, l.Direction)
		case !l.Role.Valid():
			return fmt.Errorf("leg %d: unknown role %q", i, l.Role)
		case !l.Amount.IsPositive():
			return fmt.Errorf("leg %d: amount must be positive", i)
		case !l.Amount.IsInteger():
			return fmt.Errorf("leg %d: amount must be a raw integer scaled by decimals", i)
		}
	}
	return nil
}
