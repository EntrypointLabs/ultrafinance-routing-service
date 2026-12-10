// Package jupiter is the Jupiter spot venue. Client wires the Jupiter API and its configured swap API version, the token
// catalog, the price and stock multiplier caches, the Solana client, the spot fee source and the second price sources;
// New indexes the catalog, derives the fee wallet's USDC account and builds failover HTTP clients for both APIs.
package jupiter

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/signer"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// solanaAPI is the part of the Solana client used to size and send swaps, read token balances and read stock multipliers.
type solanaAPI interface {
	SimulateUnits(ctx context.Context, unsignedTx []byte) (uint64, error)
	SendSerialized(ctx context.Context, account string, unsignedTx []byte, policy solana.Policy) (string, error)
	TokenBalances(ctx context.Context, owner string, programID string) ([]solana.TokenBalance, error)
	ScaledUIAmounts(ctx context.Context, mints []string) (map[string]solana.ScaledUIAmount, error)
}

// swapAPI is one version of Jupiter's swap API: it quotes a planned swap into the plan, says whether its quote echoes the platform fee, and turns the quoted swap into an unsigned transaction for the user with its last valid block height.
type swapAPI interface {
	// quote fetches the quote for the planned swap and keeps it in the plan.
	quote(ctx context.Context, p *swapPlan) error
	// echoesFee reports whether the quote shows the platform fee it charges.
	echoesFee() bool
	// transaction returns the unsigned swap transaction for the quoted plan and its last valid block height.
	transaction(ctx context.Context, p swapPlan) ([]byte, uint64, error)
}

// newSwapAPI returns the swap API JUPITER_SWAP_API names: Swap V2 unless it is v1.
func newSwapAPI(c *Client, version string) swapAPI {
	if version == SwapAPIV1 {
		return swapV1{c: c}
	}
	return swapV2{c: c}
}

// MidSource gives an independent middle price in USD for a crypto market named by its Hyperliquid symbol, answering venue.ErrNotFound for a market it does not list; the Hyperliquid client is one.
type MidSource interface {
	Mid(ctx context.Context, symbol string) (*big.Rat, error)
}

// Client talks to the Jupiter API and the Solana network, charging each account's spot fee when it has one and reading fills the platform booked.
type Client struct {
	venue.Recorded
	cfg         Config
	jup         venue.Endpoint
	api         swapAPI
	jupCatalog  venue.Endpoint
	xstocks     venue.Endpoint
	sol         solanaAPI
	fees        signer.SpotFeeSource
	feeAccount  string
	log         *zap.Logger
	cat         atomic.Pointer[catalogState]
	prices      *priceBook
	priceMaxAge time.Duration
	mids        MidSource
	multipliers multiplierCache
	issues      issueLog
	firstRetry  time.Duration
	maxRetry    time.Duration
	now         func() time.Time
}

// New creates a Jupiter client for the configured catalog with an optional Solana client and spot fee source and a required source of independent crypto prices; without a fee source or JUPITER_FEE_OWNER, swaps carry no platform fee.
func New(cfg Config, h venue.HTTP, sol *solana.Client, fees signer.SpotFeeSource, mids MidSource, log *zap.Logger) (*Client, error) {
	if mids == nil {
		return nil, errors.New("jupiter: a mid price source is required to check quotes against a second price")
	}
	c := &Client{Recorded: venue.Recorded{Venue: venue.Jupiter}, cfg: cfg, fees: fees, mids: mids, log: log.With(zap.String("venue", string(venue.Jupiter))), firstRetry: firstLoadRetry, maxRetry: maxFirstLoadRetry, now: time.Now}
	c.api = newSwapAPI(c, cfg.SwapAPI)
	if cfg.SwapAPI == SwapAPIV1 {
		c.log.Warn("jupiter swap api v1 is deprecated and kept only as a fallback; set JUPITER_SWAP_API=v2")
	}
	base, hc, err := h.Client("jupiter api", cfg.APIURL, cfg.APIFallbackURLs)
	if err != nil {
		return nil, err
	}
	c.jup = venue.Endpoint{Base: base, HTTP: hc, Key: cfg.APIKey, MaxBytes: cfg.MaxResponseBytes}
	c.jupCatalog = c.jup
	c.jupCatalog.MaxBytes = cfg.CatalogMaxBytes
	xbase, xhc, err := h.Client("xstocks api", cfg.XStocksURL, nil)
	if err != nil {
		return nil, err
	}
	c.xstocks = venue.Endpoint{Base: xbase, HTTP: xhc, MaxBytes: cfg.CatalogMaxBytes}
	c.priceMaxAge = h.MaxPriceAge()
	if c.feeAccount, err = cfg.feeAccount(); err != nil {
		return nil, fmt.Errorf("jupiter: fee account: %w", err)
	}
	if sol != nil {
		c.sol = sol
	}
	tokens := cfg.catalog()
	c.cat.Store(newCatalogState(tokens, nil, time.Time{}))
	c.prices = newPriceBook(cfg.PriceTTL, c.fetchPrices, func(err error) {
		c.log.Warn("jupiter price refresh failed, serving stale", zap.Error(err))
	})
	mints := make([]string, len(tokens))
	for i, t := range tokens {
		mints[i] = t.Mint
	}
	c.prices.want(mints...)
	return c, nil
}

// Name returns the venue name for Jupiter.
func (c *Client) Name() venue.Name { return venue.Jupiter }

// This line stops the build if Client no longer matches the venue client interface.
var _ venue.Client = (*Client)(nil)

// Capabilities says Jupiter takes market swaps only and serves the fills the platform booked.
func (c *Client) Capabilities() venue.Capabilities { return venue.SwapCapabilities() }
