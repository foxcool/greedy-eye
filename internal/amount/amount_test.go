package amount

import (
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParse_AcceptsPlainDecimalsWithinBounds(t *testing.T) {
	accepted := []string{
		"0",
		"500.25",
		"0.000000000000000001",
		"123456789012345678901234567890",
		strings.Repeat("1", 50),
		"0." + strings.Repeat("1", 36),
		"-5",
	}
	for _, text := range accepted {
		_, err := Parse(text)
		assert.NoError(t, err, "text %q", text)
	}
}

func TestParse_RefusesNonPlainOrOversizedAmounts(t *testing.T) {
	refused := []string{
		strings.Repeat("1", 51),
		"0." + strings.Repeat("1", 37),
		"+5",
		"1.5E-5",
		"1E5",
		"1e-2000000000",
		"1e2000000000",
		strings.Repeat("1", 200),
		"",
		".5",
		"1.",
		"abc",
	}
	for _, text := range refused {
		_, err := Parse(text)
		require.Error(t, err, "text %q must be refused", text)
		assert.Contains(t, err.Error(), "not a plain decimal", "text %q", text)
	}
}

func TestCheckDecimals(t *testing.T) {
	assert.NoError(t, CheckDecimals(0))
	assert.NoError(t, CheckDecimals(18))
	assert.NoError(t, CheckDecimals(36))
	require.Error(t, CheckDecimals(37))
	assert.Contains(t, CheckDecimals(37).Error(), "above the maximum")
	require.Error(t, CheckDecimals(math.MaxUint32))
}

func TestParseProvider(t *testing.T) {
	uint256 := "115792089237316195423570985008687907853269984665640564039457584007913129639935"
	for text, want := range map[string]string{
		"0":                             "0",
		"-1.5":                          "-1.5",
		"1e-7":                          "0.0000001",
		"1.5E+10":                       "15000000000",
		"1e18":                          "1000000000000000000",
		uint256:                         uint256,
		uint256 + ".000000000000000001": uint256 + ".000000000000000001",
	} {
		got, err := ParseProvider(text)
		require.NoError(t, err, "text %q", text)
		assert.Equal(t, want, got.String(), "text %q", text)
	}

	// Refused without being expanded: each would cost gigabytes to print.
	for _, text := range []string{
		"1e2000000000", "1e-2000000000", "0e2000000000", "1e65", "1e-129", "1e99999999999",
		strings.Repeat("9", 129), "", "abc", "NaN",
	} {
		_, err := ParseProvider(text)
		assert.Error(t, err, "text %q", text)
	}
}

func TestProviderDecimals(t *testing.T) {
	var page []struct {
		D *ProviderDecimals `json:"d"`
	}
	require.NoError(t, json.Unmarshal([]byte(
		`[{"d":18},{"d":0},{"d":null},{},{"d":-1},{"d":2147483648},{"d":1e2},{"d":"x"}]`), &page),
		"one unreadable scale does not cost the page")
	for i, want := range []ProviderDecimals{18, 0} {
		assert.Equal(t, want, *page[i].D)
	}
	assert.Nil(t, page[2].D)
	assert.Nil(t, page[3].D)
	assert.Equal(t, ProviderDecimals(-1), *page[4].D)
	for _, row := range page[5:] {
		assert.Equal(t, ProviderDecimals(math.MaxInt32), *row.D)
	}
}
