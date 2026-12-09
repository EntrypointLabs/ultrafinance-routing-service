package hyperliquid

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// snapshotTTL is how long one fetch of every market's live figures is shared before the next caller fetches again.
const snapshotTTL = time.Second

// candleIntervals are the candle intervals Hyperliquid offers.
var candleIntervals = []string{"1m", "3m", "5m", "15m", "30m", "1h", "2h", "4h", "8h", "12h", "1d", "3d", "1w", "1M"}

// These turn a market's place in its list into its order asset number: spot adds spotAssetOffset, a builder perp builderAssetOffset plus builderDexStride per dex.
const (
	spotAssetOffset    = 10000
	builderAssetOffset = 100000
	builderDexStride   = 10000
)

// asset describes one tradable Hyperliquid market and the rules for its order sizes.
type asset struct {
	Symbol      string
	Coin        string
	Index       int
	SzDecimals  int
	Spot        bool
	Base        string
	Quote       string
	MaxLeverage int
	Delisted    bool
	Dex         string
	Collateral  int
	Isolated    bool
	Class       string
}

// universe is the cached list of Hyperliquid markets, looked up by our symbol or by Hyperliquid's coin name.
type universe struct {
	bySymbol map[string]asset
	byCoin   map[string]asset
	symbols  []string
	dexes    []string
}

// nextNonce returns a time-based number that is always higher than the last one, so no two requests share it.
func (c *Client) nextNonce() int64 {
	for {
		last := c.lastNonce.Load()
		n := max(time.Now().UnixMilli(), last+1)
		if c.lastNonce.CompareAndSwap(last, n) {
			return n
		}
	}
}

// perpMeta is Hyperliquid's list of futures markets with their size, leverage and margin rules, and for a builder dex the spot token its margin is held in.
type perpMeta struct {
	Universe []struct {
		Name         string `json:"name"`
		SzDecimals   int    `json:"szDecimals"`
		MaxLeverage  int    `json:"maxLeverage"`
		IsDelisted   bool   `json:"isDelisted"`
		OnlyIsolated bool   `json:"onlyIsolated"`
		MarginMode   string `json:"marginMode"`
	} `json:"universe"`
	CollateralToken int `json:"collateralToken"`
}

// perpCtx is Hyperliquid's live figures for one futures market, such as prices, funding and volume.
type perpCtx struct {
	Funding      string   `json:"funding"`
	OpenInterest string   `json:"openInterest"`
	PrevDayPx    string   `json:"prevDayPx"`
	DayNtlVlm    string   `json:"dayNtlVlm"`
	OraclePx     string   `json:"oraclePx"`
	MarkPx       string   `json:"markPx"`
	MidPx        *string  `json:"midPx"`
	ImpactPxs    []string `json:"impactPxs"`
}

// spotMeta is Hyperliquid's list of spot markets and the tokens they trade.
type spotMeta struct {
	Universe []struct {
		Name   string `json:"name"`
		Tokens []int  `json:"tokens"`
		Index  int    `json:"index"`
	} `json:"universe"`
	Tokens []struct {
		Name       string `json:"name"`
		SzDecimals int    `json:"szDecimals"`
		Index      int    `json:"index"`
	} `json:"tokens"`
}

// spotCtx is Hyperliquid's live prices and volume for one spot market.
type spotCtx struct {
	Coin      string  `json:"coin"`
	DayNtlVlm string  `json:"dayNtlVlm"`
	MarkPx    string  `json:"markPx"`
	MidPx     *string `json:"midPx"`
	PrevDayPx string  `json:"prevDayPx"`
}

// snapshot holds the market list together with the live figures for every futures and spot market.
type snapshot struct {
	universe *universe
	perpCtxs map[string]perpCtx
	spotCtxs map[string]spotCtx
}

// decodePair reads Hyperliquid's two-part reply into the market list and the live figures.
func decodePair(raw []json.RawMessage, meta, ctxs any) error {
	if len(raw) != 2 {
		return fmt.Errorf("%w: hyperliquid unexpected meta shape", venue.ErrUpstream)
	}
	if err := json.Unmarshal(raw[0], meta); err != nil {
		return fmt.Errorf("%w: hyperliquid meta: %v", venue.ErrUpstream, err)
	}
	if err := json.Unmarshal(raw[1], ctxs); err != nil {
		return fmt.Errorf("%w: hyperliquid asset ctxs: %v", venue.ErrUpstream, err)
	}
	return nil
}

