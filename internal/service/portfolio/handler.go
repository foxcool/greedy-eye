package portfolio

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/big"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/api/v1/apiv1connect"
	"github.com/foxcool/greedy-eye/internal/amount"
	"github.com/foxcool/greedy-eye/internal/assetread"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/pricefresh"
	"github.com/foxcool/greedy-eye/internal/quoting"
	"github.com/foxcool/greedy-eye/internal/scamfilter"
	"github.com/foxcool/greedy-eye/internal/store"
	"github.com/shopspring/decimal"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// WalletSyncerSource resolves a wallet syncer from stored account credentials
// for a given user, able to sync the requested chains (see
// internal/service/credentials). An empty chains list means auto-discovery,
// which is routed by the address's shape.
type WalletSyncerSource interface {
	WalletSyncerFor(ctx context.Context, userID, address string, chains []string) (entity.WalletSyncer, error)
}

// TransferReaderSource resolves the reader of an address's transfer history
// on one chain, and the provider slug behind it (see internal/service/credentials).
type TransferReaderSource interface {
	TransferReaderFor(ctx context.Context, userID, chain string) (entity.TransferReader, string, error)
}

// ExchangeSyncerSource builds an exchange syncer from a specific account's own
// stored credentials (see internal/service/credentials).
type ExchangeSyncerSource interface {
	ExchangeSyncerForAccount(a *entity.Account) (entity.ExchangeSyncer, error)
}

// BrokerSyncerSource builds a broker syncer from a specific account's own
// stored credentials (see internal/service/credentials). Separate from
// ExchangeSyncerSource because a broker syncer speaks for ONE account at the
// broker, named by the account itself.
type BrokerSyncerSource interface {
	BrokerSyncerForAccount(a *entity.Account) (entity.BrokerSyncer, error)
}

// BrokerAccountListerSource builds, from an account's stored credentials, the
// reader that says which accounts its token reaches (see
// internal/service/credentials).
type BrokerAccountListerSource interface {
	BrokerAccountListerForAccount(a *entity.Account) (entity.BrokerAccountLister, error)
}

// Handler implements apiv1connect.PortfolioServiceHandler.
type Handler struct {
	apiv1connect.UnimplementedPortfolioServiceHandler
	store        Store
	mdClient     MarketDataClient    // optional; nil if not configured
	setClient    SettingsClient      // optional; nil means valuation defaults
	walletSyncer entity.WalletSyncer // optional; nil if not configured
	syncerSource WalletSyncerSource  // optional; takes precedence over walletSyncer
	// transferSource reads wallet transfer history into the ledger; nil
	// leaves the ledger to imports.
	transferSource TransferReaderSource
	// confirmations is how far behind a chain's head the ledger reads, per
	// chain; a chain absent here uses defaultConfirmations.
	confirmations  map[string]uint64
	exchangeSource ExchangeSyncerSource // optional; resolves per-account exchange syncers
	brokerSource   BrokerSyncerSource   // optional; resolves per-account broker syncers
	// incomePayerRefs reads the paying paper back from a recorded income
	// event, per provider slug; see WithIncomePayerRefs.
	incomePayerRefs map[string]IncomePayerRefFunc
	// recordedTransfers reads a transfer back from a recorded wallet event,
	// per provider slug; see WithRecordedTransfers.
	recordedTransfers map[string]RecordedTransferFunc
	// swapSearchOff stops the search for swaps across chains; see WithSwapSearch.
	swapSearchOff bool
	// brokerListerSource resolves the reader that says which accounts a token
	// reaches. Optional: without it a broker account must name its own.
	brokerListerSource BrokerAccountListerSource
	providers          ProviderCatalog // optional; describes the providers an account may name
	// sourceHealth reports price source health; nil makes GetAccountHealth
	// answer UNKNOWN for sources.
	sourceHealth PriceSourceHealthSource
	observeSync  SyncObserver // optional; see WithSyncObserver
	// payouts reads payout schedules; nil makes GetUpcomingPayouts unimplemented.
	// payoutsOff: see WithPayouts.
	payouts    PayoutStore
	payoutsOff bool
	// codeTries is shared by the clones the With methods make.
	codeTries *attemptLimit
	// markLocks is so too: a lock per user whose marks are being rewritten.
	markLocks *sync.Map
	log       *slog.Logger
}

func NewHandler(store Store, log *slog.Logger) *Handler {
	return &Handler{store: store, log: log, codeTries: &attemptLimit{}, markLocks: &sync.Map{}}
}

func (h *Handler) clone() *Handler {
	copied := *h
	return &copied
}

// WithMarketDataClient returns a new Handler with the MarketData client injected.
func (h *Handler) WithMarketDataClient(mc MarketDataClient) *Handler {
	copied := h.clone()
	copied.mdClient = mc
	return copied
}

// WithSettingsClient returns a new Handler that reads valuation rules from the
// caller's settings. Without it the built-in defaults apply.
func (h *Handler) WithSettingsClient(sc SettingsClient) *Handler {
	copied := h.clone()
	copied.setClient = sc
	return copied
}

// WithWalletSyncer returns a new Handler with the wallet syncer injected.
func (h *Handler) WithWalletSyncer(ws entity.WalletSyncer) *Handler {
	copied := h.clone()
	copied.walletSyncer = ws
	return copied
}

// WithWalletSyncerSource returns a new Handler resolving wallet syncers from
// stored account credentials, with walletSyncer as the fallback.
func (h *Handler) WithWalletSyncerSource(src WalletSyncerSource) *Handler {
	copied := h.clone()
	copied.syncerSource = src
	return copied
}

// WithTransferReaderSource returns a new Handler that reads wallet transfer
// history into the ledger after each wallet sync.
func (h *Handler) WithTransferReaderSource(src TransferReaderSource) *Handler {
	copied := h.clone()
	copied.transferSource = src
	return copied
}

// WithLedgerConfirmations overrides, per chain, how many blocks behind the
// head the ledger reads.
func (h *Handler) WithLedgerConfirmations(byChain map[string]uint64) *Handler {
	copied := h.clone()
	copied.confirmations = byChain
	return copied
}

// WithExchangeSyncerSource returns a new Handler resolving exchange syncers from
// stored account credentials.
func (h *Handler) WithExchangeSyncerSource(src ExchangeSyncerSource) *Handler {
	copied := h.clone()
	copied.exchangeSource = src
	return copied
}

// WithBrokerSyncerSource returns a new Handler resolving broker syncers from
// stored account credentials.
func (h *Handler) WithBrokerSyncerSource(src BrokerSyncerSource) *Handler {
	copied := h.clone()
	copied.brokerSource = src
	return copied
}

// WithBrokerAccountListerSource returns a new Handler able to ask a broker
// which accounts its token reaches.
func (h *Handler) WithBrokerAccountListerSource(src BrokerAccountListerSource) *Handler {
	copied := h.clone()
	copied.brokerListerSource = src
	return copied
}

// --- Portfolio CRUD ---

// ownedPortfolio loads a portfolio and enforces ownership.
func (h *Handler) ownedPortfolio(ctx context.Context, id string) (*entity.Portfolio, error) {
	p, err := h.store.GetPortfolio(ctx, id)
	if err != nil {
		return nil, toConnectError(err)
	}
	if err := middleware.EnsureOwner(ctx, p.UserID); err != nil {
		return nil, err
	}
	return p, nil
}

// unreadableAccountError is what ownedAccount answers for a row whose stored
// data cannot be read: a fixed phrase and the failure class. The store's read
// error is dropped, not wrapped, because its text can quote decrypted bytes and
// a connect error sends its cause's text over the wire. It still matches
// store.ErrUnreadable, and carries the row for GetAccountHealth.
type unreadableAccountError struct {
	account *entity.UnreadableAccount
}

func (e *unreadableAccountError) Error() string {
	return fmt.Sprintf("%s: its stored settings cannot be read (%s)", store.ErrUnreadable, e.account.Failure)
}

func (e *unreadableAccountError) Unwrap() error { return store.ErrUnreadable }

// ownedAccount loads an account and enforces ownership.
//
// An unreadable row has no account to check, so its owner is read off the
// store's error, or, from a store whose error does not name the row, off the
// caller's list (callersUnreadable). A caller who does not own it gets
// NotFound, as for a readable row: the read error confirms the id exists.
func (h *Handler) ownedAccount(ctx context.Context, id string) (*entity.Account, error) {
	a, err := h.store.GetAccount(ctx, id)
	if errors.Is(err, store.ErrUnreadable) {
		user, ok := middleware.UserFromContext(ctx)
		if !ok {
			return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
		}
		u, named := store.UnreadableAccountOf(err)
		if !named {
			if u, err = h.callersUnreadable(ctx, user.ID, id); err != nil {
				return nil, err
			}
		}
		if err := middleware.EnsureOwner(ctx, u.UserID); err != nil {
			return nil, err
		}
		return nil, connect.NewError(connect.CodeInternal, &unreadableAccountError{account: u})
	}
	if err != nil {
		return nil, toConnectError(err)
	}
	if err := middleware.EnsureOwner(ctx, a.UserID); err != nil {
		return nil, err
	}
	return a, nil
}

// ownedHolding loads a holding and its account, enforcing ownership via the account.
func (h *Handler) ownedHolding(ctx context.Context, id string) (*entity.Holding, *entity.Account, error) {
	hld, err := h.store.GetHolding(ctx, id)
	if err != nil {
		return nil, nil, toConnectError(err)
	}
	a, err := h.ownedAccount(ctx, hld.AccountID)
	if err != nil {
		return nil, nil, err
	}
	return hld, a, nil
}

// accountOwnersPortfolio checks that a portfolio an account, or one of its
// holdings, is put into belongs to the caller and to the account's owner.
//
// Valuation counts a position in the portfolio it names (the holding's, else
// its account's), so a position in a foreign portfolio lands in that owner's
// totals. An admin passes ownedPortfolio for any portfolio, so the portfolio's
// owner is compared with the account's, not with the caller.
func (h *Handler) accountOwnersPortfolio(ctx context.Context, portfolioID, accountOwner string) error {
	p, err := h.ownedPortfolio(ctx, portfolioID)
	if err != nil {
		return err
	}
	if p.UserID != accountOwner {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("portfolio belongs to another user than the account"))
	}
	return nil
}

func (h *Handler) CreatePortfolio(ctx context.Context, req *connect.Request[apiv1.CreatePortfolioRequest]) (*connect.Response[apiv1.Portfolio], error) {
	if req.Msg.Portfolio == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("portfolio is required"))
	}

	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}

	p := portfolioFromProto(req.Msg.Portfolio)
	p.UserID = user.ID
	created, err := h.store.CreatePortfolio(ctx, p)
	if err != nil {
		return nil, toConnectError(err)
	}

	return connect.NewResponse(portfolioToProto(created)), nil
}

func (h *Handler) GetPortfolio(ctx context.Context, req *connect.Request[apiv1.GetPortfolioRequest]) (*connect.Response[apiv1.Portfolio], error) {
	if req.Msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("portfolio ID is required"))
	}

	p, guest, err := h.readablePortfolio(ctx, req.Msg.Id)
	if err != nil {
		return nil, err
	}
	if guest {
		return connect.NewResponse(portfolioForGuest(p)), nil
	}
	if err := h.addAccessOfAdmin(ctx, p); err != nil {
		return nil, err
	}

	return connect.NewResponse(portfolioToProto(p)), nil
}

func (h *Handler) UpdatePortfolio(ctx context.Context, req *connect.Request[apiv1.UpdatePortfolioRequest]) (*connect.Response[apiv1.Portfolio], error) {
	if req.Msg.Portfolio == nil || req.Msg.Portfolio.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("portfolio with ID is required"))
	}

	owned, err := h.ownedPortfolio(ctx, req.Msg.Portfolio.Id)
	if err != nil {
		return nil, err
	}

	fields, err := resolveMask(req.Msg.UpdateMask, portfolioUpdatable)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	p := portfolioFromProto(req.Msg.Portfolio)
	// A change of the flag drops the owner's mark, which a mark being written at
	// the same time must not bring back.
	defer h.lockMarks(owned.UserID)()
	updated, err := h.store.UpdatePortfolio(ctx, p, fields)
	if err != nil {
		return nil, toConnectError(err)
	}

	return connect.NewResponse(portfolioToProto(updated)), nil
}

func (h *Handler) DeletePortfolio(ctx context.Context, req *connect.Request[apiv1.DeletePortfolioRequest]) (*connect.Response[emptypb.Empty], error) {
	if req.Msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("portfolio ID is required"))
	}

	if _, err := h.ownedPortfolio(ctx, req.Msg.Id); err != nil {
		return nil, err
	}

	if err := h.store.DeletePortfolio(ctx, req.Msg.Id); err != nil {
		return nil, toConnectError(err)
	}
	h.forgetMark(ctx, req.Msg.Id)

	return connect.NewResponse(&emptypb.Empty{}), nil
}

func (h *Handler) ListPortfolios(ctx context.Context, req *connect.Request[apiv1.ListPortfoliosRequest]) (*connect.Response[apiv1.ListPortfoliosResponse], error) {
	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}

	opts := ListPortfoliosOpts{UserID: user.ID}
	if req.Msg.UserId != nil && *req.Msg.UserId != "" && user.IsAdmin() {
		opts.UserID = *req.Msg.UserId // explicit override is admin-only
	}
	toProto := portfolioToProto
	if req.Msg.GetSharedWithMe() {
		if req.Msg.GetUserId() != "" {
			return nil, errSharedAndUser
		}
		opts = ListPortfoliosOpts{SharedWith: user.ID}
		toProto = portfolioForGuest
	}
	if req.Msg.PageSize != nil {
		opts.PageSize = int(*req.Msg.PageSize)
	}
	if req.Msg.PageToken != nil {
		opts.PageToken = *req.Msg.PageToken
	}

	portfolios, nextPageToken, err := h.store.ListPortfolios(ctx, opts)
	if err != nil {
		return nil, toConnectError(err)
	}

	out := &apiv1.ListPortfoliosResponse{NextPageToken: nextPageToken}
	for _, p := range portfolios {
		out.Portfolios = append(out.Portfolios, toProto(p))
	}
	if opts.UserID == user.ID || opts.SharedWith == user.ID {
		// The marks are the caller's, so not on a list made for somebody else.
		stored, err := h.readMarks(ctx)
		if err != nil {
			return nil, err
		}
		for i, p := range portfolios {
			out.Portfolios[i].Marks = marksToProto(markOf(stored, p))
		}
		if opts.SharedWith != "" && len(stored) > 0 {
			own, open, err := h.ownAndOpen(ctx, user.ID)
			if err != nil {
				return nil, err
			}
			out.LostFromTotal, out.LostFromRunway = lostMarks(stored, inTotal, own, open), lostMarks(stored, inRunway, own, open)
		}
	}
	return connect.NewResponse(out), nil
}

// --- Portfolio business logic (stubs) ---

// CalculatePortfolioValue values one portfolio the caller may read or, with none
// named, everything the caller counts in their total.
func (h *Handler) CalculatePortfolioValue(ctx context.Context, req *connect.Request[apiv1.CalculatePortfolioValueRequest]) (*connect.Response[apiv1.PortfolioValueResponse], error) {
	if h.mdClient == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("market data client not configured"))
	}
	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}
	var (
		over counted
		err  error
	)
	if req.Msg.PortfolioId != "" {
		over, err = h.countedOne(ctx, req.Msg.PortfolioId)
	} else {
		over, err = h.countedFor(ctx, user.ID, inTotal, false)
	}
	if err != nil {
		return nil, err
	}

	// The policy carries both rules this valuation runs under: how old a quote
	// may be, and what currency the total is expressed in when the caller names
	// none. One read, because they are one statement about how this instance
	// reports money.
	valuation := pricefresh.PolicyFrom(ctx, h.setClient, h.log)

	quoteAssetID := req.Msg.QuoteAssetId
	if quoteAssetID == "" {
		quoteAssetID = valuation.QuoteAsset()
	}
	// Resolved once, before any holding is priced: the policy names the currency
	// by ticker while price rows carry a UUID. See quoting.ResolveQuote.
	in, err := quoting.ResolveCurrencies(ctx, h.mdClient, quoteAssetID)
	if err != nil {
		return nil, err
	}

	valued, err := h.valueCounted(ctx, over, in, valuation, func(*entity.Holding, decimal.Decimal, bool) {})
	if err != nil {
		return nil, err
	}

	// Convert to result decimals (e.g., 2 for USD cents) as a raw integer decimal string.
	const resultDecimals = 2
	scale := decimal.New(1, int32(resultDecimals))

	out := &apiv1.PortfolioValueResponse{
		PortfolioId:         req.Msg.PortfolioId,
		QuoteAssetId:        in.Quote,
		TotalValueAmount:    valued.total.Mul(scale).Round(0).String(),
		Decimals:            resultDecimals,
		CalculationTime:     timestamppb.New(time.Now()),
		ExcludedCount:       valued.excludedCount,
		ExcludedValueAmount: valued.excluded.Mul(scale).Round(0).String(),
		Coverage:            valued.coverage,
	}
	if !over.one {
		out.LostPortfolioIds, out.Portfolios = over.lost, over.toProto()
	}
	return connect.NewResponse(out), nil
}

// holdingsValue is what a set of holdings is worth together: the total, what
// quarantine or a person keeps out of it, and how well the total is covered.
type holdingsValue struct {
	total         decimal.Decimal
	excluded      decimal.Decimal
	excludedCount uint32
	coverage      *apiv1.ValuationCoverage
}

// add joins the value of holdings of another owner.
func (v *holdingsValue) add(o holdingsValue) {
	v.total, v.excluded = v.total.Add(o.total), v.excluded.Add(o.excluded)
	v.excludedCount += o.excludedCount
	to, from := v.coverage, o.coverage
	to.PricedCount += from.PricedCount
	to.UnpricedCount += from.UnpricedCount
	to.StaleCount += from.StaleCount
	to.Unpriced = append(to.Unpriced, from.Unpriced...)
	to.UnpricedTruncated = to.UnpricedTruncated || from.UnpricedTruncated
	if len(to.Unpriced) > maxUnpricedDisclosed {
		to.Unpriced, to.UnpricedTruncated = to.Unpriced[:maxUnpricedDisclosed], true
	}
	to.AmountsAsOf, to.PricesAsOf = olderStamp(to.AmountsAsOf, from.AmountsAsOf), olderStamp(to.PricesAsOf, from.PricesAsOf)
}

// olderStamp keeps the earlier of two timestamps, nil being none.
func olderStamp(a, b *timestamppb.Timestamp) *timestamppb.Timestamp {
	if a == nil || b != nil && b.AsTime().Before(a.AsTime()) {
		return b
	}
	return a
}

// valueCounted values the holdings in the portfolios of a figure, those of each
// owner by that owner's positions, as the total of each portfolio is. each is
// valueHoldings'.
func (h *Handler) valueCounted(ctx context.Context, over counted, in quoting.Currencies, valuation pricefresh.Policy, each func(hld *entity.Holding, value decimal.Decimal, priced bool)) (holdingsValue, error) {
	out := holdingsValue{coverage: &apiv1.ValuationCoverage{}}
	for _, part := range over.parts {
		// Excluded ones included: they are kept out of the total and disclosed
		// beside it, as a silently shrunk total looks like a real outflow.
		holdings, err := h.allHoldings(ctx, ListHoldingsOpts{In: &part.set})
		if err != nil {
			return holdingsValue{}, toConnectError(err)
		}
		of, err := h.valueHoldings(ctx, holdings, part.ownerID, in, valuation, each)
		if err != nil {
			return holdingsValue{}, err
		}
		out.add(of)
	}
	return out, nil
}

