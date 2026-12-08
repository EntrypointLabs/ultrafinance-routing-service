package world

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// Config holds World's URLs, the keyless-only public markets proxy, the API key, the pinned Lander co-signers, on-chain addresses, limits and price checks, read from the environment.
type Config struct {
	MarketsURL           string        `env:"WORLD_MARKETS_URL" envDefault:"https://api.world.xyz"`
	MarketsFallbackURLs  []string      `env:"WORLD_MARKETS_FALLBACK_URLS" envSeparator:","`
	PublicMarketsURL     string        `env:"WORLD_PUBLIC_MARKETS_URL" envDefault:"https://markets-api-proxy.world-xyz.workers.dev"`
	OrderURL             string        `env:"WORLD_ORDER_URL"`
	OrderFallbackURLs    []string      `env:"WORLD_ORDER_FALLBACK_URLS" envSeparator:"," envDefault:"https://quote-api.world.xyz"`
	LanderURL            string        `env:"WORLD_LANDER_URL" envDefault:"https://lander.world.xyz"`
	LanderSigners        []string      `env:"WORLD_LANDER_SIGNERS" envSeparator:","`
	Origin               string        `env:"WORLD_ORIGIN" envDefault:"https://world.xyz"`
	APIKey               string        `env:"WORLD_API_KEY"`
	CashMint             string        `env:"WORLD_CASH_MINT" envDefault:"CASHx9KJUStyftLFWGvEVf59SGeG9sh5FfcnZMVPCASH"`
	PredictProgramID     string        `env:"WORLD_PREDICT_PROGRAM_ID" envDefault:"prediCtPZCttYMvm2W3PtxmMxLmT1dtN7riU6Cxh6tM"`
	DFlowProgramID       string        `env:"WORLD_DFLOW_PROGRAM_ID" envDefault:"DF1ow4tspfHX9JwWJsAb9epbkA8hmpSEAtxXy1V27QBH"`
	CatalogTTL           time.Duration `env:"WORLD_CATALOG_TTL" envDefault:"5s"`
	MaxCatalogPages      int           `env:"WORLD_MAX_CATALOG_PAGES" envDefault:"50"`
	MaxCatalogMarkets    int           `env:"WORLD_MAX_CATALOG_MARKETS" envDefault:"20000"`
	MaxResponseBytes     int           `env:"WORLD_MAX_RESPONSE_BYTES" envDefault:"2097152"`
	SlippageBps          int           `env:"WORLD_SLIPPAGE_BPS" envDefault:"200"`
	MaxSlippageBps       int           `env:"WORLD_MAX_SLIPPAGE_BPS" envDefault:"300"`
	MaxPriceDeviationBps int           `env:"WORLD_MAX_PRICE_DEVIATION_BPS" envDefault:"200"`
	MaxComputeUnitPrice  uint64        `env:"WORLD_MAX_COMPUTE_UNIT_PRICE" envDefault:"2000000"`
	MaxSOLSpendLamports  uint64        `env:"WORLD_MAX_SOL_SPEND_LAMPORTS" envDefault:"50000000"`
	Timeout              time.Duration `env:"WORLD_HTTP_TIMEOUT" envDefault:"10s"`
}

// Validate checks the URLs, addresses, co-signers, limits and slippage, and that with a key every keyed URL is on world.xyz.
func (c Config) Validate() error {
	var errs []error
	if _, err := venue.Endpoints("world markets", c.MarketsURL, c.MarketsFallbackURLs); err != nil {
		errs = append(errs, err)
	}
	if c.PublicMarketsURL != "" {
		if _, err := venue.Endpoints("world public markets", c.PublicMarketsURL, nil); err != nil {
			errs = append(errs, err)
		}
	}
	if c.APIKey != "" {
		for _, u := range slices.Concat([]string{c.MarketsURL, c.OrderURL, c.LanderURL}, c.MarketsFallbackURLs, c.OrderFallbackURLs) {
			if !officialHost(u) {
				errs = append(errs, fmt.Errorf("%w: world: with WORLD_API_KEY set, every markets, order and Lander URL must be on %s", venue.ErrNotConfigured, officialDomain))
				break
			}
		}
	}
	if _, err := venue.Endpoints("world order", c.OrderURL, c.OrderFallbackURLs); err != nil {
		errs = append(errs, err)
	}
	if _, err := venue.Endpoints("world lander", c.LanderURL, nil); err != nil {
		errs = append(errs, err)
	}
	for _, key := range append([]string{c.CashMint, c.PredictProgramID, c.DFlowProgramID}, c.LanderSigners...) {
		if _, err := solana.ParseKey(key); err != nil {
			errs = append(errs, fmt.Errorf("%w: world: %q is not a public key", venue.ErrNotConfigured, key))
		}
	}
	if c.MaxCatalogPages <= 0 || c.MaxCatalogMarkets <= 0 || c.MaxResponseBytes <= 0 {
		errs = append(errs, fmt.Errorf("%w: world catalog and response limits must be positive", venue.ErrNotConfigured))
	}
	if c.SlippageBps < 0 || c.SlippageBps > c.MaxSlippageBps || c.MaxSlippageBps >= venue.BpsDenom {
		errs = append(errs, fmt.Errorf("%w: world slippage must satisfy 0 <= WORLD_SLIPPAGE_BPS <= WORLD_MAX_SLIPPAGE_BPS < %d", venue.ErrNotConfigured, venue.BpsDenom))
	}
	if c.MaxPriceDeviationBps < 0 || c.MaxPriceDeviationBps >= venue.BpsDenom {
		errs = append(errs, fmt.Errorf("%w: WORLD_MAX_PRICE_DEVIATION_BPS must be in [0,%d)", venue.ErrNotConfigured, venue.BpsDenom))
	}
	return errors.Join(errs...)
}

// officialDomain is World's own domain; only its hosts may receive WORLD_API_KEY.
const officialDomain = "world.xyz"

// officialHost reports whether a URL is empty or an https URL on world.xyz or one of its subdomains.
func officialHost(raw string) bool {
	if raw == "" {
		return true
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" {
		return false
	}
	h := u.Hostname()
	return h == officialDomain || strings.HasSuffix(h, "."+officialDomain)
}
