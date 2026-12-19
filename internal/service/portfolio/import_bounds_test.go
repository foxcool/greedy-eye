package portfolio

import (
	"strings"
	"testing"

	"connectrpc.com/connect"
	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// refusedImportAmounts are values outside the shared plain-decimal contract:
// exponent and leading-plus forms, and integers or fractions past the bounds.
var refusedImportAmounts = []string{
	strings.Repeat("1", 200),
	strings.Repeat("1", 51),
	"0." + strings.Repeat("1", 37),
	"+5",
	"1.5E-5",
	"1E5",
	"1e-2000000000",
	"1e2000000000",
}

func TestImportPositions_RefusesDisallowedAmounts(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(manualAccount(testAccountID), nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{}, "", nil)
	md := &mockMDClient{}
	md.On("FindOrCreateAsset", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FindOrCreateAssetResponse{Asset: &apiv1.Asset{Id: testAssetID}}), nil)
	h := newHandler(s).WithMarketDataClient(md)

	for _, amount := range refusedImportAmounts {
		resp, err := h.ImportPositions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportPositionsRequest{
			AccountId: testAccountID,
			DryRun:    true,
			Positions: []*apiv1.ImportPositionItem{{Symbol: "BTC", Amount: amount}},
		}))
		require.NoError(t, err, "amount %q", amount)
		require.Len(t, resp.Msg.Items, 1, "amount %q", amount)
		require.NotNil(t, resp.Msg.Items[0].Error, "amount %q must be refused", amount)
		assert.Contains(t, *resp.Msg.Items[0].Error, "not a plain decimal", "amount %q", amount)
	}
}

func TestImportPositions_DecimalsBoundary(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(manualAccount(testAccountID), nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{}, "", nil)
	md := &mockMDClient{}
	md.On("FindOrCreateAsset", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FindOrCreateAssetResponse{Asset: &apiv1.Asset{Id: testAssetID}}), nil)
	h := newHandler(s).WithMarketDataClient(md)

	at36 := uint32(36)
	accepted, err := h.ImportPositions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportPositionsRequest{
		AccountId: testAccountID,
		DryRun:    true,
		Positions: []*apiv1.ImportPositionItem{{Symbol: "BTC", Amount: "1", Decimals: &at36}},
	}))
	require.NoError(t, err)
	require.Len(t, accepted.Msg.Items, 1)
	require.Nil(t, accepted.Msg.Items[0].Error, "36 is the maximum scale")
	assert.Equal(t, uint32(36), accepted.Msg.Items[0].Decimals)

	at37 := uint32(37)
	refused, err := h.ImportPositions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportPositionsRequest{
		AccountId: testAccountID,
		DryRun:    true,
		Positions: []*apiv1.ImportPositionItem{{Symbol: "BTC", Amount: "1", Decimals: &at37}},
	}))
	require.NoError(t, err)
	require.Len(t, refused.Msg.Items, 1)
	require.NotNil(t, refused.Msg.Items[0].Error, "37 decimals must be refused")
	assert.Contains(t, *refused.Msg.Items[0].Error, "above the maximum")
}

func TestImportTransactions_RefusesDisallowedAmounts(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(manualAccount(testAccountID), nil)
	s.On("ListLedgerEvents", mock.Anything, mock.Anything).Return([]*entity.LedgerEvent{}, "", nil)
	md := &mockMDClient{}
	h := newHandler(s).WithMarketDataClient(md)

	kind := apiv1.LedgerEventKind_LEDGER_EVENT_KIND_DEPOSIT
	for _, amount := range refusedImportAmounts {
		resp, err := h.ImportTransactions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportTransactionsRequest{
			AccountId: testAccountID,
			DryRun:    true,
			Transactions: []*apiv1.ImportTransactionItem{{
				Kind:       kind,
				ExecutedAt: timestamppb.Now(),
				Legs: []*apiv1.ImportLedgerLeg{{
					AssetId:   strPtr(testAssetID),
					Amount:    amount,
					Direction: apiv1.LedgerLegDirection_LEDGER_LEG_DIRECTION_IN,
					Role:      apiv1.LedgerLegRole_LEDGER_LEG_ROLE_PRINCIPAL,
				}},
			}},
		}))
		require.NoError(t, err, "amount %q", amount)
		require.Len(t, resp.Msg.Items, 1, "amount %q", amount)
		require.NotNil(t, resp.Msg.Items[0].Error, "amount %q must be refused", amount)
		assert.Contains(t, *resp.Msg.Items[0].Error, "not a plain decimal", "amount %q", amount)
	}
}

