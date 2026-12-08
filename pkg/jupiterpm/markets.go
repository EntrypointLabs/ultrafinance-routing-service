// Market data for Jupiter prediction markets. The catalog is the busiest Polymarket events from GET /events with
// their markets, each split into a YES and a NO outcome; a market outside it is read with GET /markets/{marketId}.
// Ticker reads the market's fresh price, and the order book turns GET /orderbook/{marketId}, which lists the bids on
// both sides, into bids and asks for one outcome: an ask for YES at p is a bid for NO at 1 - p.

package jupiterpm

import (
	"context"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// Outcome names, the decimals of micro USD and micro contracts, and the only market provider listed.
const (
	OutcomeYes    = "YES"
	OutcomeNo     = "NO"
	microDecimals = 6
	provider      = "polymarket"
)

// marketPricing is a market's buy and sell price for each side in micro USD.
type marketPricing struct {
	BuyYes  venue.Num `json:"buyYesPriceUsd"`
	SellYes venue.Num `json:"sellYesPriceUsd"`
	BuyNo   venue.Num `json:"buyNoPriceUsd"`
	SellNo  venue.Num `json:"sellNoPriceUsd"`
}

// market is one binary market as the Prediction Market API lists it.
type market struct {
	MarketID  string        `json:"marketId"`
	EventID   string        `json:"eventId"`
	Provider  string        `json:"provider"`
	Title     string        `json:"title"`
	Status    string        `json:"status"`
	Result    string        `json:"result"`
	OpenTime  venue.Num     `json:"openTime"`
	CloseTime venue.Num     `json:"closeTime"`
	Pricing   marketPricing `json:"pricing"`
}

// event is one event with its title and markets.
type event struct {
	EventID  string `json:"eventId"`
	Category string `json:"category"`
	Metadata struct {
		Title string `json:"title"`
	} `json:"metadata"`
	Markets []market `json:"markets"`
}

// outcome is one side, YES or NO, of a market, with the title of its event.
type outcome struct {
	market     market
	eventTitle string
	side       string
}

// symbol returns the trading symbol for this outcome, such as POLY-123:YES.
func (o outcome) symbol() string { return o.market.MarketID + ":" + o.side }

// isYes reports whether this outcome is the YES side.
func (o outcome) isYes() bool { return o.side == OutcomeYes }

// bidAsk returns the price this outcome sells at and the price it buys at, empty when there is none.
func (o outcome) bidAsk() (string, string) {
	p := o.market.Pricing
	if o.isYes() {
		return price(p.SellYes), price(p.BuyYes)
	}
	return price(p.SellNo), price(p.BuyNo)
}

// catalog is a saved copy of the listed outcomes with a lookup by symbol.
type catalog struct {
	outcomes []outcome
	bySymbol map[string]outcome
}

// newCatalog builds a catalog with a YES and a NO outcome for every market, filling in the event id markets listed under an event leave out and keeping the first copy of a repeated market.
func newCatalog(events []event) *catalog {
	cat := &catalog{bySymbol: map[string]outcome{}}
	for _, e := range events {
		for _, m := range e.Markets {
			if m.MarketID == "" || strings.Contains(m.MarketID, ":") {
				continue
			}
			if m.EventID == "" {
				m.EventID = e.EventID
			}
			for _, side := range []string{OutcomeYes, OutcomeNo} {
				o := outcome{market: m, eventTitle: e.Metadata.Title, side: side}
				if _, seen := cat.bySymbol[o.symbol()]; seen {
					continue
				}
				cat.outcomes = append(cat.outcomes, o)
				cat.bySymbol[o.symbol()] = o
			}
		}
	}
	return cat
}

// loadCatalog downloads the busiest events, up to JUPITER_PM_MAX_CATALOG_EVENTS, and builds the catalog.
func (c *Client) loadCatalog(ctx context.Context) (*catalog, error) {
	q := url.Values{"provider": {provider}, "includeMarkets": {"true"}, "sortBy": {"volume"}, "sortDirection": {"desc"}}
	events, _, err := pages[event](ctx, c, "/events", q, c.cfg.CatalogPageEvents, c.cfg.MaxCatalogEvents)
	if err != nil {
		return nil, err
	}
	return newCatalog(events), nil
}

// parseSymbol splits a symbol such as POLY-123:YES into its market id and side.
func parseSymbol(symbol string) (string, string, error) {
	id, side, ok := strings.Cut(symbol, ":")
	if !ok || id == "" || (side != OutcomeYes && side != OutcomeNo) {
		return "", "", fmt.Errorf("jupiter pm: symbol %q must be <marketId>:YES or <marketId>:NO: %w", symbol, venue.ErrNotFound)
	}
	return id, side, nil
}

// liveOutcome reads the market behind a symbol fresh from GET /markets/{marketId}.
func (c *Client) liveOutcome(ctx context.Context, symbol string) (outcome, error) {
	id, side, err := parseSymbol(symbol)
	if err != nil {
		return outcome{}, err
	}
	var m market
	if err := c.call(ctx, http.MethodGet, "/markets/"+url.PathEscape(id), nil, nil, &m); err != nil {
		return outcome{}, err
	}
	if m.MarketID != id {
		return outcome{}, fmt.Errorf("jupiter pm: market reply does not match %s: %w", id, venue.ErrUpstream)
	}
	return outcome{market: m, side: side}, nil
}

// marketStatus maps a market onto the shared statuses: one with a result is resolved, an open one is active, and anything else, such as closed or cancelled, is closed.
func marketStatus(m market) string {
	switch {
	case m.Result != "":
		return venue.MarketResolved
	case m.Status == "open":
		return venue.MarketActive
	default:
		return venue.MarketClosed
	}
}

// title joins the event title and the market title, such as "Brazil Presidential Election: Lula", unless they are the same or one is missing.
func title(eventTitle, marketTitle string) string {
	if eventTitle == "" || eventTitle == marketTitle {
		return marketTitle
	}
	if marketTitle == "" {
		return eventTitle
	}
	return eventTitle + ": " + marketTitle
}

// unixTime turns a time in Unix seconds into a UTC time, or nil when it is missing.
func unixTime(sec venue.Num) *time.Time {
	s, err := strconv.ParseFloat(string(sec), 64)
	if err != nil || s <= 0 {
		return nil
	}
	t := time.Unix(int64(s), 0).UTC()
	return &t
}

// toMarket turns an outcome into the shared market format; Jupiter gives no volume or open interest per market, so those stay null.
func toMarket(o outcome) venue.Market {
	m := o.market
	extra := map[string]string{
		"venueStatus": m.Status,
		"marketId":    m.MarketID,
		"eventId":     m.EventID,
		"outcome":     o.side,
		"provider":    m.Provider,
		"marketTitle": m.Title,
		"eventTitle":  o.eventTitle,
	}
	if m.Result != "" {
		extra["result"] = m.Result
	}
	return venue.Market{
		Venue:    venue.JupiterPM,
		Symbol:   o.symbol(),
		Base:     o.side,
		Quote:    "USDC",
		Kind:     venue.Prediction,
		TickSize: "0.000001",
		LotSize:  "0.01",
		Status:   marketStatus(m),
		Title:    title(o.eventTitle, m.Title),
		ClosesAt: unixTime(m.CloseTime),
		ListedAt: unixTime(m.OpenTime),
		Extra:    extra,
	}
}

// Markets returns a YES and a NO market for every market of the busiest events.
func (c *Client) Markets(ctx context.Context) ([]venue.Market, error) {
	cat, err := c.cat.Get(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]venue.Market, 0, len(cat.outcomes))
	for _, o := range cat.outcomes {
		out = append(out, toMarket(o))
	}
	return out, nil
}

