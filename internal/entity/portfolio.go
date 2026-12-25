package entity

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/shopspring/decimal"
)

// Portfolio represents a collection of holdings managed by a user.
type Portfolio struct {
	ID          string
	UserID      string
	Name        string
	Description string
	Data        map[string]json.RawMessage // Flexible metadata
	// ExcludedFromTotals keeps the portfolio out of totals that cross
	// portfolios (e.g. a paper model next to real money); valued on its own it
	// still counts in full.
	ExcludedFromTotals bool
	// Access is what the reader was given on a portfolio of somebody else. Only
	// the reads made for a guest fill it.
	Access AccessLevel
	// AccessSince is when they took it up.
	AccessSince time.Time
	// OwnerName is the name of the portfolio's owner, filled together with Access.
	OwnerName string
	// Budget is what the portfolio is meant to spend in a calendar month; nil when
	// there is none. SetPortfolioBudget alone writes it.
	Budget    *Budget
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Budget is an amount a month in units of a currency.
type Budget struct {
	Amount          decimal.Decimal
	CurrencyAssetID string
}

// AccountType represents the type of financial account.
type AccountType int32

const (
	AccountTypeUnspecified AccountType = iota
	AccountTypeWallet
	AccountTypeExchange
	AccountTypeBank
	AccountTypeBroker
	AccountTypeService // Pure data-provider API key (Moralis, Etherscan, ...); no holdings of its own
	AccountTypeManual  // No connector or credentials; positions are entered by hand or imported
)

// String returns the canonical lowercase name of the account type.
func (t AccountType) String() string {
	switch t {
	case AccountTypeWallet:
		return "wallet"
	case AccountTypeExchange:
		return "exchange"
	case AccountTypeBank:
		return "bank"
	case AccountTypeBroker:
		return "broker"
	case AccountTypeService:
		return "service"
	case AccountTypeManual:
		return "manual"
	default:
		return "unspecified"
	}
}

// AccountCapability names an operation the account credentials allow.
type AccountCapability string

const (
	CapabilityPortfolioSync   AccountCapability = "portfolio_sync"
	CapabilityTrading         AccountCapability = "trading"
	CapabilityMarketData      AccountCapability = "market_data"
	CapabilityOnchainLookup   AccountCapability = "onchain_lookup"
	CapabilityManualPositions AccountCapability = "manual_positions"
)

// allowedCapabilities maps each account type to the capabilities its
// credentials can grant.
var allowedCapabilities = map[AccountType][]AccountCapability{
	AccountTypeWallet:   {CapabilityPortfolioSync},
	AccountTypeExchange: {CapabilityPortfolioSync, CapabilityTrading, CapabilityMarketData},
	AccountTypeBank:     {CapabilityPortfolioSync},
	AccountTypeBroker:   {CapabilityPortfolioSync, CapabilityTrading, CapabilityMarketData},
	AccountTypeService:  {CapabilityMarketData, CapabilityOnchainLookup},
	AccountTypeManual:   {CapabilityManualPositions},
}

// systemScopeableCapabilities are user-agnostic: results don't belong to the
// credential owner, so an admin may share them system-wide. portfolio_sync and
// trading always stay personal.
var systemScopeableCapabilities = []AccountCapability{
	CapabilityMarketData,
	CapabilityOnchainLookup,
}

// Account represents a user's connection to an external financial entity.
type Account struct {
	ID           string
	UserID       string
	Name         string
	Description  string
	Type         AccountType
	Data         map[string]string   // API keys, identifiers, etc.
	Capabilities []AccountCapability // What the account credentials allow
	SystemScopes []AccountCapability // Subset of Capabilities usable system-wide for any user; admin-managed
	PortfolioID  string              // Optional; holdings synced from this account belong to this portfolio by default
	// DisabledAt is when the owner stood the account down; nil while active.
	DisabledAt *time.Time
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// AccountReadFailure is the class of reason a stored account cannot be read.
// It names the repair, never the content: the content is what could not be
// read, and part of it may be a secret.
type AccountReadFailure string

const (
	// ReadFailureNoKey: the data is sealed and this instance has no master key.
	ReadFailureNoKey AccountReadFailure = "no_key"
	// ReadFailureUndecryptable: no configured key opens the data, typically a
	// key dropped before every row was rewrapped under its successor.
	ReadFailureUndecryptable AccountReadFailure = "undecryptable"
	// ReadFailureKeyConflict: a data key is stored both open and sealed.
	ReadFailureKeyConflict AccountReadFailure = "key_conflict"
	// ReadFailureCorrupt: a stored value does not parse.
	ReadFailureCorrupt AccountReadFailure = "corrupt"
)

// UnreadableAccount is an account row whose open columns read but whose data
// or capabilities do not. List queries leave it out rather than fail for
// everyone; this is how its owner still sees it.
type UnreadableAccount struct {
	ID     string
	UserID string
	Name   string
	Type   AccountType
	// PortfolioID is empty for an account in no portfolio.
	PortfolioID string
	Failure     AccountReadFailure
}

// Disabled reports whether the owner has stood the account down.
//
// It is not a capability (what the credential can do) and not a scope (who may
// use it): it is the operator saying "not this one, for now" without deleting
// the row, which is the only other way to stop a provider and takes the
// write-only credential with it (personal-2cw0).
func (a *Account) Disabled() bool {
	return a.DisabledAt != nil
}

// ValidateCapabilities checks the capability invariants:
// capabilities must be allowed for the account type, and system scopes must be
// a subset of capabilities limited to user-agnostic ones.
func (a *Account) ValidateCapabilities() error {
	allowed := allowedCapabilities[a.Type]
	for _, c := range a.Capabilities {
		if !slices.Contains(allowed, c) {
			return fmt.Errorf("capability %q is not allowed for account type %q", c, a.Type)
		}
	}
	for _, s := range a.SystemScopes {
		if !slices.Contains(a.Capabilities, s) {
			return fmt.Errorf("system scope %q is not among account capabilities", s)
		}
		if !slices.Contains(systemScopeableCapabilities, s) {
			return fmt.Errorf("capability %q cannot be system-scoped", s)
		}
	}
	return nil
}

// ExclusionSource records who put a holding out of the sums.
//
// The flag alone had a way up and no way down: a sync raises it from an identity
// verdict and could never lower it, because a row a user excluded by hand and a
// row a verdict excluded were the same row. So an asset repaired back to legit
// left its holding invisible — the genuine AAVE position stayed out of a
// portfolio that had just been fixed precisely so its number would be true
// (personal-8gu1). Naming the author is what makes the release safe.
type ExclusionSource string

const (
	// ExclusionUnrecorded is the value on a row nothing has excluded, and on a
	// row excluded before the author was recorded.
	//
	// Legacy rows read as the machine's, not as unknown-and-therefore-untouchable:
	// the sync path was the only writer that ever raised the flag on its own, and
	// leaving them unreleasable would strand every exclusion this column exists
	// to undo — 612 of them on dev the day it was written. A person's exclusion
	// costs one click to reapply; a stranded one is invisible until someone
	// remembers the incident.
	ExclusionUnrecorded ExclusionSource = ""
	// ExcludedByQuarantine is an exclusion derived from a scam or impersonation
	// identity verdict. It lasts exactly as long as the verdict behind it.
	ExcludedByQuarantine ExclusionSource = "quarantine"
	// ExcludedByUser is a person's exclusion, terminal against sync the way a
	// user identity verdict is terminal against rescoring: no sync lowers it.
	// It exists only while the holding is excluded; a person's re-inclusion
	// carries no author and so is not protected from a later quarantine.
	ExcludedByUser ExclusionSource = "user"
	// ExcludedByProvider is a provider's explicit word that the holder's own
	// wallet for the token is a scam (tonapi is_scam). It judges this position
	// and not the asset, so no verdict stands behind it: it lasts exactly as
	// long as the provider keeps saying it, and only a sync lifts it.
	ExcludedByProvider ExclusionSource = "provider"
)

// ReleasableBySync reports whether a sync may lift this exclusion once the
// verdict behind it is gone. Only a person's decision survives.
func (h *Holding) ReleasableBySync() bool {
	return h.excluded && h.excludedSource != ExcludedByUser
}

// ExcludedByMachine reports whether a sync recorded itself as this
// exclusion's author, for a verdict or for a provider flag.
func (h *Holding) ExcludedByMachine() bool {
	return h.excluded && (h.excludedSource == ExcludedByQuarantine || h.excludedSource == ExcludedByProvider)
}

// ProvenanceSource records how a holding or ledger event entered the system.
// It is stamped by the server at creation time and never changed afterwards.
type ProvenanceSource string

const (
	SourceSync      ProvenanceSource = "sync"       // Created by an automatic account sync
	SourceManual    ProvenanceSource = "manual"     // Entered by hand via CRUD API
	SourceLLMImport ProvenanceSource = "llm_import" // Created by a batch import (LLM-parsed export)
)

// Valid reports whether s is one of the known provenance sources.
func (s ProvenanceSource) Valid() bool {
	switch s {
	case SourceSync, SourceManual, SourceLLMImport:
		return true
	default:
		return false
	}
}

// DatesAmounts reports whether this row's age may date a total's quantities.
//
// Two conditions, and only the first is obvious. The row must be swept, because
// an age is a symptom only where a provider was answerable for the refresh (see
// Swept). And it must still carry an amount: a zeroed row is a tombstone, not a
// position. The sync that empties a row writes it once and skips it on every
// later pass — there is nothing left to refresh — so its updated_at freezes at
// the moment of the emptying and grows older forever while the live positions
// beside it are rewritten hourly. Dating a total by it reports the age of
// something that is not in the total at all, and reports it worse the longer
// the instance runs correctly.
func (h *Holding) DatesAmounts() bool {
	return h.Swept() && !h.Amount.IsZero()
}

// Swept reports whether a provider is responsible for keeping this row current:
// a sync created it or has written it since. Only such a row may be zeroed by a
// snapshot that no longer contains it, and only its age is a symptom — a manual
// amount two weeks old is exactly as true as when it was entered.
//
// Source alone cannot answer this: it names who first asserted the row, and a
// sync that adopts an imported row refreshes it while Source stays unchanged.
// Source = sync still counts because rows synced before SyncedAt carry no stamp.
func (h *Holding) Swept() bool {
	return h.source == SourceSync || h.SyncedAt != nil
}

// Liquidity says how soon a position can be spent. It is the axis the runway
// question needs — "how much can I use, and when" — and it lives on the row
// rather than on the asset: the same ATOM is liquid in the bank pool and staked
// with a validator at the same instant.
//
// Empty is a real value and the default: "the source did not say". It is not a
// synonym for liquid — reading an unclassified balance as spendable is the same
// class of lie as reading an unpriced holding as zero.
type Liquidity string

const (
	LiquidityUnknown Liquidity = "" // the adapter cannot partition this balance
	LiquidityLiquid  Liquidity = "liquid"
	LiquidityStaked  Liquidity = "staked"
	// LiquidityUnbonding is staked value already in exit: it becomes liquid on
	// a known date without any further decision, which is exactly what a runway
	// projection needs to distinguish from open-ended staking.
	LiquidityUnbonding Liquidity = "unbonding"
	// LiquidityLocked is held by a contract or a venue with no exit schedule of
	// its own (protocol lock-ups, a frozen withdrawal).
	LiquidityLocked Liquidity = "locked"
	// LiquidityVesting unlocks on a schedule the holder does not control.
	LiquidityVesting Liquidity = "vesting"
)

// Valid reports whether l is one of the known liquidity states. Unknown ("") is
// valid: an adapter that cannot partition a balance must be able to say so.
func (l Liquidity) Valid() bool {
	switch l {
	case LiquidityUnknown, LiquidityLiquid, LiquidityStaked, LiquidityUnbonding, LiquidityLocked, LiquidityVesting:
		return true
	default:
		return false
	}
}

// Holding represents a specific quantity of an Asset held within an Account.
type Holding struct {
	ID          string
	Amount      decimal.Decimal // Raw integer balance scaled by Decimals (value = Amount / 10^Decimals); holds uint256.
	Decimals    uint32
	AssetID     string
	AccountID   string
	PortfolioID string // Optional; empty = inherit from account's portfolio_id
	// AccountPortfolioID is its account's. Only ListHoldings of the store fills it.
	AccountPortfolioID string
	// Chain names the network this amount sits on ("eth", "base", "solana").
	// Empty means the position is not chain-scoped (exchange balance, manual
	// entry) or was written before positions carried a chain — never "assume
	// Ethereum". Sync keys positions by (account, asset, chain), so the same
	// token on three chains is three rows.
	Chain string
	// Liquidity says how soon this amount can be spent. Sync keys positions by
	// (account, asset, chain, liquidity), so staked and liquid ATOM on one chain
	// are two rows. Empty means the source could not say — never "liquid".
	Liquidity Liquidity
	// excluded, excludedSource and source are unexported so their rules hold
	// in code rather than in comments; see SetExcluded and StampSource.
	excluded       bool
	excludedSource ExclusionSource
	source         ProvenanceSource
	ImportID       string // Optional batch id linking rows created by one import
	// SyncedAt is when a sync last wrote this row; nil means none ever has. See Swept.
	SyncedAt  *time.Time
	CreatedAt time.Time
	UpdatedAt time.Time
}

// CountedIn is the portfolio the position is in: its own or its account's, ""
// for none. Known for a holding ListHoldings of the store returned.
func (h *Holding) CountedIn() string { return cmp.Or(h.PortfolioID, h.AccountPortfolioID) }

// ErrSourceImmutable is returned when a holding's provenance would change after
// it was stamped.
var ErrSourceImmutable = errors.New("holding source is immutable once stamped")

// Excluded reports whether the holding is explicitly kept out of every
// portfolio calculation.
func (h *Holding) Excluded() bool { return h.excluded }

// ExcludedSource says who raised Excluded, so a machine exclusion can be lifted
// when its reason is gone while a person's stands. Always ExclusionUnrecorded
// while Excluded is false.
func (h *Holding) ExcludedSource() ExclusionSource { return h.excludedSource }

// SetExcluded is the only way to change the exclusion pair. Raising the flag
// records its author; lowering it drops the author, because an author of an
// exclusion that does not exist means nothing and would otherwise survive to
// be read as one.
func (h *Holding) SetExcluded(excluded bool, by ExclusionSource) {
	h.excluded = excluded
	if !excluded {
		by = ExclusionUnrecorded
	}
	h.excludedSource = by
}

// Source is the holding's creation provenance.
func (h *Holding) Source() ProvenanceSource { return h.source }

// StampSource sets the creation provenance once: before create by the writer
// that asserts the row, or when a stored row is read back. Stamping the same
// value again is a no-op; any other value is ErrSourceImmutable.
func (h *Holding) StampSource(s ProvenanceSource) error {
	if h.source != "" && h.source != s {
		return fmt.Errorf("%w: %q -> %q", ErrSourceImmutable, h.source, s)
	}
	h.source = s
	return nil
}
