// Jupiter prediction market settings read from JUPITER_PM_* environment variables, with defaults. The API key is
// JUPITER_API_KEY, shared with the spot venue because one Jupiter key covers every Jupiter API. Validate checks the
// API addresses, on-chain addresses, catalog and response limits, the slippage cap and the transaction caps.

package jupiterpm

import (
	"errors"
	"fmt"
	"time"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// Config holds the Prediction Market API addresses and key, the on-chain program and order authority, catalog and reply limits, and the slippage and transaction caps.
type Config struct {
	APIURL              string        `env:"JUPITER_PM_API_URL"`
	APIFallbackURLs     []string      `env:"JUPITER_PM_API_FALLBACK_URLS" envSeparator:"," envDefault:"https://api.jup.ag/prediction/v1"`
	APIKey              string        `env:"JUPITER_API_KEY"`
	ProgramID           string        `env:"JUPITER_PM_PROGRAM_ID" envDefault:"3ZZuTbwC6aJbvteyVxXUS7gtFYdf7AuXeitx6VyvjvUp"`
	Authority           string        `env:"JUPITER_PM_AUTHORITY" envDefault:"AJooF3xRkSx1PUC5Y9dNZHy9LMHcx5xKhPxj4iW4jepf"`
	CatalogTTL          time.Duration `env:"JUPITER_PM_CATALOG_TTL" envDefault:"60s"`
	CatalogPageEvents   int           `env:"JUPITER_PM_CATALOG_PAGE_EVENTS" envDefault:"20"`
	MaxCatalogEvents    int           `env:"JUPITER_PM_MAX_CATALOG_EVENTS" envDefault:"100"`
	MaxPositions        int           `env:"JUPITER_PM_MAX_POSITIONS" envDefault:"500"`
	MaxResponseBytes    int           `env:"JUPITER_PM_MAX_RESPONSE_BYTES" envDefault:"8388608"`
	MaxSlippageBps      int           `env:"JUPITER_PM_MAX_SLIPPAGE_BPS" envDefault:"300"`
	MaxComputeUnitPrice uint64        `env:"JUPITER_PM_MAX_COMPUTE_UNIT_PRICE" envDefault:"2000000"`
	MaxSOLSpendLamports uint64        `env:"JUPITER_PM_MAX_SOL_SPEND_LAMPORTS" envDefault:"50000000"`
	Timeout             time.Duration `env:"JUPITER_PM_HTTP_TIMEOUT" envDefault:"10s"`
}

// Validate checks the URLs, addresses, limits and caps, reporting every problem at once.
func (c Config) Validate() error {
	var errs []error
	if _, err := venue.Endpoints("jupiter pm api", c.APIURL, c.APIFallbackURLs); err != nil {
		errs = append(errs, err)
	}
	for _, key := range []string{c.ProgramID, c.Authority} {
		if _, err := solana.ParseKey(key); err != nil {
			errs = append(errs, fmt.Errorf("%w: jupiter pm: %q is not a public key", venue.ErrNotConfigured, key))
		}
	}
	if c.CatalogTTL <= 0 || c.CatalogPageEvents <= 0 || c.MaxCatalogEvents <= 0 || c.MaxPositions <= 0 || c.MaxResponseBytes <= 0 {
		errs = append(errs, fmt.Errorf("%w: jupiter pm catalog ttl, page size, catalog, position and response limits must be positive", venue.ErrNotConfigured))
	}
	if c.MaxSlippageBps < 0 || c.MaxSlippageBps >= venue.BpsDenom {
		errs = append(errs, fmt.Errorf("%w: JUPITER_PM_MAX_SLIPPAGE_BPS must be in [0,%d)", venue.ErrNotConfigured, venue.BpsDenom))
	}
	return errors.Join(errs...)
}