// Market returns one market outcome by its symbol, from the catalog or, for a market outside it, read with its event's title.
func (c *Client) Market(ctx context.Context, symbol string) (venue.Market, error) {
	if _, _, err := parseSymbol(symbol); err != nil {
		return venue.Market{}, err
	}
	cat, err := c.cat.Get(ctx)
	if err != nil {
		return venue.Market{}, err
	}
	if o, ok := cat.bySymbol[symbol]; ok {
		return toMarket(o), nil
	}
	o, err := c.liveOutcome(ctx, symbol)
	if err != nil {
		return venue.Market{}, err
	}
	if o.market.EventID != "" {
		var e event
		if err := c.call(ctx, http.MethodGet, "/events/"+url.PathEscape(o.market.EventID), nil, nil, &e); err != nil {
			return venue.Market{}, err
		}
		o.eventTitle = e.Metadata.Title
	}
	return toMarket(o), nil
}

// orderBook is the depth GET /orderbook/{marketId} returns: the bids on each side as [price in dollars, contracts].
type orderBook struct {
	Yes [][2]venue.Num `json:"yes_dollars"`
	No  [][2]venue.Num `json:"no_dollars"`
}

// OrderBook returns the bids and asks of an outcome, best first, up to depth levels a side when depth is positive.
func (c *Client) OrderBook(ctx context.Context, symbol string, depth int) (venue.OrderBook, error) {
	id, side, err := parseSymbol(symbol)
	if err != nil {
		return venue.OrderBook{}, err
	}
	var ob orderBook
	if err := c.call(ctx, http.MethodGet, "/orderbook/"+url.PathEscape(id), nil, nil, &ob); err != nil {
		return venue.OrderBook{}, err
	}
	own, other := ob.Yes, ob.No
	if side == OutcomeNo {
		own, other = ob.No, ob.Yes
	}
	return venue.OrderBook{
		Venue:  venue.JupiterPM,
		Symbol: symbol,
		Bids:   levels(own, depth, false),
		Asks:   levels(other, depth, true),
		Time:   time.Now().UTC(),
	}, nil
}

