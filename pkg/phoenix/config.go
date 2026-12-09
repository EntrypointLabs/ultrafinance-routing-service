package phoenix

import (
	"errors"
	"fmt"
	"math/big"
	"time"

	sol "github.com/gagliardetto/solana-go"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// Config holds the Phoenix settings read from environment variables.
type Config struct {
	APIURL              string        `env:"PHOENIX_API_URL"`
	APIFallbackURLs     []string      `env:"PHOENIX_API_FALLBACK_URLS" envSeparator:"," envDefault:"https://perp-api.phoenix.trade"`
	ProgramID           string        `env:"PHOENIX_PROGRAM_ID" envDefault:"EtrnLzgbS7nMMy5fbD42kXiUzGg8XQzJ972Xtk1cjWih"`
	TraderPDAIndex      int           `env:"PHOENIX_TRADER_PDA_INDEX" envDefault:"0"`
	DefaultSlippage     string        `env:"PHOENIX_DEFAULT_SLIPPAGE" envDefault:"0.01"`
	MaxSlippage         string        `env:"PHOENIX_MAX_SLIPPAGE" envDefault:"0.03"`
	MaxComputeUnitPrice uint64        `env:"PHOENIX_MAX_COMPUTE_UNIT_PRICE" envDefault:"2000000"`
	MaxSOLSpendLamports uint64        `env:"PHOENIX_MAX_SOL_SPEND_LAMPORTS" envDefault:"50000000"`
	MaxResponseBytes    int           `env:"PHOENIX_MAX_RESPONSE_BYTES" envDefault:"33554432"`
	MaxLeverage         string        `env:"PHOENIX_MAX_LEVERAGE" envDefault:"20"`
	USDCMint            string        `env:"PHOENIX_USDC_MINT" envDefault:"EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"`
	Onboarder           string        `env:"PHOENIX_ONBOARDER"`
	CatalogTTL          time.Duration `env:"PHOENIX_CATALOG_TTL" envDefault:"60s"`
	ReadTTL             time.Duration `env:"PHOENIX_READ_TTL" envDefault:"2s"`
}

// Validate checks the Phoenix settings and returns every problem it finds at once.
func (c Config) Validate() error {
	var errs []error
	if _, err := venue.Endpoints("phoenix api", c.APIURL, c.APIFallbackURLs); err != nil {
		errs = append(errs, err)
	}
	if _, err := sol.PublicKeyFromBase58(c.ProgramID); err != nil {
		errs = append(errs, fmt.Errorf("%w: phoenix program id %q", venue.ErrNotConfigured, c.ProgramID))
	}
	if c.TraderPDAIndex < 0 || c.TraderPDAIndex > 255 {
		errs = append(errs, fmt.Errorf("%w: phoenix trader pda index must be in [0,255]", venue.ErrNotConfigured))
	}
	maxSlip, okMax := parseDecimal(c.MaxSlippage)
	def, okDef := parseDecimal(c.DefaultSlippage)
	switch {
	case !okMax || maxSlip.Sign() <= 0 || maxSlip.Cmp(big.NewRat(1, 1)) >= 0:
		errs = append(errs, fmt.Errorf("%w: phoenix max slippage must be in (0,1)", venue.ErrNotConfigured))
	case !okDef || def.Sign() < 0 || def.Cmp(maxSlip) > 0:
		errs = append(errs, fmt.Errorf("%w: phoenix default slippage must be in [0, max slippage]", venue.ErrNotConfigured))
	}
	if lev, ok := parseDecimal(c.MaxLeverage); !ok || lev.Cmp(minTargetLeverage) < 0 {
		errs = append(errs, fmt.Errorf("%w: phoenix max leverage must be at least 0.0001", venue.ErrNotConfigured))
	}
	if _, err := sol.PublicKeyFromBase58(c.USDCMint); err != nil {
		errs = append(errs, fmt.Errorf("%w: phoenix usdc mint %q", venue.ErrNotConfigured, c.USDCMint))
	}
	if _, err := sol.PublicKeyFromBase58(c.Onboarder); c.Onboarder != "" && err != nil {
		errs = append(errs, fmt.Errorf("%w: phoenix onboarder %q", venue.ErrNotConfigured, c.Onboarder))
	}
	if c.CatalogTTL <= 0 || c.ReadTTL <= 0 {
		errs = append(errs, fmt.Errorf("%w: phoenix catalog and read ttl must be positive", venue.ErrNotConfigured))
	}
	if c.MaxResponseBytes <= 0 {
		errs = append(errs, fmt.Errorf("%w: phoenix max response bytes must be positive", venue.ErrNotConfigured))
	}
	return errors.Join(errs...)
}
