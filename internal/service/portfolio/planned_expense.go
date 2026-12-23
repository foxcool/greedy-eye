package portfolio

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/shopspring/decimal"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/amount"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/foxcool/greedy-eye/internal/middleware"
)

// CreatePlannedExpense records a plan of the caller.
func (h *Handler) CreatePlannedExpense(ctx context.Context, req *connect.Request[apiv1.CreatePlannedExpenseRequest]) (*connect.Response[apiv1.PlannedExpense], error) {
	user, err := h.spendingCaller(ctx)
	if err != nil {
		return nil, err
	}
	plan, err := h.plannedFields(ctx, &apiv1.PlannedExpense{
		Date: req.Msg.GetDate(), Amount: req.Msg.GetAmount(), CurrencyAssetId: req.Msg.GetCurrencyAssetId(),
		CategoryId: req.Msg.GetCategoryId(), Note: req.Msg.GetNote(),
	}, plannedUpdatable)
	if err != nil {
		return nil, err
	}
	plan.UserID = user.ID
	created, err := h.store.CreatePlannedExpense(ctx, plan)
	if err != nil {
		return nil, toConnectError(err)
	}
	return connect.NewResponse(plannedExpenseToProto(created)), nil
}

// GetPlannedExpense returns one plan of the caller.
func (h *Handler) GetPlannedExpense(ctx context.Context, req *connect.Request[apiv1.GetPlannedExpenseRequest]) (*connect.Response[apiv1.PlannedExpense], error) {
	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}
	plan, err := h.store.GetPlannedExpense(ctx, user.ID, req.Msg.GetId())
	if err != nil {
		return nil, toConnectError(err)
	}
	return connect.NewResponse(plannedExpenseToProto(plan)), nil
}

// UpdatePlannedExpense writes the masked fields of one plan of the caller.
func (h *Handler) UpdatePlannedExpense(ctx context.Context, req *connect.Request[apiv1.UpdatePlannedExpenseRequest]) (*connect.Response[apiv1.PlannedExpense], error) {
	user, err := h.spendingCaller(ctx)
	if err != nil {
		return nil, err
	}
	fields, err := resolveMask(req.Msg.GetUpdateMask(), plannedUpdatable)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	plan, err := h.plannedFields(ctx, req.Msg.GetPlannedExpense(), fields)
	if err != nil {
		return nil, err
	}
	plan.ID, plan.UserID = req.Msg.GetPlannedExpense().GetId(), user.ID
	updated, err := h.store.UpdatePlannedExpense(ctx, plan, fields)
	if err != nil {
		return nil, toConnectError(err)
	}
	return connect.NewResponse(plannedExpenseToProto(updated)), nil
}

// DeletePlannedExpense removes one plan of the caller.
func (h *Handler) DeletePlannedExpense(ctx context.Context, req *connect.Request[apiv1.DeletePlannedExpenseRequest]) (*connect.Response[emptypb.Empty], error) {
	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}
	if err := h.store.DeletePlannedExpense(ctx, user.ID, req.Msg.GetId()); err != nil {
		return nil, toConnectError(err)
	}
	return connect.NewResponse(&emptypb.Empty{}), nil
}

// ListPlannedExpenses returns every plan of the caller, by date.
func (h *Handler) ListPlannedExpenses(ctx context.Context, _ *connect.Request[apiv1.ListPlannedExpensesRequest]) (*connect.Response[apiv1.ListPlannedExpensesResponse], error) {
	user, ok := middleware.UserFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("user not found in context"))
	}
	plans, err := h.store.ListPlannedExpenses(ctx, user.ID)
	if err != nil {
		return nil, toConnectError(err)
	}
	out := &apiv1.ListPlannedExpensesResponse{}
	for _, p := range plans {
		out.PlannedExpenses = append(out.PlannedExpenses, plannedExpenseToProto(p))
	}
	return connect.NewResponse(out), nil
}

// GetExpenseForecast gathers what buildForecast adds up. The burn is asked of
// GetBurn, so the forecast and the burn cannot answer under two rules.
func (h *Handler) GetExpenseForecast(ctx context.Context, req *connect.Request[apiv1.GetExpenseForecastRequest]) (*connect.Response[apiv1.GetExpenseForecastResponse], error) {
	user, err := h.spendingCaller(ctx)
	if err != nil {
		return nil, err
	}
	months := int(req.Msg.GetMonths())
	if months < 1 || months > maxForecastMonths {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("months must be between 1 and %d", maxForecastMonths))
	}
	quoteAssetID, err := h.displayAsset(ctx, req.Msg.GetQuoteAssetId())
	if err != nil {
		return nil, err
	}
	burn, err := h.GetBurn(ctx, connect.NewRequest(&apiv1.GetBurnRequest{
		QuoteAssetId: &quoteAssetID, IncludeExcludedPortfolios: req.Msg.IncludeExcludedPortfolios,
	}))
	if err != nil {
		return nil, err
	}
	var monthly *decimal.Decimal
	if burn.Msg.MonthlyValue != nil {
		cents, err := decimal.NewFromString(burn.Msg.GetMonthlyValue())
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("monthly burn: %w", err))
		}
		monthly = new(cents.Shift(-incomeValueDecimals))
	}

	plans, err := h.store.ListPlannedExpenses(ctx, user.ID)
	if err != nil {
		return nil, toConnectError(err)
	}
	now := time.Now()
	currencies := make([]string, 0, len(plans))
	for _, p := range plans {
		currencies = append(currencies, p.CurrencyAssetID)
	}
	assets, err := h.assetsByID(ctx, currencies)
	if err != nil {
		return nil, err
	}
	// Only stored prices: par stands in for a past spend, not for today's rate.
	prices, err := h.spendingPricesOf(ctx, assets, quoteAssetID, now)
	if err != nil {
		return nil, err
	}
	forecast := buildForecast(plans, monthly, months, now, prices.at)
	return connect.NewResponse(forecastToProto(forecast, req.Msg.GetMonths(), burn.Msg, assets)), nil
}