// valueHoldings values a set of ownerID's holdings in the quote asset. It is the
// one place that decides which of them a total counts, so a portfolio's total
// and a split of the same money cannot answer differently.
//
// each sees every holding that is not excluded: its value when it entered the
// total, and priced=false when it has no usable price.
func (h *Handler) valueHoldings(ctx context.Context, holdings []*entity.Holding, ownerID string, in quoting.Currencies, valuation pricefresh.Policy, each func(hld *entity.Holding, value decimal.Decimal, priced bool)) (holdingsValue, error) {
	total := decimal.Zero
	excludedTotal := decimal.Zero
	var excludedCount uint32
	coverage := &apiv1.ValuationCoverage{}
	var unpriced []unpricedHolding
	// The oldest amount in the total is what the total can honestly claim to be
	// as of: one week-old position dates the whole number, however fresh the
	// prices under it are.
	//
	// Synced rows only. A manual amount cannot be refreshed by anything, so
	// including it pins this date forever and the field stops reporting the
	// sweep it exists to watch. What a stale hand-entered position needs is
	// disclosure per row — `Holding.updated_at` beside `Holding.source` — not a
	// portfolio-wide date that can never move.
	var oldestAmount time.Time
	// The same statement about the other axis. A quote can outlive its market —
	// a delisted security keeps its last print forever — and until it is dated,
	// nothing tells that apart from a price observed a minute ago.
	//
	// Fresh quotes only, and for the reason the amounts line above gives: an age
	// is a symptom only where something was responsible for updating. A quote
	// past the freshness policy is one nothing is refreshing any more — the
	// sweep asks and the source no longer answers for that asset — so letting it
	// date the total freezes the field on the one position that stopped being
	// covered, and stops it reporting the sweep it exists to watch. Those rows
	// are not dropped or hidden: they stay in the total and are counted in
	// StaleCount below, which is where "how much of this is doubtful" belongs.
	// Dating and disclosure answer different questions and must not share a
	// number.
	var oldestQuote time.Time
	valuedAt := time.Now()

	// Every price the holdings need, collected up front in a constant number of
	// calls rather than a hop per holding (see unitPrice). Excluded holdings
	// included: their value is still reported, apart from the total.
	assetIDs := make([]string, 0, len(holdings))
	for _, hld := range holdings {
		assetIDs = append(assetIDs, hld.AssetID)
	}
	quarantined, err := h.assetQuarantine(ctx, holdings)
	if err != nil {
		return holdingsValue{}, connect.NewError(connect.CodeInternal, fmt.Errorf("get asset verdicts: %w", err))
	}
	prices, err := quoting.Prefetch(ctx, h.mdClient, assetIDs, in.Quote, in.Dollar)
	if err != nil {
		return holdingsValue{}, connect.NewError(connect.CodeInternal, fmt.Errorf("get prices: %w", err))
	}
	positions, err := h.positionsOf(ctx, ownerID)
	if err != nil {
		return holdingsValue{}, err
	}

	for _, hld := range holdings {
		priced, err := h.unitPrice(ctx, prices, hld.AssetID, in, positions.with(hld))
		if err != nil {
			return holdingsValue{}, connect.NewError(connect.CodeInternal, fmt.Errorf("get price for %s: %w", hld.AssetID, err))
		}
		if excludedByCurrentVerdict(hld, quarantined) {
			// Count every quarantined holding; add its value only when priced.
			// Quarantine is its own axis: an excluded holding is out of the total
			// by decision, not for lack of a quote, so it stays out of coverage.
			excludedCount++
			if priced.outcome == quoting.Priced {
				excludedTotal = excludedTotal.Add(hld.Amount.Shift(-entity.DecI32(hld.Decimals)).Mul(priced.unit))
			}
			continue
		}
		if priced.outcome != quoting.Priced {
			// No usable price: report the holding instead of letting it contribute
			// zero. Zero is an assertion about the market; this is missing data —
			// either no quote at all, or a quote with no market behind it.
			coverage.UnpricedCount++
			unpriced = append(unpriced, unpricedHolding{holding: hld, reason: priced.outcome.Reason()})
			each(hld, decimal.Zero, false)
			continue
		}
		coverage.PricedCount++
		if hld.DatesAmounts() {
			oldestAmount = olderOf(oldestAmount, hld.UpdatedAt)
		}
		// A stale quote still counts toward the total: see ValuationCoverage on
		// why naming it beats removing it. Counted per holding, not per asset —
		// two positions in the same delisted security are two positions whose
		// value is in question. It does not date the total; see oldestQuote.
		if valuation.StaleAt(priced.quotedAt, valuedAt) {
			coverage.StaleCount++
		} else {
			oldestQuote = olderOf(oldestQuote, priced.quotedAt)
		}

		// value = (amount / 10^holding.Decimals) * unitPrice
		holdingValue := hld.Amount.Shift(-entity.DecI32(hld.Decimals)).Mul(priced.unit)
		total = total.Add(holdingValue)
		each(hld, holdingValue, true)
	}
	if !oldestAmount.IsZero() {
		coverage.AmountsAsOf = timestamppb.New(oldestAmount)
	}
	if !oldestQuote.IsZero() {
		coverage.PricesAsOf = timestamppb.New(oldestQuote)
	}

	coverage.Unpriced, coverage.UnpricedTruncated = h.describeUnpriced(ctx, unpriced)

	return holdingsValue{total: total, excluded: excludedTotal, excludedCount: excludedCount, coverage: coverage}, nil
}

// holdingsPageSize is how many holdings one store round trip asks for. It is a
// batch size, not a limit: allHoldings keeps asking until the store runs out.
const holdingsPageSize = 1000

// allHoldings reads every holding matching opts, following the store's cursor
// instead of hoping one page covers the portfolio.
//
// The single-page read this replaces was the failure section 8.3 exists to
// forbid. `ListHoldings` honours PageSize as given — there is no clamp — so a
// portfolio larger than one page had its tail silently absent: not excluded,
// not unpriced, just never read. A total computed that way looks like an
// outflow, and `ValuationCoverage` cannot disclose the gap either, because
// nothing knew the rows existed. Prod carried 312 rows on one portfolio against
// a ceiling of 1000, and the quarantined half grows on its own as synced spam
// arrives, so the margin was being consumed by nobody's decision.
//
// PageSize in opts is ignored; the caller asks for a set, not for a page.
func (h *Handler) allHoldings(ctx context.Context, opts ListHoldingsOpts) ([]*entity.Holding, error) {
	var all []*entity.Holding
	opts.PageSize = holdingsPageSize
	opts.PageToken = ""
	for {
		page, next, err := h.store.ListHoldings(ctx, opts)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		// A store that keeps returning the same cursor would spin here. Guard on
		// the page being empty as well as the token being blank: either one means
		// there is nothing further to read.
		if next == "" || len(page) == 0 {
			return all, nil
		}
		opts.PageToken = next
	}
}

// ownerPositions is how much of each asset one owner would have to sell, the
// quantity the market-depth gate weighs a market against (see quoting.AnyThin).
//
// A position is weighed with everything the owner has in portfolios that count
// anywhere for them, by their own marks, and with the rest of its own portfolio.
// So a paper portfolio takes no value from real money, and a portfolio its owner
// counts nowhere is still weighed when its value is asked for. What it is asked
// for with, and by whom, changes nothing.
//
// shortcut: two portfolios that count nowhere are not weighed together, so a sum
// over both may hold more of an asset than its market takes; to weigh them so, a
// position would have one price alone and another beside the second portfolio.
type ownerPositions struct {
	counted quoting.Positions
	// apart is by portfolio that counts nowhere.
	apart map[string]quoting.Positions
}

func (p ownerPositions) with(hld *entity.Holding) decimal.Decimal {
	return p.counted[hld.AssetID].Add(p.apart[hld.CountedIn()][hld.AssetID])
}

// positionsOf reads them for userID. A row is among them when a total would have
// it: a person's exclusion stays out, an exclusion the current verdict may lift is
// back in (releasableByVerdict), or a released position would be gated against a
// quantity of zero.
func (h *Handler) positionsOf(ctx context.Context, userID string) (ownerPositions, error) {
	uncounted, err := h.store.UncountedPortfolios(ctx, userID)
	if err != nil {
		return ownerPositions{}, toConnectError(err)
	}
	holdings, err := h.allHoldings(ctx, ListHoldingsOpts{UserID: userID})
	if err != nil {
		return ownerPositions{}, toConnectError(err)
	}
	var counted []*entity.Holding
	apart := map[string][]*entity.Holding{}
	for _, hld := range holdings {
		in := hld.CountedIn()
		switch {
		case hld.Excluded() && !releasableByVerdict(hld):
		case slices.Contains(uncounted, in):
			apart[in] = append(apart[in], hld)
		default:
			counted = append(counted, hld)
		}
	}
	out := ownerPositions{counted: quoting.SumPositions(counted), apart: map[string]quoting.Positions{}}
	for id, held := range apart {
		out.apart[id] = quoting.SumPositions(held)
	}
	return out, nil
}

// maxUnpricedDisclosed caps the per-holding detail in a coverage block: the
// count is always exact, the list is a sample bounded by read size.
const maxUnpricedDisclosed = 50

// olderOf keeps the earlier of two timestamps, treating a zero value as "no
// observation yet" rather than as the year 1.
func olderOf(current, candidate time.Time) time.Time {
	if candidate.IsZero() {
		return current
	}
	if current.IsZero() || candidate.Before(current) {
		return candidate
	}
	return current
}

// unpricedHolding pairs a position left out of the total with the reason it was.
type unpricedHolding struct {
	holding *entity.Holding
	reason  apiv1.UnpricedReason
}

// describeUnpriced labels unpriced holdings for disclosure, up to the cap, and
// reports whether the list was truncated.
//
// A failed asset lookup degrades to an empty symbol rather than failing the
// valuation: the asset_id still identifies the position, and losing the whole
// total over a display label would be a worse trade than a missing name.
func (h *Handler) describeUnpriced(ctx context.Context, holdings []unpricedHolding) ([]*apiv1.UnpricedHolding, bool) {
	if len(holdings) == 0 {
		return nil, false
	}
	listed := holdings
	truncated := false
	if len(listed) > maxUnpricedDisclosed {
		listed = listed[:maxUnpricedDisclosed]
		truncated = true
	}

	return h.labelUnpriced(ctx, listed), truncated
}

// labelUnpriced turns classified holdings into their wire form: symbol resolved,
// and NO_QUOTE sharpened where the pricing status says more (quoting.SharpenNoQuote).
//
// Shared by the coverage sample and by ListUnpricedHoldings so the two describe
// the same holding the same way. They differ in how many rows they carry, which
// is a paging question, not a labelling one.
//
// A failed asset lookup degrades to an empty symbol rather than failing the
// call: the asset_id still identifies the position, and losing a whole valuation
// over a display label would be a worse trade than a missing name.
func (h *Handler) labelUnpriced(ctx context.Context, listed []unpricedHolding) []*apiv1.UnpricedHolding {
	out := h.classifyUnpriced(ctx, listed)
	h.resolveSymbols(ctx, out)
	return out
}

// classifyUnpriced is labelUnpriced without the symbols: it settles each row's
// final reason, which is all a reason filter needs, so rows the filter drops
// cost no asset lookup.
func (h *Handler) classifyUnpriced(ctx context.Context, listed []unpricedHolding) []*apiv1.UnpricedHolding {
	if len(listed) == 0 {
		return nil
	}
	out := make([]*apiv1.UnpricedHolding, 0, len(listed))
	for _, u := range listed {
		out = append(out, &apiv1.UnpricedHolding{
			HoldingId: u.holding.ID, AssetId: u.holding.AssetID, Reason: u.reason, PortfolioId: u.holding.CountedIn(),
		})
	}
	quoting.SharpenNoQuote(out, h.pricingStatuses(ctx, out))
	return out
}

// resolveSymbols fills in display symbols from one ListAssets(ids) per batch of
// distinct assets, not one GetAsset per row: in a split deployment each call is
// a hop, and the coverage sample alone carries up to maxUnpricedDisclosed rows.
//
// Best-effort, as labelUnpriced documents: a failed read keeps the symbols
// read before it, and an asset the catalogue does not return has none.
func (h *Handler) resolveSymbols(ctx context.Context, out []*apiv1.UnpricedHolding) {
	ids := make([]string, 0, len(out))
	seen := make(map[string]struct{}, len(out))
	for _, item := range out {
		if _, ok := seen[item.GetAssetId()]; ok {
			continue
		}
		seen[item.GetAssetId()] = struct{}{}
		ids = append(ids, item.GetAssetId())
	}

	symbols := make(map[string]string, len(ids))
	err := assetread.Each(ctx, h.mdClient, ids, func(a *apiv1.Asset) {
		symbols[a.GetId()] = a.GetSymbol()
	})
	if err != nil {
		h.log.WarnContext(ctx, "unpriced holdings: asset lookup failed, reporting without symbols",
			"asset_count", len(ids), "resolved", len(symbols), "error", err)
	}
	for _, item := range out {
		item.Symbol = symbols[item.GetAssetId()]
	}
}

// pricingStatuses reads, in one batched call, what the attempt log and the
// catalogue say about the disclosed assets still reported as NO_QUOTE.
//
// One call for the whole disclosure: the set is already capped, and the
// question is per asset while the list is per holding, so two positions in the
// same instrument cost nothing extra.
//
// Best-effort by design. Losing this detail leaves the reason at NO_QUOTE,
// which is exactly what the caller would have reported without it — a weaker
// statement, never a wrong one, and not worth failing a valuation over.
func (h *Handler) pricingStatuses(ctx context.Context, unpriced []*apiv1.UnpricedHolding) []*apiv1.AssetPricingStatus {
	ids := quoting.NoQuoteAssetIDs(unpriced)
	if len(ids) == 0 {
		return nil
	}
	resp, err := h.mdClient.GetPricingStatus(ctx, connect.NewRequest(&apiv1.GetPricingStatusRequest{AssetIds: ids}))
	if err != nil {
		h.log.WarnContext(ctx, "pricing status unavailable, reporting unpriced holdings without it",
			"asset_count", len(ids), "error", err)
		return nil
	}
	return resp.Msg.GetStatuses()
}

// pricing is one asset's resolved price: the number, whether it may be used, and
// when it was observed. The observation time travels with the price because the
// caller has to date the total by the oldest quote in it, and by then the price
// row it came from is gone.
type pricing struct {
	unit     decimal.Decimal
	outcome  quoting.Outcome
	quotedAt time.Time // zero when unpriced, or when the quote carried no time
}

// unitPrice returns the per-token price of assetID expressed in the quote asset as a
// real-unit decimal (i.e. already divided by the price's decimals).
//
// A position is priced in whatever pair it actually trades in (USDT, RUB, BTC, …); the
// quote currency is not assumed. Among the ways to express it, the FRESHEST wins,
// and every candidate that reports a volume has to clear the market-depth gate.
// Both rules, and why each is the way it is, live in internal/quoting — the
// heatmap resolves its prices through the same code, so the total and the map
// cannot answer under different rules.
//
// prices is what quoting.Prefetch collected for the whole set, not the market
// data client: asked per holding, the rule costs two to four hops each in a
// split deployment, and a valuation over hundreds of holdings must not cost
// hundreds of them.
//
// A non-nil error signals an unexpected failure, not an unpriced holding.
//
// quantity is the owner's whole position in the asset (see ownerPositions),
// which the market-depth gate weighs against the market.
func (h *Handler) unitPrice(ctx context.Context, prices quoting.PriceReader, assetID string, in quoting.Currencies, quantity decimal.Decimal) (pricing, error) {
	candidates, missing, err := quoting.Candidates(ctx, prices, h.log, assetID, in.Quote, in.Dollar)
	if err != nil {
		return pricing{outcome: quoting.NoQuote}, err
	}
	if len(candidates) == 0 {
		return pricing{outcome: missing}, nil
	}

	if _, thin := quoting.AnyThin(candidates, quantity); thin {
		return pricing{outcome: quoting.ThinMarket}, nil
	}

	best := quoting.Freshest(candidates)
	// Dated by the asset's own quote, not by the cross rate. The rate is a
	// currency pair on the same footing as the market-depth gate above: judging
	// it here would let one stale FX row date every position converted through
	// it, which says nothing about whether THIS asset still trades.
	return pricing{unit: best.Unit, outcome: quoting.Priced, quotedAt: pricefresh.QuotedAt(best.Row)}, nil
}

// maxDivisorScale bounds the power of ten a holding is divided by. Real scales
// sum to a few dozen; decimal.Div materialises 10^n, so an unbounded exponent
// is a stall, not just a wrong number, and clamping to MaxInt32 would not help.
const maxDivisorScale = 1000

// divisorScale adds two decimals in int64 so the sum cannot wrap, and reports
// false when the result is not a scale worth valuing at. Unlike entity.DecI32
// (a clamp, fine for Shift, which only moves an exponent) a clamp is not enough
// here: Div materialises the power of ten.
func divisorScale(a, b uint32) (int32, bool) {
	sum := int64(a) + int64(b)
	if sum > maxDivisorScale {
		return 0, false
	}
	return int32(sum), true // #nosec G115 -- bounded by maxDivisorScale
}

// GetPortfolioPerformance: what it computes and what it ignores is documented
// on GetPortfolioPerformanceRequest in the proto.
func (h *Handler) GetPortfolioPerformance(ctx context.Context, req *connect.Request[apiv1.GetPortfolioPerformanceRequest]) (*connect.Response[apiv1.PortfolioPerformanceResponse], error) {
	if h.mdClient == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("market data client not configured"))
	}
	if req.Msg.PortfolioId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("portfolio_id is required"))
	}

	if _, _, err := h.readablePortfolio(ctx, req.Msg.PortfolioId); err != nil {
		return nil, err
	}

	from := time.Now().AddDate(0, 0, -30) // default: 30 days
	if req.Msg.From != nil {
		from = req.Msg.From.AsTime()
	}

	quoteAssetID := pricefresh.PolicyFrom(ctx, h.setClient, h.log).QuoteAsset()
	if req.Msg.BenchmarkAssetId != "" {
		quoteAssetID = req.Msg.BenchmarkAssetId
	}
	quoteAssetID, err := quoting.ResolveQuote(ctx, h.mdClient, quoteAssetID)
	if err != nil {
		return nil, err
	}

	holdings, err := h.allHoldings(ctx, ListHoldingsOpts{PortfolioID: req.Msg.PortfolioId})
	if err != nil {
		return nil, toConnectError(err)
	}

	var currentValue, fromValue decimal.Decimal

	for _, hld := range holdings {
		// Current price
		latestResp, err := h.mdClient.GetLatestPrice(ctx, connect.NewRequest(&apiv1.GetLatestPriceRequest{
			AssetId: hld.AssetID, BaseAssetId: quoteAssetID,
		}))
		if err != nil {
			if connect.CodeOf(err) == connect.CodeNotFound {
				continue
			}
			return nil, err
		}
		latestPrice := latestResp.Msg

		latestLast, err := decimal.NewFromString(latestPrice.Last)
		if err != nil {
			h.log.Warn("skip price with unparseable last", "asset_id", hld.AssetID, "last", latestPrice.Last, "error", err)
			continue
		}

		scaleCurrent, ok := divisorScale(hld.Decimals, latestPrice.Decimals)
		if !ok {
			h.log.Warn("skip holding with out-of-range decimals", "asset_id", hld.AssetID, "holding_decimals", hld.Decimals, "price_decimals", latestPrice.Decimals)
			continue
		}
		divisorCurrent := decimal.New(1, scaleCurrent)
		holdingCurrent := hld.Amount.
			Mul(latestLast).
			Div(divisorCurrent)
		currentValue = currentValue.Add(holdingCurrent)

		// Historical price (first available at or after `from`)
		pageSize := int32(1)
		histResp, err := h.mdClient.ListPriceHistory(ctx, connect.NewRequest(&apiv1.ListPriceHistoryRequest{
			AssetId: hld.AssetID, BaseAssetId: quoteAssetID,
			From:     timestamppb.New(from),
			PageSize: &pageSize,
		}))
		if err != nil {
			return nil, err
		}
		if len(histResp.Msg.Prices) == 0 {
			// No historical data — use current price as baseline (0% return for this asset)
			fromValue = fromValue.Add(holdingCurrent)
			continue
		}
		fromPrice := histResp.Msg.Prices[0]

		fromLast, err := decimal.NewFromString(fromPrice.Last)
		if err != nil {
			h.log.Warn("skip historical price with unparseable last", "asset_id", hld.AssetID, "last", fromPrice.Last, "error", err)
			fromValue = fromValue.Add(holdingCurrent)
			continue
		}

		scaleFrom, ok := divisorScale(hld.Decimals, fromPrice.Decimals)
		if !ok {
			h.log.Warn("historical price decimals out of range; baseline set to current value", "asset_id", hld.AssetID, "holding_decimals", hld.Decimals, "price_decimals", fromPrice.Decimals)
			fromValue = fromValue.Add(holdingCurrent)
			continue
		}
		divisorFrom := decimal.New(1, scaleFrom)
		holdingFrom := hld.Amount.
			Mul(fromLast).
			Div(divisorFrom)
		fromValue = fromValue.Add(holdingFrom)
	}

	var returnPct float64
	if !fromValue.IsZero() {
		returnPct, _ = currentValue.Sub(fromValue).Div(fromValue).Mul(decimal.NewFromInt(100)).Float64()
	}

	return connect.NewResponse(&apiv1.PortfolioPerformanceResponse{
		PortfolioId:      req.Msg.PortfolioId,
		ReturnPercentage: returnPct,
		// Volatility and SharpeRatio require daily price series — not yet implemented
	}), nil
}

// --- Holding CRUD ---

