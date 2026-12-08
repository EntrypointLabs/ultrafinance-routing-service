package world

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"net/url"
	"strconv"
	"strings"
	"time"

	sgo "github.com/gagliardetto/solana-go"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// Outcome names and where the token addresses sit inside an on-chain market account.
const (
	OutcomeYes        = "YES"
	OutcomeNo         = "NO"
	marketAccountSize = 320
	marketCashOffset  = 40
	marketYesOffset   = 72
	marketNoOffset    = 104
	catalogPageSize   = 200
	catalogStatus     = "active"
)

// marketDiscriminator is the tag at the start of every on-chain market account.
var marketDiscriminator = []byte{0xdb, 0xbe, 0xd5, 0x37, 0x00, 0xe3, 0xc6, 0x9a}

// marketAccounts holds the on-chain addresses for one market and payment token.
type marketAccounts struct {
	MarketLedger  string `json:"marketLedger"`
	YesMint       string `json:"yesMint"`
	NoMint        string `json:"noMint"`
	IsInitialized bool   `json:"isInitialized"`
}

// catalogMarket is one market as listed by the World markets backend, with its times in Unix seconds and the title of
// the event it belongs to filled in from the event list.
type catalogMarket struct {
	ID                   string                    `json:"id"`
	Ticker               string                    `json:"ticker"`
	EventTicker          string                    `json:"eventTicker"`
	Title                string                    `json:"title"`
	Status               string                    `json:"status"`
	CloseTime            venue.Num                 `json:"closeTime"`
	OpenTime             venue.Num                 `json:"openTime"`
	YesBid               venue.Num                 `json:"yesBid"`
	YesAsk               venue.Num                 `json:"yesAsk"`
	NoBid                venue.Num                 `json:"noBid"`
	NoAsk                venue.Num                 `json:"noAsk"`
	Volume               venue.Num                 `json:"volume"`
	Volume24hFp          venue.Num                 `json:"volume24hFp"`
	OpenInterestFp       venue.Num                 `json:"openInterestFp"`
	DisputeWindowSeconds venue.Num                 `json:"disputeWindowSeconds"`
	Accounts             map[string]marketAccounts `json:"accounts"`
	eventTitle           string
}

// catalogEvent is one event, the question group its markets belong to, as listed by the World markets backend.
type catalogEvent struct {
	Ticker string `json:"ticker"`
	Title  string `json:"title"`
}

// catalogPage is one page of the market or event list with the cursor for the next page.
type catalogPage struct {
	Markets    []catalogMarket `json:"markets"`
	Events     []catalogEvent  `json:"events"`
	Cursor     venue.Num       `json:"cursor"`
	NextCursor venue.Num       `json:"nextCursor"`
}

// unixTime reads a time World gives in whole Unix seconds, or returns nil when it is missing, zero or unreadable.
func unixTime(n venue.Num) *time.Time {
	sec, err := strconv.ParseInt(string(n), 10, 64)
	if err != nil || sec <= 0 {
		return nil
	}
	t := time.Unix(sec, 0).UTC()
	return &t
}

// key returns the market's ID, or its ticker if it has no ID.
func (m catalogMarket) key() string {
	if m.ID != "" {
		return m.ID
	}
	return m.Ticker
}

// outcomeRef points to one side, YES or NO, of a market and its token.
type outcomeRef struct {
	market   catalogMarket
	accounts marketAccounts
	outcome  string
	mint     string
}

// symbol returns the trading symbol for this outcome, such as market:YES.
func (o outcomeRef) symbol() string { return o.market.key() + ":" + o.outcome }

// bidAsk returns the best buy and sell prices for this outcome.
func (o outcomeRef) bidAsk() (string, string) {
	if o.outcome == OutcomeYes {
		return string(o.market.YesBid), string(o.market.YesAsk)
	}
	return string(o.market.NoBid), string(o.market.NoAsk)
}

