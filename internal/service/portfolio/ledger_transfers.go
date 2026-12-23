package portfolio

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/shopspring/decimal"

	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/store"
)

// defaultConfirmations is how far behind a chain's head the ledger reads, so
// a reorg does not leave an event for a transaction that no longer exists.
// Polygon has reorged deeper than the rest.
const defaultConfirmations = 64

var chainConfirmations = map[string]uint64{"polygon": 128}

func (h *Handler) confirmationsFor(chain string) uint64 {
	if n, ok := h.confirmations[chain]; ok {
		return n
	}
	if n, ok := chainConfirmations[chain]; ok {
		return n
	}
	return defaultConfirmations
}

// ledgerOutcome is what one run of a ledger reader did: events written, and
// what it could not read, one line per failure.
type ledgerOutcome struct {
	eventsCreated int32
	errors        []string
}

// readTransfers continues the account's transfer history into the ledger on
// every chain that has a cursor. With backfill, or once the account has any
// cursor, chains holding a position and having no cursor get one at block 0:
// the full history is read on request, and from then on after each sync.
//
// A chain whose read fails, or whose source confirmed nothing past the cursor,
// keeps its cursor and is reported. Events already written stay: their refs
// make the retry write nothing twice.
func (h *Handler) readTransfers(ctx context.Context, account *entity.Account, backfill bool) ledgerOutcome {
	var out ledgerOutcome
	if h.transferSource == nil {
		if backfill {
			out.errors = append(out.errors, "transfer history is not configured on this instance")
		}
		return out
	}
	addresses := walletAddresses(account)
	if len(addresses) == 0 {
		return out
	}

	cursors, err := h.store.ListLedgerCursors(ctx, account.ID)
	if err != nil {
		return ledgerOutcome{errors: []string{fmt.Sprintf("transfer history: %v", err)}}
	}
	byChain := make(map[string]*entity.LedgerCursor, len(cursors))
	for _, c := range cursors {
		byChain[c.Chain] = c
	}
	// An account with any cursor has asked for its history, so a chain it
	// holds without one (new since, or one whose first read found no source)
	// is opened on every sync, not only on the request.
	if backfill || len(cursors) > 0 {
		holdings, err := h.allHoldings(ctx, ListHoldingsOpts{AccountID: account.ID})
		if err != nil {
			return ledgerOutcome{errors: []string{fmt.Sprintf("transfer history: %v", err)}}
		}
		for _, hld := range holdings {
			if hld.Chain != "" && byChain[hld.Chain] == nil {
				byChain[hld.Chain] = &entity.LedgerCursor{AccountID: account.ID, Chain: hld.Chain}
			}
		}
	}

	for _, chain := range slices.Sorted(maps.Keys(byChain)) {
		cursor := byChain[chain]
		created, err := h.readChainTransfers(ctx, account, addresses, cursor)
		out.eventsCreated += created
		cursor.CheckedAt = time.Now()
		if err != nil {
			cursor.LastError = err.Error()
			out.errors = append(out.errors, fmt.Sprintf("chain %s: %s", chain, err.Error()))
			h.log.Warn("transfer history not reconciled",
				"account_id", account.ID, "chain", chain, "next_block", cursor.NextBlock, "error", err)
		} else {
			cursor.LastError = ""
		}
		// A cursor is saved even when nothing moved: checked_at and the
		// failure are what says how old this chain's history is.
		if cursor.Source == "" {
			continue // no source ever answered; nothing to continue from
		}
		if serr := h.store.SaveLedgerCursor(ctx, cursor); serr != nil {
			out.errors = append(out.errors, fmt.Sprintf("chain %s: cursor not saved: %v", chain, serr))
		}
	}
	return out
}

