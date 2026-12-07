// Second price sources, independent of Jupiter, that a quote is also checked against: Hyperliquid's mid price for a
// crypto token Hyperliquid lists, and the indicative share price xStocks publishes at
// /public/assets/{symbol}/price-data for a stock. A token with no second source is only logged; a source that should
// answer but fails refuses the quote.

package jupiter

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"

	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// hyperliquidMarket is the Hyperliquid market that prices a catalog token and how many tokens one unit of it is.
type hyperliquidMarket struct {
	symbol string
	per    int64
}

// hyperliquidMarkets names the Hyperliquid market of each catalog token whose market is not named like the token.
var hyperliquidMarkets = map[string]hyperliquidMarket{
	"cbBTC": {symbol: "BTC", per: 1},
	"BONK":  {symbol: "kBONK", per: 1000},
}

// xstocksPrice is the xStocks API's price reply; quote is null when no price is published.
type xstocksPrice struct {
	Quote venue.Num `json:"quote"`
}

// referencePrice returns a second USD price per share for t and the name of its source, or nil when t has none.
func (c *Client) referencePrice(ctx context.Context, t Token) (*big.Rat, string, error) {
	var (
		px     *big.Rat
		source string
		err    error
	)
	switch t.Kind {
	case KindCrypto:
		source = "hyperliquid"
		px, err = c.hyperliquidPrice(ctx, t)
	case KindStock:
		source = "xstocks"
		px, err = c.xstocksPrice(ctx, t)
	}
	if errors.Is(err, venue.ErrNotFound) || (err == nil && px == nil) {
		c.log.Warn("no second price source for jupiter quote, checked against jupiter's price only", zap.String("symbol", t.Symbol), zap.String("source", source))
		return nil, "", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("jupiter: %s price for %s: %w", source, t.Symbol, err)
	}
	return px, source, nil
}

// hyperliquidPrice returns Hyperliquid's mid price per token of t.
func (c *Client) hyperliquidPrice(ctx context.Context, t Token) (*big.Rat, error) {
	m, ok := hyperliquidMarkets[t.Symbol]
	if !ok {
		m = hyperliquidMarket{symbol: t.Symbol, per: 1}
	}
	px, err := c.mids.Mid(ctx, m.symbol)
	if err != nil {
		return nil, err
	}
	return new(big.Rat).Quo(px, big.NewRat(m.per, 1)), nil
}

// xstocksPrice returns the indicative share price xStocks publishes for t, or nil when it publishes none.
func (c *Client) xstocksPrice(ctx context.Context, t Token) (*big.Rat, error) {
	var out xstocksPrice
	path := "/public/assets/" + url.PathEscape(t.Symbol) + "/price-data"
	if err := c.callAt(ctx, c.xstocks, http.MethodGet, path, nil, nil, &out); err != nil {
		return nil, err
	}
	px, ok := new(big.Rat).SetString(string(out.Quote))
	if !ok || px.Sign() <= 0 {
		return nil, nil
	}
	return px, nil
}