func TestImportOutflow_RefusesDisallowedAmounts(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(manualAccount(testAccountID), nil)
	s.On("ListAccounts", mock.Anything, mock.Anything).Return([]*entity.Account{}, "", nil)
	s.On("GetExpenseCategory", mock.Anything, "cat-food").Return(&entity.ExpenseCategory{ID: "cat-food"}, nil)
	h := newHandler(s).WithMarketDataClient(&mockMDClient{})

	dryRun := true
	assetID := testAssetID
	for _, amount := range refusedImportAmounts {
		_, err := h.ImportOutflow(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportOutflowRequest{
			AccountId:  testAccountID,
			AssetId:    &assetID,
			Amount:     amount,
			ExecutedAt: timestamppb.Now(),
			CategoryId: "cat-food",
			DryRun:     &dryRun,
		}))
		require.Error(t, err, "amount %q must be refused", amount)
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "amount %q", amount)
		assert.Contains(t, err.Error(), "not a plain decimal", "amount %q", amount)
	}
}

func TestCreateHolding_RefusesDisallowedAmounts(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
	s.On("CreateHolding", mock.Anything, mock.Anything).Return(testHolding(testHoldingID), nil)
	h := newHandler(s)

	for _, amount := range refusedImportAmounts {
		_, err := h.CreateHolding(ctxWithUser(testUserID), connect.NewRequest(&apiv1.CreateHoldingRequest{
			Holding: &apiv1.Holding{AssetId: testAssetID, AccountId: testAccountID, Amount: amount, Decimals: 8},
		}))
		require.Error(t, err, "amount %q must be refused", amount)
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "amount %q", amount)
		assert.Contains(t, err.Error(), "not a plain decimal", "amount %q", amount)
	}
}

func TestUpdateHolding_RefusesDisallowedAmounts(t *testing.T) {
	s := &mockStore{}
	s.On("GetHolding", mock.Anything, testHoldingID).Return(testHolding(testHoldingID), nil)
	s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
	s.On("UpdateHolding", mock.Anything, mock.Anything, mock.Anything).Return(testHolding(testHoldingID), nil)
	h := newHandler(s)

	for _, amount := range refusedImportAmounts {
		_, err := h.UpdateHolding(ctxWithUser(testUserID), connect.NewRequest(&apiv1.UpdateHoldingRequest{
			Holding:    &apiv1.Holding{Id: testHoldingID, Amount: amount, Decimals: 8},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"amount"}},
		}))
		require.Error(t, err, "amount %q must be refused", amount)
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "amount %q", amount)
		assert.Contains(t, err.Error(), "not a plain decimal", "amount %q", amount)
	}
}

func TestCreateHolding_DecimalsBoundary(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
	s.On("CreateHolding", mock.Anything, mock.Anything).Return(testHolding(testHoldingID), nil)
	h := newHandler(s)

	_, err := h.CreateHolding(ctxWithUser(testUserID), connect.NewRequest(&apiv1.CreateHoldingRequest{
		Holding: &apiv1.Holding{AssetId: testAssetID, AccountId: testAccountID, Amount: "1", Decimals: 36},
	}))
	require.NoError(t, err, "36 is the maximum scale")

	_, err = h.CreateHolding(ctxWithUser(testUserID), connect.NewRequest(&apiv1.CreateHoldingRequest{
		Holding: &apiv1.Holding{AssetId: testAssetID, AccountId: testAccountID, Amount: "1", Decimals: 37},
	}))
	require.Error(t, err, "37 decimals must be refused")
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	assert.Contains(t, err.Error(), "above the maximum")
}

