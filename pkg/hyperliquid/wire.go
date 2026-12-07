package hyperliquid

import (
	"encoding/hex"
	"fmt"
	"math/big"
	"strconv"
	"strings"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// These limits cap number length, significant figures and decimal places that Hyperliquid accepts for prices and sizes.
const (
	maxNumericLen   = 32
	maxSigFigs      = 5
	perpMaxDecimals = 6
	spotMaxDecimals = 8
	quoteDecimals   = 18
)

// isPlainDecimal reports whether s is a plain number made of digits with an optional decimal point.
func isPlainDecimal(s string) bool {
	intPart, frac, hasDot := strings.Cut(s, ".")
	if intPart == "" || (hasDot && frac == "") {
		return false
	}
	for _, r := range intPart + frac {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// parseRat turns a plain number string into an exact fraction, rejecting anything too long or malformed.
func parseRat(s, field string) (*big.Rat, error) {
	s = strings.TrimSpace(s)
	if len(s) > maxNumericLen || !isPlainDecimal(s) {
		return nil, fmt.Errorf("%w: invalid %s", venue.ErrInvalidOrder, field)
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return nil, fmt.Errorf("%w: invalid %s", venue.ErrInvalidOrder, field)
	}
	return r, nil
}

// parsePositive turns a plain number string into an exact fraction and rejects zero or negative values.
func parsePositive(s, field string) (*big.Rat, error) {
	r, err := parseRat(s, field)
	if err != nil {
		return nil, err
	}
	if r.Sign() <= 0 {
		return nil, fmt.Errorf("%w: %s must be positive", venue.ErrInvalidOrder, field)
	}
	return r, nil
}

// pow10 returns 10 raised to the power n.
func pow10(n int) *big.Int {
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil)
}

// scaled multiplies r by 10 to the power of decimals.
func scaled(r *big.Rat, decimals int) *big.Rat {
	return new(big.Rat).Mul(r, new(big.Rat).SetInt(pow10(decimals)))
}

// hasDecimals reports whether r fits within the given number of decimal places.
func hasDecimals(r *big.Rat, decimals int) bool {
	return scaled(r, decimals).IsInt()
}

// ratString writes an exact fraction as a plain decimal string without trailing zeros.
func ratString(r *big.Rat) string {
	if r.IsInt() {
		return r.Num().String()
	}
	s := strings.TrimRight(r.FloatString(quoteDecimals), "0")
	return strings.TrimSuffix(s, ".")
}

// priceDecimals returns how many decimal places a price may have for this market.
func priceDecimals(a asset) int {
	maxDecimals := perpMaxDecimals
	if a.Spot {
		maxDecimals = spotMaxDecimals
	}
	return max(maxDecimals-a.SzDecimals, 0)
}

// validPrice reports whether a price is positive and fits Hyperliquid's decimal and significant-figure limits.
func validPrice(px *big.Rat, a asset) bool {
	if px.Sign() <= 0 {
		return false
	}
	if px.IsInt() {
		return true
	}
	decimals := priceDecimals(a)
	if !hasDecimals(px, decimals) {
		return false
	}
	digits := strings.TrimRight(scaled(px, decimals).Num().String(), "0")
	return len(digits) <= maxSigFigs
}

// roundPrice rounds a price up or down to the nearest value Hyperliquid will accept for this market.
func roundPrice(px *big.Rat, a asset, up bool) *big.Rat {
	decimals := priceDecimals(a)
	for d := decimals; d > 0; d-- {
		s := scaled(px, d)
		n, rem := new(big.Int).QuoRem(s.Num(), s.Denom(), new(big.Int))
		if up && rem.Sign() != 0 {
			n.Add(n, big.NewInt(1))
		}
		candidate := new(big.Rat).SetFrac(n, pow10(d))
		if validPrice(candidate, a) {
			return candidate
		}
	}
	n, rem := new(big.Int).QuoRem(px.Num(), px.Denom(), new(big.Int))
	if up && rem.Sign() != 0 {
		n.Add(n, big.NewInt(1))
	}
	return new(big.Rat).SetInt(n)
}

// slippagePrice moves a reference price by the allowed slippage against the trader and rounds it to a valid price.
func slippagePrice(ref *big.Rat, isBuy bool, slippage *big.Rat, a asset) *big.Rat {
	factor := new(big.Rat).SetInt64(1)
	if isBuy {
		factor.Add(factor, slippage)
	} else {
		factor.Sub(factor, slippage)
	}
	return roundPrice(new(big.Rat).Mul(ref, factor), a, !isBuy)
}

// priceToWire checks a price string is valid for this market and returns it as a number and as Hyperliquid's text form.
func priceToWire(s, field string, a asset) (*big.Rat, string, error) {
	px, err := parsePositive(s, field)
	if err != nil {
		return nil, "", err
	}
	if !validPrice(px, a) {
		return nil, "", fmt.Errorf("%w: %s must have at most %d significant figures and %d decimals", venue.ErrInvalidOrder, field, maxSigFigs, priceDecimals(a))
	}
	return px, ratString(px), nil
}

// sizeToWire checks an order size is positive and in the market's size steps, and returns it as text.
func sizeToWire(s string, a asset) (string, error) {
	sz, err := parsePositive(s, "size")
	if err != nil {
		return "", err
	}
	if !hasDecimals(sz, a.SzDecimals) {
		return "", fmt.Errorf("%w: size must be a multiple of 1e-%d", venue.ErrInvalidOrder, a.SzDecimals)
	}
	return ratString(sz), nil
}

// toCloid turns our order ID into the 16-byte hex ID Hyperliquid uses, hashing it if it is not already that shape.
func toCloid(clientID string) string {
	if clientID == "" {
		return ""
	}
	raw := strings.ToLower(strings.TrimPrefix(strings.ReplaceAll(clientID, "-", ""), "0x"))
	if b, err := hex.DecodeString(raw); err == nil && len(b) == 16 {
		return "0x" + raw
	}
	return "0x" + hex.EncodeToString(crypto.Keccak256([]byte(clientID))[:16])
}

// formatFloat writes a float as a plain decimal string with no extra digits.
func formatFloat(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}
