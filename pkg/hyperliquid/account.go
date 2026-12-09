package hyperliquid

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// clearinghouseState is Hyperliquid's reply describing an account's futures margin and open positions.
type clearinghouseState struct {
	MarginSummary struct {
		AccountValue    string `json:"accountValue"`
		TotalMarginUsed string `json:"totalMarginUsed"`
	} `json:"marginSummary"`
	Withdrawable   string          `json:"withdrawable"`
	AssetPositions []assetPosition `json:"assetPositions"`
	Time           int64           `json:"time"`
}

// assetPosition is one open futures position in Hyperliquid's account reply.
type assetPosition struct {
	Position struct {
		Coin          string  `json:"coin"`
		Szi           string  `json:"szi"`
		EntryPx       *string `json:"entryPx"`
		PositionValue string  `json:"positionValue"`
		UnrealizedPnl string  `json:"unrealizedPnl"`
		LiquidationPx *string `json:"liquidationPx"`
		MarginUsed    string  `json:"marginUsed"`
		Leverage      struct {
			Value int `json:"value"`
		} `json:"leverage"`
	} `json:"position"`
}

// spotClearinghouseState is Hyperliquid's reply listing an account's spot balances.
type spotClearinghouseState struct {
	Balances []struct {
		Coin  string `json:"coin"`
		Total string `json:"total"`
		Hold  string `json:"hold"`
	} `json:"balances"`
}

// wireOrder is an order as Hyperliquid reports it in open orders and order history.
type wireOrder struct {
	Coin       string `json:"coin"`
	Side       string `json:"side"`
	LimitPx    string `json:"limitPx"`
	Sz         string `json:"sz"`
	Oid        int64  `json:"oid"`
	Timestamp  int64  `json:"timestamp"`
	OrigSz     string `json:"origSz"`
	Cloid      string `json:"cloid"`
	ReduceOnly bool   `json:"reduceOnly"`
	OrderType  string `json:"orderType"`
	Tif        string `json:"tif"`
	IsTrigger  bool   `json:"isTrigger"`
	TriggerPx  string `json:"triggerPx"`
}

// deref returns the text a pointer points to, or an empty string when there is none.
func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// subDecimal subtracts one number string from another and returns the result as text, or empty if either is bad.
func subDecimal(a, b string) string {
	x, err1 := strconv.ParseFloat(a, 64)
	y, err2 := strconv.ParseFloat(b, 64)
	if err1 != nil || err2 != nil {
		return ""
	}
	return formatFloat(x - y)
}

// tifFromWire turns Hyperliquid's order duration name into our shared order duration value.
func tifFromWire(s string) venue.TimeInForce {
	switch s {
	case "Ioc", "FrontendMarket":
		return venue.IOC
	case "Alo":
		return venue.ALO
	case "Gtc":
		return venue.GTC
	}
	return ""
}

// toOrder turns a Hyperliquid order into our shared order shape, working out its type, its trigger price and how much has filled.
func toOrder(u *universe, w wireOrder, status string) venue.Order {
	o := venue.Order{
		Venue:      venue.Hyperliquid,
		Symbol:     u.symbolForCoin(w.Coin),
		OrderID:    strconv.FormatInt(w.Oid, 10),
		ClientID:   w.Cloid,
		Side:       sideFromWire(w.Side),
		Type:       venue.LimitOrder,
		Price:      w.LimitPx,
		Size:       w.OrigSz,
		Status:     status,
		ReduceOnly: w.ReduceOnly,
		TIF:        tifFromWire(w.Tif),
		Time:       time.UnixMilli(w.Timestamp).UTC(),
	}
	if o.Size == "" {
		o.Size = w.Sz
	}
	if strings.Contains(strings.ToLower(w.OrderType), "market") || w.Tif == "FrontendMarket" {
		o.Type = venue.MarketOrder
	}
	if w.IsTrigger {
		o.TriggerPrice = w.TriggerPx
	}
	if strings.HasPrefix(w.OrderType, "Stop") {
		o.Type = venue.StopOrder
	}
	o.Filled = subDecimal(o.Size, w.Sz)
	return o
}

