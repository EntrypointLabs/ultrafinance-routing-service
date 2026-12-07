package world

import (
	"context"
	"net/http"
	"time"

	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// solanaAPI is the part of the Solana client used to send transactions and read token balances.
type solanaAPI interface {
	SendSerialized(ctx context.Context, account string, unsignedTx []byte, policy solana.Policy) (string, error)
	TokenBalances(ctx context.Context, owner string, programID string) ([]solana.TokenBalance, error)
}

// accountReader reads the raw data and owner of a Solana account.
type accountReader interface {
	AccountData(ctx context.Context, address string) ([]byte, string, error)
}

// upstreamAPI holds the base URL and HTTP client for one World backend.
type upstreamAPI struct {
	base string
	http *http.Client
}

// Client talks to the World prediction market and the Solana network.
type Client struct {
	cfg      Config
	markets  upstreamAPI
	orders   upstreamAPI
	sol      solanaAPI
	accounts accountReader
	log      *zap.Logger
	cat      *venue.Cache[*catalog]
	maxAge   time.Duration
}

// New creates a World client with its market and order backends and an optional Solana client.
func New(cfg Config, h venue.HTTP, sol *solana.Client, log *zap.Logger) (*Client, error) {
	c := &Client{cfg: cfg, maxAge: h.MaxPriceAge(), log: log.With(zap.String("venue", string(venue.World)))}
	c.cat = venue.NewCache(cfg.CatalogTTL, c.loadCatalog, func(err error) {
		c.log.Warn("world catalog refresh failed, serving stale", zap.Error(err))
	})
	var err error
	if c.markets.base, c.markets.http, err = h.Client("world markets", cfg.MarketsURL, cfg.MarketsFallbackURLs); err != nil {
		return nil, err
	}
	if c.orders.base, c.orders.http, err = h.Client("world order", cfg.OrderURL, cfg.OrderFallbackURLs); err != nil {
		return nil, err
	}
	if sol != nil {
		c.sol = sol
		c.accounts = sol
	}
	return c, nil
}

// Name returns the venue name for World.
func (c *Client) Name() venue.Name { return venue.World }

// This line stops the build if Client no longer matches the venue client interface.
var _ venue.Client = (*Client)(nil)
