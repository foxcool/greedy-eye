package portfolio

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"sync"

	"connectrpc.com/connect"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/marks"
	"github.com/foxcool/greedy-eye/internal/middleware"
)

// Which portfolios count in a person's own figures (ADR-015, decision 11). Every
// figure of the runway, its money, spending, burn and income, is read over one
// set, so that they divide into each other.

// AccountSet is what a figure is read over: the accounts in some portfolios, and
// the accounts of one user that are in none: those have no mark and always count.
type AccountSet struct {
	PortfolioIDs       []string
	WithoutPortfolioOf string
}

// countedPart is what of a set belongs to one owner. Money is valued and spending
// judged with the owner's eyes, whoever asks, so each part is read apart.
type countedPart struct {
	ownerID    string
	set        AccountSet
	portfolios map[string]*entity.Portfolio
	// foreign parts belong to somebody else: the caller is a guest.
	foreign bool
}

// has says whether an account of the owner is in the part, by its portfolio.
func (p countedPart) has(portfolioID string) bool {
	if portfolioID == "" {
		return p.set.WithoutPortfolioOf != ""
	}
	return p.portfolios[portfolioID] != nil
}

// excluded says whether the portfolio is one its owner excluded from totals: a
// paper model, or money that is not theirs.
func (p countedPart) excluded(portfolioID string) bool {
	in := p.portfolios[portfolioID]
	return in != nil && in.ExcludedFromTotals
}

// counted is the portfolios a figure is read over.
type counted struct {
	parts []countedPart // the caller's own first
	// one is set when the caller named a single portfolio: the figure is then the
	// portfolio's, and nothing personal of whoever asks is in it.
	one bool
	// lost is the portfolios the caller marked that are no longer open to them.
	lost []string
}

func (c counted) all() AccountSet {
	var out AccountSet
	for _, p := range c.parts {
		out.PortfolioIDs = append(out.PortfolioIDs, p.set.PortfolioIDs...)
		if p.set.WithoutPortfolioOf != "" {
			out.WithoutPortfolioOf = p.set.WithoutPortfolioOf
		}
	}
	return out
}

// toProto names the portfolios counted, for whoever adds a figure to these.
func (c counted) toProto() []*apiv1.CountedPortfolio {
	var out []*apiv1.CountedPortfolio
	for _, part := range c.parts {
		for _, id := range part.set.PortfolioIDs {
			p := part.portfolios[id]
			row := &apiv1.CountedPortfolio{Id: id, Name: p.Name}
			row.BudgetAmount, row.BudgetCurrencyAssetId = budgetToProto(p.Budget)
			out = append(out, row)
		}
	}
	return out
}

// lostNote says that a figure is not over the portfolios the person marked.
func (c counted) lostNote() []string {
	if len(c.lost) == 0 {
		return nil
	}
	return []string{fmt.Sprintf("%d portfolio(s) marked to count here are no longer open to you, so this is over fewer portfolios than before", len(c.lost))}
}

func (c *counted) add(p *entity.Portfolio, foreign bool) {
	i := slices.IndexFunc(c.parts, func(part countedPart) bool { return part.ownerID == p.UserID })
	if i < 0 {
		i = len(c.parts)
		c.parts = append(c.parts, countedPart{ownerID: p.UserID, foreign: foreign, portfolios: map[string]*entity.Portfolio{}})
	}
	c.parts[i].set.PortfolioIDs = append(c.parts[i].set.PortfolioIDs, p.ID)
	c.parts[i].portfolios[p.ID] = p
}

// drop leaves the portfolios out; one that is not counted anyway changes nothing.
func (c *counted) drop(portfolioIDs []string) {
	for i := range c.parts {
		part := &c.parts[i]
		for _, id := range portfolioIDs {
			delete(part.portfolios, id)
		}
		part.set.PortfolioIDs = slices.DeleteFunc(part.set.PortfolioIDs, func(id string) bool { return part.portfolios[id] == nil })
	}
}

func inTotal(m marks.Mark) bool  { return m.InTotal }
func inRunway(m marks.Mark) bool { return m.InRunway }

