//go:build smoke

package smoke_test

// Cross-domain edges a handler reaches through another service's client.
// In a monolith the client is the local handler; with remotes: set it is a
// network hop, and these same tests then walk the wire. In the loopback run
// requireHops also checks that each edge left the process carrying the caller.
// The value and heatmap tests price only in the caller's own display currency,
// so a settings hop that lost X-User-Id falls back to dollars and fails them.
//
// Not covered: marketdata -> portfolio (holding provenance). It is asked only
// by SyncAccount with a wallet provider or by the rescore cron, and smoke has
// neither a provider key nor a cron it can wait for deterministically.

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	v1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/api/v1/apiv1connect"
	"github.com/foxcool/greedy-eye/internal/pricefresh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// edgeCoin is priced only in EUR, so a total in dollars cannot price it: the
// display currency has to come from the caller's own settings.
const edgeCoin = "SMK"

// pricedCoin seeds EUR and edgeCoin with two quotes inside the last day,
// 100.00 then 110.00 EUR, and returns their ids.
func pricedCoin(t *testing.T, userID string) (eurID, coinID string) {
	t.Helper()
	ctx := context.Background()
	admin := newMDAdminClient(userID)

	eur, coin := "EUR", edgeCoin
	eurResp, err := admin.CreateAsset(ctx, connect.NewRequest(&v1.CreateAssetRequest{
		Asset: &v1.Asset{Name: "Euro", Symbol: &eur, Type: v1.AssetType_ASSET_TYPE_FOREX},
	}))
	require.NoError(t, err)
	coinResp, err := admin.CreateAsset(ctx, connect.NewRequest(&v1.CreateAssetRequest{
		Asset: &v1.Asset{Name: "Smoke Coin", Symbol: &coin, Type: v1.AssetType_ASSET_TYPE_CRYPTOCURRENCY},
	}))
	require.NoError(t, err)
	eurID, coinID = eurResp.Msg.GetId(), coinResp.Msg.GetId()

	now := time.Now()
	for _, q := range []struct {
		last string
		at   time.Time
	}{
		{"10000", now.Add(-23 * time.Hour)},
		{"11000", now.Add(-time.Minute)},
	} {
		_, err := admin.CreatePrice(ctx, connect.NewRequest(&v1.CreatePriceRequest{Price: &v1.Price{
			SourceId:    "smoke",
			AssetId:     coinID,
			BaseAssetId: eurID,
			Interval:    "1h",
			Decimals:    2,
			Last:        q.last,
			Timestamp:   timestamppb.New(q.at),
		}}))
		require.NoError(t, err)
	}
	return eurID, coinID
}

// displayInEUR stores the caller's valuation setting naming EUR.
func displayInEUR(t *testing.T, userID string) {
	t.Helper()
	value, err := pricefresh.Policy{DisplayCurrency: "EUR"}.Encode()
	require.NoError(t, err)
	_, err = newSettingsClient(userID).SetSetting(context.Background(), connect.NewRequest(&v1.SetSettingRequest{
		Key:   pricefresh.SettingKey,
		Value: string(value),
	}))
	require.NoError(t, err)
}

// holdTwoCoins imports 2 edgeCoin into a fresh manual account and returns the
// portfolio id.
func holdTwoCoins(t *testing.T, userID string) string {
	t.Helper()
	ctx := context.Background()
	client := newPortfolioClient(userID)

	portResp, err := client.CreatePortfolio(ctx, connect.NewRequest(&v1.CreatePortfolioRequest{
		Portfolio: &v1.Portfolio{Name: "Edges"},
	}))
	require.NoError(t, err)
	portID := portResp.Msg.GetId()

	acctResp, err := client.CreateAccount(ctx, connect.NewRequest(&v1.CreateAccountRequest{
		Account: &v1.Account{Name: "Manual", Type: v1.AccountType_ACCOUNT_TYPE_MANUAL, PortfolioId: &portID},
	}))
	require.NoError(t, err)

	importResp, err := client.ImportPositions(ctx, connect.NewRequest(&v1.ImportPositionsRequest{
		AccountId: acctResp.Msg.GetId(),
		Positions: []*v1.ImportPositionItem{{
			Symbol:    edgeCoin,
			Amount:    "2",
			AssetType: v1.AssetType_ASSET_TYPE_CRYPTOCURRENCY,
		}},
	}))
	require.NoError(t, err)
	require.Equal(t, int32(1), importResp.Msg.GetCreated(), "import result: %v", importResp.Msg.GetItems())
	return portID
}