func (h *Handler) CreateHolding(ctx context.Context, req *connect.Request[apiv1.CreateHoldingRequest]) (*connect.Response[apiv1.Holding], error) {
	if req.Msg.Holding == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("holding is required"))
	}

	holding, err := holdingFromProto(req.Msg.Holding)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if holding.Amount.IsNegative() {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("amount must not be negative"))
	}
	// Provenance is server-stamped: everything created through this RPC is manual.
	if err := holding.StampSource(entity.SourceManual); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	// An exclusion made here is a person's, stamped as UpdateHolding does.
	if holding.Excluded() {
		holding.SetExcluded(true, entity.ExcludedByUser)
	}
	// The target account must belong to the caller, and the portfolio, when
	// set, to the account's owner: see accountOwnersPortfolio.
	account, err := h.ownedAccount(ctx, holding.AccountID)
	if err != nil {
		return nil, err
	}
	if holding.PortfolioID != "" {
		if err := h.accountOwnersPortfolio(ctx, holding.PortfolioID, account.UserID); err != nil {
			return nil, err
		}
	}
	created, err := h.store.CreateHolding(ctx, holding)
	if err != nil {
		return nil, toConnectError(err)
	}

	return connect.NewResponse(holdingToProto(created)), nil
}

func (h *Handler) GetHolding(ctx context.Context, req *connect.Request[apiv1.GetHoldingRequest]) (*connect.Response[apiv1.Holding], error) {
	if req.Msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("holding ID is required"))
	}

	holding, _, err := h.ownedHolding(ctx, req.Msg.Id)
	if err != nil {
		return nil, err
	}

	excluded, err := h.currentExclusion(ctx, []*entity.Holding{holding})
	if err != nil {
		return nil, err
	}
	p := holdingToProto(holding)
	p.Excluded = excluded(holding)
	return connect.NewResponse(p), nil
}

func (h *Handler) UpdateHolding(ctx context.Context, req *connect.Request[apiv1.UpdateHoldingRequest]) (*connect.Response[apiv1.Holding], error) {
	if req.Msg.Holding == nil || req.Msg.Holding.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("holding with ID is required"))
	}

	existing, account, err := h.ownedHolding(ctx, req.Msg.Holding.Id)
	if err != nil {
		return nil, err
	}

	fields, err := resolveMask(req.Msg.UpdateMask, holdingUpdatable)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	holding, err := holdingFromProto(req.Msg.Holding)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	// Only a written amount is judged, so a row that already holds a negative
	// one can still be excluded or moved.
	if slices.Contains(fields, "amount") && holding.Amount.IsNegative() {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("amount must not be negative"))
	}
	// The destination portfolio must belong to the caller and to the account's
	// owner, exactly as on create: visibility of a holding is scoped by its
	// portfolio's owner, so an unchecked reassignment would push a row of the
	// caller's choosing — arbitrary asset, arbitrary amount — into a stranger's
	// portfolio. Clearing the field, or naming the portfolio the row already
	// sits in, needs no check.
	if slices.Contains(fields, "portfolio_id") && holding.PortfolioID != "" && holding.PortfolioID != existing.PortfolioID {
		if err := h.accountOwnersPortfolio(ctx, holding.PortfolioID, account.UserID); err != nil {
			return nil, err
		}
	}
	// A person's exclusion is not lifted by the next sync. The author is
	// server-stamped rather than sent, the way holdings.source is — a client
	// cannot claim to be the quarantine. A re-inclusion carries no author
	// (see entity.Holding.SetExcluded), so the column is written either way.
	if slices.Contains(fields, "excluded") {
		holding.SetExcluded(holding.Excluded(), entity.ExcludedByUser)
		fields = append(fields, "excluded_source")
	}
	updated, err := h.store.UpdateHolding(ctx, holding, fields)
	if err != nil {
		return nil, toConnectError(err)
	}

	return connect.NewResponse(holdingToProto(updated)), nil
}

func (h *Handler) DeleteHolding(ctx context.Context, req *connect.Request[apiv1.DeleteHoldingRequest]) (*connect.Response[emptypb.Empty], error) {
	if req.Msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("holding ID is required"))
	}

	if _, _, err := h.ownedHolding(ctx, req.Msg.Id); err != nil {
		return nil, err
	}

	if err := h.store.DeleteHolding(ctx, req.Msg.Id); err != nil {
		return nil, toConnectError(err)
	}

	return connect.NewResponse(&emptypb.Empty{}), nil
}

// ListHoldings returns one page of holdings. Excluded on the wire is the answer
// a total gives now, not the stored flag, which waits for the account's next
// sync: a client that drops excluded rows then drops exactly what the total did.
func (h *Handler) ListHoldings(ctx context.Context, req *connect.Request[apiv1.ListHoldingsRequest]) (*connect.Response[apiv1.ListHoldingsResponse], error) {
	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}

	if req.Msg.OmitUncounted && (req.Msg.InMyTotal || req.Msg.PortfolioId != nil) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("omit_uncounted excludes in_my_total and portfolio_id"))
	}
	opts := ListHoldingsOpts{UserID: user.ID, OmitUncounted: req.Msg.OmitUncounted}
	guest := false
	foreign := map[string]bool{}
	if req.Msg.InMyTotal {
		if req.Msg.PortfolioId != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("in_my_total and portfolio_id exclude each other"))
		}
		total, err := h.countedFor(ctx, user.ID, inTotal, false)
		if err != nil {
			return nil, err
		}
		set := total.all()
		opts.UserID, opts.In = "", &set
		for _, part := range total.parts {
			for id := range part.portfolios {
				foreign[id] = part.foreign
			}
		}
	}
	if req.Msg.PortfolioId != nil {
		// A named portfolio is scoped by its own check, which lets an admin and a
		// person with access read one they do not own, as GetPortfolio does.
		var err error
		if _, guest, err = h.readablePortfolio(ctx, *req.Msg.PortfolioId); err != nil {
			return nil, err
		}
		opts.UserID = ""
		opts.PortfolioID = *req.Msg.PortfolioId
	}
	if req.Msg.AccountId != nil {
		opts.AccountID = *req.Msg.AccountId
	}
	if req.Msg.AssetId != nil {
		opts.AssetID = *req.Msg.AssetId
	}
	if req.Msg.CanonicalAssetId != nil {
		if *req.Msg.CanonicalAssetId == "" {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("canonical_asset_id must not be empty"))
		}
		opts.CanonicalAssetID = *req.Msg.CanonicalAssetId
	}
	if req.Msg.PageSize != nil {
		opts.PageSize = int(*req.Msg.PageSize)
	}
	if req.Msg.PageToken != nil {
		opts.PageToken = *req.Msg.PageToken
	}
	opts.OmitExcludedFromTotals = req.Msg.OmitExcludedFromTotals

	holdings, nextPageToken, err := h.store.ListHoldings(ctx, opts)
	if err != nil {
		return nil, toConnectError(err)
	}

	excluded, err := h.currentExclusion(ctx, holdings)
	if err != nil {
		return nil, err
	}
	protoHoldings := make([]*apiv1.Holding, 0, len(holdings))
	for _, hld := range holdings {
		p := holdingToProto(hld)
		p.Excluded = excluded(hld)
		if in := hld.CountedIn(); guest || foreign[in] {
			p = holdingForGuest(p, hld.AccountPortfolioID == in)
			p.PortfolioId = &in
		}
		protoHoldings = append(protoHoldings, p)
	}

	return connect.NewResponse(&apiv1.ListHoldingsResponse{
		Holdings:      protoHoldings,
		NextPageToken: nextPageToken,
	}), nil
}

// defaultUnpricedPageSize is what one page of the worklist holds when the caller
// does not say. Larger than the coverage sample on purpose: this endpoint exists
// to be walked, and a small page turns a 71-row tail into many round trips.
const defaultUnpricedPageSize = 100

// maxUnpricedPageSize bounds what a caller can ask for in one response. The cap
// this RPC exists to relieve was a cap with no relief valve; this one has the
// page token.
const maxUnpricedPageSize = 500

// ListUnpricedHoldings walks the positions a valuation leaves out of its total.
//
// Why this is a query and not a bigger array in the coverage block: that block
// rides along on every valuation, called by the FE, the MCP server and the
// sweep, so an unbounded per-holding list there is a response-size problem.
// Capping it was right. Capping it with no way to ask for the rest was not —
// the list is a worklist, every row is an asset to bind, a market to add or a
// verdict to reach, and a tail nobody can request is a tail nobody works.
//
// Unpricedness is not stored anywhere: it is what the pricing path concludes
// about a holding, so it is recomputed here exactly as the valuation computes
// it. That costs a full walk per page and buys the guarantee that this list
// cannot disagree with the total it explains.
//
// Paging therefore filters after reading: the store cannot select "unpriced",
// so each store page is classified and only the survivors fill the response
// page. The token is a holding id — the same cursor the store already orders
// by — which keeps it stable while the answer underneath changes. A holding
// that gets priced between two calls simply stops appearing. A page is full
// unless the store ran out; only an empty next_page_token ends the walk.
func (h *Handler) ListUnpricedHoldings(ctx context.Context, req *connect.Request[apiv1.ListUnpricedHoldingsRequest]) (*connect.Response[apiv1.ListUnpricedHoldingsResponse], error) {
	if h.mdClient == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("market data client not configured"))
	}
	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}

	var over counted
	var err error
	scope := apiv1.UnpricedScope_UNPRICED_SCOPE_MY_TOTAL
	switch portfolioID := req.Msg.GetPortfolioId(); {
	case portfolioID != "" && req.Msg.InMyRunway:
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("in_my_runway and portfolio_id exclude each other"))
	case portfolioID != "":
		// Checked here so that a foreign id is a NotFound rather than an empty page,
		// which would read as "that portfolio has no gaps".
		scope = apiv1.UnpricedScope_UNPRICED_SCOPE_PORTFOLIO
		over, err = h.countedOne(ctx, portfolioID)
	case req.Msg.InMyRunway:
		scope = apiv1.UnpricedScope_UNPRICED_SCOPE_MY_RUNWAY
		over, err = h.countedFor(ctx, user.ID, inRunway, false)
	default:
		over, err = h.countedFor(ctx, user.ID, inTotal, false)
	}
	if err != nil {
		return nil, err
	}
	set := over.all()
	opts := ListHoldingsOpts{In: &set, PageSize: holdingsPageSize}
	if req.Msg.PageToken != nil {
		opts.PageToken = *req.Msg.PageToken
	}

	want := defaultUnpricedPageSize
	if req.Msg.PageSize != nil && *req.Msg.PageSize > 0 {
		want = int(*req.Msg.PageSize)
		if want > maxUnpricedPageSize {
			want = maxUnpricedPageSize
		}
	}

	quoteAssetID := pricefresh.PolicyFrom(ctx, h.setClient, h.log).QuoteAsset()
	if req.Msg.QuoteAssetId != nil && *req.Msg.QuoteAssetId != "" {
		quoteAssetID = *req.Msg.QuoteAssetId
	}
	in, err := quoting.ResolveCurrencies(ctx, h.mdClient, quoteAssetID)
	if err != nil {
		return nil, err
	}

	var reason apiv1.UnpricedReason
	if req.Msg.Reason != nil {
		reason = *req.Msg.Reason
	}
	// Read once for the whole walk: the gate judges whole positions, not the part
	// that falls on one store page. By owner, as in GetLiquidity: a position is
	// judged by what its owner holds, whoever asks.
	positions := make([]ownerPositions, len(over.parts))
	for i, part := range over.parts {
		if positions[i], err = h.positionsOf(ctx, part.ownerID); err != nil {
			return nil, err
		}
	}

	// Labelled and filtered per store page, inside the loop: page_size counts
	// rows of the requested reason, so the scan runs until it has that many or
	// the store is exhausted. Stopping on unfiltered rows first handed back
	// short or empty pages that still carried a token.
	//
	// Cost per request: each holding the walk reaches is priced at most once,
	// so a rare reason costs one pass over the caller's holdings, the same walk
	// a valuation makes, plus one batched status read per store page. Symbols
	// cost one batched asset read for the rows the response carries.
	var (
		out  []*apiv1.UnpricedHolding
		next string
	)
	for len(out) < want {
		page, nextToken, err := h.store.ListHoldings(ctx, opts)
		if err != nil {
			return nil, toConnectError(err)
		}
		quarantined, err := h.assetQuarantine(ctx, page)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("get asset verdicts: %w", err))
		}
		// One set read per store page, as the valuation does (see unitPrice).
		assetIDs := make([]string, 0, len(page))
		for _, hld := range page {
			if !excludedByCurrentVerdict(hld, quarantined) {
				assetIDs = append(assetIDs, hld.AssetID)
			}
		}
		prices, err := quoting.Prefetch(ctx, h.mdClient, assetIDs, in.Quote, in.Dollar)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("get prices: %w", err))
		}
		var found []unpricedHolding
		for _, hld := range page {
			// Quarantine is a decision, not a missing price. An excluded holding
			// is out of the total on purpose and is disclosed by its own counter,
			// so mixing it into this worklist would merge two axes the coverage
			// block keeps apart.
			if excludedByCurrentVerdict(hld, quarantined) {
				continue
			}
			owner := slices.IndexFunc(over.parts, func(p countedPart) bool { return p.has(hld.CountedIn()) })
			if owner < 0 {
				continue // moved out of the set while the page was read
			}
			priced, err := h.unitPrice(ctx, prices, hld.AssetID, in, positions[owner].with(hld))
			if err != nil {
				return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("get price for %s: %w", hld.AssetID, err))
			}
			if priced.outcome == quoting.Priced {
				continue
			}
			found = append(found, unpricedHolding{holding: hld, reason: priced.outcome.Reason()})
		}
		// Filter only after classifying: the pricing path only tells NO_QUOTE
		// from THIN_MARKET, and NEVER_PRICED is a refinement made from the
		// attempt log. Matching the provisional value made reason=never_priced
		// return nothing, and reason=no_quote return rows that are NEVER_PRICED.
		for _, u := range h.classifyUnpriced(ctx, found) {
			if reason == apiv1.UnpricedReason_UNPRICED_REASON_UNSPECIFIED || u.GetReason() == reason {
				out = append(out, u)
			}
		}
		if nextToken == "" || len(page) == 0 {
			// The store is exhausted: whatever survived is the end of the walk,
			// unless the trim below has to hold some of it back.
			next = ""
			break
		}
		opts.PageToken = nextToken
		next = nextToken
	}

	// Trim to the requested size and resume from the last row actually returned.
	//
	// The cursor names a row that WAS returned, not the first one held back,
	// because the store compares strictly (`h.id > token`): a token naming the
	// next row would skip it, silently dropping exactly the position this
	// endpoint exists to surface. Encoded the way the store encodes its own
	// tokens, since that is what it will decode.
	if len(out) > want {
		out = out[:want]
		next = base64.StdEncoding.EncodeToString([]byte(out[len(out)-1].GetHoldingId()))
	}
	// Symbols only for rows actually returned: a rare reason scans far more
	// rows than it returns.
	h.resolveSymbols(ctx, out)

	return connect.NewResponse(&apiv1.ListUnpricedHoldingsResponse{
		Holdings:      out,
		NextPageToken: next,
		Scope:         scope,
	}), nil
}

// --- Account CRUD ---

func (h *Handler) CreateAccount(ctx context.Context, req *connect.Request[apiv1.CreateAccountRequest]) (*connect.Response[apiv1.Account], error) {
	if req.Msg.Account == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("account is required"))
	}

	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}

	account := accountFromProto(req.Msg.Account)
	account.UserID = user.ID
	// An account is born active. Standing it down is a later act with its own
	// checks (checkStandDown); the INSERT does not write the flag, so accepting it
	// here would answer with a state the row does not hold.
	account.DisabledAt = nil
	for k, v := range account.Data {
		if strings.HasPrefix(v, maskPrefix) {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("data key %q holds a masked value; send the real secret", k))
		}
	}
	if len(account.SystemScopes) > 0 && !user.IsAdmin() {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("only admins may set system scopes"))
	}
	if err := checkOperatorData(user, account.Data, nil); err != nil {
		return nil, err
	}
	if err := checkMisspelledData(account.Data); err != nil {
		return nil, err
	}
	if err := checkPolicyData(account.Data); err != nil {
		return nil, err
	}
	// The INSERT writes any portfolio_id it is given, and sync, import and
	// paper fills stamp the account's portfolio on every holding they write:
	// see accountOwnersPortfolio. UpdateAccount guards a move the same way.
	if account.PortfolioID != "" {
		if err := h.accountOwnersPortfolio(ctx, account.PortfolioID, account.UserID); err != nil {
			return nil, err
		}
	}
	created, err := h.store.CreateAccount(ctx, account)
	if err != nil {
		return nil, toConnectError(err)
	}

	return connect.NewResponse(accountToProto(created)), nil
}

func (h *Handler) GetAccount(ctx context.Context, req *connect.Request[apiv1.GetAccountRequest]) (*connect.Response[apiv1.Account], error) {
	if req.Msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("account ID is required"))
	}

	account, err := h.ownedAccount(ctx, req.Msg.Id)
	if err != nil {
		return nil, err
	}

	return connect.NewResponse(accountToProto(account)), nil
}

func (h *Handler) UpdateAccount(ctx context.Context, req *connect.Request[apiv1.UpdateAccountRequest]) (*connect.Response[apiv1.Account], error) {
	if req.Msg.Account == nil || req.Msg.Account.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("account with ID is required"))
	}

	existing, err := h.ownedAccount(ctx, req.Msg.Account.Id)
	if err != nil {
		return nil, err
	}
	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}

	// system_scopes is only touched when the mask names it, and only by admins.
	fields, err := resolveMask(req.Msg.UpdateMask, accountUpdatable)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	if slices.Contains(fields, "system_scopes") {
		if !user.IsAdmin() {
			return nil, connect.NewError(connect.CodePermissionDenied, errors.New("only admins may change system scopes"))
		}
	}

	account := accountFromProto(req.Msg.Account)
	// Every check the handler can make runs before the first write, so a
	// request refused here changes nothing — the sweep's schedule included.
	// Two refusals still come later: a failed secret rotation, and the store's
	// broker-identity index, which answers only as the row is written.
	var flagMoves bool
	if slices.Contains(fields, "disabled") || slices.Contains(fields, "type") {
		if flagMoves, err = checkStandDown(existing, account, fields); err != nil {
			return nil, err
		}
	}
	// The account's owner, not the caller, must own the portfolio: see CreateAccount.
	if slices.Contains(fields, "portfolio_id") && account.PortfolioID != "" && account.PortfolioID != existing.PortfolioID {
		if err := h.accountOwnersPortfolio(ctx, account.PortfolioID, existing.UserID); err != nil {
			return nil, err
		}
	}
	if slices.Contains(fields, "data") {
		if err := checkOperatorData(user, account.Data, existing.Data); err != nil {
			return nil, err
		}
		// An admin shared this account as a key of one provider, so which
		// provider it serves is part of that choice.
		if len(existing.SystemScopes) > 0 && !user.IsAdmin() && account.Data[providerDataKey] != existing.Data[providerDataKey] {
			return nil, connect.NewError(connect.CodePermissionDenied,
				errors.New("only admins may change the provider of an account shared system-wide"))
		}
		if err := checkMisspelledData(account.Data); err != nil {
			return nil, err
		}
		if err := checkPolicyData(account.Data); err != nil {
			return nil, err
		}
		if err := restoreMaskedSecrets(account, existing); err != nil {
			return nil, err
		}
	}
	// The store runs the capability invariant too, but only as it writes the
	// row — after the deferral and the secret copies below have moved.
	if err := checkMergedCapabilities(existing, account, fields); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	if flagMoves {
		// Cleared before the row is written: if the write then fails, the
		// account has lost a deferral it would rebuild on its next miss, not
		// kept one that contradicts its new state. The owner's id, not the
		// caller's: an admin may change somebody else's account, and the
		// deferral is filed under the owner.
		if _, err := h.store.ClearSyncDeferrals(ctx, existing.UserID, []string{existing.ID}); err != nil {
			return nil, toConnectError(err)
		}
	}
	var rotated, stale []string
	if slices.Contains(fields, "data") {
		// The copies of the old secret are carried BEFORE this row is written.
		// The other order leaves this row holding the new secret after a copy
		// fails, and a retry of the same request then sees nothing changed and
		// reports success over the copy still sending the old credential. This
		// way the row keeps the old value until every copy has the new one, so
		// a retry finds the stragglers again — and the error names them.
		rotated, stale, err = h.rotateCopiedSecrets(ctx, existing, account.Data)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf(
				"not saved: the other accounts holding the old secret could not be listed: %w%s", err, alreadyRotated(rotated)))
		}
		if len(stale) > 0 {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf(
				"not saved: these accounts still hold the old secret and could not be updated, retry to finish the rotation: %s%s",
				strings.Join(stale, ", "), alreadyRotated(rotated)))
		}
	}

	updated, err := h.store.UpdateAccount(ctx, account, fields)
	if err != nil {
		if len(rotated) > 0 {
			// The copies already send the new secret; this row still holds the
			// old one. A retry converges (the row is still a change), but the
			// person has to know the credential is already split.
			return nil, connect.NewError(connect.CodeOf(toConnectError(err)),
				fmt.Errorf("%w%s", err, alreadyRotated(rotated)))
		}
		return nil, toConnectError(err)
	}

	return connect.NewResponse(accountToProto(updated)), nil
}