// countedFor is the set of the user's figures: their portfolios and those opened
// to them that they marked, and their accounts in no portfolio. includeExcluded
// counts every portfolio of their own, marked or not.
func (h *Handler) countedFor(ctx context.Context, userID string, where func(marks.Mark) bool, includeExcluded bool) (counted, error) {
	stored, err := h.readMarks(ctx)
	if err != nil {
		return counted{}, err
	}
	out := counted{parts: []countedPart{{
		ownerID: userID, set: AccountSet{WithoutPortfolioOf: userID}, portfolios: map[string]*entity.Portfolio{},
	}}}
	own, open, err := h.ownAndOpen(ctx, userID)
	if err != nil {
		return counted{}, err
	}
	for _, p := range own {
		if includeExcluded || where(markOf(stored, p)) {
			out.add(p, false)
		}
	}
	for _, p := range open {
		if where(markOf(stored, p)) {
			out.add(p, true)
		}
	}
	out.lost = lostMarks(stored, where, own, open)
	return out, nil
}

// countedOne is the set of one portfolio the caller may read, marked or not.
func (h *Handler) countedOne(ctx context.Context, portfolioID string) (counted, error) {
	p, guest, err := h.readablePortfolio(ctx, portfolioID)
	if err != nil {
		return counted{}, err
	}
	out := counted{one: true}
	out.add(p, guest)
	return out, nil
}

// markOf is where a portfolio counts. One of somebody else counts nowhere until
// it is marked, by the access it was marked under.
func markOf(stored marks.Marks, p *entity.Portfolio) marks.Mark {
	if p.Access == "" {
		return stored.Own(p.ID, p.ExcludedFromTotals)
	}
	basis := accessBasis(p)
	if m, ok := stored[p.ID]; ok && m.Basis == basis {
		return m
	}
	return marks.Mark{Basis: basis}
}

// accessBasis is what a mark on a portfolio of somebody else rests on; see
// marks.Mark.Basis.
func accessBasis(p *entity.Portfolio) string {
	return "access:" + strconv.FormatInt(p.AccessSince.UnixMicro(), 10)
}

// lostMarks is the ids marked to count that do not any more, because the
// portfolio is closed to the person or was opened to them anew. A portfolio of
// their own is never lost: what changed about it they changed.
func lostMarks(stored marks.Marks, where func(marks.Mark) bool, own, open []*entity.Portfolio) []string {
	kept := map[string]bool{}
	for _, p := range own {
		kept[p.ID] = true
	}
	for _, p := range open {
		kept[p.ID] = stored[p.ID].Basis == accessBasis(p)
	}
	var out []string
	for _, id := range slices.Sorted(maps.Keys(stored)) {
		if where(stored[id]) && !kept[id] {
			out = append(out, id)
		}
	}
	return out
}

// ownAndOpen is the portfolios of the user and those opened to them.
func (h *Handler) ownAndOpen(ctx context.Context, userID string) (own, open []*entity.Portfolio, err error) {
	if own, err = h.allPortfolios(ctx, ListPortfoliosOpts{UserID: userID}); err != nil {
		return nil, nil, err
	}
	open, err = h.allPortfolios(ctx, ListPortfoliosOpts{SharedWith: userID})
	return own, open, err
}

func (h *Handler) allPortfolios(ctx context.Context, opts ListPortfoliosOpts) ([]*entity.Portfolio, error) {
	opts.PageSize = healthAccountsPageSize
	var out []*entity.Portfolio
	for {
		page, next, err := h.store.ListPortfolios(ctx, opts)
		if err != nil {
			return nil, toConnectError(err)
		}
		out = append(out, page...)
		if next == "" {
			return out, nil
		}
		opts.PageToken = next
	}
}

// readMarks reads the caller's marks. A setting that cannot be read is an error
// and not an absence: the figures would change without a word.
func (h *Handler) readMarks(ctx context.Context) (marks.Marks, error) {
	if h.setClient == nil {
		return marks.Marks{}, nil
	}
	resp, err := h.setClient.GetSetting(ctx, connect.NewRequest(&apiv1.GetSettingRequest{Key: marks.SettingKey}))
	if connect.CodeOf(err) == connect.CodeNotFound {
		return marks.Marks{}, nil
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("read the portfolio marks: %w", err))
	}
	out, err := marks.Parse([]byte(resp.Msg.GetSetting().GetValue()))
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return out, nil
}

