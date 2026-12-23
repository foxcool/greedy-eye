package portfolio

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/shopspring/decimal"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
)

// reread is one chain of one wallet whose history is to be read again.
type reread struct {
	account  *entity.Account
	own      []string
	chain    string
	provider string
	reader   entity.TransferRereader
	from, to uint64
}

// recordedHistory is what the ledger holds of the range to be read again.
type recordedHistory struct {
	events, unreadable int32
	sent, received     map[string]int       // movements by own address
	mined              map[uint64]time.Time // by block number
}

// RereadWalletHistory reads again what the syncs have read of a wallet's
// history on one chain. It leaves the cursor alone: moved back, it would have
// the background syncs finish the read, and would uncover the months the burn
// counts meanwhile.
func (h *Handler) RereadWalletHistory(ctx context.Context, req *connect.Request[apiv1.RereadWalletHistoryRequest]) (*connect.Response[apiv1.RereadWalletHistoryResponse], error) {
	if req.Msg.AccountId == "" || req.Msg.Chain == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("account_id and chain are required"))
	}
	if h.transferSource == nil || h.mdClient == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("transfer history is not configured on this instance"))
	}
	account, err := h.ownedAccount(ctx, req.Msg.AccountId)
	if err != nil {
		return nil, err
	}
	dryRun := req.Msg.DryRun == nil || *req.Msg.DryRun
	if !dryRun {
		// The write runs on the server's clock and alone on the account, as a
		// sync does.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), syncTimeout)
		defer cancel()
		release, err := h.claimSync(ctx, account)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	r, err := h.planReread(ctx, account, req.Msg.Chain, req.Msg.FromBlock)
	if err != nil {
		return nil, err
	}
	resp := &apiv1.RereadWalletHistoryResponse{
		DryRun: dryRun, Provider: r.provider, FromBlock: r.from, ToBlock: r.to, NextBlock: r.from,
	}
	recorded, err := h.recordedHistory(ctx, r)
	if err != nil {
		return nil, toConnectError(err)
	}
	if dryRun {
		resp.EventsRecorded, resp.EventsUnreadable = recorded.events, recorded.unreadable
		resp.Estimate = &apiv1.HistoryReadEstimate{}
		for _, addr := range r.own {
			cost := r.reader.EstimateReread(recorded.sent[addr], recorded.received[addr])
			resp.Estimate.Requests += cost.Requests
			resp.Estimate.CostUnits += cost.Units
		}
		return connect.NewResponse(resp), nil
	}
	h.runReread(ctx, r, recorded.mined, resp)
	h.log.Info("wallet history read again", "account_id", account.ID, "chain", r.chain,
		"from_block", r.from, "next_block", resp.NextBlock, "complete", resp.Complete,
		"events_created", resp.EventsCreated, "events_incomplete", resp.EventsIncomplete,
		"movements_skipped", resp.MovementsSkipped)
	return connect.NewResponse(resp), nil
}

