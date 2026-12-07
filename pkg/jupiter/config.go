// Jupiter settings read from JUPITER_* environment variables, with defaults.
// Validate checks the API addresses, which swap API version is used, program ID, slippage, limits, the price
// impact and price deviation caps, the multiplier cache and pause, the fee wallet and fee cap, the live catalog's
// refresh interval, maximum age and xStocks address, and the static token catalog, which JUPITER_TOKENS may replace
// with a JSON list of tokens that also turns the live catalog off.

package jupiter

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// The two kinds of catalog token, the most decimals a token may have and the most mints per price request.
const (
	KindCrypto     = "crypto"
	KindStock      = "stock"
	maxDecimals    = 18
	priceBatchSize = 50
)

// The swap API versions JUPITER_SWAP_API may name: Swap V2's /build, the default, and the deprecated Swap V1 kept only as a short-lived fallback.
const (
	SwapAPIV2 = "v2"
	SwapAPIV1 = "v1"
)

// Config holds the Jupiter API addresses, key, swap API version, program ID, catalog, limits, slippage, price checks, platform fee settings, how long stock multipliers are cached and trading paused around a multiplier change, and how the live catalog is refreshed and how old it may get.
type Config struct {
	APIURL               string        `env:"JUPITER_API_URL"`
	APIFallbackURLs      []string      `env:"JUPITER_API_FALLBACK_URLS" envSeparator:"," envDefault:"https://api.jup.ag"`
	APIKey               string        `env:"JUPITER_API_KEY"`
	SwapAPI              string        `env:"JUPITER_SWAP_API" envDefault:"v2"`
	ProgramID            string        `env:"JUPITER_PROGRAM_ID" envDefault:"JUP6LkbZbjS1jKKwapdHNy74zcZ3tLUZoi5QNyVTaV4"`
	Tokens               TokenList     `env:"JUPITER_TOKENS"`
	PriceTTL             time.Duration `env:"JUPITER_PRICE_TTL" envDefault:"5s"`
	MaxResponseBytes     int           `env:"JUPITER_MAX_RESPONSE_BYTES" envDefault:"2097152"`
	SlippageBps          int           `env:"JUPITER_SLIPPAGE_BPS" envDefault:"50"`
	MaxSlippageBps       int           `env:"JUPITER_MAX_SLIPPAGE_BPS" envDefault:"300"`
	MaxPriorityFee       uint64        `env:"JUPITER_MAX_PRIORITY_FEE_LAMPORTS" envDefault:"200000"`
	MaxComputeUnitPrice  uint64        `env:"JUPITER_MAX_COMPUTE_UNIT_PRICE" envDefault:"5000000"`
	MaxSOLSpendLamports  uint64        `env:"JUPITER_MAX_SOL_SPEND_LAMPORTS" envDefault:"50000000"`
	Timeout              time.Duration `env:"JUPITER_HTTP_TIMEOUT" envDefault:"10s"`
	FeeOwner             string        `env:"JUPITER_FEE_OWNER"`
	MaxFeeBps            int           `env:"JUPITER_MAX_FEE_BPS" envDefault:"100"`
	MaxPriceImpactPct    float64       `env:"JUPITER_MAX_PRICE_IMPACT_PCT" envDefault:"1"`
	MaxPriceDeviationBps int           `env:"JUPITER_MAX_PRICE_DEVIATION_BPS" envDefault:"200"`
	MultiplierTTL        time.Duration `env:"JUPITER_MULTIPLIER_TTL" envDefault:"30s"`
	MultiplierPause      time.Duration `env:"JUPITER_MULTIPLIER_PAUSE" envDefault:"15m"`
	CatalogRefresh       time.Duration `env:"JUPITER_CATALOG_REFRESH" envDefault:"10m"`
	CatalogMaxAge        time.Duration `env:"JUPITER_CATALOG_MAX_AGE" envDefault:"6h"`
	CatalogMaxBytes      int           `env:"JUPITER_CATALOG_MAX_BYTES" envDefault:"33554432"`
	XStocksURL           string        `env:"JUPITER_XSTOCKS_URL" envDefault:"https://api.xstocks.fi/api/v2"`
}

// TokenList is a token catalog given in the environment as a JSON list.
type TokenList []Token

// UnmarshalText reads a JSON list of tokens such as [{"symbol":"NVDAx","mint":"...","decimals":8,"kind":"stock"}].
func (l *TokenList) UnmarshalText(b []byte) error {
	var tokens []Token
	if err := json.Unmarshal(b, &tokens); err != nil {
		return fmt.Errorf("JUPITER_TOKENS must be a JSON list of tokens: %w", err)
	}
	*l = tokens
	return nil
}

// live reports whether the catalog is fetched from Jupiter and xStocks, which it is unless JUPITER_TOKENS is set.
func (c Config) live() bool { return len(c.Tokens) == 0 }

// catalog returns the configured tokens, or the static fallback list when none are configured.
func (c Config) catalog() []Token {
	if len(c.Tokens) > 0 {
		return c.Tokens
	}
	return defaultCatalog
}

// feeAccount returns the fee wallet's USDC token account that collects the platform fee, or "" when no fee wallet is set.
func (c Config) feeAccount() (string, error) {
	if c.FeeOwner == "" {
		return "", nil
	}
	return solana.FindATA(c.FeeOwner, USDCMint, solana.TokenProgram)
}

