package portfolio

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"

	"connectrpc.com/connect"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/store"
)

// What the owner of a portfolio lets other people do with it (ADR-015, decisions
// 2 and 5). It is granted here and nowhere else: ownedPortfolio and ownedAccount
// know nothing of access, so an RPC that calls none of these stays closed to
// everyone but the owner.
//
// Nothing is remembered between requests: access is read each time, so it ends
// with the next request after it is withdrawn.

// readablePortfolio loads a portfolio the caller may read: as ownedPortfolio
// does, or, with guest set, because its owner gave them access, at any level.
// What a guest is answered goes through the ForGuest functions below. Anyone else
// gets the refusal ownedPortfolio gives.
func (h *Handler) readablePortfolio(ctx context.Context, id string) (p *entity.Portfolio, guest bool, err error) {
	p, refusal := h.ownedPortfolio(ctx, id)
	if refusal == nil {
		return p, false, nil
	}
	if connect.CodeOf(refusal) != connect.CodeNotFound {
		return nil, false, refusal
	}
	user, err := signedIn(ctx)
	if err != nil {
		return nil, false, err
	}
	p, err = h.store.SharedPortfolio(ctx, user.ID, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, false, refusal
	}
	if err != nil {
		return nil, false, toConnectError(err)
	}
	return p, true, nil
}

// addAccessOfAdmin says on a portfolio an administrator reads by their role what
// its owner gave them besides: the role lets them read it, and not make a rule
// in it, which edit does.
func (h *Handler) addAccessOfAdmin(ctx context.Context, p *entity.Portfolio) error {
	user, err := signedIn(ctx)
	if err != nil {
		return err
	}
	if p.UserID == user.ID {
		return nil
	}
	given, err := h.store.SharedPortfolio(ctx, user.ID, p.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return toConnectError(err)
	}
	p.Access, p.AccessSince, p.OwnerName = given.Access, given.AccessSince, given.OwnerName
	return nil
}

// portfolioForGuest leaves out the free-form data, which the owner and their
// clients keep there for themselves.
func portfolioForGuest(p *entity.Portfolio) *apiv1.Portfolio {
	out := portfolioToProto(p)
	out.Data = nil
	return out
}

// categoriesInUse is those of categories a viewer needs: the system ones, which
// everybody has, and of the owner's own what the portfolio is classified under,
// with their parents. An editor picks from all of them.
func (h *Handler) categoriesInUse(ctx context.Context, portfolioID string, categories []*entity.ExpenseCategory) ([]*entity.ExpenseCategory, error) {
	used, err := h.store.CategoriesUsedIn(ctx, portfolioID)
	if err != nil {
		return nil, toConnectError(err)
	}
	for _, c := range categories {
		if used[c.ID] && c.ParentID != "" {
			used[c.ParentID] = true
		}
	}
	return slices.DeleteFunc(categories, func(c *entity.ExpenseCategory) bool { return !c.IsSystem() && !used[c.ID] }), nil
}

// nameForGuest is an account's name without what its data identifies it by: a
// sync names a broker's account after its number, and a wallet may be called by
// its address.
func nameForGuest(a *entity.Account) string {
	name := a.Name
	for _, id := range append(walletAddresses(a), a.Data[entity.BrokerAccountDataKey]) {
		if id = strings.TrimSpace(id); id == "" {
			continue
		}
		bare := regexp.MustCompile(`(?i)\s*\(\s*` + regexp.QuoteMeta(id) + `\s*\)|` + regexp.QuoteMeta(id))
		name = bare.ReplaceAllString(name, "")
	}
	if name = strings.TrimSpace(name); name == "" {
		return "account"
	}
	return name
}

// accountForGuest is the name and the type, and what ties them to a position.
// It is built up rather than cut down, so a field added to Account is not shown
// until somebody decides it is.
func accountForGuest(a *entity.Account) *apiv1.Account {
	return &apiv1.Account{
		Id: a.ID, UserId: a.UserID, Name: nameForGuest(a), Type: apiv1.AccountType(a.Type), PortfolioId: &a.PortfolioID,
	}
}

// holdingForGuest leaves out the import, and the account when it lies outside the
// portfolio: an empty position may be left there.
func holdingForGuest(p *apiv1.Holding, accountIn bool) *apiv1.Holding {
	p.ImportId = nil
	if !accountIn {
		p.AccountId = ""
	}
	return p
}

