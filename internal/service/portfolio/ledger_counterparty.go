package portfolio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
	"github.com/foxcool/greedy-eye/internal/store"
)

// RecordedTransferFunc reads one movement on chain back from the row a
// provider's sync kept.
type RecordedTransferFunc = func(chain string, raw json.RawMessage) (entity.AssetTransfer, error)

// WithRecordedTransfers returns a new Handler able to read movements back from
// the events each provider's wallet sync recorded, keyed by provider slug.
// Events of a provider without one are never backfilled.
func (h *Handler) WithRecordedTransfers(byProvider map[string]RecordedTransferFunc) *Handler {
	copied := h.clone()
	copied.recordedTransfers = byProvider
	return copied
}

// recordedMoves reads back every movement of the event's transaction. One that
// cannot be read fails the event: judged without it, several other sides could
// look like a single one.
func recordedMoves(e *entity.LedgerEvent, decode RecordedTransferFunc) ([]entity.AssetTransfer, error) {
	var raw transferRaw
	if err := json.Unmarshal(e.Raw, &raw); err != nil {
		return nil, fmt.Errorf("decode raw: %w", err)
	}
	if len(raw.Transfers) == 0 {
		return nil, errors.New("raw keeps no transfers")
	}
	moves := make([]entity.AssetTransfer, 0, len(raw.Transfers))
	for i, r := range raw.Transfers {
		t, err := decode(raw.Chain, r)
		if err != nil {
			return nil, fmt.Errorf("transfer %d: %w", i, err)
		}
		moves = append(moves, t)
	}
	return moves, nil
}

// accountAddresses finds the addresses of an account, once per account, and
// says when they cannot be relied on.
type accountAddresses struct {
	h         *Handler
	byAccount map[string]map[string]bool
	owners    map[string]bool // owner → every account of theirs can be read
	lost      []string        // the accounts that cannot
}

// own is the account's own addresses as its sync builds them: this account's
// only, since another account of the same owner is a counterparty. Nil means
// they are not known: the account names none, or an account of its owner cannot
// be read, which stops every write that rests on the owner's addresses
// (refuseUnreadableOwnAddresses).
func (a *accountAddresses) own(ctx context.Context, accountID string) (map[string]bool, error) {
	if own, ok := a.byAccount[accountID]; ok {
		return own, nil
	}
	var ownerID string
	var addresses []string
	account, err := a.h.store.GetAccount(ctx, accountID)
	if lost, ok := store.UnreadableAccountOf(err); ok {
		ownerID = lost.UserID
	} else if err != nil {
		return nil, err
	} else {
		ownerID, addresses = account.UserID, normalizedAddresses(walletAddresses(account))
	}
	if _, ok := a.owners[ownerID]; !ok {
		lost, err := a.h.store.ListUnreadableAccounts(ctx, ownerID)
		if err != nil {
			return nil, err
		}
		for _, u := range lost {
			a.lost = append(a.lost, u.ID)
		}
		a.owners[ownerID] = len(lost) == 0
	}
	var own map[string]bool
	if len(addresses) > 0 && a.owners[ownerID] {
		own = make(map[string]bool, len(addresses))
		for _, addr := range addresses {
			own[addr] = true
		}
	}
	a.byAccount[accountID] = own
	return own, nil
}

// BackfillCounterparties names the counterparty of wallet transfers recorded
// before events carried one, by transferCounterparty over the movements each
// event kept.
func (h *Handler) BackfillCounterparties(ctx context.Context, _ *connect.Request[apiv1.BackfillCounterpartiesRequest]) (*connect.Response[apiv1.BackfillCounterpartiesResponse], error) {
	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}
	if !user.IsAdmin() {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("backfilling counterparties is admin-only"))
	}

	addresses := accountAddresses{h: h, byAccount: map[string]map[string]bool{}, owners: map[string]bool{}}
	out := &apiv1.BackfillCounterpartiesResponse{}
	opts := ListLedgerOpts{CounterpartyMissing: true, PageSize: maxImportBatch}
	for {
		page, next, err := h.store.ListLedgerEvents(ctx, opts)
		if err != nil {
			return nil, toConnectError(err)
		}
		for _, e := range page {
			provider, _ := strings.CutPrefix(e.Source, entity.LedgerSyncSource(""))
			decode := h.recordedTransfers[provider]
			if decode == nil {
				continue // not written by a wallet sync
			}
			out.EventsRead++
			own, err := addresses.own(ctx, e.AccountID)
			if err != nil {
				return nil, toConnectError(err)
			}
			if own == nil {
				out.Refused++
				continue
			}
			moves, err := recordedMoves(e, decode)
			if err != nil {
				h.log.Warn("transfer event not readable", "event_id", e.ID, "error", err)
				out.UnreadableRaw++
				continue
			}
			counterparty := transferCounterparty(moves, own, e.Kind)
			if counterparty == "" {
				out.NoSingleCounterparty++
				continue
			}
			set, err := h.store.SetLedgerEventCounterparty(ctx, e.ID, counterparty)
			if err != nil {
				return nil, toConnectError(err)
			}
			if set {
				out.CounterpartiesSet++
			}
		}
		if next == "" || len(page) == 0 {
			break
		}
		opts.PageToken = next
	}
	out.UnreadableAccountIds = addresses.lost
	h.log.Info("counterparties backfilled",
		"events_read", out.EventsRead, "counterparties_set", out.CounterpartiesSet,
		"no_single_counterparty", out.NoSingleCounterparty, "unreadable_raw", out.UnreadableRaw,
		"refused", out.Refused, "unreadable_accounts", out.UnreadableAccountIds)
	return connect.NewResponse(out), nil
}
