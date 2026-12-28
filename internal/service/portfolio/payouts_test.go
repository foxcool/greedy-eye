package portfolio

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"

	apiv1 "github.com/foxcool/greedy-eye/api/v1"
	"github.com/foxcool/greedy-eye/internal/entity"
)

func TestPayoutStatusAndTax(t *testing.T) {
	const (
		stock, fund, bond = apiv1.AssetType_ASSET_TYPE_STOCK, apiv1.AssetType_ASSET_TYPE_FUND, apiv1.AssetType_ASSET_TYPE_BOND
		before, unstated  = apiv1.PayoutTax_PAYOUT_TAX_BEFORE, apiv1.PayoutTax_PAYOUT_TAX_NOT_STATED
		declared          = apiv1.PayoutStatus_PAYOUT_STATUS_DECLARED
		unconfirmed       = apiv1.PayoutStatus_PAYOUT_STATUS_NOT_CONFIRMED
		scheduled         = apiv1.PayoutStatus_PAYOUT_STATUS_SCHEDULED
	)
	today := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		kind     entity.PayoutKind
		paper    apiv1.AssetType
		currency string // empty is an amount not known
		declared time.Time
		status   apiv1.PayoutStatus
		tax      apiv1.PayoutTax
	}{
		"declared today":       {entity.PayoutDividend, stock, "RUB", today, declared, before},
		"to be declared":       {entity.PayoutDividend, stock, "USD", today.AddDate(0, 0, 1), unconfirmed, before},
		"no declaration date":  {entity.PayoutDividend, stock, "", time.Time{}, unconfirmed, unstated},
		"a currency unchecked": {entity.PayoutDividend, stock, "CNY", today, declared, unstated},
		"a fund, unchecked":    {entity.PayoutDividend, fund, "RUB", today, declared, unstated},
		"a rouble coupon":      {entity.PayoutCoupon, bond, "RUB", time.Time{}, scheduled, before},
		"a dollar coupon":      {entity.PayoutCoupon, bond, "USD", time.Time{}, scheduled, unstated},
	} {
		t.Run(name, func(t *testing.T) {
			p := entity.Payout{Kind: tc.kind, DueOn: today, DeclaredOn: tc.declared, Currency: tc.currency}
			if tc.currency != "" {
				p.Amount = new(decimal.NewFromInt(2))
			}
			got := payoutToProto(p, heldPaper{asset: &apiv1.Asset{Type: tc.paper}, quantity: decimal.NewFromInt(3)}, today)
			assert.Equal(t, tc.status, got.Status)
			assert.Equal(t, tc.tax, got.Tax)
		})
	}
}

func TestPayoutPaper_Stale(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	week := 7 * 24 * time.Hour
	for age, want := range map[time.Duration]bool{0: false, week: false, week + time.Second: true} {
		got := payoutPaperToProto(heldPaper{asset: &apiv1.Asset{}}, &entity.PayoutSchedule{ReadAt: now.Add(-age)}, now)
		assert.Equal(t, want, got.Stale, age)
	}
}
