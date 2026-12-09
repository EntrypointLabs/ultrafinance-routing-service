// Package phoenix is the client for the Phoenix perpetuals exchange on Solana. It reads markets, leverage tiers and
// accounts from Phoenix's API, keeping the market list for PHOENIX_CATALOG_TTL and market stats and order books for
// PHOENIX_READ_TTL so polling stays under Phoenix's rate limit, and checks every instruction Phoenix builds against the request before the Solana client
// signs and sends it; slippage, compute unit price, SOL spend and leverage are capped by its settings.
package phoenix

import (
	"context"
	"net/http"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// instructionSender is anything that can sign and send a list of Solana instructions for a wallet, alone or through a co-signing relay.
type instructionSender interface {
	SendInstructions(ctx context.Context, feePayer string, ixs []solana.Instruction, policy solana.Policy) (string, error)
	SendInstructionsVia(ctx context.Context, feePayer string, ixs []solana.Instruction, policy solana.Policy, relay solana.Relay) (string, error)
}

// Client talks to the Phoenix perpetuals exchange: it reads market and account data and places orders.
type Client struct {
	cfg  Config
	base string
	http *http.Client
	sol  instructionSender
	log  *zap.Logger

	arenaOnce sync.Once
	arenas    map[string]map[string]bool

	maxAge  time.Duration
	configs *venue.Cache[[]MarketConfig]
	stats   *venue.Cache[map[string]marketStats]
	books   sync.Map
}

// New builds a Phoenix client from its settings, the shared HTTP setup and an optional Solana client.
func New(cfg Config, h venue.HTTP, sol *solana.Client, log *zap.Logger) (*Client, error) {
	base, httpClient, err := h.Client("phoenix api", cfg.APIURL, cfg.APIFallbackURLs)
	if err != nil {
		return nil, err
	}
	c := &Client{cfg: cfg, base: base, http: httpClient, log: log.With(zap.String("venue", string(venue.Phoenix)))}
	c.maxAge = h.MaxPriceAge()
	c.configs = venue.NewCache(cfg.CatalogTTL, c.loadMarketConfigs, c.stale("market list"))
	c.stats = venue.NewCache(cfg.ReadTTL, c.loadMarketStats, c.stale("market stats"))
	if sol != nil {
		c.sol = sol
	}
	return c, nil
}

// stale returns the hook that logs a failed refresh of the named cached read while the last value is still served.
func (c *Client) stale(what string) func(error) {
	return func(err error) {
		c.log.Warn("phoenix refresh failed, serving stale", zap.String("read", what), zap.Error(err))
	}
}

// Name returns the venue name for Phoenix.
func (c *Client) Name() venue.Name { return venue.Phoenix }

// DefaultLeverage returns the leverage an order that names none is sent with, which is PHOENIX_MAX_LEVERAGE.
func (c *Client) DefaultLeverage() string { return c.cfg.MaxLeverage }

// This line makes the build fail if Client stops meeting the shared venue interface.
var _ venue.Client = (*Client)(nil)

// Capabilities reports what Phoenix supports: limit, market and stop orders, cancels, history and collateral moves, but no order modify.
func (c *Client) Capabilities() venue.Capabilities {
	return venue.Capabilities{
		OrderTypes:         []venue.OrderType{venue.LimitOrder, venue.MarketOrder, venue.StopOrder},
		TimeInForce:        []venue.TimeInForce{venue.GTC, venue.ALO},
		Leverage:           true,
		TakeProfitStopLoss: true,
		ReduceOnly:         true,
		CancelOrder:        true,
		CancelAll:          true,
		OpenOrders:         true,
		OrderHistory:       true,
		Fills:              true,
		Collateral:         true,
	}
}
