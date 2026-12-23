// Package amount holds the bounded decimal parsers, Parse for what a client
// sends and ParseProvider for what a provider answers, and the storage-scale
// bound shared by every RPC boundary that accepts an amount.
package amount

import (
	"fmt"
	"math"
	"regexp"
	"strconv"

	"github.com/shopspring/decimal"
)

// MaxDecimals bounds an amount's storage scale at the RPC boundary. The widest
// scale a real token carries is 18 (wei-like) up to 30 on a few chains; 36
// leaves room above that and keeps 10^36 small enough to shift cheaply, where
// a value near 2^31 would build a gigabyte integer in the numeric codec.
const MaxDecimals = 36

// MaxIntDigits bounds the integer part of every accepted amount, including a
// holding's raw amount. The largest legitimate raw amount is an 18-decimal
// token supply: even 10^30 whole tokens is 10^48 raw units (49 digits), so 50
// digits covers it with headroom. Together with the fraction bound, an
// accepted text stays under 90 bytes, where an exponent like 1e2000000000
// would expand to gigabytes the first time it is printed, shifted or compared.
const MaxIntDigits = 50

// plainDecimal admits plain decimals only: digits, an optional leading minus
// for the callers that report their own sign error, and an optional fraction.
// The decimal parser takes any exponent, and "1e2000000000" passes a sign
// check yet costs gigabytes the first time it is compared or printed.
var plainDecimal = regexp.MustCompile(fmt.Sprintf(`^-?[0-9]{1,%d}(\.[0-9]{1,%d})?$`, MaxIntDigits, MaxDecimals))

// Parse parses one amount: plain decimal, no exponent or leading plus, bounded
// integer digits and fraction digits at most MaxDecimals. Callers enforce
// positivity or non-negativity where their contract requires it.
func Parse(text string) (decimal.Decimal, error) {
	if !plainDecimal.MatchString(text) {
		return decimal.Decimal{}, fmt.Errorf("not a plain decimal of at most %d integer and %d fraction digits", MaxIntDigits, MaxDecimals)
	}
	value, err := decimal.NewFromString(text)
	if err != nil {
		return decimal.Decimal{}, err
	}
	return value, nil
}

// Bounds of a number a provider may send. A 256-bit integer with 18 fraction
// digits is 97 characters, so real answers fit, and no accepted number expands
// past 192 digits.
const (
	maxProviderText     = 128
	maxProviderExponent = 64
)

// ParseProvider parses a number from a provider's answer. It is wider than
// Parse: JSON may write a legitimate number with an exponent (1e-7, 1.5E+10),
// and raw on-chain integers can pass MaxIntDigits. What it refuses is a short
// text that would expand to gigabytes once printed, shifted or compared.
func ParseProvider(text string) (decimal.Decimal, error) {
	if len(text) > maxProviderText {
		return decimal.Decimal{}, fmt.Errorf("number of %d characters is longer than %d", len(text), maxProviderText)
	}
	value, err := decimal.NewFromString(text)
	if err != nil {
		return decimal.Decimal{}, err
	}
	if e := value.Exponent(); e > maxProviderExponent || e < -maxProviderText {
		return decimal.Decimal{}, fmt.Errorf("number with exponent %d is out of bounds", e)
	}
	return value, nil
}

// ProviderDecimals is a token's scale as a provider's JSON states it. A value
// that is not a 32-bit integer decodes to math.MaxInt32, which no bound admits:
// failing the decode instead would refuse the whole page for one token.
type ProviderDecimals int32

func (d *ProviderDecimals) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		return nil
	}
	n, err := strconv.ParseInt(string(b), 10, 32)
	if err != nil {
		n = math.MaxInt32
	}
	*d = ProviderDecimals(n)
	return nil
}

// CheckDecimals enforces the one storage-scale bound shared by every amount
// boundary: a value above MaxDecimals would make the shift build a gigabyte
// integer in the numeric codec.
func CheckDecimals(decimals uint32) error {
	if decimals > MaxDecimals {
		return fmt.Errorf("decimals %d is above the maximum %d", decimals, MaxDecimals)
	}
	return nil
}
