// Package world is the client for the World prediction market on Solana. It reads markets from World's markets API,
// asks World's order API for each trade's transaction, has the user sign it and hands it to Lander, which adds World's
// co-signature and sends it; WORLD_API_KEY goes only to World's own hosts, never to the public markets proxy.
package world

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// solanaAPI is the part of the Solana client used to sign transactions for Lander to send and to read token balances.
type solanaAPI interface {
	SendSerializedVia(ctx context.Context, account string, unsignedTx []byte, policy solana.Policy, relay solana.Relay) (string, error)
	TokenBalances(ctx context.Context, owner string, programID string) ([]solana.TokenBalance, error)
}

// accountReader reads the raw data and owner of a Solana account.
type accountReader interface {
	AccountData(ctx context.Context, address string) ([]byte, string, error)
}

// upstreamAPI holds the base URL, HTTP client and the API key to send, if any, for one World backend.
type upstreamAPI struct {
	base string
	http *http.Client
	key  string
}

// Client talks to the World prediction market, its Lander transaction sender and the Solana network, and reads fills the platform booked.
type Client struct {
	venue.Recorded
	cfg      Config
	markets  upstreamAPI
	orders   upstreamAPI
	lander   upstreamAPI
	sol      solanaAPI
	accounts accountReader
	log      *zap.Logger
	cat      *venue.Cache[*catalog]
	maxAge   time.Duration
}

// New creates a World client with its market, order and Lander backends and an optional Solana client.
func New(cfg Config, h venue.HTTP, sol *solana.Client, log *zap.Logger) (*Client, error) {
	c := &Client{Recorded: venue.Recorded{Venue: venue.World}, cfg: cfg, maxAge: h.MaxPriceAge(), log: log.With(zap.String("venue", string(venue.World)))}
	c.cat = venue.NewCache(cfg.CatalogTTL, c.loadCatalog, func(err error) {
		c.log.Warn("world catalog refresh failed, serving stale", zap.Error(err))
	})
	var err error
	marketsURL, marketsFallbacks := cfg.MarketsURL, cfg.MarketsFallbackURLs
	if cfg.APIKey == "" && cfg.PublicMarketsURL != "" {
		marketsURL, marketsFallbacks = cfg.PublicMarketsURL, nil
	}
	if c.markets.base, c.markets.http, err = h.Client("world markets", marketsURL, marketsFallbacks); err != nil {
		return nil, err
	}
	if c.orders.base, c.orders.http, err = h.Client("world order", cfg.OrderURL, cfg.OrderFallbackURLs); err != nil {
		return nil, err
	}
	if c.lander.base, c.lander.http, err = h.Client("world lander", cfg.LanderURL, nil); err != nil {
		return nil, err
	}
	c.markets.key, c.orders.key, c.lander.key = cfg.APIKey, cfg.APIKey, cfg.APIKey
	if sol != nil {
		c.sol = sol
		c.accounts = sol
	}
	return c, nil
}

// requireOrderConfig refuses a quote or order while WORLD_API_KEY or WORLD_LANDER_SIGNERS is unset.
func (c *Client) requireOrderConfig() error {
	if c.cfg.APIKey == "" {
		return fmt.Errorf("world: WORLD_API_KEY: %w", venue.ErrNotConfigured)
	}
	if len(c.cfg.LanderSigners) == 0 {
		return fmt.Errorf("world: WORLD_LANDER_SIGNERS must list the Lander co-signer keys before orders are accepted: %w", venue.ErrNotConfigured)
	}
	return nil
}

// Name returns the venue name for World.
func (c *Client) Name() venue.Name { return venue.World }

// This line stops the build if Client no longer matches the venue client interface.
var _ venue.Client = (*Client)(nil)

// Capabilities says World takes market orders only and serves the fills the platform booked.
func (c *Client) Capabilities() venue.Capabilities { return venue.SwapCapabilities() }
