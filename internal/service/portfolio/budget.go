package portfolio

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/amount"
	"github.com/foxcool/greedy-eye/internal/entity"
)

// SetBudget writes what a portfolio is meant to spend in a month (ADR-015,
// decision 12), for its owner and whoever may edit it. An administrator's role
// reads a portfolio and gives no say in it.
func (h *Handler) SetBudget(ctx context.Context, req *connect.Request[apiv1.SetBudgetRequest]) (*connect.Response[apiv1.Portfolio], error) {
	user, err := signedIn(ctx)
	if err != nil {
		return nil, err
	}
	p, guest, err := h.readablePortfolio(ctx, req.Msg.GetPortfolioId())
	if err != nil {
		return nil, err
	}
	if p.UserID != user.ID {
		if err := h.addAccessOfAdmin(ctx, p); err != nil {
			return nil, err
		}
		switch p.Access {
		case entity.AccessEdit:
		case "":
			return nil, connect.NewError(connect.CodeNotFound, errors.New("portfolio not found"))
		default:
			return nil, connect.NewError(connect.CodePermissionDenied, errors.New("you may view this portfolio, not edit it"))
		}
	}
	if p.Budget, err = h.budgetFromRequest(ctx, req.Msg); err != nil {
		return nil, err
	}
	if p.UpdatedAt, err = h.store.SetPortfolioBudget(ctx, p.ID, p.Budget); err != nil {
		return nil, toConnectError(err)
	}
	if guest {
		return connect.NewResponse(portfolioForGuest(p)), nil
	}
	return connect.NewResponse(portfolioToProto(p)), nil
}

// budgetFromRequest is what the budget is to become, nil when it is removed.
func (h *Handler) budgetFromRequest(ctx context.Context, req *apiv1.SetBudgetRequest) (*entity.Budget, error) {
	invalid := func(format string, args ...any) error {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(format, args...))
	}
	currency := strings.TrimSpace(req.GetCurrency())
	if req.GetRemove() {
		if req.GetMonthlyAmount() != "" || currency != "" {
			return nil, invalid("remove takes no monthly_amount or currency")
		}
		return nil, nil
	}
	monthly, err := amount.Parse(strings.TrimSpace(req.GetMonthlyAmount()))
	if err != nil {
		return nil, invalid("monthly_amount %q: %w", req.GetMonthlyAmount(), err)
	}
	if !monthly.IsPositive() {
		return nil, invalid("monthly_amount must be positive")
	}
	if currency == "" {
		return nil, invalid("currency is required beside monthly_amount")
	}
	if h.mdClient == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("market data client not configured"))
	}
	asset, err := h.mdClient.GetAsset(ctx, connect.NewRequest(&apiv1.GetAssetRequest{Id: currency}))
	if err != nil {
		return nil, err
	}
	return &entity.Budget{Amount: monthly, CurrencyAssetID: asset.Msg.GetId()}, nil
}

func budgetToProto(b *entity.Budget) (amount, currencyAssetID string) {
	if b == nil {
		return "", ""
	}
	return b.Amount.String(), b.CurrencyAssetID
}
