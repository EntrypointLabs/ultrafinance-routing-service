// Shared pieces of the market listing: the four market statuses every venue maps its own words onto, and helpers
// that turn a venue's volume, liquidity and open interest figures into dollar amounts, leaving them null when the
// venue gives nothing usable rather than reporting a misleading zero.

package venue

import (
	"math/big"
	"strings"
	"time"
)

// These are the market statuses every venue's listing uses: open for trading, open only to shrink positions, shut, or settled with a final outcome.
const (
	MarketActive     = "active"
	MarketReduceOnly = "reduce_only"
	MarketClosed     = "closed"
	MarketResolved   = "resolved"
)

// usdDecimals is how many decimal places listing dollar amounts keep.
const usdDecimals = 2

// Metric returns a non-negative number from a venue as plain decimal text, or nil when it is missing or not a number.
func Metric(s string) *string {
	r, ok := new(big.Rat).SetString(strings.TrimSpace(s))
	if !ok || r.Sign() < 0 {
		return nil
	}
	out := TrimDecimal(r.FloatString(8))
	return &out
}

// USD returns a non-negative dollar amount rounded to cents, or nil when it is missing or not a number.
func USD(s string) *string {
	r, ok := new(big.Rat).SetString(strings.TrimSpace(s))
	if !ok || r.Sign() < 0 {
		return nil
	}
	out := TrimDecimal(r.FloatString(usdDecimals))
	return &out
}

// USDProduct returns a times b as a dollar amount, such as open interest in coins times the coin price, or nil when either is missing.
func USDProduct(a, b string) *string {
	x, ok1 := new(big.Rat).SetString(strings.TrimSpace(a))
	y, ok2 := new(big.Rat).SetString(strings.TrimSpace(b))
	if !ok1 || !ok2 {
		return nil
	}
	return USD(x.Mul(x, y).RatString())
}

// USDSum returns a plus b as a dollar amount, such as buy plus sell volume, or nil when either is missing.
func USDSum(a, b string) *string {
	sum := AddDecimal(strings.TrimSpace(a), strings.TrimSpace(b))
	if sum == "" {
		return nil
	}
	return USD(sum)
}

// ParseListedAt reads a listing time given as RFC 3339 text, or returns nil when it is missing or unreadable.
func ParseListedAt(s string) *time.Time {
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(s))
	if err != nil || t.IsZero() {
		return nil
	}
	t = t.UTC()
	return &t
}
