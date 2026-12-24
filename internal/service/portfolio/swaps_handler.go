package portfolio

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/store"
)

// WithSwapSearch returns a new Handler that looks for swaps across chains among
// the outflows, or does not. It does by default.
func (h *Handler) WithSwapSearch(on bool) *Handler {
	copied := h.clone()
	copied.swapSearchOff = !on
	return copied
}

// swapSearch is what a search found, with what it takes to serve it.
type swapSearch struct {
	swaps    []swap
	accounts map[string]string // names by id
	assets   map[string]*apiv1.Asset
}

// searchSwaps looks for swaps among the user's outflows of [from, to), wherever
// the arrival landed: money that came to an account outside the totals is still
// the owner's. Outflows just outside the period compete for the arrivals too, so
// a pair does not depend on where the period is cut. within, unless nil, keeps
// both sides to those accounts.
func (h *Handler) searchSwaps(ctx context.Context, userID string, within *AccountSet, quoteAssetID string, own addresses, from, to time.Time, asked string) (swapSearch, error) {
	opts := ListLedgerOpts{
		UserID: userID, In: within, Outflows: true, ExcludeCounterparties: sortedKeys(own.own), ExcludeUnclassifiedTo: sortedKeys(own.others),
		ExecutedFrom: from.Add(-swapWindow), ExecutedTo: to.Add(swapWindow), PageSize: maxImportBatch,
	}
	outflows, err := h.allLedgerEvents(ctx, opts)
	if err != nil {
		return swapSearch{}, toConnectError(err)
	}
	opts.Outflows, opts.Kind, opts.ExecutedTo = false, entity.LedgerKindTransferIn, opts.ExecutedTo.Add(swapWindow)
	arrivals, err := h.allLedgerEvents(ctx, opts)
	if err != nil {
		return swapSearch{}, toConnectError(err)
	}
	// A wallet's ledger is mostly spam: only what is in the right place at the
	// right time is worth loading assets and prices for.
	near := map[string]bool{}
	for _, out := range outflows {
		for _, in := range arrivals {
			if mayAnswer(out, in) {
				near[out.ID], near[in.ID] = true, true
			}
		}
	}
	out := swapSearch{assets: map[string]*apiv1.Asset{}}
	outflows = slices.DeleteFunc(outflows, func(e *entity.LedgerEvent) bool {
		return !near[e.ID] && e.ArrivalEventID == "" && !arrivalLost(e)
	})
	arrivals = slices.DeleteFunc(arrivals, func(e *entity.LedgerEvent) bool { return !near[e.ID] })
	if len(outflows) == 0 {
		return out, nil
	}
	var assetIDs []string
	for _, e := range slices.Concat(outflows, arrivals) {
		for _, l := range e.Legs {
			assetIDs = append(assetIDs, l.AssetID)
		}
	}
	if out.assets, err = h.assetsByID(ctx, assetIDs); err != nil {
		return swapSearch{}, err
	}
	first, _ := eventSpan(outflows)
	prices, err := h.spendingPricesOf(ctx, out.assets, quoteAssetID, first)
	if err != nil {
		return swapSearch{}, err
	}
	out.swaps = slices.DeleteFunc(findSwaps(outflows, arrivals, out.assets, prices, asked), func(s swap) bool {
		return s.out.ExecutedAt.Before(from) || !s.out.ExecutedAt.Before(to)
	})
	accounts, err := h.allAccountsOf(ctx, userID)
	if err != nil {
		return swapSearch{}, toConnectError(err)
	}
	out.accounts = make(map[string]string, len(accounts))
	for _, a := range accounts {
		out.accounts[a.ID] = a.Name
	}
	return out, nil
}

// ListSwapCandidates lists the outflows that may have come back to the caller on
// another chain, each with the arrivals that may answer it.
func (h *Handler) ListSwapCandidates(ctx context.Context, req *connect.Request[apiv1.ListSwapCandidatesRequest]) (*connect.Response[apiv1.ListSwapCandidatesResponse], error) {
	user, err := h.spendingCaller(ctx)
	if err != nil {
		return nil, err
	}
	if req.Msg.From == nil || req.Msg.To == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("from and to are required"))
	}
	from, to := req.Msg.From.AsTime(), req.Msg.To.AsTime()
	if !from.Before(to) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("from must be before to"))
	}
	quoteAssetID, err := h.displayAsset(ctx, req.Msg.GetQuoteAssetId())
	if err != nil {
		return nil, err
	}
	resp := &apiv1.ListSwapCandidatesResponse{QuoteAssetId: quoteAssetID, ValueDecimals: incomeValueDecimals, SearchEnabled: !h.swapSearchOff}
	if h.swapSearchOff {
		return connect.NewResponse(resp), nil
	}
	own, gaps, err := h.ownerAddresses(ctx, user.ID)
	if err != nil {
		return nil, err
	}
	found, err := h.searchSwaps(ctx, user.ID, nil, quoteAssetID, own, from, to, "")
	if err != nil {
		return nil, err
	}
	for _, s := range found.swaps {
		resp.Candidates = append(resp.Candidates, found.toProto(s))
	}
	resp.Warnings = gaps.warnings("this list may contain transfers between the owner's own accounts")
	return connect.NewResponse(resp), nil
}