// TestEdge_PortfolioToMarketData_Import: ImportPositions resolves a symbol
// through marketdata's FindOrCreateAsset.
func TestEdge_PortfolioToMarketData_Import(t *testing.T) {
	resetDB(t)
	ctx := context.Background()
	userID := newUserID()
	_, coinID := pricedCoin(t, userID)

	mark := markHops()
	portID := holdTwoCoins(t, userID)
	requireHops(t, mark, userID, "portfolio", apiv1connect.MarketDataServiceName)

	holdings, err := newPortfolioClient(userID).ListHoldings(ctx, connect.NewRequest(&v1.ListHoldingsRequest{
		PortfolioId: &portID,
	}))
	require.NoError(t, err)
	require.Len(t, holdings.Msg.GetHoldings(), 1)
	assert.Equal(t, coinID, holdings.Msg.GetHoldings()[0].GetAssetId(),
		"the symbol must resolve to the existing catalogue row, not a new one")
}

// TestEdge_PortfolioToSettingsAndMarketData_Value: CalculatePortfolioValue
// reads the caller's display currency from settings and prices from marketdata.
func TestEdge_PortfolioToSettingsAndMarketData_Value(t *testing.T) {
	resetDB(t)
	ctx := context.Background()
	userID := newUserID()
	eurID, _ := pricedCoin(t, userID)
	portID := holdTwoCoins(t, userID)
	displayInEUR(t, userID)

	mark := markHops()
	resp, err := newPortfolioClient(userID).CalculatePortfolioValue(ctx, connect.NewRequest(&v1.CalculatePortfolioValueRequest{
		PortfolioId: portID,
	}))
	require.NoError(t, err)
	requireHops(t, mark, userID, "portfolio",
		apiv1connect.SettingsServiceName, apiv1connect.MarketDataServiceName)
	assert.Equal(t, eurID, resp.Msg.GetQuoteAssetId(), "display currency must come from the caller's setting")
	assert.Equal(t, "22000", resp.Msg.GetTotalValueAmount(), "2 x 110.00 EUR")
	assert.Equal(t, uint32(2), resp.Msg.GetDecimals())
	assert.Equal(t, uint32(1), resp.Msg.GetCoverage().GetPricedCount())
}

// TestEdge_AnalyticsToAll_Heatmap: GetHeatmap reads holdings from portfolio,
// the display currency from settings, prices and history from marketdata.
func TestEdge_AnalyticsToAll_Heatmap(t *testing.T) {
	resetDB(t)
	ctx := context.Background()
	userID := newUserID()
	eurID, coinID := pricedCoin(t, userID)
	portID := holdTwoCoins(t, userID)
	displayInEUR(t, userID)

	mark := markHops()
	resp, err := newAnalyticsClient(userID).GetHeatmap(ctx, connect.NewRequest(&v1.GetHeatmapRequest{
		Scope:   v1.HeatmapScope_HEATMAP_SCOPE_PORTFOLIO,
		ScopeId: portID,
		Window:  v1.HeatmapWindow_HEATMAP_WINDOW_24H,
	}))
	require.NoError(t, err)
	requireHops(t, mark, userID, "analytics", apiv1connect.PortfolioServiceName,
		apiv1connect.SettingsServiceName, apiv1connect.MarketDataServiceName)
	assert.Equal(t, eurID, resp.Msg.GetQuoteAssetId(), "display currency must come from the caller's setting")

	var leaf *v1.HeatmapNode
	for _, n := range resp.Msg.GetNodes() {
		if n.GetAssetId() == coinID {
			leaf = n
		}
	}
	require.NotNil(t, leaf, "heatmap must hold the imported coin, nodes: %v", resp.Msg.GetNodes())
	assert.Equal(t, edgeCoin, leaf.GetLabel())
	assert.InDelta(t, 220.0, leaf.GetSize(), 1e-9, "2 x 110.00 EUR")
	assert.InDelta(t, 10.0, leaf.GetColorValue(), 1e-9, "100.00 -> 110.00 within the window")
}