// checkStandDown checks a write that touches the disabled flag or the type,
// and reports whether the flag moves — the caller then clears the balance
// sweep's deferral of the account.
//
// A disabled manual account is refused however it would come about — by
// disabling a manual account, or by turning a disabled one manual with the
// flag left out of the mask: nothing external reads a manual account, so the
// flag would change nothing while looking like an action. The deferral goes in
// both directions. Re-enabling is what an owner does after changing something —
// often the key itself — and an account held back for misses its old key
// earned should be tried at once. Disabling drops a schedule for an account the
// sweep will no longer take, which would otherwise sit in GetSweepSchedule as
// "deferred" with nothing behind it.
func checkStandDown(existing, account *entity.Account, fields []string) (bool, error) {
	accountType, disabled := existing.Type, existing.Disabled()
	if slices.Contains(fields, "type") {
		accountType = account.Type
	}
	if slices.Contains(fields, "disabled") {
		disabled = account.Disabled()
	}
	if accountType == entity.AccountTypeManual && disabled {
		return false, connect.NewError(connect.CodeInvalidArgument, errors.New(
			"a manual account cannot be disabled: no provider reads it, so there is nothing to stand down"))
	}
	return disabled != existing.Disabled(), nil
}

// errAccountDisabled marks a sync refused because the owner stood the account
// down, so the sweep can tell a decision from a failure.
var errAccountDisabled = errors.New("disabled by its owner")

// errSyncInProgress marks a sync refused because another one holds the
// account; see claimSync.
var errSyncInProgress = errors.New("a sync of this account is already running")

// operatorDataKeys are accounts.data keys only an admin may set or change.
//
// base_url sends an account's requests to a host of the caller's choosing,
// from inside the server's network. Open to every user it is an SSRF sink with
// an oracle attached: SyncAccount hands back whether the host refused the
// connection or answered, and with what (personal-5sgx). The field exists for
// an operator pointing an account at a local replay server — an operator tool,
// not a user setting — so it is gated where it is written rather than narrowed
// per adapter, which would have to be repeated for every provider that reads
// it (T-Invest and Gate.io today).
var operatorDataKeys = []string{"base_url"}

// checkOperatorData refuses a non-admin write that sets or changes an operator
// key. stored is the account's current data (nil on create): echoing back a
// value an admin already set is not a change, and dropping one only narrows
// where the account can reach, so neither is refused. Both are compared byte
// for byte, because what arrives is what gets written: a trimmed match would
// let a user rewrite the stored value while the gate called it a no-op, and a
// whitespace-only value is not a drop — the adapters do not fall back to their
// default for it, so it would break an account an admin configured.
func checkOperatorData(user *entity.User, data, stored map[string]string) error {
	if user.IsAdmin() {
		return nil
	}
	for _, k := range operatorDataKeys {
		v := data[k]
		if v == "" || v == stored[k] {
			continue
		}
		return connect.NewError(connect.CodePermissionDenied,
			fmt.Errorf("only admins may set data key %q", k))
	}
	return nil
}

// misspelledDataKeys maps accounts.data keys nothing reads to the key that is
// read. A wallet's chains go under "chain", comma-separated; "chains" was taken
// silently and the sync swept every chain instead of the ones named.
var misspelledDataKeys = map[string]string{"chains": "chain"}

// checkMisspelledData refuses a write carrying a key that looks like a setting
// and is read by nothing.
func checkMisspelledData(data map[string]string) error {
	for wrong, right := range misspelledDataKeys {
		if _, ok := data[wrong]; ok {
			return connect.NewError(connect.CodeInvalidArgument,
				fmt.Errorf("data key %q is not read; use %q", wrong, right))
		}
	}
	return nil
}

// policyMaxTradeAmountDataKey is the account data key execution.ParsePolicy
// reads as the per-trade maximum. A malformed value is refused when the
// account is written, not later when a rule first tries to trade with it.
const policyMaxTradeAmountDataKey = "max_trade_amount"

// checkPolicyData validates the policy amount an account write is allowed to
// carry, under the same plain-decimal rule execution applies when it reads it.
func checkPolicyData(data map[string]string) error {
	raw := strings.TrimSpace(data[policyMaxTradeAmountDataKey])
	if raw == "" {
		return nil
	}
	limit, err := amount.Parse(raw)
	if err != nil || !limit.IsPositive() {
		return connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("data key %q %q is not a positive decimal", policyMaxTradeAmountDataKey, raw))
	}
	return nil
}

// checkMergedCapabilities runs the capability invariant the store runs on
// write, under the same condition — only when the mask names type,
// capabilities or system_scopes, so a data-only update of a row stored before
// the invariant tightened is not newly refused. The handler needs the answer
// earlier than the store gives it: before a rotation touches other rows.
func checkMergedCapabilities(existing, patch *entity.Account, fields []string) error {
	if !slices.ContainsFunc(fields, func(f string) bool {
		return f == "type" || f == "capabilities" || f == "system_scopes"
	}) {
		return nil
	}
	merged := *existing
	for _, f := range fields {
		switch f {
		case "type":
			merged.Type = patch.Type
		case "capabilities":
			merged.Capabilities = patch.Capabilities
		case "system_scopes":
			merged.SystemScopes = patch.SystemScopes
		}
	}
	return merged.ValidateCapabilities()
}

// alreadyRotated is the clause an error carries when copies already hold the
// new secret: without it a failed save reads as "nothing happened".
func alreadyRotated(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	return "; these accounts already carry the new secret: " + strings.Join(ids, ", ")
}

// restoreMaskedSecrets implements write-only secret semantics on update:
// masked incoming values are replaced with the currently stored ones, so
// clients can echo back the masked data map without wiping credentials.
func restoreMaskedSecrets(account, existing *entity.Account) error {
	for k, v := range account.Data {
		if !strings.HasPrefix(v, maskPrefix) {
			continue
		}
		stored, ok := existing.Data[k]
		if !ok {
			return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("data key %q holds a masked value but no stored secret exists", k))
		}
		account.Data[k] = stored
	}
	return nil
}

func (h *Handler) DeleteAccount(ctx context.Context, req *connect.Request[apiv1.DeleteAccountRequest]) (*connect.Response[emptypb.Empty], error) {
	if req.Msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("account ID is required"))
	}

	if _, err := h.ownedAccount(ctx, req.Msg.Id); err != nil {
		return nil, err
	}

	del := h.store.DeleteAccount
	if req.Msg.Cascade {
		del = h.store.DeleteAccountWithHoldings
	}

	if err := del(ctx, req.Msg.Id); err != nil {
		// Holdings and ledger events reference the account, so deleting one that
		// still owns rows is refused by the database. "Existing dependencies"
		// does not tell the caller what to clear, so name the positions.
		if errors.Is(err, store.ErrConstraint) {
			// With cascade the holdings are already gone, so whatever remains
			// is ledger history — which this path never removes.
			if req.Msg.Cascade {
				return nil, connect.NewError(connect.CodeFailedPrecondition,
					errors.New("account has ledger history, which is never deleted automatically"))
			}
			if n, countErr := h.countHoldings(ctx, req.Msg.Id); countErr == nil && n > 0 {
				return nil, connect.NewError(connect.CodeFailedPrecondition,
					fmt.Errorf("account still holds %d position(s); delete them before deleting the account", n))
			}
			return nil, connect.NewError(connect.CodeFailedPrecondition,
				errors.New("account has ledger history, which is never deleted automatically"))
		}
		return nil, toConnectError(err)
	}

	return connect.NewResponse(&emptypb.Empty{}), nil
}

// countHoldings reports how many holdings the account still owns, for error
// messages only — a best-effort count, never a gate on the delete itself.
func (h *Handler) countHoldings(ctx context.Context, accountID string) (int, error) {
	var total int
	pageToken := ""
	for {
		holdings, next, err := h.store.ListHoldings(ctx, ListHoldingsOpts{
			AccountID: accountID,
			PageSize:  100,
			PageToken: pageToken,
		})
		if err != nil {
			return 0, err
		}
		total += len(holdings)
		if next == "" {
			return total, nil
		}
		pageToken = next
	}
}

func (h *Handler) ListAccounts(ctx context.Context, req *connect.Request[apiv1.ListAccountsRequest]) (*connect.Response[apiv1.ListAccountsResponse], error) {
	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}

	opts := ListAccountsOpts{UserID: user.ID}
	if req.Msg.UserId != nil && *req.Msg.UserId != "" && user.IsAdmin() {
		opts.UserID = *req.Msg.UserId // explicit override is admin-only
	}
	toProto := accountToProto
	if id := req.Msg.GetPortfolioId(); id != "" {
		_, guest, err := h.readablePortfolio(ctx, id)
		if err != nil {
			return nil, err
		}
		opts.UserID, opts.PortfolioID = "", id
		if guest {
			toProto = accountForGuest
		}
	}
	if req.Msg.Type != nil {
		opts.Type = entity.AccountType(*req.Msg.Type)
	}
	if req.Msg.PageSize != nil {
		opts.PageSize = int(*req.Msg.PageSize)
	}
	if req.Msg.PageToken != nil {
		opts.PageToken = *req.Msg.PageToken
	}

	accounts, nextPageToken, err := h.store.ListAccounts(ctx, opts)
	if err != nil {
		return nil, toConnectError(err)
	}

	protoAccounts := make([]*apiv1.Account, 0, len(accounts))
	for _, a := range accounts {
		protoAccounts = append(protoAccounts, toProto(a))
	}

	return connect.NewResponse(&apiv1.ListAccountsResponse{
		Accounts:      protoAccounts,
		NextPageToken: nextPageToken,
	}), nil
}

// --- Account sync ---

// syncedBalance is the provider-agnostic balance shape the upsert path consumes.
// Wallet, exchange and broker syncers all normalize into this.
type syncedBalance struct {
	symbol   string
	name     string
	amount   string // raw integer string scaled by decimals
	decimals int
	// assetType and market classify the position for the catalogue. A ticker is
	// not an identity on its own — (symbol, market, type) is — and until broker
	// positions arrived every synced balance was crypto, so both were implied.
	// GAZP on moex and a GAZP token would otherwise be one asset.
	assetType entity.AssetType
	// market is empty where the type implies one (crypto, forex) and set where
	// it does not: a share, a bond or a fund is listed per venue.
	market string
	// refSource / ref are the source's own id for this thing and the namespace
	// it lives in: "onchain:<chain>" for a token contract, a broker's slug for
	// an instrument id. Both empty means the position is identified by its
	// symbol alone. It is the strongest identity available — a scam clone of a
	// real ticker resolves to its own asset — so it is tried before the symbol.
	refSource string
	ref       string
	chain     string           // network the balance is on; empty off-chain
	liquidity entity.Liquidity // how reachable it is; empty when the source cannot say
	// providerSpam / contractVerified carry a source's identity signals for scam
	// scoring at intake; nil when the source does not report them.
	providerSpam     *bool
	contractVerified *bool
	// verdictProvider / blacklisted carry a source's explicit word about the
	// token (entity.WalletBalance); holderFlagged its word about this holder's
	// own wallet for it, which excludes the position and leaves the asset alone.
	verdictProvider string
	blacklisted     bool
	holderFlagged   bool
}

// positionKey identifies one row of an account's snapshot.
type positionKey struct {
	assetID string
	chain   string // empty for venues with no chain of their own (exchanges)
	// liquidity is empty when the adapter cannot say how reachable the
	// balance is. Staked and liquid value on one chain are different money — one is spendable
	// today and the other is not — so they are different rows.
	liquidity entity.Liquidity
}

// accumulated is the quantity merged onto one positionKey across the addresses
// of a wallet.
type accumulated struct {
	qty      decimal.Decimal // real token quantity, decimals applied
	decimals int             // max decimals seen on this chain → stored scale
	excluded bool            // derived from a scam/impersonation verdict
	// holderFlagged: a provider flagged a holder's own wallet for this token.
	// One flagged address of several on the chain excludes the merged row: the
	// row cannot keep part of a quantity out of the sum.
	holderFlagged bool

	// nativeQty is the part of qty that came from the chain's own coin, and
	// hasNative says any did. They exist because a contract balance and a
	// native one for the same asset and chain can be the SAME wei seen twice.
	//
	// Optimism is the live case: 0xdead...0000 is a predeploy whose balanceOf
	// mirrors the native balance, its symbol is "ETH", so ref discovery bound
	// it to Ethereum and every sync added the mirror to the coin. That one is
	// now dropped by address (isNativeMirror) before it reaches here.
	//
	// A native coin has no contract by definition, so a contract balance
	// landing on the same (asset, chain) is never an additional position: it is
	// another window onto the one the chain already reports. The coin wins.
	nativeQty decimal.Decimal
	hasNative bool
	// mirrored names the contracts refused for this position, so the log can
	// say which binding to undo rather than only that a number changed.
	mirrored []string
}

// exclusion is who this snapshot says keeps the position out of the sums:
// the asset's verdict first, since it judges the token for every holder, then
// a provider's flag on this holder's wallet; ExclusionUnrecorded when nothing
// does.
func (a *accumulated) exclusion() entity.ExclusionSource {
	switch {
	case a.excluded:
		return entity.ExcludedByQuarantine
	case a.holderFlagged:
		return entity.ExcludedByProvider
	}
	return entity.ExclusionUnrecorded
}

// removalScope is what a sync's failures left unread. all withholds every
// removal; chains and refused withhold their own part.
type removalScope struct {
	all     bool
	chains  map[string]string
	refused []*entity.EntryError
	// confirm asks the source about positions missing from the snapshot. An
	// explicit zero it returns removes the row whatever the rest withholds.
	confirm confirmFunc
	// asked is the chains the account names; nil means every chain the reader
	// covers. A balance on any other chain keeps no row: the owner took the
	// chain off the account, and its positions leave with a whole snapshot.
	asked []string
}

// covers says whether this sync was meant to read chain.
func (s removalScope) covers(chain string) bool {
	return len(s.asked) == 0 || slices.Contains(s.asked, chain)
}

// confirmFunc reads named contracts on one chain, summed over the account's
// addresses, keyed by lower-case contract. A contract left out was not answered.
type confirmFunc func(ctx context.Context, chain string, contracts []string) (map[string]*big.Int, error)

type assetChain struct{ assetID, chain string }

// unrecordedChain returns a failed chain no row carries under that exact name.
func unrecordedChain(failed map[string]string, rows []*entity.Holding) (string, bool) {
	onRows := make(map[string]bool, len(rows))
	for _, hld := range rows {
		onRows[hld.Chain] = true
	}
	for chain := range failed {
		if !onRows[chain] {
			return chain, true
		}
	}
	return "", false
}

// withholds says whether a row is one this snapshot cannot speak for. A row
// written before positions carried a chain could be on any of them, so any
// scoped failure withholds it.
func (p writePlan) withholds(hld *entity.Holding) bool {
	if hld.Chain == "" {
		return p.partial
	}
	if _, failed := p.failedChains[hld.Chain]; failed {
		return true
	}
	return p.withheld[assetChain{hld.AssetID, hld.Chain}]
}

// confirmation is what the source said about a row's contract when asked by
// name. The zero value is no answer.
type confirmation int

const (
	unconfirmed confirmation = iota
	// confirmedZero: the address holds none of it.
	confirmedZero
	// confirmedAmount: the address holds exactly what the row records.
	confirmedAmount
	// confirmedOther: the address holds some, but not the recorded amount.
	confirmedOther
)

// reconfirmVanished asks the source, by contract, about every swept non-zero
// row the snapshot did not contain, and returns its answer by row id.
//
// Best effort: a row whose contract is unknown or whose chain did not answer
// is left to the snapshot's completeness, as before. A token the listing
// refused (no decimals) is the usual non-zero answer. The balance is a raw
// integer, as holdings.amount is, so one equal to the recorded amount confirms
// the row without the scale the listing lacked. A different one is not written:
// nothing says the row's decimals are still the contract's.
//
// shortcut: native coins are not reconfirmed (no contract to name); a native
// row still needs a complete snapshot to be zeroed — upgrade with eth_getBalance
// when one is seen stuck.
func (h *Handler) reconfirmVanished(ctx context.Context, accountID string, rows []*entity.Holding, seen map[positionKey]*accumulated, scope removalScope) map[string]confirmation {
	if scope.confirm == nil {
		return nil
	}
	// chain -> contract -> rows standing for it
	candidates := map[string]map[string][]*entity.Holding{}
	contractOf := map[assetChain]string{}
	for _, hld := range rows {
		// A token balance is what the address can move: the liquid part, or
		// the whole balance of an unstamped row. Staked, unbonding, locked and
		// vesting rows are pools the adapter split off, not the whole balance a
		// contract read answers, so they are left to the snapshot's scoped
		// removal rule rather than reconfirmed.
		partition := hld.Liquidity != entity.LiquidityUnknown && hld.Liquidity != entity.LiquidityLiquid
		if hld.Chain == "" || partition || !hld.Swept() || hld.Amount.IsZero() {
			continue
		}
		if snapshotHolds(seen, hld) {
			continue
		}
		key := assetChain{hld.AssetID, hld.Chain}
		contract, looked := contractOf[key]
		if !looked {
			contract = h.contractOn(ctx, hld.AssetID, hld.Chain)
			contractOf[key] = contract
		}
		if contract == "" {
			continue
		}
		if candidates[hld.Chain] == nil {
			candidates[hld.Chain] = map[string][]*entity.Holding{}
		}
		candidates[hld.Chain][contract] = append(candidates[hld.Chain][contract], hld)
	}

	out := map[string]confirmation{}
	for chain, byContract := range candidates {
		contracts := slices.Sorted(maps.Keys(byContract))
		got, err := scope.confirm(ctx, chain, contracts)
		if err != nil {
			h.log.Warn("vanished positions not reconfirmed", "account_id", accountID, "chain", chain, "error", err)
			continue
		}
		for _, contract := range contracts {
			balance, ok := got[contract]
			if !ok {
				continue
			}
			answer := confirmedZero
			if balance.Sign() != 0 {
				// The coin's own balance under a contract's name, never a
				// position of its own (see nativeMirrors), or a balance on a
				// chain this account no longer reads.
				if isNativeMirror(chain, contract) || !scope.covers(chain) {
					continue
				}
				// The balance is the address's whole position in the contract,
				// so it is compared with every row standing for it.
				recorded := decimal.Zero
				for _, hld := range byContract[contract] {
					recorded = recorded.Add(hld.Amount)
				}
				answer = confirmedOther
				if recorded.Equal(decimal.NewFromBigInt(balance, 0)) {
					answer = confirmedAmount
				}
				h.log.Info("vanished position reconfirmed non-zero; row kept",
					"account_id", accountID, "chain", chain, "contract", contract,
					"balance", balance.String(), "recorded", recorded.String())
			}
			for _, hld := range byContract[contract] {
				out[hld.ID] = answer
			}
		}
	}
	return out
}

// snapshotHolds says the snapshot has a position for hld: its own, or the one
// sharing its balance under the other stamp — an unstamped row is held by the
// liquid position that adopts it, and a liquid row by the unstamped one
// (see writeSyncedHoldings and counterpartKey).
func snapshotHolds(seen map[positionKey]*accumulated, hld *entity.Holding) bool {
	key := positionKey{assetID: hld.AssetID, chain: hld.Chain, liquidity: hld.Liquidity}
	if _, ok := seen[key]; ok {
		return true
	}
	counterpart, ok := counterpartKey(key)
	if !ok {
		return false
	}
	_, ok = seen[counterpart]
	return ok
}

// counterpartKey returns the other of the two keys one whole balance can be
// stamped under on a chain — unstamped and liquid — and reports false for
// anything else. A row written before its adapter stamped liquidity and one
// written after are the same money; a partitioned state (staked, locked) is a
// different pool and has no counterpart.
func counterpartKey(key positionKey) (positionKey, bool) {
	switch key.liquidity {
	case entity.LiquidityLiquid:
		key.liquidity = entity.LiquidityUnknown
		return key, true
	case entity.LiquidityUnknown:
		key.liquidity = entity.LiquidityLiquid
		return key, true
	default:
		return positionKey{}, false
	}
}

// contractOn returns the lower-case contract an asset is bound to on chain, or
// "" when it has none there or the lookup fails.
func (h *Handler) contractOn(ctx context.Context, assetID, chain string) string {
	full, err := h.mdClient.GetAsset(ctx, connect.NewRequest(&apiv1.GetAssetRequest{Id: assetID}))
	if err != nil {
		h.log.Warn("asset lookup for reconfirmation failed", "asset_id", assetID, "error", err)
		return ""
	}
	for _, r := range full.Msg.GetExternalRefs() {
		if r.GetSource() == entity.OnchainSource(chain) {
			return strings.ToLower(r.GetRef())
		}
	}
	return ""
}

