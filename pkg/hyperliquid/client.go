// Package hyperliquid is the routing service's Hyperliquid client. It reads markets, prices, candles, books and accounts
// from the info API and places, changes and cancels orders through the exchange API; every action is packed with msgpack
// and signed by the wallet service with the customer's own wallet, so this package holds no keys.
package hyperliquid

import (
	"math/big"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sync/singleflight"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/signer"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// Client talks to Hyperliquid for prices, accounts and orders, and caches the list of tradable markets.
type Client struct {
	cfg         Config
	base        string
	mainnet     bool
	http        *http.Client
	signer      signer.Hyperliquid
	log         *zap.Logger
	maxSlippage *big.Rat

	mu         sync.RWMutex
	universe   *universe
	universeAt time.Time
	snap       *snapshot
	snapAt     time.Time
	snaps      singleflight.Group
	lastNonce  atomic.Int64
}

// New builds a Hyperliquid client from settings, picking the network and preparing the HTTP connection; s signs
// customers' trading actions, normally through the wallet service.
func New(cfg Config, h venue.HTTP, s signer.Hyperliquid, log *zap.Logger) (*Client, error) {
	mainnet, err := cfg.Mainnet()
	if err != nil {
		return nil, err
	}
	base, httpClient, err := h.Client("hyperliquid api", cfg.APIURL, cfg.APIFallbackURLs)
	if err != nil {
		return nil, err
	}
	maxSlippage, ok := new(big.Rat).SetString(strconv.FormatFloat(cfg.MaxSlippage, 'f', -1, 64))
	if !ok {
		maxSlippage = new(big.Rat)
	}
	return &Client{
		cfg:         cfg,
		base:        base,
		mainnet:     mainnet,
		http:        httpClient,
		signer:      s,
		log:         log.With(zap.String("venue", string(venue.Hyperliquid))),
		maxSlippage: maxSlippage,
	}, nil
}

// Name returns the Hyperliquid venue name.
func (c *Client) Name() venue.Name { return venue.Hyperliquid }

// This line makes the build fail if Client stops meeting the shared venue client contract.
var _ venue.Client = (*Client)(nil)