// catalog is a saved copy of the market list with lookups by symbol and by token address.
type catalog struct {
	markets  []catalogMarket
	bySymbol map[string]outcomeRef
	byMint   map[string]outcomeRef
}

// newCatalog builds a catalog with a YES and a NO entry for each market, labelling each with its event's title.
func newCatalog(ms []catalogMarket, eventTitles map[string]string, cashMint string) *catalog {
	cat := &catalog{markets: ms, bySymbol: map[string]outcomeRef{}, byMint: map[string]outcomeRef{}}
	for i := range ms {
		ms[i].eventTitle = eventTitles[ms[i].EventTicker]
		m := ms[i]
		a := m.Accounts[cashMint]
		for _, o := range []outcomeRef{
			{market: m, accounts: a, outcome: OutcomeYes, mint: a.YesMint},
			{market: m, accounts: a, outcome: OutcomeNo, mint: a.NoMint},
		} {
			cat.bySymbol[o.symbol()] = o
			if o.mint != "" {
				cat.byMint[o.mint] = o
			}
		}
	}
	return cat
}

// fetchPages downloads every page of a list of active entries, World's largest page at a time, handing each page to add,
// which returns how many entries it held, and stops at repeated cursors and the page and entry limits.
func (c *Client) fetchPages(ctx context.Context, path string, q url.Values, add func(catalogPage) int) error {
	total := 0
	cursor := ""
	seen := map[string]bool{}
	for range c.cfg.MaxCatalogPages {
		pq := maps.Clone(q)
		pq.Set("status", catalogStatus)
		pq.Set("limit", strconv.Itoa(catalogPageSize))
		if cursor != "" {
			pq.Set("cursor", cursor)
		}
		var page catalogPage
		if err := c.getJSON(ctx, c.markets, path, pq, &page); err != nil {
			return err
		}
		n := add(page)
		if total += n; total > c.cfg.MaxCatalogMarkets {
			return fmt.Errorf("world: %s exceeds %d entries: %w", path, c.cfg.MaxCatalogMarkets, venue.ErrUpstream)
		}
		seen[cursor] = true
		next := string(page.NextCursor)
		if next == "" {
			next = string(page.Cursor)
		}
		if next == "" || seen[next] || n == 0 {
			return nil
		}
		cursor = next
	}
	return fmt.Errorf("world: %s exceeds %d pages: %w", path, c.cfg.MaxCatalogPages, venue.ErrUpstream)
}

// fetchCatalog downloads every active market.
func (c *Client) fetchCatalog(ctx context.Context) ([]catalogMarket, error) {
	var all []catalogMarket
	err := c.fetchPages(ctx, "/api/v1/markets", url.Values{}, func(p catalogPage) int {
		all = append(all, p.Markets...)
		return len(p.Markets)
	})
	return all, err
}

// fetchEventTitles downloads the title of every active event, game-line events included, by event ticker.
func (c *Client) fetchEventTitles(ctx context.Context) (map[string]string, error) {
	titles := map[string]string{}
	err := c.fetchPages(ctx, "/api/v1/events", url.Values{"kind": {"all"}}, func(p catalogPage) int {
		for _, e := range p.Events {
			titles[e.Ticker] = e.Title
		}
		return len(p.Events)
	})
	return titles, err
}

// loadCatalog downloads the market list and the event titles and builds its lookups; markets are still listed, without
// event titles, when the event list cannot be read.
func (c *Client) loadCatalog(ctx context.Context) (*catalog, error) {
	ms, err := c.fetchCatalog(ctx)
	if err != nil {
		return nil, err
	}
	titles, err := c.fetchEventTitles(ctx)
	if err != nil {
		c.log.Warn("world event titles unavailable, listing markets without them", zap.Error(err))
	}
	return newCatalog(ms, titles, c.cfg.CashMint), nil
}

// catalog returns the saved market list, refreshing it in the background once it is out of date.
func (c *Client) catalog(ctx context.Context) (*catalog, error) {
	return c.cat.Get(ctx)
}