// planReread checks that the history can be read again, asking no provider.
func (h *Handler) planReread(ctx context.Context, account *entity.Account, chain string, from uint64) (*reread, error) {
	refuse := func(format string, args ...any) (*reread, error) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(format, args...))
	}
	if account.Type != entity.AccountTypeWallet {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("only a wallet has a transfer history to read again"))
	}
	if account.Disabled() {
		return refuse("account %q is %w; enable it to read its history", account.Name, errAccountDisabled)
	}
	own := normalizedAddresses(walletAddresses(account))
	if len(own) == 0 {
		return refuse("account %q names no address", account.Name)
	}
	cursors, err := h.store.ListLedgerCursors(ctx, account.ID)
	if err != nil {
		return nil, toConnectError(err)
	}
	at := slices.IndexFunc(cursors, func(c *entity.LedgerCursor) bool { return c.Chain == chain })
	if at < 0 || cursors[at].NextBlock == 0 {
		return refuse("the history on %s has not been read yet; a sync with backfill_ledger starts it", chain)
	}
	cursor := cursors[at]
	if from >= cursor.NextBlock {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("from_block %d is not before block %d, up to which the history was read", from, cursor.NextBlock))
	}
	reader, slug, err := h.transferSource.TransferReaderFor(ctx, account.UserID, chain)
	if err != nil {
		return nil, toConnectError(err)
	}
	if reader == nil {
		return refuse("no transfer history source reads %s", chain)
	}
	if source := entity.LedgerSyncSource(slug); cursor.Source != source {
		return refuse("history on %s was read from %s, %s would record it twice", chain, cursor.Source, source)
	}
	if h.recordedTransfers[slug] == nil {
		// Neither the cost nor the known block times could be told.
		return refuse("events recorded from %s cannot be read back", slug)
	}
	rereader, ok := reader.(entity.TransferRereader)
	if !ok {
		return refuse("%s cannot read a history again", slug)
	}
	return &reread{account: account, own: own, chain: chain, provider: slug, reader: rereader, from: from, to: cursor.NextBlock}, nil
}

// recordedHistory reads back the movements the recorded events keep. The time
// of an event is the time of its block.
func (h *Handler) recordedHistory(ctx context.Context, r *reread) (*recordedHistory, error) {
	out := &recordedHistory{sent: map[string]int{}, received: map[string]int{}, mined: map[uint64]time.Time{}}
	decode := h.recordedTransfers[r.provider]
	opts := ListLedgerOpts{AccountID: r.account.ID, PageSize: maxImportBatch}
	for {
		page, next, err := h.store.ListLedgerEvents(ctx, opts)
		if err != nil {
			return nil, err
		}
		for _, e := range page {
			if e.Source != entity.LedgerSyncSource(r.provider) || !strings.HasPrefix(e.ExternalRef, r.chain+":") {
				continue
			}
			moves, err := recordedMoves(e, decode)
			if err != nil {
				out.events++
				out.unreadable++
				continue
			}
			if moves[0].Block < r.from {
				continue
			}
			out.events++
			out.mined[moves[0].Block] = e.ExecutedAt
			for _, t := range moves {
				out.sent[t.From]++
				out.received[t.To]++
			}
		}
		if next == "" || len(page) == 0 {
			return out, nil
		}
		opts.PageToken = next
	}
}

// runReread reads [from, to) and writes what the ledger does not have. What was
// written before a failure stays: its refs make a repeat write nothing twice.
func (h *Handler) runReread(ctx context.Context, r *reread, mined map[uint64]time.Time, resp *apiv1.RereadWalletHistoryResponse) {
	source := entity.LedgerSyncSource(r.provider)
	var total written
	for resp.NextBlock < r.to {
		batch, err := readAddresses(r.own, func(addr string) (entity.TransferBatch, error) {
			return r.reader.RereadTransfers(ctx, addr, r.chain, resp.NextBlock, h.confirmationsFor(r.chain), mined)
		})
		// Past the cursor is the next sync's to read.
		next := min(batch.Next, r.to)
		if err == nil && next <= resp.NextBlock {
			err = notReconciled(resp.NextBlock)
		}
		if err != nil {
			resp.Errors = append(resp.Errors, err.Error())
			break
		}
		created, w, err := h.writeTransactions(ctx, r.account.ID, r.own, r.chain, source, batch.Transfers, next, true,
			func(b *eventBuilder, event *entity.LedgerEvent, _ bool, moves []entity.AssetTransfer) (map[string]bool, error) {
				return h.compareRecorded(ctx, b, event, r.own, moves, &total)
			})
		resp.EventsCreated += created
		total.skips.merge(w.skips)
		if err != nil {
			resp.Errors = append(resp.Errors, err.Error())
			break
		}
		resp.NextBlock = next
	}
	resp.Complete = resp.NextBlock >= r.to
	resp.EventsIncomplete = intToI32(total.stale.count)
	resp.MovementsSkipped = intToI32(total.skips.count)
	for _, s := range []struct {
		what string
		legSkips
	}{
		{"movement(s) not recorded", total.skips},
		{"recorded event(s) lack a movement and were not rewritten", total.stale},
	} {
		if s.count > 0 {
			resp.Errors = append(resp.Errors, fmt.Sprintf("%d %s: %s", s.count, s.what, strings.Join(s.named, "; ")))
		}
	}
}

