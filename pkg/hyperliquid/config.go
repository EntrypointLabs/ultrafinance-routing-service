package hyperliquid

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// Config holds the Hyperliquid addresses, network host lists, price slippage cap, cache times and chart defaults.
type Config struct {
	APIURL           string        `env:"HYPERLIQUID_API_URL"`
	APIFallbackURLs  []string      `env:"HYPERLIQUID_API_FALLBACK_URLS" envSeparator:"," envDefault:"https://api.hyperliquid.xyz"`
	MainnetHosts     []string      `env:"HYPERLIQUID_MAINNET_HOSTS" envSeparator:"," envDefault:"api.hyperliquid.xyz"`
	TestnetHosts     []string      `env:"HYPERLIQUID_TESTNET_HOSTS" envSeparator:"," envDefault:"api.hyperliquid-testnet.xyz"`
	MaxSlippage      float64       `env:"HYPERLIQUID_MAX_SLIPPAGE" envDefault:"0.03"`
	UniverseTTL      time.Duration `env:"HYPERLIQUID_UNIVERSE_TTL" envDefault:"60s"`
	BuilderDexTTL    time.Duration `env:"HYPERLIQUID_BUILDER_DEX_TTL" envDefault:"5s"`
	MaxResponseBytes int           `env:"HYPERLIQUID_MAX_RESPONSE_BYTES" envDefault:"33554432"`
	CandleInterval   string        `env:"HYPERLIQUID_DEFAULT_CANDLE_INTERVAL" envDefault:"1m"`
	CandleLookback   time.Duration `env:"HYPERLIQUID_CANDLE_LOOKBACK" envDefault:"24h"`
}

// Validate checks that the Hyperliquid settings are filled in and within allowed ranges.
func (c Config) Validate() error {
	var errs []error
	if _, err := c.Mainnet(); err != nil {
		errs = append(errs, err)
	}
	if c.MaxSlippage <= 0 || c.MaxSlippage >= 1 {
		errs = append(errs, fmt.Errorf("%w: hyperliquid max slippage must be in (0,1)", venue.ErrNotConfigured))
	}
	if c.UniverseTTL < 0 || c.BuilderDexTTL < 0 {
		errs = append(errs, fmt.Errorf("%w: hyperliquid universe and builder dex ttls must not be negative", venue.ErrNotConfigured))
	}
	if c.MaxResponseBytes <= 0 || c.CandleLookback <= 0 || c.CandleInterval == "" {
		errs = append(errs, fmt.Errorf("%w: hyperliquid response limit, candle lookback and candle interval must be set", venue.ErrNotConfigured))
	}
	return errors.Join(errs...)
}

// Mainnet checks every Hyperliquid address is https on a host listed in exactly one of HYPERLIQUID_MAINNET_HOSTS or HYPERLIQUID_TESTNET_HOSTS, all on one network, and reports whether that network is mainnet.
func (c Config) Mainnet() (bool, error) {
	eps, err := venue.Endpoints("hyperliquid api", c.APIURL, c.APIFallbackURLs)
	if err != nil {
		return false, err
	}
	var networks []bool
	for _, raw := range append([]string{eps.Primary}, eps.Fallbacks...) {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" {
			return false, fmt.Errorf("%w: hyperliquid api url must be https", venue.ErrNotConfigured)
		}
		host := u.Hostname()
		isMainnet := slices.ContainsFunc(c.MainnetHosts, func(h string) bool { return strings.EqualFold(strings.TrimSpace(h), host) })
		isTestnet := slices.ContainsFunc(c.TestnetHosts, func(h string) bool { return strings.EqualFold(strings.TrimSpace(h), host) })
		if isMainnet == isTestnet {
			return false, fmt.Errorf("%w: hyperliquid api host %s must be listed in exactly one of HYPERLIQUID_MAINNET_HOSTS or HYPERLIQUID_TESTNET_HOSTS", venue.ErrNotConfigured, host)
		}
		networks = append(networks, isMainnet)
	}
	if slices.Contains(networks, !networks[0]) {
		return false, fmt.Errorf("%w: hyperliquid api url and fallbacks must all be on the same network", venue.ErrNotConfigured)
	}
	return networks[0], nil
}
