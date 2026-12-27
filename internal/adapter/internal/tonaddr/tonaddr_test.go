package tonaddr

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

const (
	raw           = "0:b113a994b5024a16719f69139328eb759596c38a25f59028b146fecdc3621dfe"
	bounceable    = "EQCxE6mUtQJKFnGfaROTKOt1lZbDiiX1kCixRv7Nw2Id_sDs" // as the issuer of this jetton prints it
	nonBounceable = "UQCxE6mUtQJKFnGfaROTKOt1lZbDiiX1kCixRv7Nw2Id_p0p"
)

func TestRaw(t *testing.T) {
	for in, want := range map[string]string{
		raw: raw,
		"0:" + strings.ToUpper(strings.TrimPrefix(raw, "0:")): raw,
		bounceable:                               raw,
		nonBounceable:                            raw,
		strings.ReplaceAll(bounceable, "_", "/"): raw,
		"Ef8zMzMzMzMzMzMzMzMzMzMzMzMzMzMzMzMzMzMzMzMzM0vF": "-1:" + strings.Repeat("3", 64),
	} {
		got, ok := Raw(in)
		assert.True(t, ok, in)
		assert.Equal(t, want, got, in)
	}
	for name, in := range map[string]string{
		"empty":            "",
		"last character":   bounceable[:47] + "t",
		"one in the hash":  "EQCxE6mUtQJKFnGfaROTKOt1lZbDiiX1kCixRv7Nw2Ie_sDs",
		"lower-cased":      strings.ToLower(bounceable),
		"cut short":        bounceable[:44],
		"line break":       bounceable[:46] + "\r\n",
		"line break added": bounceable + "\n",
		"test network":     "kQCxE6mUtQJKFnGfaROTKOt1lZbDiiX1kCixRv7Nw2Id_ntm",
		"unknown tag":      "EgCxE6mUtQJKFnGfaROTKOt1lZbDiiX1kCixRv7Nw2Id_nSi",
		"workchain":        "300:" + strings.Repeat("3", 64),
		"short raw":        "0:b113",
		"another chain's":  "0xdac17f958d2ee523a2206206994597c13d831ec7",
	} {
		_, ok := Raw(in)
		assert.False(t, ok, name)
	}
}

func TestBounceable(t *testing.T) {
	got, ok := Bounceable(raw)
	assert.True(t, ok)
	assert.Equal(t, bounceable, got)
	got, ok = Bounceable("-1:" + strings.Repeat("3", 64))
	assert.True(t, ok)
	assert.Equal(t, "Ef8zMzMzMzMzMzMzMzMzMzMzMzMzMzMzMzMzMzMzMzMzM0vF", got)
	for _, in := range []string{"", bounceable, "0:b113", "300:" + strings.Repeat("3", 64)} {
		_, ok := Bounceable(in)
		assert.False(t, ok, in)
	}
}