// TestEdge_AnalyticsToAll_Runway: GetRunway takes the liquid money, the income
// and the burn from portfolio, in the display currency from settings.
func TestEdge_AnalyticsToAll_Runway(t *testing.T) {
	resetDB(t)
	ctx := context.Background()
	userID := newUserID()
	eurID, _ := pricedCoin(t, userID)
	holdTwoCoins(t, userID)
	displayInEUR(t, userID)

	mark := markHops()
	resp, err := newAnalyticsClient(userID).GetRunway(ctx, connect.NewRequest(&v1.GetRunwayRequest{}))
	require.NoError(t, err)
	requireHops(t, mark, userID, "analytics", apiv1connect.PortfolioServiceName,
		apiv1connect.SettingsServiceName, apiv1connect.MarketDataServiceName)
	assert.Equal(t, eurID, resp.Msg.GetQuoteAssetId(), "display currency must come from the caller's setting")
	assert.Equal(t, "22000", resp.Msg.GetTotalValue(), "2 x 110.00 EUR")
	assert.Equal(t, "22000", resp.Msg.GetUnflaggedValue(), "a manual holding does not say how soon it can be spent")
	assert.Equal(t, "0", resp.Msg.GetLiquidValue())
	assert.Equal(t, v1.RunwayStatus_RUNWAY_STATUS_BURN_UNKNOWN, resp.Msg.GetMonths().GetStatus())
	assert.NotEmpty(t, resp.Msg.GetBurn().GetObservedUnknownReason())
}

