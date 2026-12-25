package analytics

import (
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
)

// TestBuildWithinBudgets: the budgets are added to what is observed without one. A
// figure known in part is given with a note, and only one there is nothing to work
// out from is not.
func TestBuildWithinBudgets(t *testing.T) {
	for name, tc := range map[string]struct {
		rest                        *apiv1.GetBurnResponse
		monthly, months, unbudgeted string // empty: no number
		note                        string // part of the one note; empty: none
	}{
		"a portfolio without a budget counts by what is spent": {
			&apiv1.GetBurnResponse{ValueDecimals: 2, MonthlyValue: new("50000"), RegularSpendingSeen: true, ReadInFull: true}, "200000", "10.0", "50000", ""},
		"and with a note when not all of it is read": {
			&apiv1.GetBurnResponse{ValueDecimals: 2, MonthlyValue: new("50000"), RegularSpendingSeen: true}, "200000", "10.0", "50000", "may cost more"},
		"nothing spent and all read": {
			&apiv1.GetBurnResponse{ObservedUnknownReason: "too few months", ReadInFull: true}, "150000", "13.3", "0", ""},
		"nothing seen spent and not all read": {
			&apiv1.GetBurnResponse{ObservedUnknownReason: "too few months"}, "150000", "13.3", "0", "may cost more"},
		"seen spent and too little read to say how much": {
			&apiv1.GetBurnResponse{ObservedUnknownReason: "too few months", RegularSpendingSeen: true, ReadInFull: true}, "", "", "", "is not known: too few months"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := buildWithinBudgets(liquiditySplit{liquid: dec("20000")}, dec("1500"), tc.rest, decimal.Zero, 2)
			require.NoError(t, err)
			assert.Equal(t, tc.monthly, got.GetMonthlyValue())
			assert.Equal(t, tc.unbudgeted, got.GetUnbudgetedValue())
			assert.Equal(t, tc.months, got.Months.GetMonths())
			assert.Equal(t, tc.months == "", got.Months.GetStatus() == burnUnknown)
			if tc.note == "" {
				assert.Empty(t, got.Notes)
				return
			}
			require.Len(t, got.Notes, 1)
			assert.Contains(t, got.Notes[0], tc.note)
		})
	}
}

// A budget that could not be valued says nothing, and neither does spending nobody
// has read: the sum of the two is not a month that costs nothing.
func TestBuildWithinBudgets_NothingToGoBy(t *testing.T) {
	got, err := buildWithinBudgets(liquiditySplit{liquid: dec("20000")}, decimal.Zero, &apiv1.GetBurnResponse{ObservedUnknownReason: "too few months"}, decimal.Zero, 2)
	require.NoError(t, err)
	assert.Nil(t, got.MonthlyValue)
	assert.Equal(t, burnUnknown, got.Months.GetStatus())
	require.Len(t, got.Notes, 1)
	assert.Contains(t, got.Notes[0], "is not known: too few months")
}
