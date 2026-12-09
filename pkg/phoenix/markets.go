package phoenix

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// candleIntervals are the candle intervals Phoenix offers.
var candleIntervals = []string{"1m", "5m", "15m", "30m", "1h", "4h", "1d"}

// MarketConfigs returns the full settings of every Phoenix market, read at most once per PHOENIX_CATALOG_TTL; callers must not change the list.
func (c *Client) MarketConfigs(ctx context.Context) ([]MarketConfig, error) {
	return c.configs.Get(ctx)
}

// loadMarketConfigs fetches the full settings of every Phoenix market.
func (c *Client) loadMarketConfigs(ctx context.Context) ([]MarketConfig, error) {
	var out []MarketConfig
	if err := c.get(ctx, "/v1/view/exchange/markets", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// listed returns the cached settings of one market, or a not found error when Phoenix does not list it.
func (c *Client) listed(ctx context.Context, symbol string) (MarketConfig, error) {
	cfgs, err := c.MarketConfigs(ctx)
	if err != nil {
		return MarketConfig{}, err
	}
	for _, m := range cfgs {
		if baseSymbol(m.Symbol) == baseSymbol(symbol) {
			return m, nil
		}
	}
	return MarketConfig{}, fmt.Errorf("%w: phoenix lists no market %s", venue.ErrNotFound, baseSymbol(symbol))
}

// MarketConfig fetches the full settings of one Phoenix market.
func (c *Client) MarketConfig(ctx context.Context, symbol string) (MarketConfig, error) {
	var out MarketConfig
	err := c.get(ctx, "/v1/view/exchange/market/"+url.PathEscape(baseSymbol(symbol)), nil, &out)
	return out, err
}

// Markets returns every Phoenix market in the shared market format with its latest 24h volume and open interest; when the stats call fails the markets are still listed, with null figures.
func (c *Client) Markets(ctx context.Context) ([]venue.Market, error) {
	cfgs, err := c.MarketConfigs(ctx)
	if err != nil {
		return nil, err
	}
	stats, err := c.stats.GetFresh(ctx, c.maxAge)
	if err != nil {
		c.log.Warn("phoenix market stats unavailable, listing without figures", zap.Error(err))
	}
	out := make([]venue.Market, 0, len(cfgs))
	for _, m := range cfgs {
		s, ok := stats[baseSymbol(m.Symbol)]
		out = append(out, toMarket(m, s, ok))
	}
	return out, nil
}

// Market returns one Phoenix market in the shared market format, with null figures when its stats cannot be read.
func (c *Client) Market(ctx context.Context, symbol string) (venue.Market, error) {
	m, err := c.listed(ctx, symbol)
	if err != nil {
		return venue.Market{}, err
	}
	s, err := c.marketStats(ctx, symbol)
	return toMarket(m, s, err == nil), nil
}

// loadMarketStats fetches the latest stats of every market that has them, keyed by base symbol.
func (c *Client) loadMarketStats(ctx context.Context) (map[string]marketStats, error) {
	var res struct {
		Markets []marketStats `json:"markets"`
	}
	if err := c.get(ctx, "/v1/markets/stats/latest", nil, &res); err != nil {
		return nil, err
	}
	out := make(map[string]marketStats, len(res.Markets))
	for _, s := range res.Markets {
		out[baseSymbol(s.Symbol)] = s
	}
	return out, nil
}

// marketStatus maps Phoenix's market status onto the shared ones: active and post-only markets take orders, and uninitialized, paused, closed, tombstoned or unknown markets are closed.
func marketStatus(s string) string {
	switch s {
	case "active", "postOnly":
		return venue.MarketActive
	default:
		return venue.MarketClosed
	}
}

// toMarket turns Phoenix market settings into the shared market format, including the highest leverage, and, when hasStats is set, the 24h dollar volume and open interest in dollars at the mark price.
func toMarket(m MarketConfig, s marketStats, hasStats bool) venue.Market {
	out := venue.Market{
		Venue:   venue.Phoenix,
		Symbol:  m.Symbol,
		Base:    m.Symbol,
		Quote:   "USDC",
		Kind:    venue.Perp,
		LotSize: lotSize(m.BaseLotsDecimals),
		Status:  marketStatus(m.MarketStatus),
		Extra: map[string]string{
			"perpSymbol":        m.Symbol + "-PERP",
			"marketPubkey":      m.MarketPubkey,
			"tickSizeQuoteLots": m.TickSize.String(),
			"takerFee":          m.TakerFee.String(),
			"makerFee":          m.MakerFee.String(),
			"isolatedOnly":      strconv.FormatBool(m.IsolatedOnly),
			"venueStatus":       m.MarketStatus,
		},
	}
	if hasStats {
		out.Volume24hUSD = venue.USD(num(s.DayVolumeUSD))
		out.OpenInterestUSD = venue.USDProduct(num(s.OpenInterest), num(s.MarkPrice))
	}
	var maxLev *big.Rat
	for _, t := range m.LeverageTiers {
		r, ok := new(big.Rat).SetString(t.MaxLeverage.String())
		if ok && (maxLev == nil || r.Cmp(maxLev) > 0) {
			maxLev = r
		}
	}
	if maxLev != nil {
		out.MaxLeverage = ratString(maxLev)
	}
	if m.DisplayName != nil {
		out.Title = *m.DisplayName
	} else if m.Metadata != nil && m.Metadata.Name != nil {
		out.Title = *m.Metadata.Name
	}
	if m.Metadata != nil && m.Metadata.AssetClass != nil {
		out.Extra[venue.ExtraAssetClass] = *m.Metadata.AssetClass
	}
	return out
}

// lotSize returns the smallest tradable size for a market with the given decimals.
func lotSize(decimals int) string {
	return ratString(pow10(-decimals))
}

// lotDecimals returns how many decimals each market uses for its lot size, keyed by market name.
func (c *Client) lotDecimals(ctx context.Context) (map[string]int, error) {
	cfgs, err := c.MarketConfigs(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]int, len(cfgs))
	for _, m := range cfgs {
		out[baseSymbol(m.Symbol)] = m.BaseLotsDecimals
	}
	return out, nil
}

// symbolLotsToUnits turns a lot quantity into normal units for the named market.
func symbolLotsToUnits(decimals map[string]int, symbol, lots string) (string, error) {
	d, ok := decimals[baseSymbol(symbol)]
	if !ok {
		return "", fmt.Errorf("%w: phoenix market %s missing from exchange config", venue.ErrUpstream, symbol)
	}
	return lotsToUnits(lots, d)
}

// ratString writes a number as plain decimal text without trailing zeros.
func ratString(r *big.Rat) string {
	s := r.FloatString(12)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	return s
}

// orderbook fetches the raw order book for a market from Phoenix, fresh every time, for pricing an order.
func (c *Client) orderbook(ctx context.Context, symbol string) (orderbookView, error) {
	var ob orderbookView
	err := c.get(ctx, "/v1/view/orderbook/"+url.PathEscape(baseSymbol(symbol)), nil, &ob)
	return ob, err
}

// book returns a listed market's raw order book for display, read from Phoenix at most once per PHOENIX_READ_TTL and never older than the price max age.
func (c *Client) book(ctx context.Context, symbol string) (orderbookView, error) {
	if _, err := c.listed(ctx, symbol); err != nil {
		return orderbookView{}, err
	}
	fresh := venue.NewCache(c.cfg.ReadTTL, func(ctx context.Context) (orderbookView, error) {
		return c.orderbook(ctx, symbol)
	}, c.stale("order book"))
	cached, _ := c.books.LoadOrStore(baseSymbol(symbol), fresh)
	return cached.(*venue.Cache[orderbookView]).GetFresh(ctx, c.maxAge)
}

// OrderBook returns a market's bids and asks, cut to the requested depth.
func (c *Client) OrderBook(ctx context.Context, symbol string, depth int) (venue.OrderBook, error) {
	ob, err := c.book(ctx, symbol)
	if err != nil {
		return venue.OrderBook{}, err
	}
	return venue.OrderBook{
		Venue:    venue.Phoenix,
		Symbol:   ob.Symbol,
		Bids:     toLevels(ob.Bids, depth),
		Asks:     toLevels(ob.Asks, depth),
		Sequence: ob.Slot,
		Time:     time.Now().UTC(),
	}, nil
}

// num returns a number Phoenix sent as text without its floating point noise.
func num(n json.Number) string {
	return venue.CleanFloat(n.String())
}

// toLevels turns raw price and size pairs into book levels, keeping at most depth of them.
func toLevels(in [][]json.Number, depth int) []venue.Level {
	if depth > 0 && len(in) > depth {
		in = in[:depth]
	}
	out := make([]venue.Level, 0, len(in))
	for _, l := range in {
		if len(l) < 2 {
			continue
		}
		out = append(out, venue.Level{Price: num(l[0]), Size: num(l[1])})
	}
	return out
}

// Trades returns the latest public trades on a market.
func (c *Client) Trades(ctx context.Context, symbol string, limit int) ([]venue.Trade, error) {
	var res page[fillRecord]
	if err := c.get(ctx, "/v1/trades/"+url.PathEscape(baseSymbol(symbol))+"/fills", limitQuery(nil, limit), &res); err != nil {
		return nil, err
	}
	out := make([]venue.Trade, 0, len(res.Data))
	for _, f := range res.Data {
		side, size := venue.Buy, f.BaseQty
		if strings.HasPrefix(size, "-") {
			side, size = venue.Sell, strings.TrimPrefix(size, "-")
		}
		out = append(out, venue.Trade{
			Venue:  venue.Phoenix,
			Symbol: f.MarketSymbol,
			ID:     f.TransactionSignature,
			Side:   side,
			Price:  venue.CleanFloat(f.Price),
			Size:   size,
			Time:   parseTime(string(f.Timestamp)),
		})
	}
	return out, nil
}

// Candles returns price candles for a market over the requested time range.
func (c *Client) Candles(ctx context.Context, req venue.CandleRequest) ([]venue.Candle, error) {
	q := url.Values{}
	if req.Interval != "" {
		if err := venue.CheckInterval(req.Interval, candleIntervals); err != nil {
			return nil, err
		}
		q.Set("timeframe", req.Interval)
	}
	if !req.From.IsZero() {
		q.Set("startTime", strconv.FormatInt(req.From.UnixMilli(), 10))
	}
	if !req.To.IsZero() {
		q.Set("endTime", strconv.FormatInt(req.To.UnixMilli(), 10))
	}
	var res []apiCandle
	sym := baseSymbol(req.Symbol)
	if err := c.get(ctx, "/v1/candles/"+url.PathEscape(sym), q, &res); err != nil {
		return nil, err
	}
	out := make([]venue.Candle, 0, len(res))
	for _, k := range res {
		vol := "0"
		if k.Volume != nil {
			vol = num(*k.Volume)
		}
		out = append(out, venue.Candle{
			Venue:    venue.Phoenix,
			Symbol:   sym,
			Interval: req.Interval,
			Open:     num(k.Open),
			High:     num(k.High),
			Low:      num(k.Low),
			Close:    num(k.Close),
			Volume:   vol,
			Start:    time.UnixMilli(k.Time).UTC(),
		})
	}
	return out, nil
}

// marketStats returns the latest price and volume numbers for a market from the cached stats of every market, asking Phoenix for the one market only when that list leaves it out.
func (c *Client) marketStats(ctx context.Context, symbol string) (marketStats, error) {
	all, err := c.stats.GetFresh(ctx, c.maxAge)
	if s, ok := all[baseSymbol(symbol)]; err == nil && ok {
		return s, nil
	}
	var s marketStats
	err = c.get(ctx, "/v1/market/"+url.PathEscape(baseSymbol(symbol))+"/stats/latest", nil, &s)
	return s, err
}

// Ticker returns a market's current prices, volume and funding, plus the best bid and ask when available.
func (c *Client) Ticker(ctx context.Context, symbol string) (venue.Ticker, error) {
	s, err := c.marketStats(ctx, symbol)
	if err != nil {
		return venue.Ticker{}, err
	}
	t := venue.Ticker{
		Venue:        venue.Phoenix,
		Symbol:       s.Symbol,
		Mark:         num(s.MarkPrice),
		Last:         num(s.MarkPrice),
		Index:        num(s.OraclePrice),
		Volume24h:    num(s.DayVolumeUSD),
		OpenInterest: num(s.OpenInterest),
		FundingRate:  num(s.CurrentFundingRate),
		Time:         time.Now().UTC(),
	}
	if ms, err := s.TimestampMs.Int64(); err == nil {
		t.Time = time.UnixMilli(ms).UTC()
	}
	if ob, err := c.book(ctx, symbol); err == nil {
		if len(ob.Bids) > 0 && len(ob.Bids[0]) > 0 {
			t.BestBid = num(ob.Bids[0][0])
		}
		if len(ob.Asks) > 0 && len(ob.Asks[0]) > 0 {
			t.BestAsk = num(ob.Asks[0][0])
		}
	}
	return t, nil
}

// Fees returns the market's taker fee from the cached catalog; Phoenix orders carry no app fee, so that is zero.
func (c *Client) Fees(ctx context.Context, _, symbol string) (venue.FeeRates, error) {
	m, err := c.listed(ctx, symbol)
	if err != nil {
		return venue.FeeRates{}, err
	}
	taker, ok := new(big.Rat).SetString(m.TakerFee.String())
	if !ok || taker.Sign() < 0 {
		return venue.FeeRates{}, fmt.Errorf("%w: phoenix %s has no taker fee", venue.ErrUpstream, m.Symbol)
	}
	return venue.FeeRates{Venue: ratString(taker), App: "0"}, nil
}