// readChainTransfers reads one chain from the cursor, writes its events and
// moves the cursor to where every address's read was complete.
func (h *Handler) readChainTransfers(ctx context.Context, account *entity.Account, addresses []string, cursor *entity.LedgerCursor) (int32, error) {
	reader, slug, err := h.transferSource.TransferReaderFor(ctx, account.UserID, cursor.Chain)
	if err != nil {
		return 0, err
	}
	if reader == nil {
		return 0, errors.New("no transfer history source reads this chain")
	}
	source := entity.LedgerSyncSource(slug)
	if cursor.Source != "" && cursor.Source != source {
		// Its refs would not deduplicate against the history already read.
		return 0, fmt.Errorf("history here was read from %s, %s would record it twice", cursor.Source, source)
	}
	cursor.Source = source

	// An address the cursor does not speak for has had nothing read before
	// it. The chain is read again from the start for all of them; what was
	// written already is refused by its ref.
	own := normalizedAddresses(addresses)
	from := cursor.NextBlock
	var gained []string
	if from > 0 && !isSubset(own, cursor.Addresses) {
		gained = difference(own, cursor.Addresses)
		h.log.Info("account gained an address; re-reading its transfer history from the start",
			"account_id", account.ID, "chain", cursor.Chain, "had", strings.Join(cursor.Addresses, ","), "has", strings.Join(own, ","))
		from = 0
	}

	batch, err := readAddresses(own, func(addr string) (entity.TransferBatch, error) {
		return reader.ReadTransfers(ctx, addr, cursor.Chain, from, h.confirmationsFor(cursor.Chain))
	})
	if err != nil {
		return 0, err
	}
	next := batch.Next
	cursor.Incomplete = batch.Incomplete
	if next <= from {
		return 0, notReconciled(from)
	}

	created, w, err := h.writeTransferEvents(ctx, account.ID, own, gained, cursor.Chain, source, batch.Transfers, next)
	if err != nil {
		return created, err
	}
	cursor.NextBlock, cursor.CoveredUntil, cursor.Addresses, cursor.AdvancedAt = next, batch.CoveredUntil, own, time.Now()
	// The cursor moves anyway: no retry reads these any better.
	var problems []error
	if w.skips.count > 0 {
		problems = append(problems, fmt.Errorf("%d movement(s) not recorded: %s", w.skips.count, strings.Join(w.skips.named, "; ")))
	}
	if w.stale.count > 0 {
		// Rewriting a recorded event is a reclassification and leaves a trace
		// elsewhere; here it is only named.
		problems = append(problems, fmt.Errorf("%d event(s) recorded before %s joined the account lack its legs and were not rewritten: %s",
			w.stale.count, strings.Join(gained, ","), strings.Join(w.stale.named, "; ")))
	}
	return created, errors.Join(problems...)
}

// readAddresses is what read answers for every address, as one batch. It covers
// no more than the address read least far, and is incomplete when any one of
// them is.
func readAddresses(own []string, read func(addr string) (entity.TransferBatch, error)) (entity.TransferBatch, error) {
	out := entity.TransferBatch{Next: math.MaxUint64}
	for i, addr := range own {
		batch, err := read(addr)
		if err != nil {
			return entity.TransferBatch{}, err
		}
		out.Next = min(out.Next, batch.Next)
		if i == 0 || batch.CoveredUntil.Before(out.CoveredUntil) {
			out.CoveredUntil = batch.CoveredUntil
		}
		out.Incomplete = cmp.Or(out.Incomplete, batch.Incomplete)
		out.Transfers = append(out.Transfers, batch.Transfers...)
	}
	return out, nil
}

func notReconciled(from uint64) error {
	return fmt.Errorf("not reconciled: the source confirmed nothing past block %d", from)
}

// difference is what of a is not in b.
func difference(a, b []string) []string {
	var out []string
	for _, x := range a {
		if !slices.Contains(b, x) {
			out = append(out, x)
		}
	}
	return out
}