// perpAssets turns one perp dex's market list into assets, numbered from base and with the dex name kept; the first dex has the empty name and base 0.
func perpAssets(pm perpMeta, dex string, base int) []asset {
	out := make([]asset, 0, len(pm.Universe))
	for i, p := range pm.Universe {
		a := asset{Symbol: p.Name, Coin: p.Name, Index: base + i, SzDecimals: p.SzDecimals, Base: p.Name, Quote: "USDC", MaxLeverage: p.MaxLeverage, Delisted: p.IsDelisted, Dex: dex, Collateral: pm.CollateralToken}
		if dex != "" {
			_, a.Base, _ = strings.Cut(p.Name, ":")
			a.Isolated = p.OnlyIsolated || p.MarginMode == "noCross" || p.MarginMode == "strictIsolated"
		}
		out = append(out, a)
	}
	return out
}

// builders is the cached list of builder-deployed perp markets: every dex's name, its markets with their asset class, and their live figures.
type builders struct {
	dexes  []string
	assets []asset
	ctxs   map[string]perpCtx
}

// builderSet returns the builder-deployed perp markets, reading them again once they are older than HYPERLIQUID_BUILDER_DEX_TTL.
func (c *Client) builderSet(ctx context.Context) (builders, error) {
	c.mu.RLock()
	b, at := c.builders, c.buildersAt
	c.mu.RUnlock()
	if b != nil && time.Since(at) < c.cfg.BuilderDexTTL {
		return *b, nil
	}
	v, err, _ := c.snaps.Do("builders", func() (any, error) { return c.loadBuilders(ctx) })
	if err != nil {
		return builders{}, err
	}
	return v.(builders), nil
}

// loadBuilders reads every builder-deployed perp dex (perpDexs), each dex's markets with live figures (metaAndAssetCtxs with dex) and each market's asset class (perpCategories), lowercased, with "stock" read as "stocks".
func (c *Client) loadBuilders(ctx context.Context) (builders, error) {
	var dexes []*struct {
		Name string `json:"name"`
	}
	var categories [][2]string
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return c.info(gctx, map[string]any{"type": "perpDexs"}, &dexes) })
	g.Go(func() error { return c.info(gctx, map[string]any{"type": "perpCategories"}, &categories) })
	if err := g.Wait(); err != nil {
		return builders{}, err
	}
	classes := make(map[string]string, len(categories))
	for _, pair := range categories {
		classes[pair[0]] = strings.ToLower(pair[1])
		if classes[pair[0]] == "stock" {
			classes[pair[0]] = "stocks"
		}
	}
	raws := make([][]json.RawMessage, len(dexes))
	g, gctx = errgroup.WithContext(ctx)
	for i, d := range dexes {
		if i == 0 || d == nil || d.Name == "" {
			continue
		}
		g.Go(func() error { return c.info(gctx, map[string]any{"type": "metaAndAssetCtxs", "dex": d.Name}, &raws[i]) })
	}
	if err := g.Wait(); err != nil {
		return builders{}, err
	}
	out := builders{ctxs: map[string]perpCtx{}}
	for i, raw := range raws {
		if raw == nil {
			continue
		}
		var pm perpMeta
		var pc []perpCtx
		if err := decodePair(raw, &pm, &pc); err != nil {
			return builders{}, err
		}
		out.dexes = append(out.dexes, dexes[i].Name)
		for j, a := range perpAssets(pm, dexes[i].Name, builderAssetOffset+i*builderDexStride) {
			a.Class = classes[a.Coin]
			out.assets = append(out.assets, a)
			if j < len(pc) {
				out.ctxs[a.Coin] = pc[j]
			}
		}
	}
	c.mu.Lock()
	c.builders, c.buildersAt = &out, time.Now()
	c.mu.Unlock()
	return out, nil
}