// withheldPositions finds the assets refused entries stand for: the one bound
// to each contract on its chain. A contract no asset is bound to marks no row
// with a chain; rows without one are withheld anyway (writePlan.partial). A
// lookup that fails cannot say, and the caller withholds everything.
func (h *Handler) withheldPositions(ctx context.Context, refused []*entity.EntryError) (map[assetChain]bool, error) {
	out := make(map[assetChain]bool, len(refused))
	for _, e := range refused {
		candidates, err := h.assetsMatching(ctx, e.Ref)
		if err != nil {
			return nil, fmt.Errorf("look up %s on %s: %w", e.Ref, e.Chain, err)
		}
		// The query also matches names and symbols, which an airdrop sets, and
		// carries no refs; GetAsset says which candidate is bound on this chain.
		for _, a := range candidates {
			full, err := h.mdClient.GetAsset(ctx, connect.NewRequest(&apiv1.GetAssetRequest{Id: a.GetId()}))
			if err != nil {
				return nil, fmt.Errorf("look up %s on %s: %w", e.Ref, e.Chain, err)
			}
			for _, r := range full.Msg.GetExternalRefs() {
				if r.GetSource() == entity.OnchainSource(e.Chain) && strings.EqualFold(r.GetRef(), e.Ref) {
					out[assetChain{a.GetId(), e.Chain}] = true
				}
			}
		}
	}
	return out, nil
}

// refLookupPages and refLookupPageSize bound the candidates read for one
// refused contract. Past them the list is incomplete, the contract cannot be
// placed, and the caller withholds everything.
const (
	refLookupPages    = 10
	refLookupPageSize = 100
)

// assetsMatching reads every page of a catalogue search for ref.
func (h *Handler) assetsMatching(ctx context.Context, ref string) ([]*apiv1.Asset, error) {
	var (
		out   []*apiv1.Asset
		token string
		size  = int32(refLookupPageSize)
	)
	for range refLookupPages {
		req := &apiv1.ListAssetsRequest{Query: &ref, PageSize: &size}
		if token != "" {
			req.PageToken = &token
		}
		resp, err := h.mdClient.ListAssets(ctx, connect.NewRequest(req))
		if err != nil {
			return nil, err
		}
		out = append(out, resp.Msg.GetAssets()...)
		if token = resp.Msg.GetNextPageToken(); token == "" {
			return out, nil
		}
	}
	return nil, fmt.Errorf("more than %d pages of candidates", refLookupPages)
}

// syncTimeout bounds one SyncAccount call server-side.
//
// A sync is a long operation by nature — it fans out to a provider per chain,
// resolves every balance through MarketData and then rewrites the account's
// positions. Measured on dev 2026-08-02, a heavy EVM account takes ~22s end to
// end, of which the last ~9s are asset resolution and the holdings write.
//
// Until now the handler simply inherited whatever deadline the caller sent.
// That was the browser's blanket 10s fetch timeout, so prod 2026-07-25 logged
// three syncs dying at exactly 10.005s with 'failed to list holdings: context
// canceled' — cancellation landing inside the write, leaving assets created and
// holdings half refreshed. The deadline belongs to the operation, not to
// whoever asked for it; the value is deliberately far above the measurement,
// because what it exists to stop is a provider retry storm, not a slow sync.
const syncTimeout = 3 * time.Minute

// syncClaimTTL is how long a sync's claim on its account lives. It has to
// outlast syncTimeout, which bounds the holder, so a live sync never loses its
// claim; past it, a holder that crashed stops blocking the account.
const syncClaimTTL = syncTimeout + time.Minute

// claimReleaseTimeout bounds handing the claim back, which runs after the sync
// whatever its deadline did.
const claimReleaseTimeout = 10 * time.Second

// claimSync makes this the only sync running on the account until release is
// called.
//
// A sync reads the provider, then rewrites holdings in a separate transaction.
// Two overlapping syncs of one account both write, and whichever commits last
// wins, not whichever read last: an older reading lands under a fresh
// updated_at, and a complete snapshot zeroes a position that arrived between
// the two reads. The claim is taken before the read so the whole span is one
// sync's. A second caller is refused with Aborted rather than queued: the sync
// already running is about to land the same thing.
func (h *Handler) claimSync(ctx context.Context, account *entity.Account) (release func(), err error) {
	token, err := h.store.ClaimAccountSync(ctx, account.ID, syncClaimTTL)
	if err != nil {
		return nil, toConnectError(err)
	}
	if token == "" {
		return nil, connect.NewError(connect.CodeAborted,
			fmt.Errorf("account %q: %w; try again when it finishes", account.Name, errSyncInProgress))
	}
	return func() {
		// The sync's own deadline may be what ended it, so the release gets a
		// fresh one. If it fails anyway, the claim lapses at its TTL.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), claimReleaseTimeout)
		defer cancel()
		if err := h.store.ReleaseAccountSync(rctx, account.ID, token); err != nil {
			h.log.Warn("cannot release the account's sync claim",
				"account_id", account.ID, "error", err)
		}
	}, nil
}

// SyncAccount fetches external holdings for a wallet, exchange or broker
// account and upserts assets+holdings.
func (h *Handler) SyncAccount(ctx context.Context, req *connect.Request[apiv1.SyncAccountRequest]) (answer *connect.Response[apiv1.SyncAccountResponse], err error) {
	if req.Msg.AccountId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("account_id is required"))
	}
	if h.mdClient == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("account sync not configured"))
	}

	account, err := h.ownedAccount(ctx, req.Msg.AccountId)
	if err != nil {
		return nil, err
	}
	if req.Msg.BackfillLedger && account.Type != entity.AccountTypeWallet && account.Type != entity.AccountTypeBroker {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("backfill_ledger reads a wallet's transfer history or a broker's income; this account is neither"))
	}
	if account.Disabled() {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"account %q is %w since %s; enable it to sync",
			account.Name, errAccountDisabled, account.DisabledAt.UTC().Format(time.RFC3339)))
	}

	// From here on the sync runs on the server's clock, not the caller's. See
	// syncTimeout: a client hanging up must not tear a write in progress.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), syncTimeout)
	defer cancel()

	release, err := h.claimSync(ctx, account)
	if err != nil {
		return nil, err
	}
	defer release()
	defer h.reportSync(account.Type, time.Now(), &answer, &err)

	// A broker account carrying only a token is not one account, it is the key
	// to several. It syncs them all rather than refusing: the ids are the
	// broker's to know, and an operator copying them off a phone screen was the
	// only way to learn them until this asked.
	//
	// Fanning out CREATES accounts, it does not merge them. Merging is what the
	// design refused and still refuses: two accounts holding the same share
	// would become one row, and a transfer between them would move no sum —
	// for anything watching, the event would not have happened.
	var out syncOutcome
	if account.Type == entity.AccountTypeBroker && account.Data[entity.BrokerAccountDataKey] == "" {
		out, err = h.syncBrokerAccounts(ctx, account, req.Msg.BackfillLedger)
	} else {
		out, err = h.syncOneAccount(ctx, account, req.Msg.BackfillLedger)
	}
	if err != nil {
		return nil, err
	}

	// The history is read after the snapshot landed, so both describe the
	// same moment as nearly as two calls can.
	ledger := out.ledger
	if account.Type == entity.AccountTypeWallet {
		ledger = h.readTransfers(ctx, account, req.Msg.BackfillLedger)
	}

	// Price what this sync touched, so CalculatePortfolioValue returns current
	// values. Naming the assets matters: an unfiltered request re-prices the
	// whole catalogue, which on a monthly provider quota costs as much as an
	// hour of the cron sweep and buys nothing the sync changed. One call for
	// the whole fan-out, not one per account: three accounts of the same broker
	// hold the same paper, and asking twice about it spends the plan twice.
	// The fetch is admin-only over RPC; a sync pricing what it touched carries
	// the in-process mark, so a non-admin's sync still prices their holdings.
	if len(out.syncedAssetIDs) > 0 {
		if _, err := h.mdClient.FetchExternalPrices(middleware.WithSyncAuthority(ctx), connect.NewRequest(&apiv1.FetchExternalPricesRequest{
			AssetIds: out.syncedAssetIDs,
		})); err != nil {
			h.log.Warn("fetch prices after sync failed", "error", err)
		}
	}

	resp := &apiv1.SyncAccountResponse{
		AccountId:               req.Msg.AccountId,
		AssetsUpserted:          out.assetsUpserted,
		HoldingsUpserted:        out.holdingsUpserted,
		HoldingsZeroed:          out.holdingsZeroed,
		PositionsSkipped:        intToI32(out.skips.Total()) + out.unidentified,
		AssetsDefaultedMarket:   intToI32(out.skips.DefaultedMarket),
		AccountsCreated:         out.accountsCreated,
		PositionsTypeMismatched: out.typeMismatched,
		DoubledPositions:        out.doubled,
		Errors:                  out.errors,
		LedgerEventsCreated:     ledger.eventsCreated,
		LedgerErrors:            ledger.errors,
	}

	// An account that answered owes the sweep nothing, and that holds for a
	// sync a person triggered as much as for a swept one: backoff accrued while
	// a credential was broken must not outlive its repair. Fixing the key and
	// pressing sync is the most direct way to say "it works now", so it is
	// taken at its word.
	//
	// The answer is recorded even when it was "nothing here": an account with no
	// holdings has no other record of freshness, and the sweep would take it
	// first on every fire.
	//
	// Failing to record is logged, not returned: the sync DID happen, and
	// reporting it as failed over bookkeeping would make the caller undo work
	// that landed.
	if !leftNoFresher(resp) {
		if err := h.store.RecordSyncAnswer(ctx, account.ID, time.Now()); err != nil {
			h.log.Warn("cannot record the account's sync answer",
				"account_id", account.ID, "error", err)
		}
	}

	return connect.NewResponse(resp), nil
}

// syncOutcome is what one account's sync contributed, in the shape the response
// reports. A fan-out sums several of them; a plain sync has exactly one.
type syncOutcome struct {
	assetsUpserted   int32
	holdingsUpserted int32
	holdingsZeroed   int32
	accountsCreated  int32
	skips            entity.BrokerSkips
	unidentified     int32
	typeMismatched   int32
	syncedAssetIDs   []string
	errors           []string
	doubled          []*apiv1.DoubledPosition
	// ledger is what the account's own history reader wrote after the
	// snapshot; a broker's income, for now.
	ledger ledgerOutcome
}

// merge folds one account's outcome into the aggregate, naming the account on
// every error it carries. Without the name, three accounts syncing together
// produce a list of errors nobody can attribute — and attributing them is the
// whole reason the accounts stayed separate.
func (o *syncOutcome) merge(other syncOutcome, accountName string) {
	o.assetsUpserted += other.assetsUpserted
	o.holdingsUpserted += other.holdingsUpserted
	o.holdingsZeroed += other.holdingsZeroed
	o.accountsCreated += other.accountsCreated
	o.skips.UnknownInstrument += other.skips.UnknownInstrument
	o.skips.UnknownMarket += other.skips.UnknownMarket
	o.skips.Unparsable += other.skips.Unparsable
	o.skips.DefaultedMarket += other.skips.DefaultedMarket
	o.unidentified += other.unidentified
	o.typeMismatched += other.typeMismatched
	o.syncedAssetIDs = append(o.syncedAssetIDs, other.syncedAssetIDs...)
	for _, e := range other.errors {
		o.errors = append(o.errors, fmt.Sprintf("%s: %s", accountName, e))
	}
	for _, d := range other.doubled {
		d.Message = fmt.Sprintf("%s: %s", accountName, d.Message)
		o.doubled = append(o.doubled, d)
	}
	o.ledger.eventsCreated += other.ledger.eventsCreated
	for _, e := range other.ledger.errors {
		o.ledger.errors = append(o.ledger.errors, fmt.Sprintf("%s: %s", accountName, e))
	}
}

// syncOneAccount fetches one account's positions and writes them. It does not
// price: a fan-out prices once for everything it touched. backfill re-reads a
// broker's whole income history.
func (h *Handler) syncOneAccount(ctx context.Context, account *entity.Account, backfill bool) (syncOutcome, error) {
	var (
		balances   []syncedBalance
		syncErrors []string
		skips      entity.BrokerSkips
		err        error
		// Empty for every account type but a wallet, which is the only one
		// whose parts can go dark alone.
		verdict chainVerdict
	)
	switch account.Type {
	case entity.AccountTypeWallet:
		balances, syncErrors, verdict, err = h.syncWalletBalances(ctx, account)
	case entity.AccountTypeExchange:
		balances, syncErrors, err = h.syncExchangeBalances(ctx, account)
	case entity.AccountTypeBroker:
		balances, skips, syncErrors, err = h.syncBrokerBalances(ctx, account)
	case entity.AccountTypeManual:
		// FailedPrecondition (not InvalidArgument): the account exists and is fine,
		// this kind is just never syncable — positions are entered manually.
		return syncOutcome{}, connect.NewError(connect.CodeFailedPrecondition, errors.New("manual account has nothing to sync: positions are entered manually"))
	default:
		return syncOutcome{}, connect.NewError(connect.CodeInvalidArgument, errors.New("only wallet, exchange and broker accounts can be synced"))
	}
	if err != nil {
		return syncOutcome{}, err
	}

	// What the fetch left unread may not be removed: a failed chain looks
	// exactly like an emptied one. A wallet's failures are scoped to their
	// chain or position, because one undecodable airdrop otherwise froze every
	// sold position of the account. Anything unplaceable withholds it all.
	//
	// A broker's skipped position withholds the whole account, deliberately. It is a
	// position the source DID report and this system could not name, so the
	// snapshot does not speak for it — and a holding written for it by an
	// earlier sync (paper the catalogue has since dropped is the live case)
	// would otherwise be zeroed while it is still held. That is lying in the
	// minus, which is the one direction this system refuses. The price is that
	// an account holding one unnameable position never sheds a sold one until
	// it is repaired; the count in the response is what makes that visible
	// rather than silent.
	scope := removalScope{all: len(syncErrors) > 0 || skips.Total() > 0}
	if account.Type == entity.AccountTypeWallet {
		scope = removalScope{all: verdict.unscoped, chains: verdict.failed, refused: verdict.refused, confirm: verdict.confirm, asked: verdict.asked}
	}
	result, err := h.upsertSyncedBalances(ctx, account, balances, scope)
	if err != nil {
		return syncOutcome{}, err
	}

	// The snapshot landed, so this sync has a verdict on every chain of the
	// account: the ones that failed whole extend their run, the rest clear
	// theirs. Best effort — the run is bookkeeping for whoever watches, and
	// the balances above are already written.
	if account.Type == entity.AccountTypeWallet {
		if _, ferr := h.store.RecordChainFailures(ctx, account.ID, verdict.failed, verdict.answered, time.Now()); ferr != nil {
			h.log.Warn("chain failure bookkeeping failed", "account_id", account.ID, "error", ferr)
		}
	}

	// Skips reach the caller as a count; the log is where the operator looking
	// at a total that seems short will actually be. Four indistinguishable
	// silent branches cost seventeen days of blindness on prod once already
	// (personal-1y6i), and a count with no account or provider beside it is the
	// same shape of silence one level up.
	if skips.Total() > 0 || skips.DefaultedMarket > 0 {
		h.log.Warn("broker sync did not account for every position",
			"account_id", account.ID,
			"provider", account.Data[providerDataKey],
			"unknown_instrument", skips.UnknownInstrument,
			"unknown_market", skips.UnknownMarket,
			"unparsable", skips.Unparsable,
			"defaulted_market", skips.DefaultedMarket,
			"removal_withheld", skips.Total() > 0)
	}

	// The history is read after the snapshot landed, so both describe the
	// same moment as nearly as two calls can.
	var ledger ledgerOutcome
	if account.Type == entity.AccountTypeBroker {
		ledger = h.readBrokerIncome(ctx, account, backfill)
	}

	// The snapshot landed whatever this read answers, and account health makes
	// the same check, so a failure costs this answer the warning and no more.
	doubled, derr := h.doubledAfterSync(ctx, account)
	if derr != nil {
		h.log.Warn("cannot check the account for doubled positions", "account_id", account.ID, "error", derr)
	}

	return syncOutcome{
		ledger:           ledger,
		doubled:          doubled,
		assetsUpserted:   result.assetsUpserted,
		holdingsUpserted: result.holdingsUpserted,
		holdingsZeroed:   result.holdingsZeroed,
		skips:            skips,
		unidentified:     result.skipped,
		typeMismatched:   result.typeMismatched,
		syncedAssetIDs:   result.syncedAssetIDs,
		errors:           append(syncErrors, result.syncErrors...),
	}, nil
}

// syncWalletBalances resolves the wallet syncer for the account owner and
// returns its balances normalized to syncedBalance. A partial failure surfaces
// as a sync error string, not a hard error.
func (h *Handler) syncWalletBalances(ctx context.Context, account *entity.Account) ([]syncedBalance, []string, chainVerdict, error) {
	// An account normally holds one address, but UTXO chains spread a wallet
	// over many, so "addresses" accepts a list. Every address on an account
	// belongs to the same ecosystem: the syncer is resolved once, from the
	// first, and reused for the rest.
	addresses := walletAddresses(account)
	if len(addresses) == 0 {
		return nil, nil, chainVerdict{}, connect.NewError(connect.CodeInvalidArgument,
			errors.New("account.data.address or account.data.addresses is required for wallet sync"))
	}
	address := addresses[0]

	// Resolve which chains to sync from the account config.
	// Empty or "auto" → let the syncer auto-discover (pass nil).
	// Otherwise a comma-separated list: "eth,base,arbitrum".
	var chains []string
	if chainRaw := strings.TrimSpace(account.Data["chain"]); chainRaw != "" && chainRaw != "auto" {
		chains = splitChains(chainRaw)
	}

	// Resolve the syncer routed by the account's chains: each provider covers
	// one ecosystem, so a Substrate account must not land on an EVM syncer.
	// A wired source is the sole authority — it knows every provider's chains
	// and carries the env-configured syncer as its own fallback. The statically
	// wired syncer only serves setups without a source (tests, minimal configs)
	// and is assumed EVM-only.
	walletSyncer := h.walletSyncer
	if h.syncerSource != nil {
		resolved, err := h.syncerSource.WalletSyncerFor(ctx, account.UserID, address, chains)
		if err != nil {
			return nil, nil, chainVerdict{}, toConnectError(err)
		}
		walletSyncer = resolved
	}
	if walletSyncer == nil {
		if len(chains) > 0 {
			return nil, nil, chainVerdict{}, connect.NewError(connect.CodeUnimplemented,
				fmt.Errorf("no wallet syncer configured for chain(s) %s", strings.Join(chains, ",")))
		}
		return nil, nil, chainVerdict{}, connect.NewError(connect.CodeUnimplemented, errors.New("wallet sync not configured"))
	}

	// The syncer owns all provider mechanics (discovery, fan-out, native vs token).
	// Partial failures arrive as a joined error alongside the balances gathered so far.
	// Balances from several addresses are concatenated here and merged
	// downstream per (asset, chain), so a wallet split across addresses reports
	// one holding per asset per chain — several addresses on one chain are one
	// place, two chains are not.
	var (
		syncErrors []string
		balances   []entity.WalletBalance
		// Chains that failed whole on ANY address: two addresses on one
		// chain are one place, and half of it unread is still unread.
		failedChains = map[string]string{}
		// Chains the syncer itself reports as answered, empty ones included.
		// Only a syncer with a fixed sweep says this (AnsweringWalletSyncer).
		reported []string
		refused  []*entity.EntryError
		unscoped bool
	)
	answering, _ := walletSyncer.(entity.AnsweringWalletSyncer)
	for _, addr := range addresses {
		var (
			got []entity.WalletBalance
			err error
		)
		if answering != nil {
			var answered []string
			got, answered, err = answering.SyncWalletAnswered(ctx, addr, chains)
			reported = append(reported, answered...)
		} else {
			got, err = walletSyncer.SyncWallet(ctx, addr, chains)
		}
		failures := entity.ScopeFailures(err)
		for chain, msg := range failures.Chains {
			if _, seen := failedChains[chain]; !seen {
				failedChains[chain] = msg
			}
		}
		refused = append(refused, failures.Entries...)
		unscoped = unscoped || failures.Unscoped
		if err != nil {
			// Name the address: with several in play, an unqualified provider
			// error says nothing about which part of the wallet went missing.
			if len(addresses) > 1 {
				syncErrors = append(syncErrors, fmt.Sprintf("%s: %s", addr, err.Error()))
			} else {
				syncErrors = append(syncErrors, err.Error())
			}
		}
		balances = append(balances, got...)
	}

	balances, scaleErrs := refuseUnscalable(balances)
	for _, err := range scaleErrs {
		// Account health counts the position as unconfirmed; the network, the
		// contract and the reason are only here and in the sync's own errors.
		h.log.WarnContext(ctx, "wallet sync refused a balance", "account_id", account.ID, "error", err)
		syncErrors = append(syncErrors, err.Error())
	}
	failures := entity.ScopeFailures(errors.Join(scaleErrs...))
	for chain, msg := range failures.Chains {
		if _, seen := failedChains[chain]; !seen {
			failedChains[chain] = msg
		}
	}
	refused = append(refused, failures.Entries...)
	unscoped = unscoped || (len(scaleErrs) > 0 && failures.Unscoped)

	result := make([]syncedBalance, 0, len(balances))
	for _, b := range balances {
		if isNativeMirror(b.Chain, b.ContractAddress) {
			continue
		}
		sb := syncedBalance{
			symbol: b.Symbol,
			name:   b.Name,
			amount: b.Amount,
			// A chain reader returns tokens and native coins, and both are
			// crypto: the market that implies ("crypto") is global, so no
			// venue is named here.
			assetType:        entity.AssetTypeCryptocurrency,
			decimals:         b.Decimals,
			chain:            b.Chain,
			liquidity:        b.Liquidity,
			providerSpam:     b.ProviderSpam,
			contractVerified: b.ContractVerified,
			verdictProvider:  b.VerdictProvider,
			blacklisted:      b.Blacklisted,
			holderFlagged:    b.HolderFlagged,
		}
		// A contract is an identity only together with its chain: the same
		// address on two networks is two assets.
		if b.ContractAddress != "" && b.Chain != "" {
			sb.refSource = entity.OnchainSource(b.Chain)
			sb.ref = b.ContractAddress
		}
		result = append(result, sb)
	}
	return result, syncErrors, chainVerdict{
		failed:   failedChains,
		answered: answeredChains(chains, balances, failedChains, reported),
		refused:  refused,
		unscoped: unscoped,
		confirm:  confirmAcross(walletSyncer, addresses),
		asked:    chains,
	}, nil
}

