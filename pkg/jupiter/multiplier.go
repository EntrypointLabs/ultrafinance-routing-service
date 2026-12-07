// xStock multipliers. Stocks, and any other catalog token whose Token-2022 mint carries the Scaled UI Amount
// extension, show shares: raw units times a multiplier read from each mint over RPC, cached for
// JUPITER_MULTIPLIER_TTL and reread once a scheduled change takes effect or the catalog changes.
// Trades and quotes take the effective multiplier, are paused for JUPITER_MULTIPLIER_PAUSE around a change, and are
// refused when the chain cannot be read or disagrees with the Price API's scaledUiConfig. Unscaled tokens are always 1.

package jupiter

import (
	"context"
	"fmt"
	"math/big"
	"strconv"
	"sync"
	"time"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// multiplierTolerance is the largest relative gap allowed between the chain's multiplier and the Price API's.
var multiplierTolerance = big.NewRat(1, 1_000_000_000)

// unitMultiplier is the multiplier of every token that is not a stock; it is shared and never changed.
var unitMultiplier = big.NewRat(1, 1)

// msThreshold is the size above which a Price API effective time is taken as Unix milliseconds rather than seconds.
const msThreshold = 100_000_000_000

// scaledUI is the Price API's scaledUiConfig block, sent only for a token whose multiplier is not 1.
type scaledUI struct {
	USDPricePrescaled        venue.Num `json:"usdPricePrescaled"`
	Multiplier               venue.Num `json:"multiplier"`
	NewMultiplier            venue.Num `json:"newMultiplier"`
	NewMultiplierEffectiveAt venue.Num `json:"newMultiplierEffectiveAt"`
}

// multiplierCache holds every scaled mint's scaled UI amount setting as last read from chain, when it was read and the catalog it was read for.
type multiplierCache struct {
	mu      sync.Mutex
	fetched time.Time
	cat     *catalogState
	byMint  map[string]solana.ScaledUIAmount
}

// scaledUIAmounts returns every scaled mint's setting, rereading the chain when the copy is older than JUPITER_MULTIPLIER_TTL, the catalog has changed or a scheduled change has taken effect since it was read; a failed read is an error, never a stale copy.
func (c *Client) scaledUIAmounts(ctx context.Context) (map[string]solana.ScaledUIAmount, error) {
	if c.sol == nil {
		return nil, fmt.Errorf("jupiter: solana client: %w", venue.ErrNotConfigured)
	}
	m := &c.multipliers
	m.mu.Lock()
	defer m.mu.Unlock()
	now, cat := c.now(), c.cat.Load()
	if m.byMint != nil && m.cat == cat && now.Sub(m.fetched) < c.cfg.MultiplierTTL && !changedSince(m.byMint, m.fetched, now) {
		return m.byMint, nil
	}
	var mints []string
	for _, t := range cat.tokens {
		if t.scaled() {
			mints = append(mints, t.Mint)
		}
	}
	byMint, err := c.sol.ScaledUIAmounts(ctx, mints)
	if err != nil {
		m.byMint = nil
		return nil, fmt.Errorf("jupiter: read stock multipliers: %w: %w", venue.ErrUpstream, err)
	}
	m.byMint, m.fetched, m.cat = byMint, now, cat
	return byMint, nil
}

// changedSince reports whether any mint's scheduled multiplier change took effect after from and by now.
func changedSince(byMint map[string]solana.ScaledUIAmount, from, now time.Time) bool {
	for _, s := range byMint {
		at := time.Unix(s.NewMultiplierEffectiveTimestamp, 0)
		if at.After(from) && !at.After(now) {
			return true
		}
	}
	return false
}

// multiplier returns a token's effective multiplier now, with its chain setting: 1 for an unscaled token, and for a scaled one its newMultiplier once that has taken effect and its stored multiplier before; a scaled token with no readable setting is an error.
func (c *Client) multiplier(ctx context.Context, t Token) (*big.Rat, solana.ScaledUIAmount, error) {
	if !t.scaled() {
		return unitMultiplier, solana.ScaledUIAmount{}, nil
	}
	all, err := c.scaledUIAmounts(ctx)
	if err != nil {
		return nil, solana.ScaledUIAmount{}, err
	}
	s, ok := all[t.Mint]
	if !ok {
		return nil, s, fmt.Errorf("jupiter: %s has no scaled ui amount multiplier on chain: %w", t.Symbol, venue.ErrUpstream)
	}
	m, err := effectiveMultiplier(s.Multiplier, s.NewMultiplier, s.NewMultiplierEffectiveTimestamp, c.now())
	if err != nil {
		return nil, s, fmt.Errorf("jupiter: %s chain multiplier: %w", t.Symbol, err)
	}
	return m, s, nil
}

// effectiveMultiplier picks newMultiplier once its effective Unix second has come and multiplier before, refusing
// either value when it is not a positive number.
func effectiveMultiplier(multiplier, newMultiplier string, effectiveAt int64, now time.Time) (*big.Rat, error) {
	stored, err := positiveRat(multiplier)
	if err != nil {
		return nil, err
	}
	next, err := positiveRat(newMultiplier)
	if err != nil {
		return nil, err
	}
	if now.Unix() >= effectiveAt {
		return next, nil
	}
	return stored, nil
}

// positiveRat reads a multiplier, refusing anything that is not a positive number.
func positiveRat(s string) (*big.Rat, error) {
	r, ok := new(big.Rat).SetString(s)
	if !ok || r.Sign() <= 0 {
		return nil, fmt.Errorf("multiplier %q is not a positive number: %w", s, venue.ErrUpstream)
	}
	return r, nil
}

// tradeMultiplier returns the multiplier a trade or quote in t uses, refusing a stock inside the pause window around a
// scheduled change or when the Price API's scaledUiConfig disagrees with the chain.
func (c *Client) tradeMultiplier(ctx context.Context, t Token) (*big.Rat, error) {
	m, s, err := c.multiplier(ctx, t)
	if err != nil || !t.scaled() {
		return m, err
	}
	at, now := time.Unix(s.NewMultiplierEffectiveTimestamp, 0).UTC(), c.now()
	pause := c.cfg.MultiplierPause
	if !now.Before(at.Add(-pause)) && !now.After(at.Add(pause)) {
		return nil, fmt.Errorf("jupiter: %s multiplier changes at %s, trading is paused from %s to %s: %w",
			t.Symbol, at.Format(time.RFC3339), at.Add(-pause).Format(time.RFC3339), at.Add(pause).Format(time.RFC3339), venue.ErrRejected)
	}
	prices, err := c.prices.Get(ctx)
	if err != nil {
		return nil, fmt.Errorf("jupiter: no cached price for %s: %w", t.Symbol, err)
	}
	if api := prices[t.Mint].ScaledUI; api != nil {
		if err := checkAgainstAPI(m, s, *api, now); err != nil {
			return nil, fmt.Errorf("jupiter: %s: %w", t.Symbol, err)
		}
	}
	return m, nil
}

// checkAgainstAPI refuses a chain multiplier whose effective value, next value or effective time differs from the
// Price API's scaledUiConfig, allowing a relative gap of 1e-9 in the values.
func checkAgainstAPI(chain *big.Rat, s solana.ScaledUIAmount, api scaledUI, now time.Time) error {
	at, err := apiEffectiveAt(string(api.NewMultiplierEffectiveAt))
	if err != nil {
		return err
	}
	if at != s.NewMultiplierEffectiveTimestamp {
		return fmt.Errorf("price api multiplier change time %d differs from the chain's %d: %w", at, s.NewMultiplierEffectiveTimestamp, venue.ErrUpstream)
	}
	apiM, err := effectiveMultiplier(string(api.Multiplier), string(api.NewMultiplier), at, now)
	if err != nil {
		return fmt.Errorf("price api %w", err)
	}
	apiNext, _ := positiveRat(string(api.NewMultiplier))
	chainNext, err := positiveRat(s.NewMultiplier)
	if err != nil {
		return err
	}
	if !near(apiM, chain) || !near(apiNext, chainNext) {
		return fmt.Errorf("price api multiplier %s differs from the chain's %s: %w", apiM.FloatString(9), chain.FloatString(9), venue.ErrUpstream)
	}
	return nil
}

// apiEffectiveAt reads the Price API's newMultiplierEffectiveAt as Unix seconds, accepting Unix seconds, Unix
// milliseconds or an RFC 3339 time; empty means no change is scheduled.
func apiEffectiveAt(v string) (int64, error) {
	if v == "" {
		return 0, nil
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t.Unix(), nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("price api multiplier change time %q is not a time: %w", v, venue.ErrUpstream)
	}
	if n > msThreshold {
		n /= 1000
	}
	return n, nil
}

// near reports whether a and b differ by at most multiplierTolerance relative to b.
func near(a, b *big.Rat) bool {
	gap := new(big.Rat).Abs(new(big.Rat).Sub(a, b))
	return gap.Cmp(new(big.Rat).Mul(new(big.Rat).Abs(b), multiplierTolerance)) <= 0
}

// sharesToRaw turns a size in shares into raw units: shares in base units divided by the multiplier, rounded down,
// refusing a size that rounds to nothing.
func sharesToRaw(size string, decimals int, m *big.Rat) (string, error) {
	ui, err := venue.ToUnits(size, decimals)
	if err != nil {
		return "", err
	}
	r, _ := new(big.Rat).SetString(ui)
	r.Quo(r, m)
	raw := new(big.Int).Quo(r.Num(), r.Denom())
	if raw.Sign() <= 0 {
		return "", fmt.Errorf("size %q is less than one raw unit: %w", size, venue.ErrInvalidOrder)
	}
	return raw.String(), nil
}

// rawToShares turns raw units into what users see: raw times the multiplier, cut to whole base units as Token-2022
// does, over the token's decimals.
func rawToShares(raw string, decimals int, m *big.Rat) string {
	r, ok := new(big.Rat).SetString(raw)
	if !ok {
		return ""
	}
	r.Mul(r, m)
	return venue.FromUnits(new(big.Int).Quo(r.Num(), r.Denom()).String(), decimals)
}