// ConfirmSwap plans or records that an outflow came back as an arrival: it is
// classified as an own transfer and names the arrival.
func (h *Handler) ConfirmSwap(ctx context.Context, req *connect.Request[apiv1.ConfirmSwapRequest]) (*connect.Response[apiv1.ConfirmSwapResponse], error) {
	user, err := h.spendingCaller(ctx)
	if err != nil {
		return nil, err
	}
	refuse := func(format string, args ...any) (*connect.Response[apiv1.ConfirmSwapResponse], error) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(format, args...))
	}
	outflowID, err := uuid.Parse(req.Msg.OutflowEventId)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("outflow_event_id is not a UUID"))
	}
	arrivalID, err := uuid.Parse(req.Msg.ArrivalEventId)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("arrival_event_id is not a UUID"))
	}
	if h.swapSearchOff {
		return refuse("the search for swaps is switched off on this instance")
	}
	quoteAssetID, err := h.displayAsset(ctx, req.Msg.GetQuoteAssetId())
	if err != nil {
		return nil, err
	}
	dryRun := req.Msg.DryRun == nil || *req.Msg.DryRun
	own, gaps, err := h.ownerAddresses(ctx, user.ID)
	if err != nil {
		return nil, err
	}
	if gaps.unreadable > 0 && !dryRun {
		return nil, refuseUnreadableOwnAddresses(gaps.unreadable)
	}
	// Scoped to the caller, so another owner's event reads as missing.
	named, _, err := h.store.ListLedgerEvents(ctx, ListLedgerOpts{UserID: user.ID, IDs: []string{outflowID.String(), arrivalID.String()}, PageSize: 2})
	if err != nil {
		return nil, toConnectError(err)
	}
	byID := make(map[string]*entity.LedgerEvent, len(named))
	for _, e := range named {
		byID[e.ID] = e
	}
	outflow, arrival := byID[outflowID.String()], byID[arrivalID.String()]
	if outflow == nil || arrival == nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("ledger event not found"))
	}
	if outflow.ExpenseKind != "" && outflow.ExpenseKind != entity.ExpenseOwnTransfer {
		return refuse("the outflow is classified as %s; classify it as an own transfer first", outflow.ExpenseKind)
	}
	resp := &apiv1.ConfirmSwapResponse{
		DryRun: dryRun, QuoteAssetId: quoteAssetID, ValueDecimals: incomeValueDecimals,
		Unchanged: outflow.ArrivalEventID == arrival.ID,
		Warnings:  gaps.warnings("this may be a transfer between the owner's own accounts"),
	}
	found, err := h.searchSwaps(ctx, user.ID, nil, quoteAssetID, own, outflow.ExecutedAt, outflow.ExecutedAt.Add(time.Microsecond), outflow.ID)
	if err != nil {
		return nil, err
	}
	fits := false
	for _, s := range found.swaps {
		if s.out.ID != outflow.ID {
			continue
		}
		s.arrivals = slices.DeleteFunc(slices.Clone(s.arrivals), func(a swapArrival) bool { return a.event.ID != arrival.ID })
		fits = len(s.arrivals) == 1
		resp.Swap = found.toProto(s)
	}
	switch {
	case resp.Unchanged:
		return connect.NewResponse(resp), nil
	case !fits:
		return refuse("the arrival does not answer this outflow: it must be on another chain within %s, in assets that are priced and not quarantined, worth about as much, and not confirmed for another outflow", swapWindow)
	case dryRun:
		return connect.NewResponse(resp), nil
	}
	changed, err := h.store.ConfirmLedgerArrival(ctx, outflow.ID, arrival.ID)
	if errors.Is(err, store.ErrAlreadyExists) {
		return nil, connect.NewError(connect.CodeAlreadyExists, errors.New("the arrival is confirmed for another outflow"))
	}
	if err != nil {
		return nil, toConnectError(err)
	}
	if !changed {
		return nil, connect.NewError(connect.CodeAborted, errors.New("the outflow changed meanwhile; list the candidates again"))
	}
	return connect.NewResponse(resp), nil
}

func (f swapSearch) toProto(s swap) *apiv1.SwapCandidate {
	out := &apiv1.SwapCandidate{Outflow: f.sideToProto(s.out), ArrivalLost: s.lost}
	if s.valued {
		out.Outflow.Value = new(spendingCents(s.value))
	}
	for _, a := range s.arrivals {
		arrival := &apiv1.SwapArrival{
			Arrival: f.sideToProto(a.event), Suggested: a.suggested,
			SecondsAfter: int64(a.event.ExecutedAt.Sub(s.out.ExecutedAt) / time.Second),
		}
		if a.valued {
			arrival.Arrival.Value = new(spendingCents(a.value))
		}
		if loss, ok := s.loss(a); ok {
			arrival.LossValue = new(spendingCents(loss))
		}
		out.Arrivals = append(out.Arrivals, arrival)
	}
	return out
}

func (f swapSearch) sideToProto(e *entity.LedgerEvent) *apiv1.SwapSide {
	out := &apiv1.SwapSide{
		EventId: e.ID, AccountId: e.AccountID, AccountName: f.accounts[e.AccountID], Chain: eventChain(e),
		ExecutedAt: timestamppb.New(e.ExecutedAt), Counterparty: e.Counterparty,
	}
	for _, l := range e.Legs {
		if l.Role == entity.LedgerRoleFee {
			continue
		}
		out.Amounts = append(out.Amounts, &apiv1.SwapAmount{
			AssetId: l.AssetID, Symbol: f.assets[l.AssetID].GetSymbol(), Amount: l.Amount.String(), Decimals: l.Decimals,
		})
	}
	return out
}

func swapSumToProto(s swapSum) *apiv1.PossibleSwaps {
	return &apiv1.PossibleSwaps{Events: intToI32(s.events), Value: spendingCents(s.value), UnvaluedEvents: intToI32(s.unvalued)}
}

// possibleSwaps is the sum over all months; nil when the search is off or
// failed, which is not the same as having found none.
func (s spending) possibleSwaps() *apiv1.PossibleSwaps {
	if s.swaps == nil {
		return nil
	}
	var total swapSum
	for month := range maps.Keys(s.swaps) {
		total = total.plus(s.swaps[month])
	}
	return swapSumToProto(total)
}
