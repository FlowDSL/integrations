package billing

import (
	"math/big"
	"sort"
	"strings"

	"github.com/flowdsl/integrations/packet"
)

// Sum adds amounts per currency, never across currencies, sorted by
// currency; amounts with no currency are their own line (currency empty,
// last). Each total keeps as many decimals as its amounts have. Amounts that
// aren't decimal text are skipped.
func Sum(amounts []packet.Money) []packet.Money {
	type acc struct {
		sum    *big.Rat
		places int
	}
	by := map[string]*acc{}
	for _, m := range amounts {
		r, ok := new(big.Rat).SetString(m.Amount)
		if !ok || strings.ContainsAny(m.Amount, "eE/") {
			continue
		}
		a := by[m.Currency]
		if a == nil {
			a = &acc{sum: new(big.Rat)}
			by[m.Currency] = a
		}
		a.sum.Add(a.sum, r)
		if _, frac, ok := strings.Cut(m.Amount, "."); ok && len(frac) > a.places {
			a.places = len(frac)
		}
	}
	out := make([]packet.Money, 0, len(by))
	for cur, a := range by {
		out = append(out, packet.Money{Amount: a.sum.FloatString(a.places), Currency: cur})
	}
	sort.Slice(out, func(i, j int) bool {
		if (out[i].Currency == "") != (out[j].Currency == "") {
			return out[j].Currency == ""
		}
		return out[i].Currency < out[j].Currency
	})
	return out
}
