// Decimal helpers shared by the venues that swap tokens on Solana.
// Amounts travel as text and are worked out with big.Rat, so no precision is
// lost converting between readable amounts and a token's smallest units.

package venue

import (
	"encoding/json"
	"fmt"
	"math/big"
	"strconv"
	"strings"
)

// The longest number text accepted and the number of basis points in one whole.
const (
	MaxNumericLen = 32
	BpsDenom      = 10000
)

// Num is a number that may arrive from JSON as a string, a number or null.
type Num string

// UnmarshalJSON reads a number given as a string, a number or null.
func (n *Num) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		*n = ""
		return nil
	}
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*n = Num(s)
		return nil
	}
	var v json.Number
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	*n = Num(v.String())
	return nil
}

// ParseDecimal reads a number from text, rejecting overly long or invalid values as an invalid order.
func ParseDecimal(field, s string) (*big.Rat, error) {
	s = strings.TrimSpace(s)
	if len(s) > MaxNumericLen {
		return nil, fmt.Errorf("%s longer than %d characters: %w", field, MaxNumericLen, ErrInvalidOrder)
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return nil, fmt.Errorf("%s %q is not a number: %w", field, s, ErrInvalidOrder)
	}
	return r, nil
}

// scale returns ten to the given power as a fraction.
func scale(decimals int) *big.Rat {
	return new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil))
}

// ToUnits turns a positive token amount into whole smallest units, rejecting more decimal places than the token has.
func ToUnits(amount string, decimals int) (string, error) {
	r, err := ParseDecimal("size", amount)
	if err != nil {
		return "", err
	}
	if r.Sign() <= 0 {
		return "", fmt.Errorf("size %q must be positive: %w", amount, ErrInvalidOrder)
	}
	r.Mul(r, scale(decimals))
	if !r.IsInt() {
		return "", fmt.Errorf("size %q exceeds %d decimals: %w", amount, decimals, ErrInvalidOrder)
	}
	return r.Num().String(), nil
}

// FromUnits turns an amount in smallest units back into a readable token amount, or empty if it is not a number.
func FromUnits(raw string, decimals int) string {
	r, ok := new(big.Rat).SetString(raw)
	if !ok {
		return ""
	}
	return TrimDecimal(r.Quo(r, scale(decimals)).FloatString(decimals))
}

// RoundToInt rounds a fraction to the nearest whole number, with halves rounded away from zero.
func RoundToInt(r *big.Rat) *big.Int {
	q, m := new(big.Int).QuoRem(r.Num(), r.Denom(), new(big.Int))
	if m.Lsh(m, 1).CmpAbs(r.Denom()) >= 0 {
		q.Add(q, big.NewInt(int64(r.Sign())))
	}
	return q
}

// SlippageBps turns a requested slippage fraction into basis points, using the default when empty and refusing anything over the cap.
func SlippageBps(requested string, defaultBps, maxBps int) (int, error) {
	bps := defaultBps
	if requested != "" {
		r, err := ParseDecimal("slippage", requested)
		if err != nil {
			return 0, err
		}
		if r.Sign() < 0 || r.Cmp(big.NewRat(1, 1)) >= 0 {
			return 0, fmt.Errorf("slippage %q must be a fraction in [0,1): %w", requested, ErrInvalidOrder)
		}
		bps = int(RoundToInt(r.Mul(r, big.NewRat(BpsDenom, 1))).Int64())
	}
	if bps < 0 || bps > maxBps {
		return 0, fmt.Errorf("slippage %d bps exceeds the %d bps cap: %w", bps, maxBps, ErrInvalidOrder)
	}
	return bps, nil
}

// MinAfterSlippage returns the smallest whole amount still accepted after allowing the given slippage.
func MinAfterSlippage(raw string, bps int) (string, bool) {
	n, ok := new(big.Int).SetString(raw, 10)
	if !ok || n.Sign() <= 0 {
		return "", false
	}
	n.Mul(n, big.NewInt(int64(BpsDenom-bps)))
	n.Quo(n, big.NewInt(BpsDenom))
	return n.String(), true
}

// CheckPrice refuses a trade that gets got back for paid, both valued in the same currency, when got falls more than
// maxBps short of paid; getting more than paid is always let through.
func CheckPrice(paid, got *big.Rat, maxBps int) error {
	least := new(big.Rat).Mul(paid, big.NewRat(int64(BpsDenom-maxBps), BpsDenom))
	if got.Cmp(least) < 0 {
		return fmt.Errorf("pays %s for %s, more than %d bps short: %w", got.FloatString(6), paid.FloatString(6), maxBps, ErrUpstream)
	}
	return nil
}

// Ratio divides one number by another and returns the result with up to 8 decimal places.
func Ratio(num, den string) string {
	n, ok1 := new(big.Rat).SetString(num)
	d, ok2 := new(big.Rat).SetString(den)
	if !ok1 || !ok2 || d.Sign() == 0 {
		return ""
	}
	return TrimDecimal(n.Quo(n, d).FloatString(8))
}

// Mid returns the price halfway between bid and ask, or empty if either is missing.
func Mid(bid, ask string) string {
	if bid == "" || ask == "" {
		return ""
	}
	return Ratio(AddDecimal(bid, ask), "2")
}

// TrimDecimal removes trailing zeros and a trailing decimal point.
func TrimDecimal(s string) string {
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	return s
}

// AddDecimal adds two numbers given as text and returns the exact sum, or empty if either is invalid.
func AddDecimal(a, b string) string {
	x, ok1 := new(big.Rat).SetString(a)
	y, ok2 := new(big.Rat).SetString(b)
	if !ok1 || !ok2 {
		return ""
	}
	return x.Add(x, y).RatString()
}

// CleanFloat rounds a venue's floating point number to 15 significant digits, so 60.03999999999999 reads 60.04, and returns other text unchanged.
func CleanFloat(s string) string {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return s
	}
	rounded, err := strconv.ParseFloat(strconv.FormatFloat(f, 'g', 15, 64), 64)
	if err != nil {
		return s
	}
	return strconv.FormatFloat(rounded, 'f', -1, 64)
}
