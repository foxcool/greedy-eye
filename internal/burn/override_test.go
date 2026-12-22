package burn

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseOverride(t *testing.T) {
	got, err := ParseOverride([]byte(`{"monthly_amount":"2500.50","currency":" THB "}`))
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "2500.5", got.Monthly.String())
	assert.Equal(t, "THB", got.Currency)

	none, err := ParseOverride([]byte(`{}`))
	require.NoError(t, err)
	assert.Nil(t, none, "an empty object removes the override")
}

func TestParseOverride_Refused(t *testing.T) {
	for name, raw := range map[string]string{
		"empty text":       ``,
		"null":             `null`,
		"not an object":    `"2500"`,
		"misspelt field":   `{"montly_amount":"2500","currency":"USD"}`,
		"number, not text": `{"monthly_amount":2500,"currency":"USD"}`,
		"no currency":      `{"monthly_amount":"2500"}`,
		"currency alone":   `{"currency":"USD"}`,
		"zero":             `{"monthly_amount":"0","currency":"USD"}`,
		"negative":         `{"monthly_amount":"-1","currency":"USD"}`,
		"exponent":         `{"monthly_amount":"1e2000000000","currency":"USD"}`,
		"not a number":     `{"monthly_amount":"a lot","currency":"USD"}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseOverride([]byte(raw))
			assert.Error(t, err)
		})
	}
}