// levels turns bids sorted by rising price into levels best first: as they are, or as asks on the other side at 1 - price.
func levels(bids [][2]venue.Num, depth int, complement bool) []venue.Level {
	out := []venue.Level{}
	one := big.NewRat(1, 1)
	for i := len(bids) - 1; i >= 0 && (depth <= 0 || len(out) < depth); i-- {
		px, ok := new(big.Rat).SetString(string(bids[i][0]))
		size := venue.Metric(string(bids[i][1]))
		if !ok || px.Sign() <= 0 || px.Cmp(one) >= 0 || size == nil || *size == "0" {
			continue
		}
		if complement {
			px.Sub(one, px)
		}
		out = append(out, venue.Level{Price: venue.TrimDecimal(px.FloatString(microDecimals)), Size: *size})
	}
	return out
}

// Ticker returns the fresh best buy and sell prices of an outcome and the price halfway between them.
func (c *Client) Ticker(ctx context.Context, symbol string) (venue.Ticker, error) {
	o, err := c.liveOutcome(ctx, symbol)
	if err != nil {
		return venue.Ticker{}, err
	}
	bid, ask := o.bidAsk()
	return venue.Ticker{Venue: venue.JupiterPM, Symbol: symbol, BestBid: bid, BestAsk: ask, Mark: venue.Mid(bid, ask), Time: time.Now().UTC()}, nil
}

// Trades is not supported because Jupiter only offers a trade feed across every market.
func (c *Client) Trades(ctx context.Context, symbol string, limit int) ([]venue.Trade, error) {
	return nil, venue.ErrUnsupported
}

// Candles is not supported because Jupiter offers no price history.
func (c *Client) Candles(ctx context.Context, req venue.CandleRequest) ([]venue.Candle, error) {
	return nil, venue.ErrUnsupported
}
