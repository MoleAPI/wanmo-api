package billingexpr_test

import (
	"testing"

	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func tierLen(n int64) *int64 { return &n }

func TestQuotePriceTiers(t *testing.T) {
	const peak = `weekday("Asia/Shanghai") >= 1 && weekday("Asia/Shanghai") <= 5 && ((hour("Asia/Shanghai") >= 9 && hour("Asia/Shanghai") < 12) || (hour("Asia/Shanghai") >= 14 && hour("Asia/Shanghai") < 18))`
	a := map[string]float64{"p": 1, "c": 4}
	b := map[string]float64{"p": 2, "c": 6}
	c := map[string]float64{"p": 3, "c": 8}
	const ea, eb, ec = `tier("a", p * 1 + c * 4)`, `tier("b", p * 2 + c * 6)`, `tier("c", p * 3 + c * 8)`

	for _, tc := range []struct {
		name, expr string
		want       []billingexpr.PriceTier
	}{
		{"two tiers with every rate", `len <= 272000 ? tier("standard", p * 8 + c * 40 + cr * 0.4 + cc * 10 + cc12h * 20) : tier("long_context", p * 16 + c * 60 + cr * 0.8 + cc * 20 + cc12h * 40)`, []billingexpr.PriceTier{
			{Label: "standard", MaxLen: tierLen(272000), Standard: true, Tokens: map[string]float64{"p": 8, "c": 40, "cr": 0.4, "cc": 10, "cc12h": 20}},
			{Label: "long_context", MinLen: tierLen(272000), Tokens: map[string]float64{"p": 16, "c": 60, "cr": 0.8, "cc": 20, "cc12h": 40}},
		}},
		{"version prefix", `v1:len <= 100 ? ` + ea + ` : ` + eb, []billingexpr.PriceTier{
			{Label: "a", MaxLen: tierLen(100), Standard: true, Tokens: a}, {Label: "b", MinLen: tierLen(100), Tokens: b},
		}},
		{"strict less than", `len < 100 ? ` + ea + ` : ` + eb, []billingexpr.PriceTier{
			{Label: "a", MaxLen: tierLen(99), Standard: true, Tokens: a}, {Label: "b", MinLen: tierLen(99), Tokens: b},
		}},
		{"long tier first keeps formula order", `len > 100 ? ` + eb + ` : ` + ea, []billingexpr.PriceTier{
			{Label: "b", MinLen: tierLen(100), Tokens: b}, {Label: "a", MaxLen: tierLen(100), Standard: true, Tokens: a},
		}},
		{"greater or equal", `len >= 100 ? ` + eb + ` : ` + ea, []billingexpr.PriceTier{
			{Label: "b", MinLen: tierLen(99), Tokens: b}, {Label: "a", MaxLen: tierLen(99), Standard: true, Tokens: a},
		}},
		{"reversed operands and negation", `!(100 < len) ? ` + ea + ` : ` + eb, []billingexpr.PriceTier{
			{Label: "a", MaxLen: tierLen(100), Standard: true, Tokens: a}, {Label: "b", MinLen: tierLen(100), Tokens: b},
		}},
		{"three nested tiers", `len <= 32000 ? ` + ea + ` : len <= 128000 ? ` + eb + ` : ` + ec, []billingexpr.PriceTier{
			{Label: "a", MaxLen: tierLen(32000), Standard: true, Tokens: a},
			{Label: "b", MinLen: tierLen(32000), MaxLen: tierLen(128000), Tokens: b},
			{Label: "c", MinLen: tierLen(128000), Tokens: c},
		}},
		{"nested in the first branch", `len <= 128000 ? (len <= 32000 ? ` + ea + ` : ` + eb + `) : ` + ec, []billingexpr.PriceTier{
			{Label: "a", MaxLen: tierLen(32000), Standard: true, Tokens: a},
			{Label: "b", MinLen: tierLen(32000), MaxLen: tierLen(128000), Tokens: b},
			{Label: "c", MinLen: tierLen(128000), Tokens: c},
		}},
		{"tier no length can reach is left out", `len <= 100 ? ` + ea + ` : len <= 50 ? ` + ec + ` : ` + eb, []billingexpr.PriceTier{
			{Label: "a", MaxLen: tierLen(100), Standard: true, Tokens: a}, {Label: "b", MinLen: tierLen(100), Tokens: b},
		}},
		{"separate length ranges become separate rows", `len <= 10 || len > 20 ? ` + ea + ` : ` + eb, []billingexpr.PriceTier{
			{Label: "a", MaxLen: tierLen(10), Standard: true, Tokens: a}, {Label: "a", MinLen: tierLen(20), Tokens: a},
			{Label: "b", MinLen: tierLen(10), MaxLen: tierLen(20), Tokens: b},
		}},
		{"time tiers use the dearer one", peak + ` ? tier("peak", p * 1.32 + cr * 0.044 + c * 3.96) : tier("off_peak", p * 0.66 + cr * 0.022 + c * 1.98)`, []billingexpr.PriceTier{
			{Label: "peak", TimeBased: true, Standard: true, Tokens: map[string]float64{"p": 1.32, "cr": 0.044, "c": 3.96}},
			{Label: "off_peak", TimeBased: true, Tokens: map[string]float64{"p": 0.66, "cr": 0.022, "c": 1.98}},
		}},
		{"dearer time tier listed last", `hour("UTC") < 8 ? ` + ea + ` : ` + eb, []billingexpr.PriceTier{
			{Label: "a", TimeBased: true, Tokens: a}, {Label: "b", TimeBased: true, Standard: true, Tokens: b},
		}},
		{"equal input falls back to output", `hour("UTC") < 8 ? tier("a", p * 2 + c * 4) : tier("b", p * 2 + c * 6)`, []billingexpr.PriceTier{
			{Label: "a", TimeBased: true, Tokens: map[string]float64{"p": 2, "c": 4}}, {Label: "b", TimeBased: true, Standard: true, Tokens: b},
		}},
		{"a long tier never wins on price", `len > 100 ? ` + ec + ` : (` + peak + ` ? ` + eb + ` : ` + ea + `)`, []billingexpr.PriceTier{
			{Label: "c", MinLen: tierLen(100), Tokens: c},
			{Label: "b", MaxLen: tierLen(100), TimeBased: true, Standard: true, Tokens: b},
			{Label: "a", MaxLen: tierLen(100), TimeBased: true, Tokens: a},
		}},
		{"length and time in one condition", `len <= 100 && hour("UTC") >= 9 ? ` + eb + ` : ` + ea, []billingexpr.PriceTier{
			{Label: "b", MaxLen: tierLen(100), TimeBased: true, Standard: true, Tokens: b},
			{Label: "a", MaxLen: tierLen(100), TimeBased: true, Tokens: a},
			{Label: "a", MinLen: tierLen(100), Tokens: a},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := billingexpr.QuotePriceTiers(tc.expr)
			require.True(t, ok)
			assert.Equal(t, tc.want, got)
			_, flat := billingexpr.QuoteFlatPrice(tc.expr)
			assert.False(t, flat, "the single-tier quote must keep refusing branches")
		})
	}
}

// Every published range is checked against the evaluator that charges requests.
func TestQuotePriceTiersMatchesCharges(t *testing.T) {
	for _, expression := range []string{
		`len <= 272000 ? tier("standard", p * 8 + c * 40) : tier("long", p * 16 + c * 60)`,
		`len < 200000 ? tier("a", p * 1 + c * 4) : len < 400000 ? tier("b", p * 2 + c * 6) : tier("c", p * 3 + c * 8)`,
		`len != 5 && !(len >= 9.5) ? tier("a", p * 1 + c * 1) : tier("b", p * 2 + c * 1)`,
	} {
		tiers, ok := billingexpr.QuotePriceTiers(expression)
		require.True(t, ok, expression)
		for _, length := range []int64{1, 4, 5, 6, 9, 10, 199999, 200000, 272000, 272001, 399999, 400000, 400001} {
			charged, trace, err := billingexpr.RunExpr(expression, billingexpr.TokenParams{P: 7, C: 3, Len: float64(length)})
			require.NoError(t, err)
			matches := 0
			for _, tier := range tiers {
				if (tier.MinLen == nil || length > *tier.MinLen) && (tier.MaxLen == nil || length <= *tier.MaxLen) {
					matches++
					assert.Equal(t, trace.MatchedTier, tier.Label, "%s at %d", expression, length)
					assert.InDelta(t, charged, 7*tier.Tokens["p"]+3*tier.Tokens["c"], 1e-9)
					assert.Equal(t, tier.Standard, tier.MinLen == nil)
				}
			}
			assert.Equal(t, 1, matches, "%s at %d", expression, length)
		}
	}
}

func TestQuotePriceTiersRefusesWhatItCannotRead(t *testing.T) {
	for name, expression := range map[string]string{
		"empty":                       ``,
		"invalid":                     `len <= `,
		"single tier":                 `tier("base", p * 2 + c * 8)`,
		"prompt tokens in condition":  `p <= 200000 ? tier("a", p * 1 + c * 1) : tier("b", p * 2 + c * 1)`,
		"output tokens in condition":  `len <= 100 && c < 10 ? tier("a", p * 1 + c * 1) : tier("b", p * 2 + c * 1)`,
		"nested condition on output":  `len <= 100 ? tier("a", p * 1 + c * 1) : c > 5 ? tier("b", p * 2 + c * 1) : tier("c", p * 3 + c * 1)`,
		"request parameter":           `param("service_tier") == "fast" ? tier("a", p * 2 + c * 1) : tier("b", p * 1 + c * 1)`,
		"parameter mixed with time":   `hour("UTC") > 8 || param("fast") == true ? tier("a", p * 2 + c * 1) : tier("b", p * 1 + c * 1)`,
		"length compared with time":   `len > hour("UTC") ? tier("a", p * 2 + c * 1) : tier("b", p * 1 + c * 1)`,
		"length arithmetic":           `len / 1000 > 272 ? tier("a", p * 2 + c * 1) : tier("b", p * 1 + c * 1)`,
		"constant added to a tier":    `len <= 100 ? tier("a", p * 1 + c * 1 + 5) : tier("b", p * 2 + c * 1)`,
		"function inside a tier":      `len <= 100 ? tier("a", p * 1 + c * 1 + max(p, c) * 1) : tier("b", p * 2 + c * 1)`,
		"length charged as tokens":    `len <= 100 ? tier("a", p * 1 + c * 1 + len * 1) : tier("b", p * 2 + c * 1)`,
		"image count in a tier":       `len <= 100 ? tier("a", p * 1 + c * 1 + image_count * 3) : tier("b", p * 2 + c * 1)`,
		"per-request tier":            `len <= 100 ? tier("a", fixed(0.1)) : tier("b", p * 2 + c * 1)`,
		"negative rate":               `len <= 100 ? tier("a", p * -1 + c * 1) : tier("b", p * 2 + c * 1)`,
		"multiplier outside":          `(len <= 100 ? tier("a", p * 1 + c * 1) : tier("b", p * 2 + c * 1)) * (hour("UTC") > 8 ? 2 : 1)`,
		"computed tier name":          `len <= 100 ? tier(header("x"), p * 1 + c * 1) : tier("b", p * 2 + c * 1)`,
		"tier without output price":   `len <= 100 ? tier("a", p * 1 + c * 1) : tier("b", p * 2)`,
		"tier without input price":    `len <= 100 ? tier("a", c * 1) : tier("b", p * 2 + c * 1)`,
		"unreachable tier incomplete": `len <= 100 ? tier("a", p * 1 + c * 1) : len <= 50 ? tier("b", p * 2) : tier("c", p * 3 + c * 1)`,
	} {
		t.Run(name, func(t *testing.T) {
			tiers, ok := billingexpr.QuotePriceTiers(expression)
			assert.False(t, ok)
			assert.Nil(t, tiers)
		})
	}
}

func TestQuoteFlatPriceTokenRates(t *testing.T) {
	quote, ok := billingexpr.QuoteFlatPrice(`tier("base", p * 5 + c * 30 + cr * 1.25 + cc * 6 + cc1h * 8 + cc12h * 9 + img * 8 + img_cr * 2 + img_o * 3 + ai * 4 + ao * 7)`)
	require.True(t, ok)
	assert.Equal(t, 5.0, quote.Tokens["p"])
	assert.Equal(t, 30.0, quote.Tokens["c"])
	for _, expression := range []string{`tier("base", p * 5)`, `tier("base", c * 5)`, `tier("image", p * 5 + img_o * 40)`, `tier("base", p * 5 + c * 30 + image_count * 2)`, `tier("base", p * 5 + c * 30 + len * 2)`} {
		_, ok := billingexpr.QuoteFlatPrice(expression)
		assert.False(t, ok, expression)
	}
}