// compareRecorded names a recorded event that has no leg for one of its
// transaction's movements, and keeps the outflows among them for the burn. It
// answers which movements have theirs.
//
// Legs are compared and not raw, which also keeps the movements no leg could be
// written for: an event of a coin sent whose proceeds were refused then would
// pass for whole and stay spending.
func (h *Handler) compareRecorded(ctx context.Context, b *eventBuilder, event *entity.LedgerEvent, own []string, moves []entity.AssetTransfer, total *written) (map[string]bool, error) {
	legs, err := h.store.LedgerEventLegs(ctx, event.AccountID, event.Source, event.ExternalRef)
	if err != nil {
		return nil, err
	}
	has := b.withLegs(moves, legs)
	lacks := slices.IndexFunc(moves, func(t entity.AssetTransfer) bool { return !has[t.ID] })
	if lacks < 0 {
		return has, nil
	}
	total.stale.add(moves[lacks], "has no leg in the recorded event")
	outflows := slices.DeleteFunc(b.outflowsFrom(own, event, moves), func(o entity.SkippedOutflow) bool { return has[o.MovementID] })
	if len(outflows) == 0 {
		return has, nil
	}
	return has, h.store.AddSkippedOutflows(ctx, event.AccountID, event.Source, event.ExternalRef, outflows)
}

// withLegs is the ids of the movements that have all their legs among legs, each
// leg standing for one movement. A leg does not name its movement, so they are
// matched by direction, amount and asset, and only then without the asset or
// the scale: the catalogue may refuse the token by now, or hold it under another
// row. A movement of nothing needs no leg.
func (b *eventBuilder) withLegs(moves []entity.AssetTransfer, legs []entity.LedgerLeg) map[string]bool {
	type need struct {
		id     string
		dir    entity.LedgerDirection
		amount decimal.Decimal
		scale  *int
		asset  string
	}
	has := make(map[string]bool, len(moves))
	var needs []need
	for _, t := range moves {
		amount, err := decimal.NewFromString(t.Amount)
		dirs := directions(t, b.own)
		has[t.ID] = err == nil
		if err != nil || amount.IsZero() {
			continue
		}
		for _, dir := range dirs {
			needs = append(needs, need{t.ID, dir, amount, t.Decimals, b.assets[t.ContractAddress]})
		}
	}
	free := slices.Clone(legs)
	take := func(match func(need, entity.LedgerLeg) bool) {
		needs = slices.DeleteFunc(needs, func(n need) bool {
			i := slices.IndexFunc(free, func(l entity.LedgerLeg) bool {
				return l.Direction == n.dir && l.Amount.Equal(n.amount) && match(n, l)
			})
			if i < 0 {
				return false
			}
			free = slices.Delete(free, i, i+1)
			return true
		})
	}
	take(func(n need, l entity.LedgerLeg) bool { return l.AssetID == n.asset })
	take(func(n need, l entity.LedgerLeg) bool { return n.scale != nil && int64(*n.scale) == int64(l.Decimals) })
	take(func(need, entity.LedgerLeg) bool { return true })
	for _, n := range needs {
		has[n.id] = false
	}
	return has
}

// merge adds what another pass counted.
func (s *legSkips) merge(o legSkips) {
	s.count += o.count
	s.named = append(s.named, o.named[:min(len(o.named), maxSkipsNamed-len(s.named))]...)
}