func TestUpdateHolding_DecimalsBoundary(t *testing.T) {
	s := &mockStore{}
	s.On("GetHolding", mock.Anything, testHoldingID).Return(testHolding(testHoldingID), nil)
	s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
	s.On("UpdateHolding", mock.Anything, mock.Anything, []string{"decimals"}).Return(testHolding(testHoldingID), nil)
	h := newHandler(s)

	_, err := h.UpdateHolding(ctxWithUser(testUserID), connect.NewRequest(&apiv1.UpdateHoldingRequest{
		Holding:    &apiv1.Holding{Id: testHoldingID, Amount: "1", Decimals: 36},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"decimals"}},
	}))
	require.NoError(t, err, "36 is the maximum scale")

	_, err = h.UpdateHolding(ctxWithUser(testUserID), connect.NewRequest(&apiv1.UpdateHoldingRequest{
		Holding:    &apiv1.Holding{Id: testHoldingID, Amount: "1", Decimals: 37},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"decimals"}},
	}))
	require.Error(t, err, "37 decimals must be refused")
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	assert.Contains(t, err.Error(), "above the maximum")
}

func TestImportPositions_PlainAmountBounds(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(manualAccount(testAccountID), nil)
	s.On("ListHoldings", mock.Anything, mock.Anything).Return([]*entity.Holding{}, "", nil)
	md := &mockMDClient{}
	md.On("FindOrCreateAsset", mock.Anything, mock.Anything).
		Return(connect.NewResponse(&apiv1.FindOrCreateAssetResponse{Asset: &apiv1.Asset{Id: testAssetID}}), nil)
	h := newHandler(s).WithMarketDataClient(md)

	accepted := []struct {
		amount   string
		decimals uint32
	}{
		{strings.Repeat("1", 50), 8},
		{"0." + strings.Repeat("1", 36), 36},
	}
	for _, tc := range accepted {
		decimals := tc.decimals
		resp, err := h.ImportPositions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportPositionsRequest{
			AccountId: testAccountID,
			DryRun:    true,
			Positions: []*apiv1.ImportPositionItem{{Symbol: "BTC", Amount: tc.amount, Decimals: &decimals}},
		}))
		require.NoError(t, err, "amount %q", tc.amount)
		require.Len(t, resp.Msg.Items, 1, "amount %q", tc.amount)
		require.Nil(t, resp.Msg.Items[0].Error, "amount %q must be accepted", tc.amount)
		assert.Equal(t, decimals, resp.Msg.Items[0].Decimals)
	}

	refused := []struct {
		amount   string
		decimals uint32
	}{
		{strings.Repeat("1", 51), 8},
		{"0." + strings.Repeat("1", 37), 36},
	}
	for _, tc := range refused {
		decimals := tc.decimals
		resp, err := h.ImportPositions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportPositionsRequest{
			AccountId: testAccountID,
			DryRun:    true,
			Positions: []*apiv1.ImportPositionItem{{Symbol: "BTC", Amount: tc.amount, Decimals: &decimals}},
		}))
		require.NoError(t, err, "amount %q", tc.amount)
		require.Len(t, resp.Msg.Items, 1, "amount %q", tc.amount)
		require.NotNil(t, resp.Msg.Items[0].Error, "amount %q must be refused", tc.amount)
		assert.Contains(t, *resp.Msg.Items[0].Error, "not a plain decimal", "amount %q", tc.amount)
	}
}

