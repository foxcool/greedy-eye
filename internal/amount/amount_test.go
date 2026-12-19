package amount

import (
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
