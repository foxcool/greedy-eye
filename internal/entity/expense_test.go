package entity

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// outflow candidates are chosen from the legs alone: anything that came in
// makes the event a swap or a protocol deposit, not spending.
func TestLedgerEvent_IsOutflowCandidate(t *testing.T) {
	cases := map[string]struct {
		kind LedgerEventKind
		legs []LedgerLeg
		want bool
	}{
		"a plain transfer out": {
			kind: LedgerKindTransferOut,
			legs: []LedgerLeg{{Direction: LedgerOut, Role: LedgerRolePrincipal}},
			want: true,
		},
		"a transfer out with a fee leg": {
			kind: LedgerKindTransferOut,
			legs: []LedgerLeg{
				{Direction: LedgerOut, Role: LedgerRolePrincipal},
				{Direction: LedgerOut, Role: LedgerRoleFee},
			},
			want: true,
		},
		"a swap comes back with an in leg": {
			kind: LedgerKindTrade,
			legs: []LedgerLeg{
				{Direction: LedgerIn, Role: LedgerRolePrincipal},
				{Direction: LedgerOut, Role: LedgerRoleCounter},
			},
			want: false,
		},
		"a protocol deposit comes back with an in leg": {
			kind: LedgerKindDeposit,
			legs: []LedgerLeg{
				{Direction: LedgerIn, Role: LedgerRolePrincipal},
				{Direction: LedgerOut, Role: LedgerRoleCounter},
			},
			want: false,
		},
		"an inflow is not an outflow": {
			kind: LedgerKindTransferIn,
			legs: []LedgerLeg{{Direction: LedgerIn, Role: LedgerRolePrincipal}},
			want: false,
		},
		"a tax withheld is income, not spending": {
			kind: LedgerKindIncome,
			legs: []LedgerLeg{{Direction: LedgerOut, Role: LedgerRoleIncome}},
			want: false,
		},
		"no legs": {
			kind: LedgerKindWithdrawal,
			legs: nil,
			want: false,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := &LedgerEvent{Kind: tc.kind, Legs: tc.legs}
			assert.Equal(t, tc.want, e.IsOutflowCandidate())
		})
	}
}

func TestValidExpense(t *testing.T) {
	assert.NoError(t, ValidExpense("", ""), "unclassified is valid")
	assert.Error(t, ValidExpense("", "cat"), "a category needs a classification")

	assert.NoError(t, ValidExpense(ExpenseSpend, "cat"))
	assert.Error(t, ValidExpense(ExpenseSpend, ""), "a spend needs a category")
	assert.Error(t, ValidExpense(ExpenseOneOff, ""), "a one-off needs a category")
	assert.NoError(t, ValidExpense(ExpenseOneOff, "cat"))

	assert.NoError(t, ValidExpense(ExpenseOwnTransfer, ""))
	assert.Error(t, ValidExpense(ExpenseOwnTransfer, "cat"), "an own transfer names no category")
	assert.NoError(t, ValidExpense(ExpenseDuplicate, ""))
	assert.Error(t, ValidExpense("later", ""), "an unknown kind is refused")
}

func TestExpenseKind_IsSpending(t *testing.T) {
	assert.True(t, ExpenseSpend.IsSpending())
	assert.True(t, ExpenseOneOff.IsSpending())
	assert.False(t, ExpenseOwnTransfer.IsSpending())
	assert.False(t, ExpenseDuplicate.IsSpending())
	assert.False(t, ExpenseKind("").IsSpending())
}

// The event's own validation holds the same rule as ValidExpense.
func TestLedgerEventValidate_Expense(t *testing.T) {
	e := validTrade()
	e.ExpenseKind, e.CategoryID = ExpenseSpend, ""
	assert.Error(t, e.Validate(), "a spend without a category is refused")

	e.ExpenseKind, e.CategoryID = ExpenseOwnTransfer, "cat"
	assert.Error(t, e.Validate(), "an own transfer that names a category is refused")

	e.ExpenseKind, e.CategoryID = ExpenseSpend, "cat"
	assert.NoError(t, e.Validate())
}