// changeMarks rewrites the caller's marks, which are one setting.
//
// shortcut: two changes at once are kept apart within this process only; give the
// settings service a compare-and-set if several ever serve portfolios.
func (h *Handler) changeMarks(ctx context.Context, userID string, change func(marks.Marks)) error {
	if h.setClient == nil {
		return connect.NewError(connect.CodeUnimplemented, errors.New("settings client not configured"))
	}
	defer h.lockMarks(userID)()
	stored, err := h.readMarks(ctx)
	if err != nil {
		return err
	}
	before := maps.Clone(stored)
	change(stored)
	if maps.Equal(before, stored) {
		return nil
	}
	value, err := stored.Format()
	if err != nil {
		return connect.NewError(connect.CodeInternal, err)
	}
	if _, err := h.setClient.SetSetting(ctx, connect.NewRequest(&apiv1.SetSettingRequest{Key: marks.SettingKey, Value: value})); err != nil {
		return fmt.Errorf("write the portfolio marks: %w", err)
	}
	return nil
}

// lockMarks makes the changes of one person's marks wait for each other.
func (h *Handler) lockMarks(userID string) (unlock func()) {
	lock, _ := h.markLocks.LoadOrStore(userID, &sync.Mutex{})
	lock.(*sync.Mutex).Lock()
	return lock.(*sync.Mutex).Unlock
}

// SetPortfolioMarks says where a portfolio counts for the caller. It changes
// nobody else's figures, so it needs no more than the right to read, given by the
// owner: an administrator's role does not make the money theirs to count.
func (h *Handler) SetPortfolioMarks(ctx context.Context, req *connect.Request[apiv1.SetPortfolioMarksRequest]) (*connect.Response[apiv1.PortfolioMarks], error) {
	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}
	id := req.Msg.GetPortfolioId()
	p, _, refusal := h.readablePortfolio(ctx, id)
	if refusal == nil {
		if refusal = h.addAccessOfAdmin(ctx, p); refusal == nil && p.UserID != user.ID && p.Access == "" {
			refusal = connect.NewError(connect.CodeNotFound, errors.New("portfolio not found"))
		}
	}
	if refusal != nil && connect.CodeOf(refusal) != connect.CodeNotFound {
		return nil, refusal
	}
	var out marks.Mark
	found := refusal == nil
	err := h.changeMarks(ctx, user.ID, func(stored marks.Marks) {
		if !found {
			// What is no longer theirs may still be taken off their own list.
			var listed bool
			if out, listed = stored[id]; !listed || req.Msg.GetInTotal() || req.Msg.GetInRunway() {
				return
			}
			refusal = nil
			out.InTotal = out.InTotal && req.Msg.InTotal == nil
			out.InRunway = out.InRunway && req.Msg.InRunway == nil
			if stored[id] = out; !out.Counted() {
				delete(stored, id)
			}
			return
		}
		unmarked := markOf(nil, p)
		out = markOf(stored, p)
		if req.Msg.InTotal != nil {
			out.InTotal = req.Msg.GetInTotal()
		}
		if req.Msg.InRunway != nil {
			out.InRunway = req.Msg.GetInRunway()
		}
		if stored[id] = out; out == unmarked {
			delete(stored, id)
		}
	})
	if err != nil {
		return nil, err
	}
	if refusal != nil {
		return nil, refusal
	}
	return connect.NewResponse(marksToProto(out)), nil
}

// forgetMark drops the caller's mark on a portfolio they deleted, which they need
// not be told is gone. The deletion stands whether or not this succeeds.
func (h *Handler) forgetMark(ctx context.Context, portfolioID string) {
	user, ok := middleware.UserFromContext(ctx)
	if !ok || h.setClient == nil {
		return
	}
	if err := h.changeMarks(ctx, user.ID, func(stored marks.Marks) { delete(stored, portfolioID) }); err != nil {
		h.log.WarnContext(ctx, "mark of a deleted portfolio not removed", "portfolio_id", portfolioID, "error", err)
	}
}

func marksToProto(m marks.Mark) *apiv1.PortfolioMarks {
	return &apiv1.PortfolioMarks{InTotal: m.InTotal, InRunway: m.InRunway}
}