func TestImportTransactions_DecimalsBoundary(t *testing.T) {
	s := &mockStore{}
	s.On("GetAccount", mock.Anything, testAccountID).Return(manualAccount(testAccountID), nil)
	s.On("ListLedgerEvents", mock.Anything, mock.Anything).Return([]*entity.LedgerEvent{}, "", nil)
	h := newHandler(s).WithMarketDataClient(&mockMDClient{})

	kind := apiv1.LedgerEventKind_LEDGER_EVENT_KIND_DEPOSIT
	leg := func(decimals *uint32) *apiv1.ImportLedgerLeg {
		return &apiv1.ImportLedgerLeg{
			AssetId:   strPtr(testAssetID),
			Amount:    "1",
			Decimals:  decimals,
			Direction: apiv1.LedgerLegDirection_LEDGER_LEG_DIRECTION_IN,
			Role:      apiv1.LedgerLegRole_LEDGER_LEG_ROLE_PRINCIPAL,
		}
	}
	at36 := uint32(36)
	accepted, err := h.ImportTransactions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportTransactionsRequest{
		AccountId: testAccountID,
		DryRun:    true,
		Transactions: []*apiv1.ImportTransactionItem{{
			Kind: kind, ExecutedAt: timestamppb.Now(), Legs: []*apiv1.ImportLedgerLeg{leg(&at36)},
		}},
	}))
	require.NoError(t, err)
	require.Len(t, accepted.Msg.Items, 1)
	require.Nil(t, accepted.Msg.Items[0].Error, "36 is the maximum scale")

	at37 := uint32(36 + 1)
	refused, err := h.ImportTransactions(ctxWithUser(testUserID), connect.NewRequest(&apiv1.ImportTransactionsRequest{
		AccountId: testAccountID,
		DryRun:    true,
		Transactions: []*apiv1.ImportTransactionItem{{
			Kind: kind, ExecutedAt: timestamppb.Now(), Legs: []*apiv1.ImportLedgerLeg{leg(&at37)},
		}},
	}))
	require.NoError(t, err)
	require.Len(t, refused.Msg.Items, 1)
	require.NotNil(t, refused.Msg.Items[0].Error, "37 decimals must be refused")
	assert.Contains(t, *refused.Msg.Items[0].Error, "above the maximum")
}

func TestUpdateHolding_ValidatesHoldingOutsideMask(t *testing.T) {
	s := &mockStore{}
	s.On("GetHolding", mock.Anything, testHoldingID).Return(testHolding(testHoldingID), nil)
	s.On("GetAccount", mock.Anything, testAccountID).Return(testAccount(testAccountID), nil)
	s.On("UpdateHolding", mock.Anything, mock.Anything, mock.Anything).Return(testHolding(testHoldingID), nil)
	h := newHandler(s)

	cases := []struct {
		name    string
		holding *apiv1.Holding
		want    string
	}{
		{"invalid amount", &apiv1.Holding{Id: testHoldingID, Amount: "1e2000000000", Decimals: 8}, "not a plain decimal"},
		{"invalid decimals", &apiv1.Holding{Id: testHoldingID, Amount: "1", Decimals: 36 + 1}, "above the maximum"},
	}
	for _, tc := range cases {
		_, err := h.UpdateHolding(ctxWithUser(testUserID), connect.NewRequest(&apiv1.UpdateHoldingRequest{
			Holding:    tc.holding,
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"excluded"}},
		}))
		require.Error(t, err, tc.name)
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), tc.name)
		assert.Contains(t, err.Error(), tc.want, tc.name)
	}

	_, err := h.UpdateHolding(ctxWithUser(testUserID), connect.NewRequest(&apiv1.UpdateHoldingRequest{
		Holding:    &apiv1.Holding{Id: testHoldingID, Amount: "1", Decimals: 8},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"excluded"}},
	}))
	require.NoError(t, err, "a well-formed holding passes even when the mask names neither amount nor decimals")
}