// refuseUnscalable takes out the balances whose decimals no holding may carry:
// applied, one would build a number of gigabytes. A refused token leaves the
// rest of its chain readable; a refused native coin fails the chain, since
// nothing names that position more closely. A balance refused at one address is
// refused at all of them, because the sum of the others would understate it.
func refuseUnscalable(balances []entity.WalletBalance) ([]entity.WalletBalance, []error) {
	type key struct{ chain, contract string }
	bad := map[key]bool{}
	var errs []error
	for _, b := range balances {
		k := key{b.Chain, b.ContractAddress}
		if (b.Decimals >= 0 && b.Decimals <= amount.MaxDecimals) || bad[k] || isNativeMirror(b.Chain, b.ContractAddress) {
			continue
		}
		bad[k] = true
		err := fmt.Errorf("decimals %d is outside 0 to %d", b.Decimals, amount.MaxDecimals)
		switch {
		case b.Chain == "":
			errs = append(errs, fmt.Errorf("%s: %w", b.Symbol, err))
		case b.ContractAddress == "":
			errs = append(errs, &entity.ChainError{Chain: b.Chain, Err: fmt.Errorf("native coin: %w", err)})
		default:
			errs = append(errs, &entity.EntryError{Chain: b.Chain, Ref: b.ContractAddress, Err: err})
		}
	}
	if len(errs) == 0 {
		return balances, nil
	}
	return slices.DeleteFunc(balances, func(b entity.WalletBalance) bool {
		return bad[key{b.Chain, b.ContractAddress}]
	}), errs
}

// confirmAcross sums a confirmer's answers over every address of the account:
// a position is one per (asset, chain), however many addresses hold it. A
// contract counts as answered only when every address answered for it.
func confirmAcross(syncer entity.WalletSyncer, addresses []string) confirmFunc {
	confirmer, ok := syncer.(entity.BalanceConfirmer)
	if !ok {
		return nil
	}
	return func(ctx context.Context, chain string, contracts []string) (map[string]*big.Int, error) {
		total := make(map[string]*big.Int, len(contracts))
		answered := make(map[string]int, len(contracts))
		for _, addr := range addresses {
			got, err := confirmer.ConfirmBalances(ctx, addr, chain, contracts)
			if err != nil {
				return nil, err
			}
			for contract, raw := range got {
				n, ok := new(big.Int).SetString(raw, 10)
				if !ok {
					continue
				}
				if total[contract] == nil {
					total[contract] = new(big.Int)
				}
				total[contract].Add(total[contract], n)
				answered[contract]++
			}
		}
		for contract := range total {
			if answered[contract] != len(addresses) {
				delete(total, contract)
			}
		}
		return total, nil
	}
}

// nativeMirrors are the contracts through which a chain shows its own coin as a
// token: their balance is the account's native balance, so a reader listing one
// reports the coin a second time. Known by address, because the catalogue may
// bind it to the coin or mint it its own asset, and only the first case is
// caught by the drop in upsertSyncedBalances. A wrapped coin (WETH) is not one:
// it holds balances of its own.
//
// Every EVM chain a reader covers is decided in TestNativeMirrors_EveryEVMChain,
// so adding a chain asks the question again.
var nativeMirrors = map[string]string{
	"optimism": "0xdeaddeaddeaddeaddeaddeaddeaddeaddead0000", // OP Stack LegacyERC20ETH
	"base":     "0xdeaddeaddeaddeaddeaddeaddeaddeaddead0000", // OP Stack LegacyERC20ETH
	"polygon":  "0x0000000000000000000000000000000000001010", // MRC20
	"zksync":   "0x000000000000000000000000000000000000800a", // L2BaseToken
}

func isNativeMirror(chain, contract string) bool {
	mirror, ok := nativeMirrors[chain]
	return ok && strings.EqualFold(contract, mirror)
}

// syncExchangeBalances builds the exchange syncer from the account's own stored
// credentials and returns its balances normalized to syncedBalance.
func (h *Handler) syncExchangeBalances(ctx context.Context, account *entity.Account) ([]syncedBalance, []string, error) {
	if h.exchangeSource == nil {
		return nil, nil, connect.NewError(connect.CodeUnimplemented, errors.New("exchange sync not configured"))
	}
	syncer, err := h.exchangeSource.ExchangeSyncerForAccount(account)
	if err != nil {
		return nil, nil, toConnectError(err)
	}
	if syncer == nil {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, errors.New("no exchange adapter for account provider; set account.data.provider (e.g. \"binance\")"))
	}

	var syncErrors []string
	balances, err := syncer.SyncExchange(ctx)
	if err != nil {
		syncErrors = append(syncErrors, err.Error())
	}

	result := make([]syncedBalance, 0, len(balances))
	for _, b := range balances {
		// Spot balances on a crypto exchange, and the adapter reports no
		// identity beyond the ticker — except cash: a USD or EUR balance is the
		// currency, and declaring it crypto made every sync report a mismatch
		// against the catalogue's forex row. The type implies the market either
		// way, so none is named.
		assetType := entity.AssetTypeCryptocurrency
		if entity.IsExchangeFiat(b.Symbol) {
			assetType = entity.AssetTypeForex
		}
		result = append(result, syncedBalance{
			symbol:    b.Symbol,
			name:      b.Symbol, // exchanges report only the ticker; use it as the name
			amount:    b.Amount,
			decimals:  b.Decimals,
			assetType: assetType,
			liquidity: b.Liquidity,
		})
	}
	return result, syncErrors, nil
}