// loadSnapshot fetches all futures and spot markets with their live figures and refreshes the cached market list.
func (c *Client) loadSnapshot(ctx context.Context) (snapshot, error) {
	var perpRaw, spotRaw []json.RawMessage
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return c.info(gctx, map[string]any{"type": "metaAndAssetCtxs"}, &perpRaw) })
	g.Go(func() error { return c.info(gctx, map[string]any{"type": "spotMetaAndAssetCtxs"}, &spotRaw) })
	if err := g.Wait(); err != nil {
		return snapshot{}, err
	}
	var pm perpMeta
	var pc []perpCtx
	if err := decodePair(perpRaw, &pm, &pc); err != nil {
		return snapshot{}, err
	}
	var sm spotMeta
	var sc []spotCtx
	if err := decodePair(spotRaw, &sm, &sc); err != nil {
		return snapshot{}, err
	}
	b, err := c.builderSet(ctx)
	if err != nil {
		return snapshot{}, err
	}
	u := &universe{bySymbol: map[string]asset{}, byCoin: map[string]asset{}, dexes: b.dexes}
	add := func(a asset) {
		u.bySymbol[a.Symbol] = a
		u.byCoin[a.Coin] = a
		u.symbols = append(u.symbols, a.Symbol)
	}
	snap := snapshot{universe: u, perpCtxs: map[string]perpCtx{}, spotCtxs: map[string]spotCtx{}}
	for i, a := range perpAssets(pm, "", 0) {
		add(a)
		if i < len(pc) {
			snap.perpCtxs[a.Coin] = pc[i]
		}
	}
	tokens := map[int]int{}
	for i, t := range sm.Tokens {
		tokens[t.Index] = i
	}
	for _, a := range b.assets {
		if t, ok := tokens[a.Collateral]; ok {
			a.Quote = sm.Tokens[t].Name
		}
		add(a)
	}
	maps.Copy(snap.perpCtxs, b.ctxs)
	for _, s := range sm.Universe {
		if len(s.Tokens) != 2 {
			continue
		}
		bi, okb := tokens[s.Tokens[0]]
		qi, okq := tokens[s.Tokens[1]]
		if !okb || !okq {
			continue
		}
		base, quote := sm.Tokens[bi], sm.Tokens[qi]
		add(asset{Symbol: base.Name + "/" + quote.Name, Coin: s.Name, Index: spotAssetOffset + s.Index, SzDecimals: base.SzDecimals, Spot: true, Base: base.Name, Quote: quote.Name})
	}
	for _, s := range sc {
		snap.spotCtxs[s.Coin] = s
	}
	c.mu.Lock()
	c.universe, c.universeAt = u, time.Now()
	c.snap, c.snapAt = &snap, c.universeAt
	c.mu.Unlock()
	return snap, nil
}

// liveSnapshot returns the live market figures, sharing one fetch between callers for up to snapshotTTL.
func (c *Client) liveSnapshot(ctx context.Context) (snapshot, error) {
	c.mu.RLock()
	snap, at := c.snap, c.snapAt
	c.mu.RUnlock()
	if snap != nil && time.Since(at) < snapshotTTL {
		return *snap, nil
	}
	v, err, _ := c.snaps.Do("snapshot", func() (any, error) { return c.loadSnapshot(ctx) })
	if err != nil {
		return snapshot{}, err
	}
	return v.(snapshot), nil
}

// assets returns the cached market list, reloading it from Hyperliquid when it is missing or too old.
func (c *Client) assets(ctx context.Context) (*universe, error) {
	c.mu.RLock()
	u, at := c.universe, c.universeAt
	c.mu.RUnlock()
	if u != nil && time.Since(at) < c.cfg.UniverseTTL {
		return u, nil
	}
	snap, err := c.loadSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	return snap.universe, nil
}

// resolve finds a market by our symbol or Hyperliquid's coin name, or returns a not-found error.
func (c *Client) resolve(ctx context.Context, symbol string) (asset, error) {
	u, err := c.assets(ctx)
	if err != nil {
		return asset{}, err
	}
	if a, ok := u.bySymbol[symbol]; ok {
		return a, nil
	}
	if a, ok := u.byCoin[symbol]; ok {
		return a, nil
	}
	return asset{}, fmt.Errorf("%w: hyperliquid market %q", venue.ErrNotFound, symbol)
}

// assetByIndex finds a market by the asset number Hyperliquid uses in actions, or returns a not-found error.
func (c *Client) assetByIndex(ctx context.Context, index int) (asset, error) {
	u, err := c.assets(ctx)
	if err != nil {
		return asset{}, err
	}
	for _, a := range u.bySymbol {
		if a.Index == index {
			return a, nil
		}
	}
	return asset{}, fmt.Errorf("%w: hyperliquid asset %d", venue.ErrNotFound, index)
}

// symbolForCoin turns a Hyperliquid coin name into our market symbol, or returns it unchanged if unknown.
func (u *universe) symbolForCoin(coin string) string {
	if a, ok := u.byCoin[coin]; ok {
		return a.Symbol
	}
	return coin
}

