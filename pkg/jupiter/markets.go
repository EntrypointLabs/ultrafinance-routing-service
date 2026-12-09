// Spot markets: every catalog token paired with USDC, named like NVDAx/USDC, with details from the catalog and
// tickers from Jupiter's Price API, fetched in batches for every token asked about so far and cached.
// Jupiter has no order book or trade history, so those calls are unsupported.

package jupiter

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// The quote asset of every market and the number of decimals USDC has.
const (
	quoteSymbol  = "USDC"
	usdcDecimals = 6
)

// price is one token's entry in the Price API reply: the USD price of one whole token as users see it, a share for a
// stock, and the stock's scaledUiConfig when its multiplier is not 1.
type price struct {
	USDPrice venue.Num `json:"usdPrice"`
	ScaledUI *scaledUI `json:"scaledUiConfig"`
}

// symbolOf returns the market symbol for a token, such as NVDAx/USDC.
func symbolOf(t Token) string { return t.Symbol + "/" + quoteSymbol }

// priceBook caches Price API prices for the mints that have been asked about. Asking about a new mint starts a new cache covering it, so its first price is fetched before any caller reads it; that first load asks only for the new mints and reuses prices loaded within the last ttl, so a burst of new symbols does not refetch every known price. Prices are then refreshed in the background like any other venue cache.
type priceBook struct {
	ttl     time.Duration
	fetch   func(ctx context.Context, mints []string) (map[string]price, error)
	onStale func(error)
	mu      sync.Mutex
	wanted  map[string]bool
	last    map[string]price
	lastAt  time.Time
	cur     atomic.Pointer[venue.Cache[map[string]price]]
}

// newPriceBook creates a price book that fetches with fetch, keeps prices for ttl and reports failed refreshes to onStale.
func newPriceBook(ttl time.Duration, fetch func(ctx context.Context, mints []string) (map[string]price, error), onStale func(error)) *priceBook {
	p := &priceBook{ttl: ttl, fetch: fetch, onStale: onStale, wanted: map[string]bool{}}
	p.cur.Store(venue.NewCache(ttl, func(context.Context) (map[string]price, error) { return map[string]price{}, nil }, onStale))
	return p
}

// Get returns the cached prices of every mint asked about so far.
func (p *priceBook) Get(ctx context.Context) (map[string]price, error) {
	return p.cur.Load().Get(ctx)
}

// GetFresh returns the cached prices like Get, refusing prices loaded more than maxAge ago.
func (p *priceBook) GetFresh(ctx context.Context, maxAge time.Duration) (map[string]price, error) {
	return p.cur.Load().GetFresh(ctx, maxAge)
}

// want adds mints to the price book, starting a new cache that covers them when any is new.
func (p *priceBook) want(mints ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	added := false
	for _, m := range mints {
		if !p.wanted[m] {
			p.wanted[m], added = true, true
		}
	}
	if !added {
		return
	}
	list := slices.Sorted(maps.Keys(p.wanted))
	var first atomic.Bool
	first.Store(true)
	p.cur.Store(venue.NewCache(p.ttl, func(ctx context.Context) (map[string]price, error) { return p.load(ctx, list, first.Swap(false)) }, p.onStale))
}

// load fetches prices for list; a cache's first load asks only for mints without a price loaded within the last ttl and reuses the rest.
func (p *priceBook) load(ctx context.Context, list []string, first bool) (map[string]price, error) {
	p.mu.Lock()
	known, knownAt := p.last, p.lastAt
	p.mu.Unlock()
	reuse := first && known != nil && time.Since(knownAt) < p.ttl
	ask := list
	if reuse {
		ask = slices.DeleteFunc(slices.Clone(list), func(m string) bool { _, ok := known[m]; return ok })
	}
	got, err := p.fetch(ctx, ask)
	if err != nil {
		return nil, err
	}
	if reuse {
		got = maps.Clone(got)
		for m, pr := range known {
			if _, ok := got[m]; !ok {
				got[m] = pr
			}
		}
	}
	p.mu.Lock()
	if !reuse {
		p.lastAt = time.Now()
	}
	p.last = got
	p.mu.Unlock()
	return got, nil
}

// listed finds the catalog token for a market symbol, for reading market data.
func (c *Client) listed(symbol string) (*catalogState, Token, error) {
	cat := c.cat.Load()
	t, ok := cat.bySymbol[symbol]
	if !ok {
		return cat, Token{}, fmt.Errorf("jupiter: market %q must be <token>/%s from the catalog: %w", symbol, quoteSymbol, venue.ErrNotFound)
	}
	c.prices.want(t.Mint)
	return cat, t, nil
}

// token finds the catalog token for a market symbol to quote or trade, failing closed for a token outside the static fallback once the live catalog is older than JUPITER_CATALOG_MAX_AGE.
func (c *Client) token(symbol string) (Token, error) {
	cat, t, err := c.listed(symbol)
	if err != nil {
		return Token{}, err
	}
	if !c.tradable(cat, t) {
		return Token{}, fmt.Errorf("jupiter: token catalog is older than %s, %s cannot be traded until it refreshes: %w", c.cfg.CatalogMaxAge, symbol, venue.ErrUpstream)
	}
	return t, nil
}