// plannedFields checks the named fields of in and returns a plan holding them.
func (h *Handler) plannedFields(ctx context.Context, in *apiv1.PlannedExpense, fields []string) (*entity.PlannedExpense, error) {
	invalid := func(format string, args ...any) error {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(format, args...))
	}
	out := &entity.PlannedExpense{}
	for _, field := range fields {
		switch field {
		case "date":
			day, err := time.Parse(time.DateOnly, in.GetDate())
			if err != nil {
				return nil, invalid("date %q is not a YYYY-MM-DD day", in.GetDate())
			}
			out.Date = day
		case "amount":
			value, err := amount.Parse(in.GetAmount())
			if err != nil {
				return nil, invalid("invalid amount %q: %w", in.GetAmount(), err)
			}
			if !value.IsPositive() {
				return nil, invalid("amount must be positive")
			}
			out.Amount = value
		case "currency_asset_id":
			named := strings.TrimSpace(in.GetCurrencyAssetId())
			if named == "" {
				return nil, invalid("currency_asset_id is required")
			}
			asset, err := h.mdClient.GetAsset(ctx, connect.NewRequest(&apiv1.GetAssetRequest{Id: named}))
			if err != nil {
				return nil, err
			}
			if !isStable(asset.Msg) {
				return nil, invalid("asset %s is neither a currency nor a listed stablecoin", named)
			}
			out.CurrencyAssetID = asset.Msg.GetId()
		case "category_id":
			named := strings.TrimSpace(in.GetCategoryId())
			if named == "" {
				return nil, invalid("category_id is required")
			}
			category, err := h.usableCategory(ctx, named)
			if err != nil {
				return nil, err
			}
			out.CategoryID = category.ID
		case "note":
			out.Note = strings.TrimSpace(in.GetNote())
			if utf8.RuneCountInString(out.Note) > maxOutflowTextLen {
				return nil, invalid("note is longer than %d characters", maxOutflowTextLen)
			}
		}
	}
	return out, nil
}

func plannedExpenseToProto(p *entity.PlannedExpense) *apiv1.PlannedExpense {
	return &apiv1.PlannedExpense{
		Id: p.ID, Date: p.Date.Format(time.DateOnly), Amount: p.Amount.String(),
		CurrencyAssetId: p.CurrencyAssetID, CategoryId: p.CategoryID, Note: p.Note,
		CreatedAt: timestamppb.New(p.CreatedAt), UpdatedAt: timestamppb.New(p.UpdatedAt),
	}
}

func forecastToProto(f expenseForecast, months int32, burn *apiv1.GetBurnResponse, assets map[string]*apiv1.Asset) *apiv1.GetExpenseForecastResponse {
	rows := func(plans []forecastPlan) []*apiv1.ForecastPlan {
		var out []*apiv1.ForecastPlan
		for _, p := range plans {
			row := &apiv1.ForecastPlan{
				PlannedExpense: plannedExpenseToProto(p.plan), CurrencySymbol: assets[p.plan.CurrencyAssetID].GetSymbol(),
			}
			if p.valued {
				row.Value = new(spendingCents(p.value))
			}
			out = append(out, row)
		}
		return out
	}
	out := &apiv1.GetExpenseForecastResponse{
		QuoteAssetId: burn.GetQuoteAssetId(), ValueDecimals: incomeValueDecimals, Months: months,
		HorizonFrom: f.from.Format(time.DateOnly), HorizonTo: f.to.Format(time.DateOnly),
		Status:       apiv1.ExpenseForecastStatus_EXPENSE_FORECAST_STATUS_COMPLETE,
		PlannedValue: spendingCents(f.planned),
		Planned:      rows(f.counted), Unvalued: rows(f.unvalued), Overdue: rows(f.overdue),
		Burn: burn,
	}
	if len(f.unvalued) > 0 {
		out.Status = apiv1.ExpenseForecastStatus_EXPENSE_FORECAST_STATUS_PLANS_UNVALUED
	}
	if f.total == nil {
		out.Status = apiv1.ExpenseForecastStatus_EXPENSE_FORECAST_STATUS_BURN_UNKNOWN
		// A figure set by hand that cannot be valued is why the observed one does
		// not apply, so its reason comes first.
		out.StatusReason = cmp.Or(burn.GetManualUnknownReason(), burn.GetObservedUnknownReason())
		return out
	}
	out.BurnValue, out.TotalValue = new(spendingCents(*f.burn)), new(spendingCents(*f.total))
	return out
}
