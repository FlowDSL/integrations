package stripe

import (
	"strconv"
	"strings"

	"github.com/flowdsl/integrations/packet"
)

// Stripe gives amounts as whole numbers of the currency's smallest unit
// (docs.stripe.com/currencies). Most currencies have two decimals; these
// have none or three.
var (
	zeroDecimal = set("BIF", "CLP", "DJF", "GNF", "JPY", "KMF", "KRW", "MGA", "PYG", "RWF", "UGX", "VND", "VUV", "XAF", "XOF", "XPF")
	// Three-decimal currencies: Stripe takes amounts in thousandths.
	threeDecimal = set("BHD", "JOD", "KWD", "OMR", "TND")
)

func set(ss ...string) map[string]bool {
	m := make(map[string]bool, len(ss))
	for _, s := range ss {
		m[s] = true
	}
	return m
}

// decimals is how many decimals an amount of the currency has.
func decimals(cur string) int {
	switch {
	case zeroDecimal[cur]:
		return 0
	case threeDecimal[cur]:
		return 3
	}
	return 2
}

// money turns Stripe's smallest-unit amount and lowercase currency into
// packet.Money: decimal text, ISO 4217 upper case. Never a float.
func money(minor int64, currency string) packet.Money {
	cur := strings.ToUpper(strings.TrimSpace(currency))
	if len(cur) != 3 {
		cur = ""
	}
	return packet.Money{Amount: decimal(minor, decimals(cur)), Currency: cur}
}

func decimal(minor int64, places int) string {
	neg := minor < 0
	if neg {
		minor = -minor
	}
	s := strconv.FormatInt(minor, 10)
	if places > 0 {
		for len(s) <= places {
			s = "0" + s
		}
		s = s[:len(s)-places] + "." + s[len(s)-places:]
	}
	if neg {
		s = "-" + s
	}
	return s
}