// normalizedAddresses is the set of addresses lower case, sorted, once each.
func normalizedAddresses(addresses []string) []string {
	out := make([]string, 0, len(addresses))
	for _, a := range addresses {
		out = append(out, strings.ToLower(strings.TrimSpace(a)))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func isSubset(sub, of []string) bool {
	for _, a := range sub {
		if !slices.Contains(of, a) {
			return false
		}
	}
	return true
}

// maxSkipsNamed bounds the movements named in one error line.
const maxSkipsNamed = 5

// legSkips counts the movements no leg was written for and names the first few.
type legSkips struct {
	count int
	named []string
}

func (s *legSkips) add(t entity.AssetTransfer, why string) {
	s.count++
	if len(s.named) < maxSkipsNamed {
		s.named = append(s.named, fmt.Sprintf("%s %s: %s", t.TxHash, t.ID, why))
	}
}

// written is what writeTransferEvents could not record as read: movements
// with no leg, and events already recorded with fewer legs than they have now.
type written struct {
	skips legSkips
	stale legSkips
}

// writeTransferEvents groups the transfers before `next` by transaction and
// writes one event per transaction. A failure a retry could get past is an
// error. An event that exists already is left as it is; when it touches an
// address in gained it was recorded without that address's legs, and is named.
func (h *Handler) writeTransferEvents(ctx context.Context, accountID string, own, gained []string, chain, source string,
	transfers []entity.AssetTransfer, next uint64) (int32, written, error) {
	var stale legSkips
	created, w, err := h.writeTransactions(ctx, accountID, own, chain, source, transfers, next, false,
		func(b *eventBuilder, event *entity.LedgerEvent, recordable bool, moves []entity.AssetTransfer) (map[string]bool, error) {
			if err := h.markUnrecordedOutflows(ctx, event, b.outflowsFrom(gained, event, moves)); err != nil {
				return nil, err
			}
			if recordable && touchesAny(moves, gained) {
				stale.add(moves[0], "recorded before the address was the account's")
			}
			return nil, nil
		})
	w.stale = stale
	return created, w, err
}

// writeTransactions writes one event per transaction of the transfers before
// `next`. A transaction the ledger has already is never rewritten: it is handed
// to recorded, with whether an event could be built of it now, and the movements
// recorded answers with are not counted as skipped. With lookup, one of which
// nothing can be written now is handed over too, and store.ErrNotFound says the
// ledger does not have it.
func (h *Handler) writeTransactions(ctx context.Context, accountID string, own []string, chain, source string,
	transfers []entity.AssetTransfer, next uint64, lookup bool,
	recorded func(b *eventBuilder, event *entity.LedgerEvent, recordable bool, moves []entity.AssetTransfer) (map[string]bool, error)) (int32, written, error) {
	byTx := map[string][]entity.AssetTransfer{}
	var order []string
	seen := map[string]bool{}
	for _, t := range transfers {
		// Several addresses read the same transfer between them once each.
		if t.Block >= next || seen[t.TxHash+"|"+t.ID] {
			continue
		}
		seen[t.TxHash+"|"+t.ID] = true
		if _, ok := byTx[t.TxHash]; !ok {
			order = append(order, t.TxHash)
		}
		byTx[t.TxHash] = append(byTx[t.TxHash], t)
	}

	b := eventBuilder{h: h, accountID: accountID, chain: chain, source: source, assets: map[string]string{}, refused: map[string]string{}, own: map[string]bool{}}
	for _, a := range own {
		b.own[a] = true
	}
	var created int32
	for _, tx := range order {
		event, ok, err := b.build(ctx, tx, byTx[tx])
		if err != nil {
			return created, written{skips: b.skips}, err
		}
		switch {
		case ok:
			_, err = h.store.CreateLedgerEvent(ctx, event)
		case len(event.SkippedOutflows) > 0:
			err = h.store.SaveSkippedOutflows(ctx, accountID, source, event.ExternalRef, event.SkippedOutflows)
		case lookup:
			err = store.ErrAlreadyExists
		}
		if errors.Is(err, store.ErrAlreadyExists) {
			has, err := recorded(&b, event, ok, byTx[tx])
			if err != nil && (!lookup || !errors.Is(err, store.ErrNotFound)) {
				return created, written{skips: b.skips}, fmt.Errorf("mark what the event of %s lacks: %w", tx, err)
			}
			b.countSkips(has)
			continue
		}
		if err != nil {
			return created, written{skips: b.skips}, fmt.Errorf("write event %s: %w", tx, err)
		}
		b.countSkips(nil)
		if ok {
			created++
		}
	}
	return created, written{skips: b.skips}, nil
}

// markUnrecordedOutflows keeps those of outflows the event recorded under
// event's ref has never seen. An event keeps every movement read for the
// addresses the account had then, so one that is not there was sent by an
// address gained later, and one that is there belongs to an address that was
// removed and came back. When raw does not decode all are kept: no retry reads
// it better, and a doubt about the burn is said, not dropped. A failure to fetch
// it is an error instead: the next sync asks again, while marking all would
// charge an address that came back for good.
func (h *Handler) markUnrecordedOutflows(ctx context.Context, event *entity.LedgerEvent, outflows []entity.SkippedOutflow) error {
	if len(outflows) == 0 {
		return nil
	}
	raw, err := h.store.LedgerEventRaw(ctx, event.AccountID, event.Source, event.ExternalRef)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	provider, _ := strings.CutPrefix(event.Source, entity.LedgerSyncSource(""))
	if decode := h.recordedTransfers[provider]; decode != nil {
		moves, err := recordedMoves(&entity.LedgerEvent{Raw: raw}, decode)
		if err != nil {
			h.log.Warn("recorded transfer event not readable", "account_id", event.AccountID, "ref", event.ExternalRef, "error", err)
		}
		for _, t := range moves {
			seen[t.ID] = true
		}
	}
	outflows = slices.DeleteFunc(outflows, func(o entity.SkippedOutflow) bool { return seen[o.MovementID] })
	if len(outflows) == 0 {
		return nil
	}
	return h.store.AddSkippedOutflows(ctx, event.AccountID, event.Source, event.ExternalRef, outflows)
}

// touchesAny reports whether any of the moves is from or to one of addresses.
func touchesAny(moves []entity.AssetTransfer, addresses []string) bool {
	for _, t := range moves {
		if slices.Contains(addresses, t.From) || slices.Contains(addresses, t.To) {
			return true
		}
	}
	return false
}

// transferRaw is what a wallet transfer event keeps in raw: every movement of
// the transaction as received, those no leg was written for included.
type transferRaw struct {
	Chain     string            `json:"chain"`
	Block     uint64            `json:"block"`
	Transfers []json.RawMessage `json:"transfers"`
}

// eventBuilder turns one transaction's transfers into a ledger event, keeping
// the assets it resolved for the rest of the run.
type eventBuilder struct {
	h                        *Handler
	accountID, chain, source string
	own                      map[string]bool
	assets                   map[string]string // contract ("" for the coin) → asset id
	refused                  map[string]string // contract → why the catalogue refused it
	skips                    legSkips
	pending                  []pendingSkip // of the transaction last built
}

// pendingSkip is a movement no leg can be written for now.
type pendingSkip struct {
	move entity.AssetTransfer
	why  string
}

func (b *eventBuilder) skip(t entity.AssetTransfer, why string) {
	b.pending = append(b.pending, pendingSkip{t, why})
}

// countSkips counts what the transaction last built skipped, but for the
// movements the ledger has a leg for.
func (b *eventBuilder) countSkips(recorded map[string]bool) {
	for _, p := range b.pending {
		if !recorded[p.move.ID] {
			b.skips.add(p.move, p.why)
		}
	}
	b.pending = nil
}

// build returns the transaction's event, and false when there is nothing to
// write but its SkippedOutflows.
func (b *eventBuilder) build(ctx context.Context, tx string, moves []entity.AssetTransfer) (*entity.LedgerEvent, bool, error) {
	b.pending = nil
	event := &entity.LedgerEvent{
		AccountID:   b.accountID,
		ExecutedAt:  moves[0].At,
		ExternalRef: b.chain + ":" + tx,
		Source:      b.source,
	}
	raws := make([]json.RawMessage, 0, len(moves))
	var ins, outs int
	skipped := map[string]bool{} // by movement id
	for _, t := range moves {
		raws = append(raws, t.Raw)
		amount, err := decimal.NewFromString(t.Amount)
		if t.Decimals == nil || err != nil || !amount.IsPositive() {
			b.skip(t, "amount or scale unknown")
			skipped[t.ID] = true
			continue
		}
		assetID, ok, err := b.asset(ctx, t)
		if err != nil {
			return nil, false, err
		}
		if !ok {
			skipped[t.ID] = true
			continue
		}
		for _, dir := range directions(t, b.own) {
			event.Legs = append(event.Legs, entity.LedgerLeg{
				AssetID:   assetID,
				Direction: dir,
				Amount:    amount,
				Decimals:  uint32(*t.Decimals), // #nosec G115 -- the reader caps decimals at 255
				Chain:     b.chain,
			})
			if dir == entity.LedgerIn {
				ins++
			} else {
				outs++
			}
		}
	}
	undated := event.ExecutedAt.IsZero()
	// Something came in: a swap, which is not spending with the leg or without.
	if ins == 0 {
		for _, t := range moves {
			if (undated || skipped[t.ID]) && b.mayBeOutflow(t) {
				event.SkippedOutflows = append(event.SkippedOutflows, b.skippedOutflow(t))
			}
		}
	}
	if len(event.Legs) == 0 {
		return event, false, nil
	}
	if undated {
		b.skip(moves[0], "no block time")
		return event, false, nil
	}
	classify(event, ins, outs)
	event.Counterparty = transferCounterparty(moves, b.own, event.Kind)
	raw, err := json.Marshal(transferRaw{Chain: b.chain, Block: moves[0].Block, Transfers: raws})
	if err != nil {
		return nil, false, fmt.Errorf("encode raw of %s: %w", tx, err)
	}
	event.Raw = raw
	return event, true, nil
}

func (b *eventBuilder) skippedOutflow(t entity.AssetTransfer) entity.SkippedOutflow {
	return entity.SkippedOutflow{MovementID: t.ID, Chain: b.chain, ExecutedAt: t.At, Counterparty: normalizeAddress(t.To)}
}

// outflowsFrom is what addresses sent out of the account in the transaction of
// event, as build made it: nothing when something came in, which is a swap.
func (b *eventBuilder) outflowsFrom(addresses []string, event *entity.LedgerEvent, moves []entity.AssetTransfer) []entity.SkippedOutflow {
	if slices.ContainsFunc(event.Legs, func(l entity.LedgerLeg) bool { return l.Direction == entity.LedgerIn }) {
		return nil
	}
	var out []entity.SkippedOutflow
	for _, t := range moves {
		if slices.Contains(addresses, t.From) && b.mayBeOutflow(t) {
			out = append(out, b.skippedOutflow(t))
		}
	}
	return out
}

// mayBeOutflow reports whether the movement could have taken something out of
// the account. A zero amount took nothing whatever its scale, and is how a
// spammer puts a transfer "from" somebody else's address on the chain.
func (b *eventBuilder) mayBeOutflow(t entity.AssetTransfer) bool {
	if amount, err := decimal.NewFromString(t.Amount); err == nil && amount.IsZero() {
		return false
	}
	return b.own[t.From] && !b.own[t.To]
}

// asset resolves the transfer's asset once per run. The catalogue refusing
// the token is final and skips the leg; it being unreachable is an error, and
// must not cost the leg.
func (b *eventBuilder) asset(ctx context.Context, t entity.AssetTransfer) (string, bool, error) {
	if id, ok := b.assets[t.ContractAddress]; ok {
		return id, true, nil
	}
	// A refusal is final for the run: a spam token moved a thousand times is
	// asked about once.
	if why, ok := b.refused[t.ContractAddress]; ok {
		b.skip(t, why)
		return "", false, nil
	}
	id, err := b.h.transferAsset(ctx, t)
	if err != nil {
		if code := connect.CodeOf(err); code != connect.CodeInvalidArgument && code != connect.CodeFailedPrecondition {
			return "", false, fmt.Errorf("resolve asset of %s: %w", t.TxHash, err)
		}
		b.refused[t.ContractAddress] = err.Error()
		b.skip(t, err.Error())
		return "", false, nil
	}
	b.assets[t.ContractAddress] = id
	return id, true, nil
}

// transferCounterparty is the other side's address of a one-way transfer: the
// address the assets left to (an outflow) or came from (an inflow), lower case
// and empty when the source named none or the event moved between two sides (a
// trade, which has no single counterparty). It is what lets a spend report say
// an outflow went to an address the owner already holds.
func transferCounterparty(moves []entity.AssetTransfer, own map[string]bool, kind entity.LedgerEventKind) string {
	var seen []string
	pick := func(addr string) {
		addr = normalizeAddress(addr)
		if addr == "" || own[addr] || slices.Contains(seen, addr) {
			return
		}
		seen = append(seen, addr)
	}
	switch kind {
	case entity.LedgerKindTransferOut:
		for _, t := range moves {
			pick(t.To)
		}
	case entity.LedgerKindTransferIn:
		for _, t := range moves {
			pick(t.From)
		}
	default:
		return ""
	}
	if len(seen) != 1 {
		return ""
	}
	return seen[0]
}

// directions is how a transfer moved the account: in, out, or both for one
// between two of its own addresses (or to itself).
func directions(t entity.AssetTransfer, own map[string]bool) []entity.LedgerDirection {
	var dirs []entity.LedgerDirection
	if own[t.From] {
		dirs = append(dirs, entity.LedgerOut)
	}
	if own[t.To] {
		dirs = append(dirs, entity.LedgerIn)
	}
	return dirs
}

// classify sets the kind and the leg roles. A transaction that moved assets
// both ways is a trade: what came in is the principal, what went out paid
// for it. Reclassifying swaps more finely is a later change.
func classify(e *entity.LedgerEvent, ins, outs int) {
	switch {
	case ins > 0 && outs > 0:
		e.Kind = entity.LedgerKindTrade
		for i := range e.Legs {
			e.Legs[i].Role = entity.LedgerRolePrincipal
			if e.Legs[i].Direction == entity.LedgerOut {
				e.Legs[i].Role = entity.LedgerRoleCounter
			}
		}
		return
	case ins > 0:
		e.Kind = entity.LedgerKindTransferIn
	default:
		e.Kind = entity.LedgerKindTransferOut
	}
	for i := range e.Legs {
		e.Legs[i].Role = entity.LedgerRolePrincipal
	}
}

// transferAsset finds the asset a movement is of, the way a sync finds the
// asset of a balance: by contract on its chain, or the chain's coin.
func (h *Handler) transferAsset(ctx context.Context, t entity.AssetTransfer) (string, error) {
	b := syncedBalance{
		symbol:    t.Symbol,
		assetType: entity.AssetTypeCryptocurrency,
		decimals:  *t.Decimals,
		chain:     t.Chain,
	}
	if t.ContractAddress != "" {
		b.refSource, b.ref = entity.OnchainSource(t.Chain), t.ContractAddress
		if strings.TrimSpace(b.symbol) == "" {
			b.symbol, _ = contractDisplaySymbol(b.refSource, b.ref)
		}
	}
	if h.mdClient == nil {
		return "", errors.New("asset catalogue not configured")
	}
	a, err := h.resolveSyncedAsset(ctx, b)
	return a.id, err
}