// syncBrokerBalances builds the broker syncer from the account's own stored
// credentials and returns the positions of the ONE broker account it names.
//
// The skips come back beside the balances rather than folded into the error
// strings: they are not failures of this sync, they are positions the source
// returned and this system could not name. The caller reports them as a count,
// and — for the ones it could not account for at all — refuses to treat the
// snapshot as complete.
func (h *Handler) syncBrokerBalances(ctx context.Context, account *entity.Account) ([]syncedBalance, entity.BrokerSkips, []string, error) {
	var skips entity.BrokerSkips
	if h.brokerSource == nil {
		return nil, skips, nil, connect.NewError(connect.CodeUnimplemented, errors.New("broker sync not configured"))
	}
	syncer, err := h.brokerSource.BrokerSyncerForAccount(account)
	if err != nil {
		// Every way this factory fails today is the account's own stored
		// configuration: no broker account named, a malformed host, a missing
		// trust anchor. toConnectError's fallback is Internal, which tells the
		// caller "server fault, retry" about the one class of problem retrying
		// cannot fix — and gets counted as a 5xx by anything watching the RPC.
		// The message is kept: it names the field to fix, which is the whole
		// point of refusing here instead of later inside TLS.
		return nil, skips, nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if syncer == nil {
		return nil, skips, nil, connect.NewError(connect.CodeInvalidArgument, errors.New("no broker adapter for account provider; set account.data.provider (e.g. \"tinvest\")"))
	}

	var syncErrors []string
	positions, skips, err := syncer.SyncBroker(ctx)
	if err != nil {
		syncErrors = append(syncErrors, err.Error())
	}

	// The namespace an instrument id lives in is the provider that issued it:
	// two brokers may spell the same paper differently, and a ref is only ever
	// resolved against the source that wrote it. The adapter returns the id
	// alone because it does not know which account slug it was built for.
	refSource := strings.TrimSpace(account.Data[providerDataKey])

	result := make([]syncedBalance, 0, len(positions))
	for _, p := range positions {
		sb := syncedBalance{
			symbol:    p.Symbol,
			name:      p.Name,
			amount:    p.Amount,
			decimals:  p.Decimals,
			assetType: p.Type,
			market:    p.Market,
			liquidity: p.Liquidity,
		}
		// Cash carries no ref by design: a currency line's instrument id names
		// a settlement contract, not the currency, so binding by it would tie
		// dollars to whatever the broker settles them through.
		if p.Ref != "" && refSource != "" {
			sb.refSource = refSource
			sb.ref = p.Ref
		}
		result = append(result, sb)
	}
	return result, skips, syncErrors, nil
}

// upsertSyncedBalances resolves each balance to an asset and upserts holdings
// for the account. Resolution is by contract identity (external ref) first and
// by symbol otherwise, so a scam clone of a real ticker resolves to its own
// asset while cross-chain instances of the same asset collapse onto one
// asset_id.
//
// Positions are keyed by (asset, chain, liquidity), not by asset alone.
// Collapsing chains destroyed the only copy of where an amount sits: USDC on
// Base and USDC on Arbitrum became one row, summed across mismatched decimals
// (USDC is 6 on Ethereum and 18 on BSC) and stored at the largest scale seen.
// Liquidity is the same argument in time rather than space: staked ATOM and
// bank-balance ATOM are one asset on one chain, but only one of them can be
// spent today. Within one chain and one liquidity state, several addresses of
// the same wallet still merge — that is the same place, so quantities are
// summed as real amounts (raw / 10^decimals).
//
// syncedAssetIDs lists the assets whose holdings this sync actually wrote. It
// is what the caller prices afterwards: a provider quota is monthly, and
// re-pricing the whole catalogue on every sync spends it on data the sync did
// not touch.
//
// scope says what the fetch stage left unread. Only what it does not cover
// may be zeroed for being absent — see writeSyncedHoldings.
func (h *Handler) upsertSyncedBalances(ctx context.Context, account *entity.Account, balances []syncedBalance, scope removalScope) (syncResult, error) {
	var (
		assetsUpserted int32
		skipped        int32
		typeMismatched int32
		syncErrors     []string
	)
	byPosition := make(map[positionKey]*accumulated)
	// Insertion order, so a resync writes rows in a stable order and the legacy
	// row below is adopted by the first chain seen rather than by map luck.
	var order []positionKey

	for _, b := range balances {
		amt, ok := new(big.Int).SetString(strings.TrimSpace(b.amount), 10)
		if !ok {
			syncErrors = append(syncErrors, fmt.Sprintf("parse amount %q for %s", b.amount, b.symbol))
			continue
		}
		if amt.Sign() == 0 {
			continue
		}
		// The symbol is a label, the contract is the identity. A token whose
		// provider reported no symbol is still named by its address, so it gets a
		// label derived from that address and goes the same way as any other
		// contract: the catalogue binds the ref, and an unconfirmed contract lands
		// in a market of its own, so the made-up label cannot meet a real ticker.
		unnamed := strings.TrimSpace(b.symbol) == ""
		if unnamed {
			if sym, ok := contractDisplaySymbol(b.refSource, b.ref); ok {
				b.symbol, unnamed = sym, false
			}
		}
		// What is left unnamed has no on-chain contract to label it by. Dropping
		// it is a filter, not a failed observation — it costs the snapshot no
		// right to remove positions. Counting it as a failure did, and one such
		// balance on dev's 'hot' wallet kept the account from ever shedding a
		// position sold in July. It is counted in the response instead, so the
		// position does not vanish unseen.
		if unnamed && strings.TrimSpace(b.ref) == "" {
			h.log.Warn("skipping unidentifiable balance", "chain", b.chain, "amount", b.amount)
			skipped++
			continue
		}

		resolved, rerr := h.resolveSyncedAsset(ctx, b)
		if rerr != nil {
			if unnamed {
				// Named by neither symbol nor a ref the catalogue knows, and the
				// ref is not a contract a label can be derived from. The residual
				// risk is a pre-external-ref asset whose token stopped reporting
				// its symbol: it would resolve by symbol and no longer can, so its
				// row may be zeroed while still held.
				h.log.Warn("skipping unidentifiable balance",
					"chain", b.chain, "ref_source", b.refSource, "ref", b.ref, "amount", b.amount, "error", rerr)
				skipped++
				continue
			}
			syncErrors = append(syncErrors, fmt.Sprintf("resolve asset %s: %v", b.symbol, rerr))
			continue
		}
		if resolved.created {
			assetsUpserted++
		}
		if resolved.typeMismatch {
			typeMismatched++
		}
		assetID, verdict := resolved.id, resolved.verdict

		qty := decimal.NewFromBigInt(amt, -intToI32(b.decimals)) // raw / 10^decimals
		key := positionKey{assetID: assetID, chain: b.chain, liquidity: b.liquidity}
		// The chain's own coin: on a chain, and behind no contract.
		native := b.chain != "" && b.ref == ""
		if entry, ok := byPosition[key]; ok {
			entry.qty = entry.qty.Add(qty)
			if native {
				entry.nativeQty = entry.nativeQty.Add(qty)
				entry.hasNative = true
			} else {
				entry.mirrored = append(entry.mirrored, b.ref)
			}
			if b.decimals > entry.decimals {
				entry.decimals = b.decimals
			}
			entry.excluded = entry.excluded || scamfilter.Quarantines(scamfilter.Verdict(verdict))
			entry.holderFlagged = entry.holderFlagged || b.holderFlagged
		} else {
			entry := &accumulated{
				qty:           qty,
				decimals:      b.decimals,
				excluded:      scamfilter.Quarantines(scamfilter.Verdict(verdict)),
				holderFlagged: b.holderFlagged,
			}
			if native {
				entry.nativeQty, entry.hasNative = qty, true
			} else if b.ref != "" {
				entry.mirrored = []string{b.ref}
			}
			byPosition[key] = entry
			order = append(order, key)
		}
	}

	// A contract balance that landed on the same (asset, chain) as the coin is
	// dropped, and the coin stands. Not counted as a sync error on purpose: the
	// position is not missing from the snapshot — its value is already in it,
	// once — so this must not withhold the removal of positions that really are
	// gone. Known mirrors never get here (isNativeMirror); this catches the
	// ones nobody has listed yet, and the log names the contract to list.
	for _, key := range order {
		entry := byPosition[key]
		if !entry.hasNative || len(entry.mirrored) == 0 {
			continue
		}
		dropped := entry.qty.Sub(entry.nativeQty)
		entry.qty = entry.nativeQty
		h.log.Warn("contract balance mirrors the native coin and was not added to it",
			"account_id", account.ID,
			"chain", key.chain,
			"asset_id", key.assetID,
			"contracts", strings.Join(entry.mirrored, ","),
			"dropped_quantity", dropped.String())
	}

	// A balance that failed to parse or to resolve is a position this snapshot
	// cannot speak for, and nothing here says which row it would have been.
	scopedFailures := !scope.all && len(syncErrors) == 0
	complete := scopedFailures

	var withheld map[assetChain]bool
	if complete && len(scope.refused) > 0 {
		var werr error
		if withheld, werr = h.withheldPositions(ctx, scope.refused); werr != nil {
			complete = false
			scopedFailures = false
			syncErrors = append(syncErrors, fmt.Sprintf("refused positions not located, removal withheld: %v", werr))
		}
	}

	// Build existing holdings map for this account
	// Every existing row, not one page: a holding missed here is not adopted but
	// created again, so an unpaged read turns into a duplicated position rather
	// than a missing one.
	existingHoldings, err := h.allHoldings(ctx, ListHoldingsOpts{AccountID: account.ID})
	if err != nil {
		return syncResult{}, toConnectError(err)
	}
	// A failed chain is scoped only under the exact name the account's rows
	// carry. Any other spelling — empty, an unmapped alias, a case variant
	// typed into the config — would protect nothing and zero the rows it
	// meant. A correctly spelled chain that never held anything here looks the
	// same and withholds everything too, which is the old behaviour.
	if complete {
		if chain, ok := unrecordedChain(scope.chains, existingHoldings); ok {
			complete = false
			syncErrors = append(syncErrors, fmt.Sprintf("chain %q failed and no position here is recorded under that name, so its rows cannot be told apart: removal withheld", chain))
		}
	}

	holdingByPosition := make(map[positionKey]*entity.Holding, len(existingHoldings))
	// Rows written before positions carried a chain or a liquidity state: one
	// summed row per asset, both fields empty. The first position of that asset
	// adopts the row instead of leaving it beside the new ones, where it would
	// double the holding until someone deleted it by hand. Adoption keeps the
	// row's id, provenance, portfolio assignment and manual excluded override.
	//
	// Provenance is deliberately NOT a filter here. Before positions had
	// dimensions, sync updated whatever row it found for the asset — including
	// an imported one — so an imported ATOM position was refreshed in place.
	// Adopting only sync-written rows looked tidier and doubled that position on
	// the first resync: caught on dev, where an llm_import row of 66.54 ATOM sat
	// beside a freshly synced 21.84 liquid + 45.00 staked.
	//
	// A row marked by hand on a then manual account is adopted too, when it is
	// the asset's only row here: see soleMarkedRow.
	legacyByAsset := make(map[string][]*entity.Holding)
	rowsOf := make(map[string]int, len(existingHoldings))
	for _, hld := range existingHoldings {
		rowsOf[hld.AssetID]++
	}
	for _, hld := range existingHoldings {
		key := positionKey{assetID: hld.AssetID, chain: hld.Chain, liquidity: hld.Liquidity}
		holdingByPosition[key] = hld
		_, reported := byPosition[key]
		if hld.Chain == "" && hld.Liquidity == "" || !reported && soleMarkedRow(hld, rowsOf[hld.AssetID]) {
			legacyByAsset[hld.AssetID] = append(legacyByAsset[hld.AssetID], hld)
		}
	}

	// An empty result from a provider that reported no error is the one case
	// where "gone" and "not answered" are impossible to tell apart, and reading
	// it as an emptied account would wipe the whole snapshot in one sync. Say so
	// instead: the rows survive, and the caller learns why they were left alone.
	//
	// An empty snapshot has two causes with the same remedy for the rows and
	// different ones for the operator: the provider returned nothing, or all it
	// returned was unidentifiable and counted in skipped. The message names which.
	if complete && len(order) == 0 {
		if untouched := countSyncWritten(existingHoldings); untouched > 0 {
			complete = false
			cause := "provider returned no positions"
			if skipped > 0 {
				cause = fmt.Sprintf("provider returned no identifiable positions (%d skipped as unidentifiable)", skipped)
			}
			syncErrors = append(syncErrors, fmt.Sprintf(
				"%s: %d synced holding(s) left untouched rather than zeroed", cause, untouched))
		}
	}

	confirmed := h.reconfirmVanished(ctx, account.ID, existingHoldings, byPosition, scope)

	// Every row of the new snapshot is written in one transaction. A sync does
	// not add positions, it replaces the picture of an account, and half a
	// picture is not a smaller truth — it is a total that looks whole and is
	// wrong. A row that fails therefore aborts the set instead of being
	// collected into syncErrors: the account keeps the snapshot it had, which
	// is coherent, rather than a mix of two syncs.
	plan := writePlan{
		order:             order,
		byPosition:        byPosition,
		holdingByPosition: holdingByPosition,
		legacyByAsset:     legacyByAsset,
		existing:          existingHoldings,
		zeroVanished:      complete,
		scopedFailures:    scopedFailures,
		confirmed:         confirmed,
		failedChains:      scope.chains,
		withheld:          withheld,
		partial:           len(scope.chains) > 0 || len(scope.refused) > 0,
		accountID:         account.ID,
	}
	result := syncResult{assetsUpserted: assetsUpserted, skipped: skipped, typeMismatched: typeMismatched, syncErrors: syncErrors}
	var released int32
	err = h.store.InHoldingsTx(ctx, func(w HoldingWriter) error {
		written, werr := h.writeSyncedHoldings(ctx, w, plan)
		result.holdingsUpserted = written.holdingsUpserted
		result.holdingsZeroed = written.holdingsZeroed
		result.syncedAssetIDs = written.syncedAssetIDs
		released = written.holdingsReleased
		return werr
	})
	if err != nil {
		return syncResult{}, toConnectError(err)
	}
	// A release makes the total grow on its own, which is the one direction a
	// number must never move unexplained.
	if released > 0 {
		h.log.Info("sync released holdings whose quarantine verdict is gone",
			"account_id", account.ID, "released", released)
	}

	return result, nil
}

// soleMarkedRow reports whether hld is a position its owner marked by hand
// (liquid, locked) that no sync has written, and the only one of its asset on
// the account. The source's answer for the asset is then the same money, as far
// as mayBecome allows, and the row takes the source's amount and state; a liquid
// mark is not kept when the source gives none, since it described an amount that
// is now replaced.
//
// A row a sync has written is left out: it is a state of its own, and when the
// answer could not read it, another state taking it over would lose its amount.
//
// With several rows nothing says which one the answer is, and every row not
// adopted stays in the sums beside it: doubledRows names them to the owner.
func soleMarkedRow(hld *entity.Holding, rowsOfAsset int) bool {
	return rowsOfAsset == 1 && !hld.Swept() && hld.Chain == "" && hld.Liquidity != entity.LiquidityUnknown
}

// mayBecome reports whether a position in the given state may take the row over.
// A row with no mark, or a liquid one, is the balance any source reads. Money
// marked locked (or staked, unbonding, vesting) is not in the balance of a source
// that says liquid or nothing: an exchange read on spot does not see its term
// products. Only the same state named by the source is the same money; otherwise
// the row stays beside it and doubledRows names it to the owner.
func mayBecome(hld *entity.Holding, state entity.Liquidity) bool {
	return hld.Liquidity == entity.LiquidityUnknown || hld.Liquidity == entity.LiquidityLiquid || hld.Liquidity == state
}

// chainVerdict is what one wallet sync can say about each chain: the ones that
// failed whole, and the ones that positively answered.
type chainVerdict struct {
	failed   map[string]string
	answered []string
	// refused are single positions the reader could not read on chains that
	// answered; unscoped is an error that names neither chain nor position.
	refused  []*entity.EntryError
	unscoped bool
	// confirm is nil when the syncer cannot be asked about named contracts.
	confirm confirmFunc
	// asked is the account's own chain list, nil on auto-discovery.
	asked []string
}

// answeredChains is the chains this sync has positive evidence for: the ones
// the account names explicitly (they were asked, and did not fail), the ones
// that returned a balance, and the ones the syncer reports as answered — the
// only evidence there is for a chain that answered empty on auto-discovery
// (personal-uvbn). Not "every chain that did not fail": an account on
// auto-discovery is asked about whatever the discovery answered with, and a
// discovery call that hiccups falls back to one chain without an error — a
// dead chain nobody asked would read as a chain that answered, and its run
// would be erased by the very silence it exists to count.
func answeredChains(configured []string, balances []entity.WalletBalance, failed map[string]string, reported []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(chain string) {
		if chain == "" || seen[chain] {
			return
		}
		if _, f := failed[chain]; f {
			return
		}
		seen[chain] = true
		out = append(out, chain)
	}
	for _, c := range configured {
		add(c)
	}
	for _, b := range balances {
		add(b.Chain)
	}
	for _, c := range reported {
		add(c)
	}
	return out
}

// syncResult is what one SyncAccount write produced, reported back to the
// caller: positions written, positions zeroed because the provider no longer
// reports them, the assets to re-price, and the non-fatal errors met on the way.
type syncResult struct {
	assetsUpserted   int32
	holdingsUpserted int32
	holdingsZeroed   int32
	syncedAssetIDs   []string
	syncErrors       []string
	// skipped counts balances dropped as unidentifiable. They do not withhold
	// removal (see upsertSyncedBalances); the count is what keeps them seen.
	skipped int32
	// typeMismatched counts positions written to an asset of another type
	// than the source declared (see resolvedAsset).
	typeMismatched int32
}

// countSyncWritten counts the rows a sync is allowed to zero, adopted ones
// included (see entity.Holding.Swept).
func countSyncWritten(holdings []*entity.Holding) int {
	n := 0
	for _, hld := range holdings {
		if hld.Swept() && !hld.Amount.IsZero() {
			n++
		}
	}
	return n
}

// writePlan is what upsertSyncedBalances resolved before touching the database:
// the positions to write, in insertion order, and the rows already on the
// account that they map onto.
type writePlan struct {
	order             []positionKey
	byPosition        map[positionKey]*accumulated
	holdingByPosition map[positionKey]*entity.Holding
	legacyByAsset     map[string][]*entity.Holding
	// existing is every row the account already had, needed whole because the
	// rows this snapshot does NOT contain are as much a part of it as the ones
	// it does.
	existing []*entity.Holding
	// zeroVanished says the snapshot is trustworthy enough to remove with: no
	// unplaceable failure, no unresolved balance, not empty. See writeSyncedHoldings.
	zeroVanished bool
	// scopedFailures says every failure this sync reported was scoped to a
	// chain or refused contract, with no unscoped error, parse or asset-lookup
	// failure, or unlocatable refusal. Only then may a pool of a named
	// (asset, chain) absent from a partial snapshot be zeroed.
	scopedFailures bool
	// confirmed is what the source, asked by name, said about rows the snapshot
	// did not contain. It outranks zeroVanished either way: that is a
	// statement, not an inference from silence.
	confirmed map[string]confirmation
	// failedChains and withheld are what it still may not remove: every row on
	// a chain that failed, and the positions a refused entry stands for.
	failedChains map[string]string
	withheld     map[assetChain]bool
	// partial says some failure was scoped. A row with no chain cannot be
	// matched to a failed chain or a refused contract, so it is withheld then.
	partial   bool
	accountID string
}

// writtenSnapshot is what one transactional write of a snapshot produced.
type writtenSnapshot struct {
	holdingsUpserted int32
	holdingsZeroed   int32
	// holdingsReleased counts exclusions this sync lifted because the verdict
	// behind them is gone. It changes the total, so it is logged rather than
	// left to be inferred from a number that grew.
	holdingsReleased int32
	syncedAssetIDs   []string
}

// writeSyncedHoldings applies the plan through w, which is transactional: it
// runs whole or not at all. A retried transaction re-runs it from the plan, so
// it must not mutate one.
func (h *Handler) writeSyncedHoldings(ctx context.Context, w HoldingWriter, plan writePlan) (written writtenSnapshot, err error) {
	// Adoption consumes from legacyByAsset, so a retried transaction must start
	// from the same list rather than one the previous attempt already drained.
	legacyByAsset := make(map[string][]*entity.Holding, len(plan.legacyByAsset))
	for assetID, rows := range plan.legacyByAsset {
		legacyByAsset[assetID] = slices.Clone(rows)
	}

	// Which existing rows this snapshot spoke for. Adoption decides some of them
	// here rather than in the plan, so the vanished set can only be known after
	// the write loop has run.
	refreshed := make(map[string]struct{}, len(plan.existing))
	// One instant per snapshot: it is one observation of the account.
	syncedAt := time.Now()

	// First: see HoldingWriter.LockAccountPortfolio.
	portfolioID, err := w.LockAccountPortfolio(ctx, plan.accountID)
	if err != nil {
		return writtenSnapshot{}, err
	}

	for _, key := range plan.order {
		entry := plan.byPosition[key]
		assetID := key.assetID
		decimals := intToU32(entry.decimals)
		// holdings.amount is NUMERIC: store the merged quantity as a raw integer at the
		// holding's decimals scale (exact — qty has at most `decimals` fractional digits).
		amount := entry.qty.Shift(intToI32(entry.decimals))

		existing, ok := plan.holdingByPosition[key]
		adopted := false
		// A row on this chain written before its adapter stamped liquidity, or
		// after it stopped, is the same whole balance the position now reports
		// with the other stamp. The reader behind an account can change between
		// syncs (a lapsed key falls through to another provider), so either
		// side may hold a row the other does not name. Left beside it, the two
		// would double the position until a complete snapshot zeroed the old
		// one, and a partial one never would.
		if !ok && key.chain != "" {
			if counterpart, found := counterpartKey(key); found {
				if _, claimed := plan.byPosition[counterpart]; !claimed {
					existing, ok = plan.holdingByPosition[counterpart]
					adopted = ok
				}
			}
		}
		// A frozen pool written before Subscan stamped it locked carried the
		// unstamped liquidity, the same field a whole balance uses. It is the
		// old name of this pool, so adopt it rather than leave it beside the
		// locked row. The old row is adopted only when this snapshot names no
		// unstamped whole balance for the asset and chain, and either names no
		// liquid position there or that liquid position already has a row of
		// its own; in the other cases the unstamped row is the whole balance
		// the liquid position adopts as its counterpart.
		if !ok && key.chain != "" && key.liquidity == entity.LiquidityLocked {
			whole := positionKey{assetID: assetID, chain: key.chain}
			liquid := positionKey{assetID: assetID, chain: key.chain, liquidity: entity.LiquidityLiquid}
			_, namesWhole := plan.byPosition[whole]
			_, namesLiquid := plan.byPosition[liquid]
			_, hasLiquidRow := plan.holdingByPosition[liquid]
			if !namesWhole && (!namesLiquid || hasLiquidRow) {
				if candidate, found := plan.holdingByPosition[whole]; found {
					if _, claimed := refreshed[candidate.ID]; !claimed {
						existing, ok, adopted = candidate, true, true
					}
				}
			}
		}
		if !ok {
			if legacy := legacyByAsset[assetID]; len(legacy) > 0 && mayBecome(legacy[0], key.liquidity) {
				existing, ok, adopted = legacy[0], true, true
				legacyByAsset[assetID] = legacy[1:]
			}
		}

		if ok {
			// Update existing holding: only refresh amount/decimals (and the
			// chain when adopting a pre-chain row); never touch portfolio assignment.
			existing.Amount = amount
			existing.Decimals = decimals
			existing.SyncedAt = &syncedAt
			fields := []string{"amount", "decimals", "synced_at"}
			if adopted {
				existing.Chain = key.chain
				existing.Liquidity = key.liquidity
				fields = append(fields, "chain", "liquidity")
			}
			// A verdict that quarantines reaches rows that already exist, not
			// only new ones: an impostor is usually unmasked after its position
			// has been syncing for a while (personal-go65 — the ticker collision
			// is only visible once the real asset is listed).
			//
			// And it lets go when the verdict does. The flag used to be raised
			// and never lowered, so an asset repaired back to legit left its
			// holding invisible: the genuine AAVE position stayed out of a
			// portfolio that had just been fixed precisely so its number would be
			// true (personal-8gu1). What made lowering unsafe was that the flag
			// did not say who set it; now it does, and only the machine's own
			// exclusions are lifted here. A person's exclusion stands; a person's
			// re-inclusion does not: an included row carries no author (see
			// entity.Holding.SetExcluded), so a quarantining verdict excludes it
			// again on the next sync.
			//
			// A machine exclusion whose reason changed is re-authored, so the
			// row names the reason that holds it now: a provider flag lifted
			// under a standing verdict must not leave "provider" behind.
			switch want := entry.exclusion(); {
			case want != entity.ExclusionUnrecorded && !existing.Excluded():
				existing.SetExcluded(true, want)
				fields = append(fields, "excluded", "excluded_source")
			case want != entity.ExclusionUnrecorded && existing.ExcludedByMachine() && existing.ExcludedSource() != want:
				existing.SetExcluded(true, want)
				fields = append(fields, "excluded_source")
			case want == entity.ExclusionUnrecorded && existing.ReleasableBySync():
				existing.SetExcluded(false, entity.ExclusionUnrecorded)
				fields = append(fields, "excluded", "excluded_source")
				written.holdingsReleased++
			}
			if _, err := w.UpdateHolding(ctx, existing, fields); err != nil {
				return writtenSnapshot{}, fmt.Errorf("update holding for asset %s: %w", assetID, err)
			}
			refreshed[existing.ID] = struct{}{}
		} else {
			// Create new holding in the account's portfolio as of this transaction.
			// A scam/impersonation verdict on the asset excludes the new holding
			// from the sums; the position still syncs (no frozen holding), it is
			// just quarantined. Existing rows are handled in the branch above.
			created := &entity.Holding{
				AssetID:     assetID,
				AccountID:   plan.accountID,
				PortfolioID: portfolioID,
				Amount:      amount,
				Decimals:    decimals,
				Chain:       key.chain,
				Liquidity:   key.liquidity,
				SyncedAt:    &syncedAt,
			}
			if err := created.StampSource(entity.SourceSync); err != nil {
				return writtenSnapshot{}, fmt.Errorf("create holding for asset %s: %w", assetID, err)
			}
			if want := entry.exclusion(); want != entity.ExclusionUnrecorded {
				created.SetExcluded(true, want)
			}
			_, err := w.CreateHolding(ctx, created)
			if err != nil {
				return writtenSnapshot{}, fmt.Errorf("create holding for asset %s: %w", assetID, err)
			}
		}
		written.holdingsUpserted++
		written.syncedAssetIDs = append(written.syncedAssetIDs, assetID)
	}

	// A sync is a snapshot, not an append. Until now it only ever wrote the rows
	// the provider returned, so a position that stopped being returned — sold,
	// moved out, or newly rejected by a spam filter — kept its last amount
	// forever. That is worse than never filtering it: an untouched row looks like
	// a live position that merely stopped moving, and nothing distinguishes the
	// two. Observed on dev 2026-08-02: 563.99 USDT sold on 2026-07-07 still
	// counted as $564 of a $6917 portfolio, and no amount of resyncing removed it.
	//
	// Zero rather than delete: the row keeps its id, provenance and history, falls
	// out of every sum, and a later sync that sees the position again refreshes it
	// in place. Only swept rows are eligible — an imported or manual position no
	// sync has ever written is the user's claim, not the provider's to erase.
	//
	// plan.zeroVanished says the snapshot answered whole enough to infer
	// absence: no unscoped error, no parse or asset-lookup failure, every
	// failed chain matched to its rows, every refused contract located, and a
	// non-empty answer. A row the source said is still held, on a chain this
	// account reads, is never zeroed, and one it confirmed to the unit is
	// stamped as synced. Scoped failures still withhold their own chain or
	// asset/chain through plan.withholds. When plan.zeroVanished is false, only
	// a confirmed zero may remove a row, except that a pool of a named (asset,
	// chain) is zeroed when every failure was scoped (plan.scopedFailures);
	// rows without a chain are never zeroed by that rule.
	named := make(map[assetChain]bool, len(plan.order))
	for _, key := range plan.order {
		named[assetChain{key.assetID, key.chain}] = true
	}
	for _, hld := range plan.existing {
		if _, ok := refreshed[hld.ID]; ok {
			continue
		}
		if !hld.Swept() || hld.Amount.IsZero() {
			continue
		}
		switch plan.confirmed[hld.ID] {
		case confirmedZero:
		case confirmedAmount:
			// This sync did read the amount, only not from the listing. Left
			// unstamped, the row would date the total by the last listing that
			// could read the token. Not added to syncedAssetIDs: nothing about
			// it changed, so no price is asked for.
			hld.SyncedAt = &syncedAt
			if _, err := w.UpdateHolding(ctx, hld, []string{"synced_at"}); err != nil {
				return writtenSnapshot{}, fmt.Errorf("stamp confirmed holding %s: %w", hld.ID, err)
			}
			written.holdingsUpserted++
			continue
		case confirmedOther:
			continue
		case unconfirmed:
			if plan.withholds(hld) {
				continue
			}
			if !plan.zeroVanished {
				if hld.Chain == "" || !plan.scopedFailures || !named[assetChain{hld.AssetID, hld.Chain}] {
					continue
				}
			}
		}
		hld.Amount = decimal.Zero
		hld.SyncedAt = &syncedAt
		if _, err := w.UpdateHolding(ctx, hld, []string{"amount", "synced_at"}); err != nil {
			return writtenSnapshot{}, fmt.Errorf("zero vanished holding %s: %w", hld.ID, err)
		}
		// Deliberately not added to syncedAssetIDs: a zero position needs no
		// price, and the provider quota is monthly.
		written.holdingsZeroed++
	}

	return written, nil
}

// resolveSyncedAsset resolves (creating when needed) the asset for one synced
// balance through the MarketData service. A balance that carries an external
// ref is resolved by that identity first, so a token is matched by its contract
// before its symbol and cross-chain instances of the same asset collapse onto
// one asset_id. A broker instrument is the same mechanism in a different
// namespace: the FIGI is the only honest identity a broker line has, since its
// ticker field frequently holds an ISIN.
//
// Type and market come from the balance rather than being assumed. They were
// hardcoded to cryptocurrency while every source was a chain or an exchange,
// and a share resolved that way would be created — or found — as a crypto asset
// with the same ticker.
//
// The catalogue may answer with an asset of another type than the balance
// declared: a ref bound under the old classification, or a symbol it holds
// under another type. The asset keeps its type and the mismatch is reported,
// never repaired here.
func (h *Handler) resolveSyncedAsset(ctx context.Context, b syncedBalance) (resolvedAsset, error) {
	msg := &apiv1.FindOrCreateAssetRequest{
		Symbol: b.symbol,
		// The enum values are shared with entity.AssetType by construction; see
		// the conversion in marketdata's handler.
		Type:             apiv1.AssetType(b.assetType),
		ProviderSpam:     b.providerSpam,
		ContractVerified: b.contractVerified,
	}
	if b.verdictProvider != "" {
		provider, blacklisted := b.verdictProvider, b.blacklisted
		msg.VerdictProvider = &provider
		msg.ProviderBlacklisted = &blacklisted
	}
	if b.name != "" {
		msg.Name = &b.name
	}
	// Sent when the source named one, and only then. A chain reader names none,
	// so MarketData derives "crypto" as it always did; a broker names one on
	// every line, including cash — where it spells out the same "forex" the
	// type implies. What must never happen is this end inventing a venue: a
	// stock, a bond or a fund has no implied market and is refused without one,
	// which is the refusal that keeps a guessed listing out of the catalogue.
	if b.market != "" {
		market := b.market
		msg.Market = &market
	}
	if b.refSource != "" && b.ref != "" {
		source, ref := b.refSource, b.ref
		msg.ExternalRefSource = &source
		msg.ExternalRef = &ref
	}

	// The ref is what the provider reported for this position, so the sync
	// may bind it (middleware.WithSyncAuthority).
	resp, err := h.mdClient.FindOrCreateAsset(middleware.WithSyncAuthority(ctx), connect.NewRequest(msg))
	if err != nil {
		return resolvedAsset{}, err
	}
	a := resp.Msg.Asset
	if a == nil {
		return resolvedAsset{}, fmt.Errorf("marketdata returned no asset for %s", b.symbol)
	}
	// An unspecified type is resolved as cryptocurrency, as MarketData does.
	declared := msg.Type
	if declared == apiv1.AssetType_ASSET_TYPE_UNSPECIFIED {
		declared = apiv1.AssetType_ASSET_TYPE_CRYPTOCURRENCY
	}
	return resolvedAsset{
		id:           a.Id,
		created:      resp.Msg.Created,
		verdict:      a.GetIdentityVerdict(),
		typeMismatch: a.Type != apiv1.AssetType_ASSET_TYPE_UNSPECIFIED && a.Type != declared,
	}, nil
}

// resolvedAsset is what the catalogue answered for one synced balance.
type resolvedAsset struct {
	id      string
	created bool
	verdict string
	// typeMismatch: the asset's type is not the one the balance declared.
	typeMismatch bool
}

// contractDisplaySymbol labels a token the provider reported without a symbol,
// from its contract alone: the same contract always gets the same label, and it
// is short enough to read in a list. It is display only — identity is the
// contract, which the ref carries. Only an on-chain contract qualifies: that is
// the namespace in which an unconfirmed ref gets a market of its own, so two
// labels can never collide on (symbol, market, type). A broker or provider id
// shares the global market and is not labelled this way.
func contractDisplaySymbol(refSource, ref string) (string, bool) {
	if _, ok := entity.ChainFromOnchainSource(refSource); !ok {
		return "", false
	}
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", false
	}
	const head, tail = 6, 4 // "0x" plus four hex digits, and the last four
	if len(ref) <= head+tail+2 {
		return ref, true
	}
	return ref[:head] + ".." + ref[len(ref)-tail:], true
}

