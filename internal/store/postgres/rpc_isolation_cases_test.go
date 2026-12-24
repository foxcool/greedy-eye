//go:build integration

package postgres

import (
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
)

// rpcCases gives every RPC its class (see rpcClass). An attempt on a personal
// one names the first user's rows; one on a shared RPC only has to be answered.
var rpcCases = map[string]rpcCase{
	// --- PortfolioService ---

	"PortfolioService/CreatePortfolio": {personal, func(w *isolationWorld) []attempt {
		return []attempt{{msg: &apiv1.CreatePortfolioRequest{Portfolio: &apiv1.Portfolio{Id: w.main.ID, UserId: w.user.ID, Name: "forged"}},
			admin: adminNever, shows: func(m proto.Message) bool { return m.(*apiv1.Portfolio).GetUserId() == w.user.ID }}}
	}},
	"PortfolioService/GetPortfolio": {personal, func(w *isolationWorld) []attempt {
		return notFound(&apiv1.GetPortfolioRequest{Id: w.main.ID})
	}},
	"PortfolioService/UpdatePortfolio": {personal, func(w *isolationWorld) []attempt {
		return notFound(&apiv1.UpdatePortfolioRequest{
			Portfolio: &apiv1.Portfolio{Id: w.main.ID, UserId: w.user.ID, Description: new("x")}, UpdateMask: mask("description")})
	}},
	"PortfolioService/DeletePortfolio": {personal, func(w *isolationWorld) []attempt {
		return destroys(&apiv1.DeletePortfolioRequest{Id: w.main.ID})
	}},
	"PortfolioService/ListPortfolios": {personal, func(w *isolationWorld) []attempt {
		return []attempt{
			{name: "all", msg: &apiv1.ListPortfoliosRequest{}, admin: adminNever},
			{name: "of another user", msg: &apiv1.ListPortfoliosRequest{UserId: &w.user.ID}},
		}
	}},
	"PortfolioService/CalculatePortfolioValue": {personal, func(w *isolationWorld) []attempt {
		return notFound(&apiv1.CalculatePortfolioValueRequest{PortfolioId: w.main.ID, QuoteAssetId: w.usd.ID})
	}},
	"PortfolioService/GetLiquidity": {personal, func(w *isolationWorld) []attempt {
		return []attempt{{msg: &apiv1.GetLiquidityRequest{QuoteAssetId: &w.usd.ID, IncludeExcludedPortfolios: new(true)}, admin: adminNever}}
	}},
	"PortfolioService/ListUnpricedHoldings": {personal, func(w *isolationWorld) []attempt {
		return []attempt{
			{name: "all", msg: &apiv1.ListUnpricedHoldingsRequest{QuoteAssetId: &w.usd.ID}, admin: adminNever},
			// The role opens the portfolio, and the list is then scoped to the
			// caller, so an administrator gets an empty page.
			{name: "of a portfolio", msg: &apiv1.ListUnpricedHoldingsRequest{PortfolioId: &w.main.ID, QuoteAssetId: &w.usd.ID}, want: connect.CodeNotFound},
		}
	}},
	"PortfolioService/GetPortfolioPerformance": {personal, func(w *isolationWorld) []attempt {
		return notFound(&apiv1.GetPortfolioPerformanceRequest{PortfolioId: w.main.ID, BenchmarkAssetId: w.usd.ID})
	}},
	"PortfolioService/CreateHolding": {personal, func(w *isolationWorld) []attempt {
		return []attempt{
			{name: "in a foreign account", want: connect.CodeNotFound, msg: &apiv1.CreateHoldingRequest{
				Holding: &apiv1.Holding{Id: w.holding, AccountId: w.manual.ID, AssetId: w.usdt.ID, Amount: "1"}}},
			{name: "in a foreign portfolio", want: connect.CodeNotFound, own: true, msg: &apiv1.CreateHoldingRequest{
				Holding: &apiv1.Holding{AccountId: w.theirAccount, PortfolioId: &w.main.ID, AssetId: w.usdt.ID, Amount: "1"}}},
		}
	}},
	"PortfolioService/GetHolding": {personal, func(w *isolationWorld) []attempt {
		return notFound(&apiv1.GetHoldingRequest{Id: w.holding})
	}},
	"PortfolioService/UpdateHolding": {personal, func(w *isolationWorld) []attempt {
		return []attempt{
			{name: "of a foreign account", want: connect.CodeNotFound, msg: &apiv1.UpdateHoldingRequest{
				Holding: &apiv1.Holding{Id: w.holding, AccountId: w.hot.ID, Amount: "1", Decimals: 6}, UpdateMask: mask("amount")}},
			{name: "into a foreign portfolio", want: connect.CodeNotFound, own: true, msg: &apiv1.UpdateHoldingRequest{
				Holding: &apiv1.Holding{Id: w.theirHolding, PortfolioId: &w.main.ID}, UpdateMask: mask("portfolio_id")}},
		}
	}},
	"PortfolioService/DeleteHolding": {personal, func(w *isolationWorld) []attempt {
		return destroys(&apiv1.DeleteHoldingRequest{Id: w.holding})
	}},
	"PortfolioService/ImportPositions": {personal, func(w *isolationWorld) []attempt {
		return notFound(&apiv1.ImportPositionsRequest{AccountId: w.manual.ID, FullSnapshot: true,
			Positions: []*apiv1.ImportPositionItem{{AssetId: &w.usdt.ID, Amount: "1"}}})
	}},
	"PortfolioService/ImportTransactions": {personal, func(w *isolationWorld) []attempt {
		return notFound(&apiv1.ImportTransactionsRequest{AccountId: w.manual.ID,
			Transactions: []*apiv1.ImportTransactionItem{{Kind: apiv1.LedgerEventKind_LEDGER_EVENT_KIND_DEPOSIT, ExecutedAt: timestamppb.Now()}}})
	}},
	"PortfolioService/ListHoldings": {personal, func(w *isolationWorld) []attempt {
		return []attempt{
			{name: "all", msg: &apiv1.ListHoldingsRequest{}, admin: adminNever},
			{name: "of an account", msg: &apiv1.ListHoldingsRequest{AccountId: &w.hot.ID}, admin: adminNever},
			{name: "of an asset", msg: &apiv1.ListHoldingsRequest{AssetId: &w.ghost.ID}, admin: adminNever},
			{name: "of a canonical asset", msg: &apiv1.ListHoldingsRequest{CanonicalAssetId: &w.ghost.ID}, admin: adminNever},
			{name: "of a portfolio", msg: &apiv1.ListHoldingsRequest{PortfolioId: &w.main.ID}, want: connect.CodeNotFound},
		}
	}},
	"PortfolioService/CreateAccount": {personal, func(w *isolationWorld) []attempt {
		forged := func(portfolioID *string) *apiv1.CreateAccountRequest {
			return &apiv1.CreateAccountRequest{Account: &apiv1.Account{Id: w.hot.ID, UserId: w.user.ID, Name: "forged",
				Type: apiv1.AccountType_ACCOUNT_TYPE_MANUAL, PortfolioId: portfolioID}}
		}
		return []attempt{
			{name: "for another user", msg: forged(nil), admin: adminNever,
				shows: func(m proto.Message) bool { return m.(*apiv1.Account).GetUserId() == w.user.ID }},
			// An administrator is refused too, as the portfolio is not the
			// account owner's, but with a reason of its own.
			{name: "in a foreign portfolio", msg: forged(&w.main.ID), want: connect.CodeNotFound},
		}
	}},
	"PortfolioService/GetAccount": {personal, func(w *isolationWorld) []attempt {
		return notFound(&apiv1.GetAccountRequest{Id: w.hot.ID})
	}},
	"PortfolioService/UpdateAccount": {personal, func(w *isolationWorld) []attempt {
		return []attempt{
			{name: "of another user", want: connect.CodeNotFound, msg: &apiv1.UpdateAccountRequest{
				Account: &apiv1.Account{Id: w.hot.ID, UserId: w.user.ID, Description: new("x")}, UpdateMask: mask("description")}},
			{name: "into a foreign portfolio", want: connect.CodeNotFound, own: true, msg: &apiv1.UpdateAccountRequest{
				Account: &apiv1.Account{Id: w.theirAccount, PortfolioId: &w.main.ID}, UpdateMask: mask("portfolio_id")}},
		}
	}},
	"PortfolioService/DeleteAccount": {personal, func(w *isolationWorld) []attempt {
		return destroys(&apiv1.DeleteAccountRequest{Id: w.idle.ID, Cascade: true})
	}},
	"PortfolioService/ListAccounts": {personal, func(w *isolationWorld) []attempt {
		return []attempt{
			{name: "all", msg: &apiv1.ListAccountsRequest{}, admin: adminNever},
			{name: "of another user", msg: &apiv1.ListAccountsRequest{UserId: &w.user.ID}},
		}
	}},
	"PortfolioService/ListProviders": {shared, func(*isolationWorld) []attempt {
		// No adapter registry in the test: the answer is about the build.
		return []attempt{{msg: &apiv1.ListProvidersRequest{}, want: connect.CodeUnimplemented}}
	}},
	"PortfolioService/ListLedger": {personal, func(w *isolationWorld) []attempt {
		return []attempt{{msg: &apiv1.ListLedgerRequest{AccountId: w.hot.ID}, admin: adminNever}}
	}},
	"PortfolioService/GetIncomeReport": {personal, func(w *isolationWorld) []attempt {
		from, to := w.period()
		return []attempt{
			{name: "of a portfolio", want: connect.CodeNotFound, msg: &apiv1.GetIncomeReportRequest{PortfolioId: &w.main.ID, From: from, To: to, QuoteAssetId: &w.usd.ID}},
			{name: "of an account", want: connect.CodeNotFound, msg: &apiv1.GetIncomeReportRequest{AccountId: &w.hot.ID, From: from, To: to, QuoteAssetId: &w.usd.ID}},
		}
	}},
	"PortfolioService/BackfillIncomePayers":   {class: administrative},
	"PortfolioService/BackfillCounterparties": {class: administrative},
	"PortfolioService/ListExpenseCategories": {personal, func(*isolationWorld) []attempt {
		return []attempt{{msg: &apiv1.ListExpenseCategoriesRequest{}, admin: adminNever}}
	}},
	"PortfolioService/CreateExpenseCategory": {personal, func(w *isolationWorld) []attempt {
		return []attempt{{msg: &apiv1.CreateExpenseCategoryRequest{Name: "child", ParentId: &w.category}, want: connect.CodeNotFound, admin: adminNever}}
	}},
	"PortfolioService/ListUnclassifiedOutflows": {personal, func(w *isolationWorld) []attempt {
		return []attempt{
			{name: "all", msg: &apiv1.ListUnclassifiedOutflowsRequest{}, admin: adminNever},
			{name: "of an account", msg: &apiv1.ListUnclassifiedOutflowsRequest{AccountId: &w.hot.ID}, admin: adminNever},
		}
	}},
	"PortfolioService/ClassifyOutflows": {personal, func(w *isolationWorld) []attempt {
		classify := func(eventID, categoryID string) *apiv1.ClassifyOutflowsRequest {
			return &apiv1.ClassifyOutflowsRequest{DryRun: new(false), Classifications: []*apiv1.OutflowClassification{{
				EventId: eventID, Kind: apiv1.ExpenseKind_EXPENSE_KIND_SPEND, CategoryId: &categoryID}}}
		}
		applied := func(m proto.Message) bool { return m.(*apiv1.ClassifyOutflowsResponse).GetFailed() == 0 }
		return []attempt{
			// Last: a classified outflow is no longer on the lists the owner is shown.
			{name: "of another user", msg: classify(w.sent.ID, w.food), admin: adminNever, shows: applied, last: true},
			{name: "under a foreign category", msg: classify(w.theirEvent, w.category), own: true, shows: applied},
		}
	}},
	"PortfolioService/ListSwapCandidates": {personal, func(w *isolationWorld) []attempt {
		from, to := w.period()
		return []attempt{{msg: &apiv1.ListSwapCandidatesRequest{From: from, To: to, QuoteAssetId: &w.usd.ID}, admin: adminNever}}
	}},
	"PortfolioService/ConfirmSwap": {personal, func(w *isolationWorld) []attempt {
		return []attempt{
			{name: "of another user", want: connect.CodeNotFound, admin: adminNever, msg: &apiv1.ConfirmSwapRequest{
				OutflowEventId: w.sent.ID, ArrivalEventId: w.came.ID, QuoteAssetId: &w.usd.ID, DryRun: new(false)}, last: true},
			{name: "with a foreign arrival", want: connect.CodeNotFound, own: true, msg: &apiv1.ConfirmSwapRequest{
				OutflowEventId: w.theirEvent, ArrivalEventId: w.came.ID, QuoteAssetId: &w.usd.ID, DryRun: new(false)}},
		}
	}},
	"PortfolioService/ImportOutflow": {personal, func(w *isolationWorld) []attempt {
		outflow := func(accountID, categoryID string) *apiv1.ImportOutflowRequest {
			return &apiv1.ImportOutflowRequest{AccountId: accountID, CategoryId: categoryID, AssetId: &w.usdt.ID,
				Amount: "1", ExecutedAt: timestamppb.Now(), DryRun: new(false)}
		}
		return []attempt{
			{name: "in a foreign account", msg: outflow(w.manual.ID, w.food), want: connect.CodeNotFound},
			{name: "under a foreign category", msg: outflow(w.theirAccount, w.category), want: connect.CodeNotFound, own: true},
		}
	}},
	"PortfolioService/GetSpendingReport": {personal, func(w *isolationWorld) []attempt {
		from, to := w.period()
		return []attempt{{msg: &apiv1.GetSpendingReportRequest{From: from, To: to, QuoteAssetId: &w.usd.ID, IncludeExcludedPortfolios: new(true)}, admin: adminNever}}
	}},
	"PortfolioService/GetBurn": {personal, func(w *isolationWorld) []attempt {
		return []attempt{{msg: &apiv1.GetBurnRequest{QuoteAssetId: &w.usd.ID, IncludeExcludedPortfolios: new(true)}, admin: adminNever}}
	}},
	"PortfolioService/CreatePlannedExpense": {personal, func(w *isolationWorld) []attempt {
		return []attempt{{want: connect.CodeNotFound, admin: adminNever, msg: &apiv1.CreatePlannedExpenseRequest{
			Date: "2030-01-01", Amount: "1", CurrencyAssetId: w.usd.ID, CategoryId: w.category}}}
	}},
	"PortfolioService/GetPlannedExpense": {personal, func(w *isolationWorld) []attempt {
		return []attempt{{msg: &apiv1.GetPlannedExpenseRequest{Id: w.plan}, want: connect.CodeNotFound, admin: adminNever}}
	}},
	"PortfolioService/UpdatePlannedExpense": {personal, func(w *isolationWorld) []attempt {
		return []attempt{
			{name: "of another user", want: connect.CodeNotFound, admin: adminNever, msg: &apiv1.UpdatePlannedExpenseRequest{
				PlannedExpense: &apiv1.PlannedExpense{Id: w.plan, Note: "x"}, UpdateMask: mask("note")}},
			{name: "under a foreign category", want: connect.CodeNotFound, own: true, msg: &apiv1.UpdatePlannedExpenseRequest{
				PlannedExpense: &apiv1.PlannedExpense{Id: w.theirPlan, CategoryId: w.category}, UpdateMask: mask("category_id")}},
		}
	}},
	"PortfolioService/DeletePlannedExpense": {personal, func(w *isolationWorld) []attempt {
		return []attempt{{msg: &apiv1.DeletePlannedExpenseRequest{Id: w.plan}, want: connect.CodeNotFound, admin: adminNever, last: true}}
	}},
	"PortfolioService/ListPlannedExpenses": {personal, func(*isolationWorld) []attempt {
		return []attempt{{msg: &apiv1.ListPlannedExpensesRequest{}, admin: adminNever}}
	}},
	"PortfolioService/GetExpenseForecast": {personal, func(w *isolationWorld) []attempt {
		return []attempt{{msg: &apiv1.GetExpenseForecastRequest{Months: 3, QuoteAssetId: &w.usd.ID}, admin: adminNever}}
	}},
	"PortfolioService/SyncAccount": {personal, func(w *isolationWorld) []attempt {
		return notFound(&apiv1.SyncAccountRequest{AccountId: w.hot.ID})
	}},
	"PortfolioService/RereadWalletHistory": {personal, func(w *isolationWorld) []attempt {
		return notFound(&apiv1.RereadWalletHistoryRequest{AccountId: w.hot.ID, Chain: "bsc", DryRun: new(false)})
	}},
	"PortfolioService/GetAccountSweepSchedule": {personal, func(w *isolationWorld) []attempt {
		waiting := func(m proto.Message) bool { return m.(*apiv1.GetAccountSweepScheduleResponse).GetDueNow() > 0 }
		return []attempt{
			// An administrator is told the length of the whole queue.
			{name: "all", msg: &apiv1.GetAccountSweepScheduleRequest{}, admin: adminAlways, shows: waiting},
			{name: "of an account", msg: &apiv1.GetAccountSweepScheduleRequest{AccountId: &w.cold.ID}, admin: adminNever},
		}
	}},
	"PortfolioService/ResetAccountSweepSchedule": {personal, func(w *isolationWorld) []attempt {
		return []attempt{{msg: &apiv1.ResetAccountSweepScheduleRequest{AccountIds: []string{w.cold.ID}}, admin: adminNever, last: true,
			shows: func(m proto.Message) bool { return m.(*apiv1.ResetAccountSweepScheduleResponse).GetAccountsFreed() > 0 }}}
	}},
	"PortfolioService/GetAccountHealth": {personal, func(w *isolationWorld) []attempt {
		return []attempt{
			{name: "all", msg: &apiv1.GetAccountHealthRequest{}, admin: adminNever},
			{name: "of an account", msg: &apiv1.GetAccountHealthRequest{AccountId: &w.hot.ID}, want: connect.CodeNotFound},
		}
	}},
	"PortfolioService/GetUnattendedOperator": {class: administrative},
	"PortfolioService/SetUnattendedOperator": {class: administrative},
	"PortfolioService/ListUnsolicitedAssets": {class: administrative},
	// The second user is in no household here. An administrator gets nothing of
	// somebody else's either: sharing is the owner's own consent.
	"PortfolioService/CreateHousehold": {personal, func(*isolationWorld) []attempt {
		// Last: the other attempts need them in none.
		return []attempt{{msg: &apiv1.CreateHouseholdRequest{}, own: true, last: true}}
	}},
	"PortfolioService/GetHousehold": {personal, func(*isolationWorld) []attempt {
		return []attempt{{msg: &apiv1.GetHouseholdRequest{}, want: connect.CodeNotFound, admin: adminNever}}
	}},
	"PortfolioService/CreateHouseholdInvitation": {personal, func(*isolationWorld) []attempt {
		return []attempt{{msg: &apiv1.CreateHouseholdInvitationRequest{}, want: connect.CodeNotFound, admin: adminNever}}
	}},
	"PortfolioService/WithdrawHouseholdInvitation": {personal, func(*isolationWorld) []attempt {
		return []attempt{{msg: &apiv1.WithdrawHouseholdInvitationRequest{}, want: connect.CodeNotFound, admin: adminNever}}
	}},
	"PortfolioService/PreviewHouseholdInvitation": {personal, func(*isolationWorld) []attempt {
		return []attempt{{msg: &apiv1.PreviewHouseholdInvitationRequest{Code: "GUESS"}, want: connect.CodeNotFound, own: true}}
	}},
	"PortfolioService/JoinHousehold": {personal, func(*isolationWorld) []attempt {
		return []attempt{
			{name: "by a guess", msg: &apiv1.JoinHouseholdRequest{Code: "GUESS", AdminAccessAcknowledged: true}, want: connect.CodeNotFound, own: true},
			{name: "unacknowledged", msg: &apiv1.JoinHouseholdRequest{Code: "GUESS"}, want: connect.CodeFailedPrecondition, own: true},
		}
	}},
	"PortfolioService/LeaveHousehold": {personal, func(*isolationWorld) []attempt {
		return []attempt{{msg: &apiv1.LeaveHouseholdRequest{}, want: connect.CodeNotFound, admin: adminNever, last: true}}
	}},
	"PortfolioService/RemoveHouseholdMember": {personal, func(w *isolationWorld) []attempt {
		return []attempt{
			{name: "a member", msg: &apiv1.RemoveHouseholdMemberRequest{UserId: w.partner.ID}, want: connect.CodeNotFound, admin: adminNever},
			{name: "the manager", msg: &apiv1.RemoveHouseholdMemberRequest{UserId: w.user.ID}, want: connect.CodeNotFound, admin: adminNever},
		}
	}},
	"PortfolioService/SharePortfolio": {personal, func(w *isolationWorld) []attempt {
		return []attempt{
			{name: "of another user", msg: &apiv1.SharePortfolioRequest{PortfolioId: w.aside.ID, AdminAccessAcknowledged: true}, want: connect.CodeNotFound, admin: adminNever},
			{name: "of nobody", msg: &apiv1.SharePortfolioRequest{PortfolioId: uuid.NewString(), AdminAccessAcknowledged: true}, want: connect.CodeNotFound, own: true},
		}
	}},
	"PortfolioService/UnsharePortfolio": {personal, func(w *isolationWorld) []attempt {
		return []attempt{{msg: &apiv1.UnsharePortfolioRequest{PortfolioId: w.main.ID}, want: connect.CodeNotFound, admin: adminNever}}
	}},

	// --- AutomationService ---

	"AutomationService/CreateRule": {personal, func(w *isolationWorld) []attempt {
		forged := w.plainRule(w.main.ID)
		forged.Id, forged.UserId = w.rule, w.user.ID
		// The database refuses the pair of a portfolio and a rule of another
		// user, an administrator's included.
		return []attempt{{msg: &apiv1.CreateRuleRequest{Rule: forged}, want: connect.CodeFailedPrecondition, admin: adminNever}}
	}},
	"AutomationService/GetRule": {personal, func(w *isolationWorld) []attempt {
		return notFound(&apiv1.GetRuleRequest{Id: w.rule})
	}},
	"AutomationService/UpdateRule": {personal, func(w *isolationWorld) []attempt {
		return []attempt{
			{name: "of another user", want: connect.CodeNotFound, msg: &apiv1.UpdateRuleRequest{
				Rule: &apiv1.Rule{Id: w.rule, Name: "x"}, UpdateMask: mask("name")}},
			{name: "into a foreign portfolio", own: true, msg: &apiv1.UpdateRuleRequest{
				Rule: &apiv1.Rule{Id: w.theirRule, Name: "x", PortfolioId: w.main.ID, UserId: w.user.ID}, UpdateMask: mask("name", "portfolio_id", "user_id")},
				shows: func(m proto.Message) bool { return m.(*apiv1.Rule).GetPortfolioId() != w.theirPortfolio }},
		}
	}},
	"AutomationService/DeleteRule": {personal, func(w *isolationWorld) []attempt {
		return destroys(&apiv1.DeleteRuleRequest{Id: w.rule})
	}},
	"AutomationService/ListRules": {personal, func(w *isolationWorld) []attempt {
		return []attempt{
			{name: "all", msg: &apiv1.ListRulesRequest{}, admin: adminNever},
			{name: "of a portfolio", msg: &apiv1.ListRulesRequest{PortfolioId: &w.main.ID}, admin: adminNever},
			{name: "of another user", msg: &apiv1.ListRulesRequest{UserId: &w.user.ID}},
		}
	}},
	"AutomationService/ExecuteRule": {personal, func(w *isolationWorld) []attempt {
		return notFound(&apiv1.ExecuteRuleRequest{RuleId: w.rule})
	}},
	"AutomationService/CancelRuleExecution": {personal, func(w *isolationWorld) []attempt {
		return destroys(&apiv1.CancelRuleExecutionRequest{ExecutionId: w.execution})
	}},
	"AutomationService/ValidateRule": {personal, func(w *isolationWorld) []attempt {
		config := &structpb.Struct{Fields: map[string]*structpb.Value{
			"account_id": structpb.NewStringValue(w.hot.ID), "asset_id": structpb.NewStringValue(w.usdt.ID),
			"quote_asset_id": structpb.NewStringValue(w.usd.ID), "quote_amount": structpb.NewStringValue("1"),
		}}
		return []attempt{{msg: &apiv1.ValidateRuleRequest{Rule: &apiv1.Rule{Id: w.rule, UserId: w.user.ID, Name: "rule",
			RuleType: "dca", PortfolioId: w.main.ID, Configuration: config}},
			shows: func(m proto.Message) bool { return m.(*apiv1.ValidateRuleResponse).GetValid() }}}
	}},
	"AutomationService/SimulateRule": {personal, func(w *isolationWorld) []attempt {
		return notFound(&apiv1.SimulateRuleRequest{RuleId: w.rule})
	}},
	"AutomationService/EnableRule": {personal, func(w *isolationWorld) []attempt {
		return notFound(&apiv1.EnableRuleRequest{RuleId: w.rule})
	}},
	"AutomationService/DisableRule": {personal, func(w *isolationWorld) []attempt {
		return notFound(&apiv1.DisableRuleRequest{RuleId: w.rule})
	}},
	"AutomationService/PauseRule": {personal, func(w *isolationWorld) []attempt {
		return notFound(&apiv1.PauseRuleRequest{RuleId: w.rule})
	}},
	"AutomationService/ResumeRule": {personal, func(w *isolationWorld) []attempt {
		return notFound(&apiv1.ResumeRuleRequest{RuleId: w.rule})
	}},
	"AutomationService/CreateRuleExecution": {personal, func(w *isolationWorld) []attempt {
		run := func(ruleID string, portfolioID, userID *string) *apiv1.CreateRuleExecutionRequest {
			return &apiv1.CreateRuleExecutionRequest{RuleExecution: &apiv1.RuleExecution{
				Id: w.execution, RuleId: ruleID, PortfolioId: portfolioID, UserId: userID, Status: apiv1.ExecutionStatus_EXECUTION_STATUS_COMPLETED}}
		}
		return []attempt{
			{name: "of a foreign rule", msg: run(w.rule, nil, nil), want: connect.CodeNotFound},
			{name: "on a foreign portfolio", msg: run(w.theirRule, &w.main.ID, nil), want: connect.CodeFailedPrecondition, own: true},
			{name: "for another user", msg: run(w.theirRule, nil, &w.user.ID), want: connect.CodeFailedPrecondition, own: true},
		}
	}},
	"AutomationService/GetRuleExecution": {personal, func(w *isolationWorld) []attempt {
		return notFound(&apiv1.GetRuleExecutionRequest{Id: w.execution})
	}},
	"AutomationService/UpdateRuleExecution": {personal, func(w *isolationWorld) []attempt {
		return []attempt{
			{name: "of another user", want: connect.CodeNotFound, msg: &apiv1.UpdateRuleExecutionRequest{
				RuleExecution: &apiv1.RuleExecution{Id: w.execution, ErrorMessage: new("x")}, UpdateMask: mask("error_message")}},
			{name: "onto foreign rows", own: true, msg: &apiv1.UpdateRuleExecutionRequest{
				RuleExecution: &apiv1.RuleExecution{Id: w.theirRun, RuleId: w.rule, PortfolioId: &w.main.ID, UserId: &w.user.ID, ErrorMessage: new("x")},
				UpdateMask:    mask("error_message", "rule_id", "portfolio_id", "user_id")},
				shows: func(m proto.Message) bool { return m.(*apiv1.RuleExecution).GetRuleId() != w.theirRule }},
		}
	}},
	"AutomationService/ListRuleExecutions": {personal, func(w *isolationWorld) []attempt {
		return []attempt{
			{name: "all", msg: &apiv1.ListRuleExecutionsRequest{}, admin: adminNever},
			{name: "of a rule", msg: &apiv1.ListRuleExecutionsRequest{RuleId: &w.rule}, admin: adminNever},
			{name: "of a portfolio", msg: &apiv1.ListRuleExecutionsRequest{PortfolioId: &w.main.ID}, admin: adminNever},
			{name: "of another user", msg: &apiv1.ListRuleExecutionsRequest{UserId: &w.user.ID}},
		}
	}},

	// --- AnalyticsService ---

	"AnalyticsService/GetHeatmap": {personal, func(w *isolationWorld) []attempt {
		return []attempt{
			{name: "of the balance", admin: adminNever, msg: &apiv1.GetHeatmapRequest{Scope: apiv1.HeatmapScope_HEATMAP_SCOPE_BALANCE,
				GroupBy: apiv1.HeatmapGroupBy_HEATMAP_GROUP_BY_ACCOUNT, QuoteAssetId: w.usd.ID}},
			{name: "of a portfolio", want: connect.CodeNotFound, msg: &apiv1.GetHeatmapRequest{
				Scope: apiv1.HeatmapScope_HEATMAP_SCOPE_PORTFOLIO, ScopeId: w.main.ID, QuoteAssetId: w.usd.ID}},
		}
	}},
	"AnalyticsService/GetRunway": {personal, func(w *isolationWorld) []attempt {
		return []attempt{{msg: &apiv1.GetRunwayRequest{QuoteAssetId: &w.usd.ID, IncludeExcludedPortfolios: new(true)}, admin: adminNever}}
	}},
	"AnalyticsService/ListDocuments":    answered(&apiv1.ListDocumentsRequest{}),
	"AnalyticsService/ListNewsSources":  answered(&apiv1.ListNewsSourcesRequest{}),
	"AnalyticsService/CreateNewsSource": {class: administrative},
	"AnalyticsService/UpdateNewsSource": {class: administrative},
	"AnalyticsService/DeleteNewsSource": {class: administrative},

	// --- SettingsService ---

	"SettingsService/GetSetting": {personal, func(*isolationWorld) []attempt {
		return []attempt{{msg: &apiv1.GetSettingRequest{Key: "dashboard.v1"}, want: connect.CodeNotFound, admin: adminNever}}
	}},
	"SettingsService/SetSetting": {personal, func(*isolationWorld) []attempt {
		// Everybody writes under the same key; what must hold is that the first
		// user's value stays, which the comparison of their rows checks. Last,
		// so that GetSetting is asked before the second user has a value.
		return []attempt{{msg: &apiv1.SetSettingRequest{Key: "dashboard.v1", Value: `{}`}, own: true, last: true}}
	}},

	// --- MarketDataService ---

	"MarketDataService/GetAsset": {shared, func(w *isolationWorld) []attempt {
		return []attempt{{msg: &apiv1.GetAssetRequest{Id: w.usdt.ID}}}
	}},
	"MarketDataService/ListAssets": answered(&apiv1.ListAssetsRequest{}),
	"MarketDataService/FindOrCreateAsset": {shared, func(w *isolationWorld) []attempt {
		return []attempt{
			{name: "that exists", msg: &apiv1.FindOrCreateAssetRequest{Symbol: w.usdt.Symbol, Type: apiv1.AssetType(w.usdt.Type), Market: &w.usdt.Market}},
			{name: "that is new", msg: &apiv1.FindOrCreateAssetRequest{Symbol: "NOBODYHASIT"}, want: connect.CodePermissionDenied},
		}
	}},
	"MarketDataService/GetLatestPrice": {shared, func(w *isolationWorld) []attempt {
		return []attempt{{msg: &apiv1.GetLatestPriceRequest{AssetId: w.usdt.ID, BaseAssetId: w.usd.ID}}}
	}},
	"MarketDataService/ListPriceHistory": {shared, func(w *isolationWorld) []attempt {
		return []attempt{{msg: &apiv1.ListPriceHistoryRequest{AssetId: w.usdt.ID, BaseAssetId: w.usd.ID}}}
	}},
	"MarketDataService/ListPricesByInterval": {shared, func(w *isolationWorld) []attempt {
		return []attempt{{msg: &apiv1.ListPricesByIntervalRequest{AssetId: w.usdt.ID, BaseAssetId: w.usd.ID, Interval: "latest"}}}
	}},
	"MarketDataService/GetPrices": {shared, func(w *isolationWorld) []attempt {
		return []attempt{{msg: &apiv1.GetPricesRequest{Lookups: []*apiv1.PriceLookup{{AssetId: w.usdt.ID, BaseAssetId: w.usd.ID}}}}}
	}},
	"MarketDataService/GetPricingStatus": {shared, func(w *isolationWorld) []attempt {
		return []attempt{{msg: &apiv1.GetPricingStatusRequest{AssetIds: []string{w.usdt.ID}}}}
	}},
	"MarketDataService/GetMacroRates":    answered(&apiv1.GetMacroRatesRequest{}),
	"MarketDataService/GetYieldRates":    answered(&apiv1.GetYieldRatesRequest{}),
	"MarketDataService/GetYieldAlerts":   answered(&apiv1.GetYieldAlertsRequest{}),
	"MarketDataService/GetSweepSchedule": answered(&apiv1.GetSweepScheduleRequest{}),
	// Not built. The day one answers, this fails and asks for a class again.
	"MarketDataService/EnrichAssetData":   unbuilt(&apiv1.EnrichAssetDataRequest{}),
	"MarketDataService/FindSimilarAssets": unbuilt(&apiv1.FindSimilarAssetsRequest{}),

	"MarketDataService/CreateAsset":            {class: administrative},
	"MarketDataService/UpdateAsset":            {class: administrative},
	"MarketDataService/DeleteAsset":            {class: administrative},
	"MarketDataService/MergeAssets":            {class: administrative},
	"MarketDataService/LinkAsset":              {class: administrative},
	"MarketDataService/UnlinkAsset":            {class: administrative},
	"MarketDataService/ListAssetCandidates":    {class: administrative},
	"MarketDataService/SetAssetVerdict":        {class: administrative},
	"MarketDataService/DeleteAssetExternalRef": {class: administrative},
	"MarketDataService/AddAssetRiskFlag":       {class: administrative},
	"MarketDataService/DeleteAssetRiskFlag":    {class: administrative},
	"MarketDataService/CreatePrice":            {class: administrative},
	"MarketDataService/CreatePrices":           {class: administrative},
	"MarketDataService/DeletePrice":            {class: administrative},
	"MarketDataService/DeletePrices":           {class: administrative},
	"MarketDataService/FetchExternalPrices":    {class: administrative},
	"MarketDataService/ResetSweepSchedule":     {class: administrative},
	"MarketDataService/BackfillCbrRates":       {class: administrative},
}

// notFound is one attempt refused as a missing row is, and open to an
// administrator by adminSeesForeignRows.
func notFound(m proto.Message) []attempt { return []attempt{{msg: m, want: connect.CodeNotFound}} }

// destroys is notFound for a request that removes the row.
func destroys(m proto.Message) []attempt {
	return []attempt{{msg: m, want: connect.CodeNotFound, last: true}}
}

// answered is a shared RPC any signed-in user may call.
func answered(m proto.Message) rpcCase {
	return rpcCase{shared, func(*isolationWorld) []attempt { return []attempt{{msg: m}} }}
}

func unbuilt(m proto.Message) rpcCase {
	return rpcCase{shared, func(*isolationWorld) []attempt { return []attempt{{msg: m, want: connect.CodeUnimplemented}} }}
}

func mask(paths ...string) *fieldmaskpb.FieldMask { return &fieldmaskpb.FieldMask{Paths: paths} }

// period covers everything the first user's ledger holds.
func (w *isolationWorld) period() (from, to *timestamppb.Timestamp) {
	return timestamppb.New(w.months[0].AddDate(0, -2, 0)), timestamppb.New(time.Now())
}