// TestEdge_AutomationToPortfolioAndMarketData_ExecuteRule: a DCA rule on a
// manual account reads the account and holdings from portfolio and the price
// from marketdata, then fills on paper through portfolio's imports.
func TestEdge_AutomationToPortfolioAndMarketData_ExecuteRule(t *testing.T) {
	resetDB(t)
	ctx := context.Background()
	userID := newUserID()
	eurID, coinID := pricedCoin(t, userID) // latest 110.00 EUR
	pClient := newPortfolioClient(userID)

	portResp, err := pClient.CreatePortfolio(ctx, connect.NewRequest(&v1.CreatePortfolioRequest{
		Portfolio: &v1.Portfolio{Name: "Paper"},
	}))
	require.NoError(t, err)
	portID := portResp.Msg.GetId()
	acctResp, err := pClient.CreateAccount(ctx, connect.NewRequest(&v1.CreateAccountRequest{
		Account: &v1.Account{Name: "Paper", Type: v1.AccountType_ACCOUNT_TYPE_MANUAL, PortfolioId: &portID},
	}))
	require.NoError(t, err)
	accountID := acctResp.Msg.GetId()
	eurDecimals := uint32(2)
	_, err = pClient.ImportPositions(ctx, connect.NewRequest(&v1.ImportPositionsRequest{
		AccountId: accountID,
		Positions: []*v1.ImportPositionItem{{AssetId: &eurID, Amount: "1000", Decimals: &eurDecimals}},
	}))
	require.NoError(t, err)

	config, err := structpb.NewStruct(map[string]any{
		"account_id":     accountID,
		"asset_id":       coinID,
		"quote_asset_id": eurID,
		"quote_amount":   "55",
	})
	require.NoError(t, err)
	aClient := newAutomationClient(userID)
	ruleResp, err := aClient.CreateRule(ctx, connect.NewRequest(&v1.CreateRuleRequest{Rule: &v1.Rule{
		Name: "DCA", RuleType: "dca", PortfolioId: portID, Status: v1.RuleStatus_RULE_STATUS_ACTIVE, Configuration: config,
	}}))
	require.NoError(t, err)

	mark := markHops()
	execResp, err := aClient.ExecuteRule(ctx, connect.NewRequest(&v1.ExecuteRuleRequest{RuleId: ruleResp.Msg.GetId()}))
	require.NoError(t, err)
	requireHops(t, mark, userID, "automation", apiv1connect.PortfolioServiceName, apiv1connect.MarketDataServiceName)
	exec := execResp.Msg.GetExecution()
	require.Equal(t, v1.ExecutionStatus_EXECUTION_STATUS_COMPLETED, exec.GetStatus(), exec.GetErrorMessage())

	holdings, err := pClient.ListHoldings(ctx, connect.NewRequest(&v1.ListHoldingsRequest{AccountId: &accountID}))
	require.NoError(t, err)
	amounts := map[string]string{}
	for _, h := range holdings.Msg.GetHoldings() {
		amounts[h.GetAssetId()] = h.GetAmount()
	}
	assert.Equal(t, "94500", amounts[eurID], "1000.00 - 55 EUR")
	assert.Equal(t, "50000000", amounts[coinID], "55 / 110.00 = 0.5, at 8 decimals")

	ledger, err := pClient.ListLedger(ctx, connect.NewRequest(&v1.ListLedgerRequest{AccountId: accountID}))
	require.NoError(t, err)
	require.Len(t, ledger.Msg.GetEvents(), 1)
	ev := ledger.Msg.GetEvents()[0]
	assert.Equal(t, v1.LedgerEventKind_LEDGER_EVENT_KIND_TRADE, ev.GetKind())
	assert.Equal(t, exec.GetId(), ev.GetImportId())
	require.Len(t, ev.GetLegs(), 2)
	assert.Equal(t, coinID, ev.GetLegs()[0].GetAssetId())
	assert.Equal(t, v1.LedgerLegDirection_LEDGER_LEG_DIRECTION_IN, ev.GetLegs()[0].GetDirection())
	assert.Equal(t, eurID, ev.GetLegs()[1].GetAssetId())
	assert.Equal(t, v1.LedgerLegDirection_LEDGER_LEG_DIRECTION_OUT, ev.GetLegs()[1].GetDirection())
	assert.Equal(t, []string{ev.GetId()}, exec.GetCreatedTransactionIds())
	assert.Len(t, exec.GetAffectedHoldingIds(), 2)
}