// fetchPrices asks the Price API for the given mints' USD prices, at most priceBatchSize mints per request.
func (c *Client) fetchPrices(ctx context.Context, mints []string) (map[string]price, error) {
	out := make(map[string]price, len(mints))
	for batch := range slices.Chunk(mints, priceBatchSize) {
		var page map[string]price
		if err := c.call(ctx, http.MethodGet, "/price/v3", url.Values{"ids": {strings.Join(batch, ",")}}, nil, &page); err != nil {
			return nil, err
		}
		for _, m := range batch {
			if p, ok := page[m]; ok {
				out[m] = p
			}
		}
	}
	return out, nil
}

// toMarket turns a catalog token into the shared market format with its 24h volume, liquidity and listing time; a scaled token's sizes are shares and its multiplier, the shares per raw token, is shown when it could be read. A token that may not be traded from a stale catalog shows as closed.
func (c *Client) toMarket(ctx context.Context, cat *catalogState, t Token) venue.Market {
	st := cat.stats[t.Mint]
	m := venue.Market{
		Venue:        venue.Jupiter,
		Symbol:       symbolOf(t),
		Base:         t.Symbol,
		Quote:        quoteSymbol,
		Kind:         venue.Spot,
		LotSize:      venue.FromUnits("1", t.Decimals),
		Status:       venue.MarketActive,
		Title:        t.Name,
		Volume24hUSD: st.volume24h,
		LiquidityUSD: st.liquidity,
		ListedAt:     st.listedAt,
		Extra: map[string]string{
			"mint":        t.Mint,
			"quoteMint":   USDCMint,
			"decimals":    strconv.Itoa(t.Decimals),
			"assetKind":   t.Kind,
			"units":       "raw",
			"venueStatus": "active",
		},
	}
	if st.halted {
		m.Extra["tradingHalted"] = "true"
	}
	if !c.tradable(cat, t) {
		m.Status, m.Extra["venueStatus"] = venue.MarketClosed, "catalogStale"
	}
	if !t.scaled() {
		return m
	}
	m.Extra["units"] = "shares"
	mult, _, err := c.multiplier(ctx, t)
	if err != nil {
		c.log.Warn("jupiter stock multiplier unavailable", zap.String("symbol", t.Symbol), zap.Error(err))
		return m
	}
	m.Extra["multiplier"] = venue.TrimDecimal(mult.FloatString(18))
	return m
}

// Markets returns a USDC spot market for every catalog token, refusing with ErrMarketDataUnavailable until the live catalog has loaded once, so the static fallback is never listed as the whole venue.
func (c *Client) Markets(ctx context.Context) ([]venue.Market, error) {
	cat := c.cat.Load()
	if c.cfg.live() && cat.fetched.IsZero() {
		return nil, fmt.Errorf("jupiter: live token catalog has not loaded yet: %w", venue.ErrMarketDataUnavailable)
	}
	out := make([]venue.Market, 0, len(cat.tokens))
	for _, t := range cat.tokens {
		out = append(out, c.toMarket(ctx, cat, t))
	}
	return out, nil
}

// Market returns one spot market by its symbol.
func (c *Client) Market(ctx context.Context, symbol string) (venue.Market, error) {
	cat, t, err := c.listed(symbol)
	if err != nil {
		return venue.Market{}, err
	}
	return c.toMarket(ctx, cat, t), nil
}

// Ticker returns the token's latest USD price from the cached Price API reply, per share for a stock.
func (c *Client) Ticker(ctx context.Context, symbol string) (venue.Ticker, error) {
	_, t, err := c.listed(symbol)
	if err != nil {
		return venue.Ticker{}, err
	}
	prices, err := c.prices.Get(ctx)
	if err != nil {
		return venue.Ticker{}, err
	}
	p, ok := prices[t.Mint]
	if !ok || p.USDPrice == "" {
		return venue.Ticker{}, fmt.Errorf("jupiter: no price for %s: %w", symbol, venue.ErrNotFound)
	}
	return venue.Ticker{Venue: venue.Jupiter, Symbol: symbol, Last: string(p.USDPrice), Mark: string(p.USDPrice), Time: time.Now().UTC()}, nil
}

// OrderBook is not supported because Jupiter routes swaps instead of keeping an order book.
func (c *Client) OrderBook(ctx context.Context, symbol string, depth int) (venue.OrderBook, error) {
	return venue.OrderBook{}, venue.ErrUnsupported
}

// Trades is not supported by Jupiter and always returns an unsupported error.
func (c *Client) Trades(ctx context.Context, symbol string, limit int) ([]venue.Trade, error) {
	return nil, venue.ErrUnsupported
}

// Candles is not supported by Jupiter and always returns an unsupported error.
func (c *Client) Candles(ctx context.Context, req venue.CandleRequest) ([]venue.Candle, error) {
	return nil, venue.ErrUnsupported
}