// ledgerEventForGuest leaves out what leads to the account rather than to the
// money: the source's own id (a transaction hash names the wallet it was sent
// from) and the provider behind the sync. The payee of an imported event is left
// out as well: it is a line of the owner's bank statement.
func ledgerEventForGuest(e *entity.LedgerEvent) *apiv1.LedgerEvent {
	out := ledgerEventToProto(e)
	out.ExternalRef, out.ImportId, out.Payee = nil, nil, nil
	out.Source, _, _ = strings.Cut(out.Source, ":")
	return out
}

// errPayeeOfOwner refuses a guest the search by payee: what it finds would tell
// what ledgerEventForGuest leaves out.
var errPayeeOfOwner = connect.NewError(connect.CodePermissionDenied, errors.New("only the owner of the account can search it by payee"))

// outflowJudge is how an outflow in somebody else's portfolio is classified: by
// its owner's addresses and categories, or not at all.
type outflowJudge struct {
	ownerID string
	own     map[string]bool
	refusal error
}

// judgeSharedOutflows adds to byID the events among ids that lie in portfolios
// the user has access to, and says of each how it is judged. An event the user
// may not even see is in neither, and reads as not found.
func (h *Handler) judgeSharedOutflows(ctx context.Context, userID string, ids []string, byID map[string]*entity.LedgerEvent) (map[string]outflowJudge, error) {
	var missing []string
	for _, id := range ids {
		if byID[id] == nil {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return nil, nil
	}
	events, _, err := h.store.ListLedgerEvents(ctx, ListLedgerOpts{SharedWith: userID, IDs: missing, PageSize: maxImportBatch})
	if err != nil {
		return nil, toConnectError(err)
	}
	out := map[string]outflowJudge{}
	byAccount, byOwner := map[string]*entity.SharedAccount{}, map[string]outflowJudge{}
	for _, e := range events {
		account, seen := byAccount[e.AccountID]
		if !seen {
			if account, err = h.store.SharedAccount(ctx, userID, e.AccountID); err != nil {
				return nil, toConnectError(err)
			}
			byAccount[e.AccountID] = account
		}
		if account == nil {
			continue // withdrawn since the events were read
		}
		byID[e.ID] = e
		if account.Level != entity.AccessEdit {
			out[e.ID] = outflowJudge{refusal: errors.New("you may view this portfolio, not edit it")}
			continue
		}
		if e.ArrivalEventID != "" {
			// Classifying it anew would drop the arrival, which only the owner can
			// confirm again.
			out[e.ID] = outflowJudge{refusal: store.ErrArrivalConfirmed}
			continue
		}
		judge, seen := byOwner[account.OwnerID]
		if !seen {
			own, gaps, err := h.ownerAddresses(ctx, account.OwnerID)
			if err != nil {
				return nil, err
			}
			judge = outflowJudge{ownerID: account.OwnerID, own: own.own}
			if gaps.unreadable > 0 {
				// As for one's own, where a commit is refused; why is not the
				// guest's to know.
				judge = outflowJudge{refusal: errors.New("cannot be classified now: what is known of the owner's own transfers is incomplete")}
			}
			byOwner[account.OwnerID] = judge
		}
		out[e.ID] = judge
	}
	return out, nil
}

// unresolvedPayersForGuest names no provider: the namespace of a paper the
// catalogue lacks is the slug of the broker it came from. It is all an income
// report leaves out for a guest.
func unresolvedPayersForGuest(payers []*apiv1.UnresolvedPayer) []*apiv1.UnresolvedPayer {
	for _, u := range payers {
		u.RefSource = ""
	}
	return payers
}

var errSharedAndUser = connect.NewError(connect.CodeInvalidArgument,
	errors.New("shared_with_me and user_id exclude each other"))

func accessLevelToProto(l entity.AccessLevel) apiv1.PortfolioAccessLevel {
	switch l {
	case entity.AccessView:
		return apiv1.PortfolioAccessLevel_PORTFOLIO_ACCESS_LEVEL_VIEW
	case entity.AccessEdit:
		return apiv1.PortfolioAccessLevel_PORTFOLIO_ACCESS_LEVEL_EDIT
	}
	return apiv1.PortfolioAccessLevel_PORTFOLIO_ACCESS_LEVEL_UNSPECIFIED
}

func accessLevelFromProto(l apiv1.PortfolioAccessLevel) (entity.AccessLevel, error) {
	switch l {
	case apiv1.PortfolioAccessLevel_PORTFOLIO_ACCESS_LEVEL_VIEW:
		return entity.AccessView, nil
	case apiv1.PortfolioAccessLevel_PORTFOLIO_ACCESS_LEVEL_EDIT:
		return entity.AccessEdit, nil
	}
	return "", connect.NewError(connect.CodeInvalidArgument, errors.New("level is required: view or edit"))
}
