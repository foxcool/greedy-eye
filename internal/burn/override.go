// Package burn owns the monthly spending figure a person sets by hand: the
// setting that stores it and what a valid one is. The settings service refuses
// an invalid one at the write, and the portfolio service reads it back beside
// the burn it observes.
package burn

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/foxcool/greedy-eye/internal/amount"
	"github.com/shopspring/decimal"
)

// SettingKey names the per-user setting that holds the override:
//
//	{"monthly_amount": "2500", "currency": "USD"}
//
// An empty object means no override: a setting cannot be deleted, only
// replaced.
const SettingKey = "burn.v1"

// Override is a monthly spending figure set by hand.
type Override struct {
	Monthly decimal.Decimal
	// Currency is the asset the figure is in, a symbol or an id. It is stored
	// with the figure so a change of display currency cannot restate it.
	Currency string
}

type settingValue struct {
	MonthlyAmount string `json:"monthly_amount"`
	Currency      string `json:"currency"`
}

// ParseOverride reads the stored setting; nil means none is set. A field it
// does not know is an error: a misspelt one would read as no override.
func ParseOverride(raw []byte) (*Override, error) {
	var v *settingValue
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("parse burn setting: %w", err)
	}
	if v == nil {
		return nil, errors.New("parse burn setting: null is not an object")
	}
	if *v == (settingValue{}) {
		return nil, nil
	}
	monthly, err := amount.Parse(strings.TrimSpace(v.MonthlyAmount))
	if err != nil {
		return nil, fmt.Errorf("monthly_amount %q: %w", v.MonthlyAmount, err)
	}
	if !monthly.IsPositive() {
		return nil, fmt.Errorf("monthly_amount must be positive, got %q", v.MonthlyAmount)
	}
	currency := strings.TrimSpace(v.Currency)
	if currency == "" {
		return nil, errors.New("currency is required beside monthly_amount")
	}
	return &Override{Monthly: monthly, Currency: currency}, nil
}