// toMarket turns a Hyperliquid market into our shared market description, with its 24h volume and, for a perp, its open interest in dollars from the snapshot's live figures; a market missing from the snapshot has null figures.
func toMarket(a asset, snap snapshot) venue.Market {
	m := venue.Market{
		Venue:   venue.Hyperliquid,
		Symbol:  a.Symbol,
		Base:    a.Base,
		Quote:   a.Quote,
		Kind:    venue.Perp,
		LotSize: formatFloat(math.Pow10(-a.SzDecimals)),
		Status:  venue.MarketActive,
		Extra: map[string]string{
			"coin":        a.Coin,
			"asset":       strconv.Itoa(a.Index),
			"szDecimals":  strconv.Itoa(a.SzDecimals),
			"venueStatus": "active",
		},
	}
	if a.Spot {
		m.Kind = venue.Spot
		if sc, ok := snap.spotCtxs[a.Coin]; ok {
			m.Volume24hUSD = venue.USD(sc.DayNtlVlm)
		}
	} else {
		m.MaxLeverage = strconv.Itoa(a.MaxLeverage)
		builderExtra(a, m.Extra)
		if pc, ok := snap.perpCtxs[a.Coin]; ok {
			m.Volume24hUSD = venue.USD(pc.DayNtlVlm)
			m.OpenInterestUSD = venue.USDProduct(pc.OpenInterest, pc.MarkPx)
		}
	}
	if a.Delisted {
		m.Status, m.Extra["venueStatus"] = venue.MarketClosed, "delisted"
	}
	return m
}

// builderExtra names a builder-deployed perp's dex, its asset class when Hyperliquid gives one and whether it trades on isolated margin only; other markets are left as they are.
func builderExtra(a asset, extra map[string]string) {
	if a.Dex == "" {
		return
	}
	extra["dex"] = a.Dex
	if a.Class != "" {
		extra["assetClass"] = a.Class
	}
	if a.Isolated {
		extra["marginMode"] = "isolated"
	}
}

// Markets lists every Hyperliquid market using fresh data, with each market's volume and open interest.
func (c *Client) Markets(ctx context.Context) ([]venue.Market, error) {
	snap, err := c.liveSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]venue.Market, 0, len(snap.universe.symbols))
	for _, s := range snap.universe.symbols {
		out = append(out, toMarket(snap.universe.bySymbol[s], snap))
	}
	return out, nil
}

// Market returns the description of one Hyperliquid market with its volume and open interest.
func (c *Client) Market(ctx context.Context, symbol string) (venue.Market, error) {
	snap, err := c.liveSnapshot(ctx)
	if err != nil {
		return venue.Market{}, err
	}
	a, err := c.resolve(ctx, symbol)
	if err != nil {
		return venue.Market{}, err
	}
	return toMarket(a, snap), nil
}

// Ticker returns current prices, volume and best bid and ask for one Hyperliquid market.
func (c *Client) Ticker(ctx context.Context, symbol string) (venue.Ticker, error) {
	a, err := c.resolve(ctx, symbol)
	if err != nil {
		return venue.Ticker{}, err
	}
	var book venue.OrderBook
	var bookErr error
	fetched := make(chan struct{})
	go func() {
		defer close(fetched)
		book, bookErr = c.OrderBook(ctx, a.Symbol, 1)
	}()
	snap, err := c.liveSnapshot(ctx)
	<-fetched
	if err != nil {
		return venue.Ticker{}, err
	}
	t := venue.Ticker{Venue: venue.Hyperliquid, Symbol: a.Symbol, Time: time.Now().UTC()}
	if a.Spot {
		sc := snap.spotCtxs[a.Coin]
		t.Mark, t.Volume24h = sc.MarkPx, sc.DayNtlVlm
		if sc.MidPx != nil {
			t.Last = *sc.MidPx
		}
	} else {
		pc := snap.perpCtxs[a.Coin]
		t.Mark, t.Index, t.Volume24h, t.OpenInterest, t.FundingRate = pc.MarkPx, pc.OraclePx, pc.DayNtlVlm, pc.OpenInterest, pc.Funding
		if pc.MidPx != nil {
			t.Last = *pc.MidPx
		}
	}
	if bookErr == nil {
		if len(book.Bids) > 0 {
			t.BestBid = book.Bids[0].Price
		}
		if len(book.Asks) > 0 {
			t.BestAsk = book.Asks[0].Price
		}
	}
	return t, nil
}

// l2Level is one price level in a Hyperliquid order book with its total size and order count.
type l2Level struct {
	Px string `json:"px"`
	Sz string `json:"sz"`
	N  int    `json:"n"`
}