// TestEdge_GuestOfAPortfolio: what a guest may do is decided by portfolio and
// asked by analytics and automation as the guest, so a hop that loses the caller
// refuses them or, worse, lets them on after the owner took the access back.
func TestEdge_GuestOfAPortfolio(t *testing.T) {
	resetDB(t)
	ctx := context.Background()
	owner, guest := newUserID(), newUserID()
	pricedCoin(t, owner)
	portID := holdTwoCoins(t, owner)
	displayInEUR(t, owner)
	displayInEUR(t, guest)
	heatmap := func(userID string) (*v1.GetHeatmapResponse, error) {
		resp, err := newAnalyticsClient(userID).GetHeatmap(ctx, connect.NewRequest(&v1.GetHeatmapRequest{
			Scope: v1.HeatmapScope_HEATMAP_SCOPE_PORTFOLIO, ScopeId: portID, GroupBy: v1.HeatmapGroupBy_HEATMAP_GROUP_BY_ACCOUNT}))
		if err != nil {
			return nil, err
		}
		resp.Msg.CalculatedAt = nil
		return resp.Msg, nil
	}
	_, err := heatmap(guest)
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "a stranger")

	invitation, err := newPortfolioClient(owner).CreatePortfolioInvitation(ctx, connect.NewRequest(&v1.CreatePortfolioInvitationRequest{
		PortfolioId: portID, Level: v1.PortfolioAccessLevel_PORTFOLIO_ACCESS_LEVEL_EDIT}))
	require.NoError(t, err)
	accepted, err := newPortfolioClient(guest).AcceptPortfolioInvitation(ctx, connect.NewRequest(&v1.AcceptPortfolioInvitationRequest{
		Code: invitation.Msg.GetCode(), AdminAccessAcknowledged: true}))
	require.NoError(t, err)
	require.Equal(t, portID, accepted.Msg.GetId())

	want, err := heatmap(owner)
	require.NoError(t, err)
	mark := markHops()
	got, err := heatmap(guest)
	require.NoError(t, err)
	requireHops(t, mark, guest, "analytics", apiv1connect.PortfolioServiceName)
	require.NotEmpty(t, got.GetNodes())
	assert.Equal(t, nodeSizes(want), nodeSizes(got), "one portfolio is one number")

	// Marked, it counts in the guest's own figures: the mark is a setting, written
	// and read as the guest.
	mark = markHops()
	_, err = newPortfolioClient(guest).SetPortfolioMarks(ctx, connect.NewRequest(&v1.SetPortfolioMarksRequest{
		PortfolioId: portID, InTotal: new(true), InRunway: new(true)}))
	require.NoError(t, err)
	requireHops(t, mark, guest, "portfolio", apiv1connect.SettingsServiceName)
	runway, err := newAnalyticsClient(guest).GetRunway(ctx, connect.NewRequest(&v1.GetRunwayRequest{}))
	require.NoError(t, err)
	assert.Equal(t, "22000", runway.Msg.GetTotalValue(), "2 x 110.00 EUR")

	config, err := structpb.NewStruct(map[string]any{})
	require.NoError(t, err)
	guestRules := newAutomationClient(guest)
	mark = markHops()
	rule, err := guestRules.CreateRule(ctx, connect.NewRequest(&v1.CreateRuleRequest{Rule: &v1.Rule{
		Name: "Targets", RuleType: "target_allocation", PortfolioId: portID, Status: v1.RuleStatus_RULE_STATUS_ACTIVE, Configuration: config}}))
	require.NoError(t, err)
	requireHops(t, mark, guest, "automation", apiv1connect.PortfolioServiceName)
	_, err = newAutomationClient(owner).GetRule(ctx, connect.NewRequest(&v1.GetRuleRequest{Id: rule.Msg.GetId()}))
	require.NoError(t, err, "the rule is the owner's")

	guests, err := newPortfolioClient(owner).ListPortfolioAccess(ctx, connect.NewRequest(&v1.ListPortfolioAccessRequest{PortfolioId: portID}))
	require.NoError(t, err)
	require.Len(t, guests.Msg.GetGuests(), 1)
	_, err = newPortfolioClient(owner).RevokePortfolioAccess(ctx, connect.NewRequest(&v1.RevokePortfolioAccessRequest{
		PortfolioId: portID, UserId: guests.Msg.GetGuests()[0].GetUserId()}))
	require.NoError(t, err)
	_, err = heatmap(guest)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	_, err = guestRules.GetRule(ctx, connect.NewRequest(&v1.GetRuleRequest{Id: rule.Msg.GetId()}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}

func nodeSizes(m *v1.GetHeatmapResponse) map[string]float64 {
	out := map[string]float64{}
	for _, n := range m.GetNodes() {
		out[n.GetId()+" "+n.GetLabel()] = n.GetSize()
	}
	return out
}