// verifyMarket checks that the market's on-chain account matches what the market list says.
func (c *Client) verifyMarket(ctx context.Context, ref outcomeRef) error {
	if c.accounts == nil {
		return fmt.Errorf("world: on-chain market reader: %w", venue.ErrNotConfigured)
	}
	a := ref.accounts
	if a.MarketLedger == "" {
		return fmt.Errorf("world: %s has no CASH market ledger: %w", ref.symbol(), venue.ErrNotFound)
	}
	if _, err := solana.ParseKey(a.MarketLedger); err != nil {
		return fmt.Errorf("world: %s market ledger is not a public key: %w", ref.symbol(), venue.ErrUpstream)
	}
	data, owner, err := c.accounts.AccountData(ctx, a.MarketLedger)
	if err != nil {
		return fmt.Errorf("world: read market %s: %w: %w", a.MarketLedger, venue.ErrUpstream, err)
	}
	if len(data) == 0 {
		return fmt.Errorf("world: market %s does not exist on-chain: %w", a.MarketLedger, venue.ErrNotFound)
	}
	if owner != c.cfg.PredictProgramID || len(data) != marketAccountSize || !bytes.Equal(data[:len(marketDiscriminator)], marketDiscriminator) {
		return fmt.Errorf("world: %s is not a prediCt market account: %w", a.MarketLedger, venue.ErrUpstream)
	}
	for _, f := range []struct {
		name   string
		offset int
		want   string
	}{{"CASH mint", marketCashOffset, c.cfg.CashMint}, {"YES mint", marketYesOffset, a.YesMint}, {"NO mint", marketNoOffset, a.NoMint}} {
		if sgo.PublicKeyFromBytes(data[f.offset:f.offset+32]).String() != f.want {
			return fmt.Errorf("world: catalog %s for %s does not match chain: %w", f.name, ref.symbol(), venue.ErrUpstream)
		}
	}
	return nil
}

// outcome finds the market outcome for a symbol such as market:YES.
func (c *Client) outcome(ctx context.Context, symbol string) (outcomeRef, error) {
	if !strings.HasSuffix(symbol, ":"+OutcomeYes) && !strings.HasSuffix(symbol, ":"+OutcomeNo) {
		return outcomeRef{}, fmt.Errorf("world: symbol %q must be <marketId>:YES or <marketId>:NO: %w", symbol, venue.ErrNotFound)
	}
	cat, err := c.catalog(ctx)
	if err != nil {
		return outcomeRef{}, err
	}
	o, ok := cat.bySymbol[symbol]
	if !ok {
		return outcomeRef{}, fmt.Errorf("world: market %q: %w", symbol, venue.ErrNotFound)
	}
	return o, nil
}

// marketStatus maps a World market's lifecycle status onto the shared ones: active trades, a determined, disputed, amended, finalized or settled market is resolved, and anything else, such as initialized, inactive or closed, is closed.
func marketStatus(s string) string {
	switch s {
	case "active":
		return venue.MarketActive
	case "determined", "disputed", "amended", "finalized", "settled":
		return venue.MarketResolved
	default:
		return venue.MarketClosed
	}
}