// l2Book is Hyperliquid's order book reply with buy and sell levels.
type l2Book struct {
	Coin   string      `json:"coin"`
	Time   int64       `json:"time"`
	Levels [][]l2Level `json:"levels"`
}

// toLevels turns Hyperliquid price levels into our shared shape, keeping at most depth levels.
func toLevels(in []l2Level, depth int) []venue.Level {
	if depth > 0 && len(in) > depth {
		in = in[:depth]
	}
	out := make([]venue.Level, len(in))
	for i, l := range in {
		out[i] = venue.Level{Price: l.Px, Size: l.Sz}
	}
	return out
}

// OrderBook returns the buy and sell price levels for one Hyperliquid market.
func (c *Client) OrderBook(ctx context.Context, symbol string, depth int) (venue.OrderBook, error) {
	a, err := c.resolve(ctx, symbol)
	if err != nil {
		return venue.OrderBook{}, err
	}
	var b l2Book
	if err := c.info(ctx, map[string]any{"type": "l2Book", "coin": a.Coin, "nSigFigs": nil}, &b); err != nil {
		return venue.OrderBook{}, err
	}
	ob := venue.OrderBook{Venue: venue.Hyperliquid, Symbol: a.Symbol, Bids: []venue.Level{}, Asks: []venue.Level{}, Sequence: uint64(b.Time), Time: time.UnixMilli(b.Time).UTC()}
	if len(b.Levels) == 2 {
		ob.Bids = toLevels(b.Levels[0], depth)
		ob.Asks = toLevels(b.Levels[1], depth)
	}
	return ob, nil
}

// sideFromWire turns Hyperliquid's side letter into buy or sell.
func sideFromWire(s string) venue.Side {
	if s == "B" {
		return venue.Buy
	}
	return venue.Sell
}

// Trades lists recent trades in one Hyperliquid market, keeping at most limit entries.
func (c *Client) Trades(ctx context.Context, symbol string, limit int) ([]venue.Trade, error) {
	a, err := c.resolve(ctx, symbol)
	if err != nil {
		return nil, err
	}
	var raw []struct {
		Side string `json:"side"`
		Px   string `json:"px"`
		Sz   string `json:"sz"`
		Time int64  `json:"time"`
		Tid  int64  `json:"tid"`
	}
	if err := c.info(ctx, map[string]any{"type": "recentTrades", "coin": a.Coin}, &raw); err != nil {
		return nil, err
	}
	if limit > 0 && len(raw) > limit {
		raw = raw[:limit]
	}
	out := make([]venue.Trade, len(raw))
	for i, t := range raw {
		out[i] = venue.Trade{Venue: venue.Hyperliquid, Symbol: a.Symbol, ID: strconv.FormatInt(t.Tid, 10), Side: sideFromWire(t.Side), Price: t.Px, Size: t.Sz, Time: time.UnixMilli(t.Time).UTC()}
	}
	return out, nil
}

// Candles returns price chart bars for a Hyperliquid market, filling in default interval and time range when missing.
func (c *Client) Candles(ctx context.Context, req venue.CandleRequest) ([]venue.Candle, error) {
	a, err := c.resolve(ctx, req.Symbol)
	if err != nil {
		return nil, err
	}
	interval := req.Interval
	if interval == "" {
		interval = c.cfg.CandleInterval
	}
	if err := venue.CheckInterval(interval, candleIntervals); err != nil {
		return nil, err
	}
	to := req.To
	if to.IsZero() {
		to = time.Now()
	}
	from := req.From
	if from.IsZero() {
		from = to.Add(-c.cfg.CandleLookback)
	}
	var raw []struct {
		T   int64  `json:"t"`
		End int64  `json:"T"`
		O   string `json:"o"`
		H   string `json:"h"`
		L   string `json:"l"`
		C   string `json:"c"`
		V   string `json:"v"`
	}
	body := map[string]any{"type": "candleSnapshot", "req": map[string]any{"coin": a.Coin, "interval": interval, "startTime": from.UnixMilli(), "endTime": to.UnixMilli()}}
	if err := c.info(ctx, body, &raw); err != nil {
		return nil, err
	}
	out := make([]venue.Candle, len(raw))
	for i, k := range raw {
		out[i] = venue.Candle{Venue: venue.Hyperliquid, Symbol: a.Symbol, Interval: interval, Open: k.O, High: k.H, Low: k.L, Close: k.C, Volume: k.V, Start: time.UnixMilli(k.T).UTC()}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Start.Before(out[j].Start) })
	return out, nil
}