// AccountState fetches an account's balances, margin and positions from Hyperliquid in our shared shape.
func (c *Client) AccountState(ctx context.Context, account string) (venue.AccountState, error) {
	u, err := c.assets(ctx)
	if err != nil {
		return venue.AccountState{}, err
	}
	dexes := append([]string{""}, u.dexes...)
	perps := make([]clearinghouseState, len(dexes))
	var spot spotClearinghouseState
	g, gctx := errgroup.WithContext(ctx)
	for i, dex := range dexes {
		g.Go(func() error {
			return c.info(gctx, map[string]any{"type": "clearinghouseState", "user": account, "dex": dex}, &perps[i])
		})
	}
	g.Go(func() error {
		return c.info(gctx, map[string]any{"type": "spotClearinghouseState", "user": account}, &spot)
	})
	if err := g.Wait(); err != nil {
		return venue.AccountState{}, err
	}
	perp := perps[0]
	st := venue.AccountState{
		Venue:        venue.Hyperliquid,
		Account:      account,
		Equity:       perp.MarginSummary.AccountValue,
		MarginUsed:   perp.MarginSummary.TotalMarginUsed,
		Withdrawable: perp.Withdrawable,
		Balances:     []venue.Balance{},
		Positions:    []venue.Position{},
		Time:         time.UnixMilli(perp.Time).UTC(),
	}
	if perp.Time == 0 {
		st.Time = time.Now().UTC()
	}
	for _, b := range spot.Balances {
		st.Balances = append(st.Balances, venue.Balance{Asset: b.Coin, Total: b.Total, Available: subDecimal(b.Total, b.Hold)})
	}
	var positions []assetPosition
	for _, p := range perps {
		positions = append(positions, p.AssetPositions...)
	}
	for _, ap := range positions {
		p := ap.Position
		side, size := venue.Buy, p.Szi
		if strings.HasPrefix(p.Szi, "-") {
			side, size = venue.Sell, strings.TrimPrefix(p.Szi, "-")
		}
		pos := venue.Position{
			Venue:            venue.Hyperliquid,
			Symbol:           u.symbolForCoin(p.Coin),
			Side:             side,
			Size:             size,
			EntryPrice:       deref(p.EntryPx),
			LiquidationPrice: deref(p.LiquidationPx),
			UnrealizedPnl:    p.UnrealizedPnl,
			Margin:           p.MarginUsed,
		}
		if p.Leverage.Value > 0 {
			pos.Leverage = strconv.Itoa(p.Leverage.Value)
		}
		if sz, err := strconv.ParseFloat(size, 64); err == nil && sz != 0 {
			if v, err := strconv.ParseFloat(p.PositionValue, 64); err == nil {
				pos.MarkPrice = formatFloat(v / sz)
			}
		}
		st.Positions = append(st.Positions, pos)
	}
	return st, nil
}

// frontendOpenOrders fetches an account's open orders on the first perp dex, spot and every builder dex from Hyperliquid in its own format.
func (c *Client) frontendOpenOrders(ctx context.Context, account string, u *universe) ([]wireOrder, error) {
	dexes := append([]string{""}, u.dexes...)
	lists := make([][]wireOrder, len(dexes))
	g, gctx := errgroup.WithContext(ctx)
	for i, dex := range dexes {
		g.Go(func() error {
			return c.info(gctx, map[string]any{"type": "frontendOpenOrders", "user": account, "dex": dex}, &lists[i])
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return slices.Concat(lists...), nil
}

// OpenOrders lists an account's open orders on Hyperliquid in our shared shape.
func (c *Client) OpenOrders(ctx context.Context, account string) ([]venue.Order, error) {
	u, err := c.assets(ctx)
	if err != nil {
		return nil, err
	}
	raw, err := c.frontendOpenOrders(ctx, account, u)
	if err != nil {
		return nil, err
	}
	out := make([]venue.Order, len(raw))
	for i, w := range raw {
		out[i] = toOrder(u, w, "open")
	}
	return out, nil
}

// OrderHistory lists an account's past orders on Hyperliquid, keeping at most limit entries.
func (c *Client) OrderHistory(ctx context.Context, account string, limit int) ([]venue.Order, error) {
	u, err := c.assets(ctx)
	if err != nil {
		return nil, err
	}
	var raw []struct {
		Order           wireOrder `json:"order"`
		Status          string    `json:"status"`
		StatusTimestamp int64     `json:"statusTimestamp"`
	}
	if err := c.info(ctx, map[string]any{"type": "historicalOrders", "user": account}, &raw); err != nil {
		return nil, err
	}
	if limit > 0 && len(raw) > limit {
		raw = raw[:limit]
	}
	out := make([]venue.Order, len(raw))
	for i, h := range raw {
		out[i] = toOrder(u, h.Order, h.Status)
	}
	return out, nil
}

// Fills lists an account's executed trades on Hyperliquid, keeping at most limit entries.
func (c *Client) Fills(ctx context.Context, account string, limit int) ([]venue.Fill, error) {
	u, err := c.assets(ctx)
	if err != nil {
		return nil, err
	}
	var raw []struct {
		Coin string `json:"coin"`
		Px   string `json:"px"`
		Sz   string `json:"sz"`
		Side string `json:"side"`
		Time int64  `json:"time"`
		Oid  int64  `json:"oid"`
		Tid  int64  `json:"tid"`
		Fee  string `json:"fee"`
	}
	if err := c.info(ctx, map[string]any{"type": "userFills", "user": account}, &raw); err != nil {
		return nil, err
	}
	if limit > 0 && len(raw) > limit {
		raw = raw[:limit]
	}
	out := make([]venue.Fill, len(raw))
	for i, f := range raw {
		out[i] = venue.Fill{Venue: venue.Hyperliquid, Symbol: u.symbolForCoin(f.Coin), OrderID: strconv.FormatInt(f.Oid, 10), TradeID: strconv.FormatInt(f.Tid, 10), Side: sideFromWire(f.Side), Price: f.Px, Size: f.Sz, Fee: f.Fee, Time: time.UnixMilli(f.Time).UTC()}
	}
	return out, nil
}