// toMarket turns an outcome into the shared market format, with the market's 24h volume and open interest counted in
// contracts, scaled down from World's raw six-decimal units, and estimated in dollars at the outcome's mid price, marked extra.usdEstimated, since
// World gives no dollar figures and has no last price; the dollar figures stay null without a mid. Its opening time is
// the listing time, and extra.eventTicker and extra.eventTitle name the event, the question group, it belongs to.
func toMarket(o outcomeRef) venue.Market {
	a := o.accounts
	px := venue.Mid(o.bidAsk())
	m := venue.Market{
		Venue:                 venue.World,
		Symbol:                o.symbol(),
		Base:                  o.outcome,
		Quote:                 "CASH",
		Kind:                  venue.Prediction,
		TickSize:              "0.000001",
		LotSize:               "0.000001",
		Status:                marketStatus(o.market.Status),
		Title:                 o.market.Title,
		ClosesAt:              unixTime(o.market.CloseTime),
		Volume24hContracts:    venue.Metric(contracts(o.market.Volume24hFp)),
		OpenInterestContracts: venue.Metric(contracts(o.market.OpenInterestFp)),
		Volume24hUSD:          venue.USDProduct(contracts(o.market.Volume24hFp), px),
		OpenInterestUSD:       venue.USDProduct(contracts(o.market.OpenInterestFp), px),
		ListedAt:              unixTime(o.market.OpenTime),
		Extra: map[string]string{
			"venueStatus":   o.market.Status,
			"marketId":      o.market.key(),
			"outcome":       o.outcome,
			"mint":          o.mint,
			"yesMint":       a.YesMint,
			"noMint":        a.NoMint,
			"marketLedger":  a.MarketLedger,
			"isInitialized": fmt.Sprint(a.IsInitialized),
		},
	}
	if o.market.EventTicker != "" {
		m.Extra["eventTicker"] = o.market.EventTicker
	}
	if o.market.eventTitle != "" {
		m.Extra["eventTitle"] = o.market.eventTitle
	}
	if m.Volume24hUSD != nil || m.OpenInterestUSD != nil {
		m.Extra["usdEstimated"] = "true"
	}
	return m
}

// Markets returns a YES and a NO market for every listed World market.
func (c *Client) Markets(ctx context.Context) ([]venue.Market, error) {
	cat, err := c.catalog(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]venue.Market, 0, 2*len(cat.markets))
	for _, m := range cat.markets {
		out = append(out, toMarket(cat.bySymbol[m.key()+":"+OutcomeYes]), toMarket(cat.bySymbol[m.key()+":"+OutcomeNo]))
	}
	return out, nil
}

// Market returns one market outcome by its symbol.
func (c *Client) Market(ctx context.Context, symbol string) (venue.Market, error) {
	o, err := c.outcome(ctx, symbol)
	if err != nil {
		return venue.Market{}, err
	}
	return toMarket(o), nil
}

// OrderBook returns the best buy and sell price for an outcome.
func (c *Client) OrderBook(ctx context.Context, symbol string, depth int) (venue.OrderBook, error) {
	o, err := c.outcome(ctx, symbol)
	if err != nil {
		return venue.OrderBook{}, err
	}
	bid, ask := o.bidAsk()
	book := venue.OrderBook{Venue: venue.World, Symbol: symbol, Bids: []venue.Level{}, Asks: []venue.Level{}, Time: time.Now().UTC()}
	if bid != "" {
		book.Bids = append(book.Bids, venue.Level{Price: bid})
	}
	if ask != "" {
		book.Asks = append(book.Asks, venue.Level{Price: ask})
	}
	return book, nil
}

// Ticker returns the latest prices, volume and open interest for an outcome.
func (c *Client) Ticker(ctx context.Context, symbol string) (venue.Ticker, error) {
	o, err := c.outcome(ctx, symbol)
	if err != nil {
		return venue.Ticker{}, err
	}
	bid, ask := o.bidAsk()
	return venue.Ticker{
		Venue:        venue.World,
		Symbol:       symbol,
		BestBid:      bid,
		BestAsk:      ask,
		Mark:         venue.Mid(bid, ask),
		Volume24h:    contracts(o.market.Volume24hFp),
		OpenInterest: contracts(o.market.OpenInterestFp),
		Time:         time.Now().UTC(),
	}, nil
}

// Trades is not supported by World and always returns an unsupported error.
func (c *Client) Trades(ctx context.Context, symbol string, limit int) ([]venue.Trade, error) {
	return nil, venue.ErrUnsupported
}

// Candles is not supported by World and always returns an unsupported error.
func (c *Client) Candles(ctx context.Context, req venue.CandleRequest) ([]venue.Candle, error) {
	return nil, venue.ErrUnsupported
}