// Validate checks the URLs, swap API version, program ID, limits, slippage, price checks, multiplier settings, fee settings, live catalog settings and token catalog, reporting every problem at once.
func (c Config) Validate() error {
	var errs []error
	if _, err := venue.Endpoints("jupiter api", c.APIURL, c.APIFallbackURLs); err != nil {
		errs = append(errs, err)
	}
	if c.SwapAPI != SwapAPIV2 && c.SwapAPI != SwapAPIV1 {
		errs = append(errs, fmt.Errorf("%w: JUPITER_SWAP_API must be %s or %s", venue.ErrNotConfigured, SwapAPIV2, SwapAPIV1))
	}
	if _, err := solana.ParseKey(c.ProgramID); err != nil {
		errs = append(errs, fmt.Errorf("%w: jupiter program id %q is not a public key", venue.ErrNotConfigured, c.ProgramID))
	}
	if c.PriceTTL <= 0 || c.MaxResponseBytes <= 0 || c.MultiplierTTL <= 0 {
		errs = append(errs, fmt.Errorf("%w: jupiter price ttl, multiplier ttl and response limit must be positive", venue.ErrNotConfigured))
	}
	if c.MultiplierPause < 0 {
		errs = append(errs, fmt.Errorf("%w: JUPITER_MULTIPLIER_PAUSE must not be negative", venue.ErrNotConfigured))
	}
	if c.SlippageBps < 0 || c.SlippageBps > c.MaxSlippageBps || c.MaxSlippageBps >= venue.BpsDenom {
		errs = append(errs, fmt.Errorf("%w: jupiter slippage must satisfy 0 <= JUPITER_SLIPPAGE_BPS <= JUPITER_MAX_SLIPPAGE_BPS < %d", venue.ErrNotConfigured, venue.BpsDenom))
	}
	if _, err := c.feeAccount(); err != nil {
		errs = append(errs, fmt.Errorf("%w: JUPITER_FEE_OWNER %q is not a public key", venue.ErrNotConfigured, c.FeeOwner))
	}
	if !(c.MaxPriceImpactPct > 0 && c.MaxPriceImpactPct <= 100) {
		errs = append(errs, fmt.Errorf("%w: JUPITER_MAX_PRICE_IMPACT_PCT must be in (0,100]", venue.ErrNotConfigured))
	}
	if c.MaxPriceDeviationBps < 0 || c.MaxPriceDeviationBps >= venue.BpsDenom {
		errs = append(errs, fmt.Errorf("%w: JUPITER_MAX_PRICE_DEVIATION_BPS must be in [0,%d)", venue.ErrNotConfigured, venue.BpsDenom))
	}
	if c.MaxFeeBps < 0 || c.MaxFeeBps >= venue.BpsDenom {
		errs = append(errs, fmt.Errorf("%w: JUPITER_MAX_FEE_BPS must be in [0,%d)", venue.ErrNotConfigured, venue.BpsDenom))
	}
	if _, err := venue.Endpoints("xstocks api", c.XStocksURL, nil); err != nil {
		errs = append(errs, err)
	}
	if c.live() {
		if c.CatalogRefresh <= 0 || c.CatalogMaxAge <= c.CatalogRefresh || c.CatalogMaxBytes <= 0 {
			errs = append(errs, fmt.Errorf("%w: JUPITER_CATALOG_REFRESH and JUPITER_CATALOG_MAX_BYTES must be positive and JUPITER_CATALOG_MAX_AGE longer than the refresh", venue.ErrNotConfigured))
		}
	}
	if err := validateCatalog(c.catalog()); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// validateCatalog checks that every token has a unique symbol and mint, a valid mint, sane decimals and a known kind.
func validateCatalog(tokens []Token) error {
	if len(tokens) == 0 {
		return fmt.Errorf("%w: jupiter token catalog is empty", venue.ErrNotConfigured)
	}
	var errs []error
	symbols, mints := map[string]bool{}, map[string]bool{USDCMint: true}
	for _, t := range tokens {
		if _, err := solana.ParseKey(t.Mint); err != nil {
			errs = append(errs, fmt.Errorf("%w: jupiter token %q mint %q is not a public key", venue.ErrNotConfigured, t.Symbol, t.Mint))
		}
		if t.Symbol == "" || symbols[t.Symbol] || mints[t.Mint] {
			errs = append(errs, fmt.Errorf("%w: jupiter token %q is unnamed, repeated or USDC", venue.ErrNotConfigured, t.Symbol))
		}
		if t.Decimals < 0 || t.Decimals > maxDecimals {
			errs = append(errs, fmt.Errorf("%w: jupiter token %q decimals must be in [0,%d]", venue.ErrNotConfigured, t.Symbol, maxDecimals))
		}
		if t.Kind != KindCrypto && t.Kind != KindStock {
			errs = append(errs, fmt.Errorf("%w: jupiter token %q kind must be %s or %s", venue.ErrNotConfigured, t.Symbol, KindCrypto, KindStock))
		}
		symbols[t.Symbol], mints[t.Mint] = true, true
	}
	return errors.Join(errs...)
}