// currentExclusion answers, for the given holdings, whether each is out of the
// sums now: excludedByCurrentVerdict over one batched verdict read. Without a
// market data client there is no verdict to read and the stored flag stands. A
// failed read fails the caller, as it fails a valuation.
func (h *Handler) currentExclusion(ctx context.Context, holdings []*entity.Holding) (func(*entity.Holding) bool, error) {
	assets, err := h.currentAssets(ctx, holdings)
	return assets.excluded, err
}

// heldAssets is what one catalogue read says of the assets of some holdings.
type heldAssets struct {
	// excluded is currentExclusion's answer for those holdings.
	excluded func(*entity.Holding) bool
	// symbols is by asset id. An asset only excluded holdings are in may lack one.
	symbols map[string]string
}

func (h *Handler) currentAssets(ctx context.Context, holdings []*entity.Holding) (heldAssets, error) {
	if h.mdClient == nil {
		return heldAssets{excluded: (*entity.Holding).Excluded}, nil
	}
	symbols := map[string]string{}
	quarantined, err := h.readQuarantine(ctx, holdings, func(a *apiv1.Asset) { symbols[a.GetId()] = a.GetSymbol() })
	if err != nil {
		return heldAssets{}, connect.NewError(connect.CodeInternal, fmt.Errorf("get asset verdicts: %w", err))
	}
	return heldAssets{symbols: symbols, excluded: func(hld *entity.Holding) bool {
		return excludedByCurrentVerdict(hld, quarantined)
	}}, nil
}

// assetQuarantine reads the current asset verdicts for a set of holdings. The
// holding flag is a materialized sync result and can lag a verdict written
// between syncs, so the current quarantine is derived from the asset itself.
// ListAssets is batched because the catalogue belongs to MarketDataService and
// may live in a different database.
func (h *Handler) assetQuarantine(ctx context.Context, holdings []*entity.Holding) (map[string]bool, error) {
	return h.readQuarantine(ctx, holdings, func(*apiv1.Asset) {})
}

// readQuarantine is assetQuarantine that also hands seen every asset it read.
func (h *Handler) readQuarantine(ctx context.Context, holdings []*entity.Holding, seen func(*apiv1.Asset)) (map[string]bool, error) {
	ids := make([]string, 0, len(holdings))
	asked := make(map[string]struct{}, len(holdings))
	for _, holding := range holdings {
		if holding.Excluded() && !releasableByVerdict(holding) {
			continue
		}
		if _, ok := asked[holding.AssetID]; ok {
			continue
		}
		asked[holding.AssetID] = struct{}{}
		ids = append(ids, holding.AssetID)
	}

	// Strict: a verdict not read would count a scam in the total, so any
	// failure, a stalled page included, fails the caller.
	quarantined := make(map[string]bool)
	err := assetread.Each(ctx, h.mdClient, ids, func(asset *apiv1.Asset) {
		seen(asset)
		if scamfilter.Quarantines(scamfilter.Verdict(asset.GetIdentityVerdict())) {
			quarantined[asset.GetId()] = true
		}
	})
	if err != nil {
		return nil, err
	}
	return quarantined, nil
}

// excludedByCurrentVerdict keeps a person's exclusion and derives the machine
// exclusion from the current asset verdict, including when a prior sync left a
// stale flag on the holding.
func excludedByCurrentVerdict(holding *entity.Holding, quarantined map[string]bool) bool {
	return quarantined[holding.AssetID] || holding.Excluded() && !releasableByVerdict(holding)
}

// releasableByVerdict reports whether the current verdict may lift the
// holding's exclusion: one the quarantine raised, or one with no recorded
// author on a row a sync wrote, which only a sync could have raised. With no
// author on a row made by hand, the exclusion is a person's. A provider's flag
// on the holder's wallet is not a verdict, so no verdict lifts it.
func releasableByVerdict(holding *entity.Holding) bool {
	switch holding.ExcludedSource() {
	case entity.ExcludedByQuarantine:
		return true
	case entity.ExclusionUnrecorded:
		return holding.Excluded() && holding.Source() == entity.SourceSync
	}
	return false
}

// --- Ledger ---

// ListLedger returns an account's ledger events with their legs. The list is
// scoped to the caller's accounts the way ListHoldings is, so a foreign or
// unknown account reads as an empty page rather than an error that confirms it
// exists. Raw source payloads stay server-side.
func (h *Handler) ListLedger(ctx context.Context, req *connect.Request[apiv1.ListLedgerRequest]) (*connect.Response[apiv1.ListLedgerResponse], error) {
	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}
	if req.Msg.AccountId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("account_id is required"))
	}
	payee, err := cleanPayee(req.Msg.GetPayee())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	opts := ListLedgerOpts{
		UserID:    user.ID,
		AccountID: req.Msg.AccountId,
		AssetID:   req.Msg.GetAssetId(),
		Payee:     payee,
		PageSize:  int(req.Msg.GetPageSize()),
		PageToken: req.Msg.GetPageToken(),
	}
	if req.Msg.ExecutedFrom != nil {
		opts.ExecutedFrom = req.Msg.ExecutedFrom.AsTime()
	}
	if req.Msg.ExecutedTo != nil {
		opts.ExecutedTo = req.Msg.ExecutedTo.AsTime()
	}

	toProto := ledgerEventToProto
	shared, err := h.store.SharedAccount(ctx, user.ID, req.Msg.AccountId)
	if err != nil {
		return nil, toConnectError(err)
	}
	if shared != nil {
		if opts.Payee != "" {
			return nil, errPayeeOfOwner
		}
		// Scoped by the portfolio as well as the account, so that an account moved
		// out of it since the check gives nothing.
		opts.UserID, opts.PortfolioID = "", shared.PortfolioID
		toProto = ledgerEventForGuest
	}

	events, nextPageToken, err := h.store.ListLedgerEvents(ctx, opts)
	if err != nil {
		return nil, toConnectError(err)
	}
	out := make([]*apiv1.LedgerEvent, 0, len(events))
	for _, e := range events {
		out = append(out, toProto(e))
	}
	return connect.NewResponse(&apiv1.ListLedgerResponse{Events: out, NextPageToken: nextPageToken}), nil
}

// --- Converters ---

func toConnectError(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return connect.NewError(connect.CodeNotFound, err)
	}
	if errors.Is(err, store.ErrInvalidArgument) {
		return connect.NewError(connect.CodeInvalidArgument, err)
	}
	if errors.Is(err, store.ErrConstraint) {
		return connect.NewError(connect.CodeFailedPrecondition, err)
	}
	if errors.Is(err, store.ErrAlreadyExists) {
		return connect.NewError(connect.CodeAlreadyExists, err)
	}
	return connect.NewError(connect.CodeInternal, err)
}

func portfolioFromProto(p *apiv1.Portfolio) *entity.Portfolio {
	result := &entity.Portfolio{
		ID:                 p.Id,
		UserID:             p.UserId,
		Name:               p.Name,
		ExcludedFromTotals: p.ExcludedFromTotals,
	}
	if p.Description != nil {
		result.Description = *p.Description
	}
	if p.Data != nil {
		result.Data = make(map[string]json.RawMessage)
		for k, v := range p.Data {
			if v != nil {
				result.Data[k] = v.Value
			}
		}
	}
	return result
}

func portfolioToProto(p *entity.Portfolio) *apiv1.Portfolio {
	result := &apiv1.Portfolio{
		Id:                 p.ID,
		UserId:             p.UserID,
		Name:               p.Name,
		ExcludedFromTotals: p.ExcludedFromTotals,
		Access:             accessLevelToProto(p.Access),
		OwnerName:          withoutAddress(p.OwnerName),
		CreatedAt:          timestamppb.New(p.CreatedAt),
		UpdatedAt:          timestamppb.New(p.UpdatedAt),
	}
	result.BudgetAmount, result.BudgetCurrencyAssetId = budgetToProto(p.Budget)
	if p.Description != "" {
		result.Description = &p.Description
	}
	if p.Data != nil {
		result.Data = make(map[string]*anypb.Any)
		for k, v := range p.Data {
			result.Data[k] = &anypb.Any{Value: v}
		}
	}
	return result
}

func holdingFromProto(h *apiv1.Holding) (*entity.Holding, error) {
	// Empty amount is treated as unset (zero) so partial updates that omit it still work;
	// a non-empty but malformed amount is rejected rather than silently coerced to zero.
	parsed := decimal.Zero
	if h.Amount != "" {
		var err error
		parsed, err = amount.Parse(h.Amount)
		if err != nil {
			return nil, fmt.Errorf("invalid amount %q: %w", h.Amount, err)
		}
	}
	if err := amount.CheckDecimals(h.Decimals); err != nil {
		return nil, err
	}
	// Provenance fields (source, import_id) are deliberately not mapped:
	// they are output-only and stamped by the server.
	result := &entity.Holding{
		ID:        h.Id,
		Amount:    parsed,
		Decimals:  h.Decimals,
		AssetID:   h.AssetId,
		AccountID: h.AccountId,
		Chain:     h.Chain,
		Liquidity: entity.Liquidity(h.Liquidity),
	}
	// The author is never taken from the wire; UpdateHolding stamps it.
	result.SetExcluded(h.Excluded, entity.ExclusionUnrecorded)
	if h.PortfolioId != nil {
		result.PortfolioID = *h.PortfolioId
	}
	return result, nil
}

func holdingToProto(h *entity.Holding) *apiv1.Holding {
	result := &apiv1.Holding{
		Id:        h.ID,
		Amount:    h.Amount.String(),
		Decimals:  h.Decimals,
		AssetId:   h.AssetID,
		AccountId: h.AccountID,
		Chain:     h.Chain,
		Liquidity: string(h.Liquidity),
		Excluded:  h.Excluded(),
		Source:    provenanceToProto(h.Source()),
		CreatedAt: timestamppb.New(h.CreatedAt),
		UpdatedAt: timestamppb.New(h.UpdatedAt),
	}
	if h.PortfolioID != "" {
		result.PortfolioId = &h.PortfolioID
	}
	if h.ImportID != "" {
		result.ImportId = &h.ImportID
	}
	if h.SyncedAt != nil {
		result.SyncedAt = timestamppb.New(*h.SyncedAt)
	}
	return result
}

func provenanceToProto(s entity.ProvenanceSource) apiv1.ProvenanceSource {
	switch s {
	case entity.SourceSync:
		return apiv1.ProvenanceSource_PROVENANCE_SOURCE_SYNC
	case entity.SourceManual:
		return apiv1.ProvenanceSource_PROVENANCE_SOURCE_MANUAL
	case entity.SourceLLMImport:
		return apiv1.ProvenanceSource_PROVENANCE_SOURCE_LLM_IMPORT
	default:
		return apiv1.ProvenanceSource_PROVENANCE_SOURCE_UNSPECIFIED
	}
}

func accountFromProto(a *apiv1.Account) *entity.Account {
	result := &entity.Account{
		ID:           a.Id,
		UserID:       a.UserId,
		Name:         a.Name,
		Type:         entity.AccountType(a.Type),
		Data:         a.Data,
		Capabilities: capabilitiesFromProto(a.Capabilities),
		SystemScopes: capabilitiesFromProto(a.SystemScopes),
	}
	if a.Description != nil {
		result.Description = *a.Description
	}
	if a.Disabled {
		// A marker: the store stamps its own clock, never the caller's.
		now := time.Now()
		result.DisabledAt = &now
	}
	if a.PortfolioId != nil {
		result.PortfolioID = *a.PortfolioId
	}
	return result
}

func accountToProto(a *entity.Account) *apiv1.Account {
	result := &apiv1.Account{
		Id:           a.ID,
		UserId:       a.UserID,
		Name:         a.Name,
		Type:         apiv1.AccountType(a.Type),
		Data:         maskSecrets(a.Data),
		Capabilities: capabilitiesToProto(a.Capabilities),
		SystemScopes: capabilitiesToProto(a.SystemScopes),
		CreatedAt:    timestamppb.New(a.CreatedAt),
		UpdatedAt:    timestamppb.New(a.UpdatedAt),
		Disabled:     a.Disabled(),
	}
	if a.Description != "" {
		result.Description = &a.Description
	}
	if a.PortfolioID != "" {
		result.PortfolioId = &a.PortfolioID
	}
	if a.DisabledAt != nil {
		result.DisabledAt = timestamppb.New(*a.DisabledAt)
	}
	return result
}

func capabilitiesFromProto(caps []string) []entity.AccountCapability {
	if len(caps) == 0 {
		return nil
	}
	result := make([]entity.AccountCapability, len(caps))
	for i, c := range caps {
		result[i] = entity.AccountCapability(c)
	}
	return result
}

func capabilitiesToProto(caps []entity.AccountCapability) []string {
	if len(caps) == 0 {
		return nil
	}
	result := make([]string, len(caps))
	for i, c := range caps {
		result[i] = string(c)
	}
	return result
}

// maskPrefix marks a secret value as masked in API responses; an incoming
// value with this prefix means "keep the stored secret".
const maskPrefix = "••••"

// providerDataKey names, in accounts.data, the adapter the account speaks
// through. It mirrors credentials.DataProviderKey, which this package does not
// import on purpose: a service here takes the interfaces it needs and knows
// nothing about who builds them.
const providerDataKey = "provider"

// nonSecretDataKeys are accounts.data keys that look secret-ish by name but
// are safe to return as is.
var nonSecretDataKeys = map[string]bool{
	providerDataKey: true,
	"address":       true,
	"addresses":     true,
	"chain":         true,
	"pro":           true,
}

// isSecretKey classifies accounts.data keys by name: anything containing
// key/secret/token/password is treated as a credential unless explicitly
// allowlisted. Fail-safe: an unknown provider's credential key gets masked
// without code changes.
func isSecretKey(key string) bool {
	if nonSecretDataKeys[key] {
		return false
	}
	k := strings.ToLower(key)
	for _, marker := range []string{"key", "secret", "token", "password"} {
		if strings.Contains(k, marker) {
			return true
		}
	}
	return false
}

// maskSecrets returns a copy of data with secret values replaced by
// maskPrefix+last4 (or just maskPrefix for short values). The input map is
// shared with the credentials resolver and must not be mutated.
func maskSecrets(data map[string]string) map[string]string {
	if data == nil {
		return nil
	}
	masked := make(map[string]string, len(data))
	for k, v := range data {
		if isSecretKey(k) {
			// last4 only when it reveals at most half of the secret
			if len(v) >= 8 {
				v = maskPrefix + v[len(v)-4:]
			} else {
				v = maskPrefix
			}
		}
		masked[k] = v
	}
	return masked
}

// splitChains splits a comma-separated chain string, defaulting to ["eth"] when empty.
func splitChains(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return []string{"eth"}
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ' ' })
	if len(parts) == 0 {
		return []string{"eth"}
	}
	result := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			result = append(result, p)
		}
	}
	return result
}

// walletAddresses is the account's list of addresses, or its single one.
func walletAddresses(account *entity.Account) []string {
	addresses := splitAddresses(account.Data["addresses"])
	if len(addresses) == 0 {
		if single := strings.TrimSpace(account.Data["address"]); single != "" {
			addresses = []string{single}
		}
	}
	return addresses
}

// splitAddresses reads the comma- or space-separated address list an account
// may carry instead of a single address. Unlike splitChains there is no default:
// an absent list means the account uses the single-address form.
func splitAddresses(raw string) []string {
	parts := strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ' ' })
	result := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			result = append(result, p)
		}
	}
	return result
}

// ledgerEventToProto leaves Raw out on purpose: the source payload can carry
// whatever the export had, and the API answers with the ledger, not the input.
func ledgerEventToProto(e *entity.LedgerEvent) *apiv1.LedgerEvent {
	out := &apiv1.LedgerEvent{
		Id:         e.ID,
		AccountId:  e.AccountID,
		Kind:       ledgerKindToProto[e.Kind],
		ExecutedAt: timestamppb.New(e.ExecutedAt),
		Source:     e.Source,
		CreatedAt:  timestamppb.New(e.CreatedAt),
		UpdatedAt:  timestamppb.New(e.UpdatedAt),
	}
	if e.ExternalRef != "" {
		out.ExternalRef = &e.ExternalRef
	}
	if e.ImportID != "" {
		out.ImportId = &e.ImportID
	}
	if e.PayerAssetID != "" {
		out.PayerAssetId = &e.PayerAssetID
	}
	// The expense classification is a column on the event, so the ledger read
	// shows it too: an unclassified event reads as UNSPECIFIED with no category.
	out.ExpenseKind = expenseKindToProto[e.ExpenseKind]
	if e.CategoryID != "" {
		out.CategoryId = &e.CategoryID
	}
	if e.Counterparty != "" {
		out.Counterparty = &e.Counterparty
	}
	if e.Payee != "" {
		out.Payee = &e.Payee
	}
	if e.Kind == entity.LedgerKindIncome {
		out.IncomeKind = incomeKindToProto[e.ReportedIncomeKind()]
	}
	for _, l := range e.Legs {
		out.Legs = append(out.Legs, &apiv1.LedgerLeg{
			Id:        l.ID,
			AssetId:   l.AssetID,
			Direction: ledgerDirectionToProto[l.Direction],
			Role:      ledgerRoleToProto[l.Role],
			Amount:    l.Amount.String(),
			Decimals:  l.Decimals,
			Chain:     l.Chain,
		})
	}
	return out
}

var ledgerKindToProto = map[entity.LedgerEventKind]apiv1.LedgerEventKind{
	entity.LedgerKindTrade:       apiv1.LedgerEventKind_LEDGER_EVENT_KIND_TRADE,
	entity.LedgerKindTransferIn:  apiv1.LedgerEventKind_LEDGER_EVENT_KIND_TRANSFER_IN,
	entity.LedgerKindTransferOut: apiv1.LedgerEventKind_LEDGER_EVENT_KIND_TRANSFER_OUT,
	entity.LedgerKindDeposit:     apiv1.LedgerEventKind_LEDGER_EVENT_KIND_DEPOSIT,
	entity.LedgerKindWithdrawal:  apiv1.LedgerEventKind_LEDGER_EVENT_KIND_WITHDRAWAL,
	entity.LedgerKindIncome:      apiv1.LedgerEventKind_LEDGER_EVENT_KIND_INCOME,
	entity.LedgerKindFee:         apiv1.LedgerEventKind_LEDGER_EVENT_KIND_FEE,
	entity.LedgerKindOpening:     apiv1.LedgerEventKind_LEDGER_EVENT_KIND_OPENING,
}

var incomeKindToProto = map[entity.IncomeKind]apiv1.IncomeKind{
	entity.IncomeCoupon:        apiv1.IncomeKind_INCOME_KIND_COUPON,
	entity.IncomeDividend:      apiv1.IncomeKind_INCOME_KIND_DIVIDEND,
	entity.IncomeInterest:      apiv1.IncomeKind_INCOME_KIND_INTEREST,
	entity.IncomeStakingReward: apiv1.IncomeKind_INCOME_KIND_STAKING_REWARD,
	entity.IncomeOther:         apiv1.IncomeKind_INCOME_KIND_OTHER,
	entity.IncomeTax:           apiv1.IncomeKind_INCOME_KIND_TAX,
}

var ledgerDirectionToProto = map[entity.LedgerDirection]apiv1.LedgerLegDirection{
	entity.LedgerIn:  apiv1.LedgerLegDirection_LEDGER_LEG_DIRECTION_IN,
	entity.LedgerOut: apiv1.LedgerLegDirection_LEDGER_LEG_DIRECTION_OUT,
}

var ledgerRoleToProto = map[entity.LedgerRole]apiv1.LedgerLegRole{
	entity.LedgerRolePrincipal: apiv1.LedgerLegRole_LEDGER_LEG_ROLE_PRINCIPAL,
	entity.LedgerRoleCounter:   apiv1.LedgerLegRole_LEDGER_LEG_ROLE_COUNTER,
	entity.LedgerRoleFee:       apiv1.LedgerLegRole_LEDGER_LEG_ROLE_FEE,
	entity.LedgerRoleIncome:    apiv1.LedgerLegRole_LEDGER_LEG_ROLE_INCOME,
}

// protoLedgerKind and its siblings invert the maps above; an unknown or
// unspecified value comes back as "" and fails entity validation.
func protoLedgerKind(k apiv1.LedgerEventKind) entity.LedgerEventKind {
	for e, p := range ledgerKindToProto {
		if p == k {
			return e
		}
	}
	return ""
}

func protoIncomeKind(k apiv1.IncomeKind) entity.IncomeKind {
	for e, p := range incomeKindToProto {
		if p == k {
			return e
		}
	}
	return ""
}

func protoLedgerDirection(d apiv1.LedgerLegDirection) entity.LedgerDirection {
	for e, p := range ledgerDirectionToProto {
		if p == d {
			return e
		}
	}
	return ""
}

func protoLedgerRole(r apiv1.LedgerLegRole) entity.LedgerRole {
	for e, p := range ledgerRoleToProto {
		if p == r {
			return e
		}
	}
	return ""
}
