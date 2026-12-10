package hyperliquid

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strconv"
	"strings"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/signer"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// exchangeRequest is the signed body we send to Hyperliquid to trade or cancel.
type exchangeRequest struct {
	Action       any       `json:"action"`
	Nonce        int64     `json:"nonce"`
	Signature    signature `json:"signature"`
	VaultAddress *string   `json:"vaultAddress"`
	ExpiresAfter *int64    `json:"expiresAfter"`
}

// exchangeResponse is Hyperliquid's top-level reply to a trade request: ok or error, plus details.
type exchangeResponse struct {
	Status   string          `json:"status"`
	Response json.RawMessage `json:"response"`
}

// exchangeBody is the detail part of a successful trade reply, with one status per order.
type exchangeBody struct {
	Type string `json:"type"`
	Data *struct {
		Statuses []json.RawMessage `json:"statuses"`
	} `json:"data"`
}

// orderStatus is Hyperliquid's result for one order: resting on the book, filled, or rejected with a reason.
type orderStatus struct {
	Resting *struct {
		Oid   int64  `json:"oid"`
		Cloid string `json:"cloid"`
	} `json:"resting"`
	Filled *struct {
		TotalSz string `json:"totalSz"`
		AvgPx   string `json:"avgPx"`
		Oid     int64  `json:"oid"`
		Cloid   string `json:"cloid"`
	} `json:"filled"`
	Error string `json:"error"`
}

// leg is the result of one part of an order request, with any rejection reason and whether we understood it.
type leg struct {
	result venue.OrderResult
	reason string
	known  bool
}

// unconfirmed builds an error saying we cannot tell whether Hyperliquid carried out a trade request.
func unconfirmed(format string, args ...any) error {
	return fmt.Errorf("%w: hyperliquid /exchange: "+format, append([]any{venue.ErrUnconfirmed}, args...)...)
}

// exchange signs and sends a trade request for an account and returns the expected number of per-order results.
func (c *Client) exchange(ctx context.Context, account string, action any, want int) ([]json.RawMessage, error) {
	if account == "" {
		return nil, fmt.Errorf("%w: account required", venue.ErrInvalidOrder)
	}
	action, nonce, sig, err := c.signed(ctx, account, action)
	if err != nil {
		return nil, err
	}
	data, err := c.send(ctx, "/exchange", exchangeRequest{Action: action, Nonce: nonce, Signature: sig}, func(int) error { return venue.ErrUnconfirmed })
	if err != nil {
		return nil, err
	}
	var resp exchangeResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, unconfirmed("undecodable response")
	}
	switch resp.Status {
	case "ok":
	case "err":
		var msg string
		if json.Unmarshal(resp.Response, &msg) != nil || msg == "" {
			return nil, unconfirmed("undecodable error response")
		}
		return nil, fmt.Errorf("%w: hyperliquid: %s", venue.ErrRejected, msg)
	default:
		return nil, unconfirmed("unexpected status")
	}
	var body exchangeBody
	if err := json.Unmarshal(resp.Response, &body); err != nil {
		return nil, unconfirmed("undecodable response body")
	}
	if want == 0 {
		if body.Type != "default" {
			return nil, unconfirmed("unexpected response type")
		}
		return nil, nil
	}
	if body.Data == nil || len(body.Data.Statuses) != want {
		return nil, unconfirmed("expected %d statuses", want)
	}
	return body.Data.Statuses, nil
}

// signed has the action signed at a fresh nonce and returns the action as signed: an order first takes the account's
// builder fee; it takes one more nonce if the wallet saw the first used for another action, puts on the builder fee
// the wallet names once when the fee changed, and lowers the account's leverage to the business's cap, once per
// market, when the wallet asks for that first.
func (c *Client) signed(ctx context.Context, account string, action any) (any, int64, signature, error) {
	action, err := c.withBuilder(ctx, account, action)
	if err != nil {
		return nil, 0, signature{}, err
	}
	lowered := map[int]bool{}
	reused, rebuilt := false, false
	for {
		nonce := c.nextNonce()
		sig, err := c.signL1Action(ctx, account, action, nonce)
		var above signer.LeverageAboveCapError
		var builder signer.BuilderFeeMismatchError
		switch {
		case err == nil:
			return action, nonce, sig, nil
		case errors.Is(err, signer.ErrNonceReused) && !reused:
			reused = true
		case errors.Is(err, signer.ErrNonceReused):
			return nil, 0, signature{}, fmt.Errorf("%w: %v", venue.ErrUpstream, err)
		case errors.As(err, &builder) && !rebuilt:
			rebuilt = true
			if action, err = setBuilder(action, builder.Want); err != nil {
				return nil, 0, signature{}, err
			}
		case errors.As(err, &builder):
			return nil, 0, signature{}, fmt.Errorf("%w: %v", venue.ErrUpstream, err)
		case errors.As(err, &above) && !lowered[above.Asset]:
			lowered[above.Asset] = true
			if err := c.lowerLeverage(ctx, account, above); err != nil {
				return nil, 0, signature{}, err
			}
		case errors.As(err, &above):
			return nil, 0, signature{}, aboveCap(above)
		default:
			return nil, 0, signature{}, err
		}
	}
}

// withBuilder puts the account's builder fee on an order action when the signer knows it; other actions are unchanged.
func (c *Client) withBuilder(ctx context.Context, account string, action any) (any, error) {
	src, ok := c.signer.(signer.BuilderSource)
	if _, order := action.(orderAction); !ok || !order {
		return action, nil
	}
	fee, err := src.BuilderFor(ctx, account)
	if err != nil {
		return nil, err
	}
	return setBuilder(action, fee)
}

// setBuilder returns an order action carrying fee as its builder, or none when fee is nil; it refuses any other action.
func setBuilder(action any, fee *signer.BuilderFee) (any, error) {
	a, ok := action.(orderAction)
	if !ok {
		return nil, fmt.Errorf("%w: the wallet asked for a builder fee on an action that is not an order", venue.ErrUpstream)
	}
	a.Builder = nil
	if fee != nil {
		a.Builder = &builderWire{Address: strings.ToLower(fee.Address), Fee: fee.Fee}
	}
	return a, nil
}

// aboveCap is the transient refusal the caller sees when leverage could not be brought under the business's cap; the order was not sent.
func aboveCap(above signer.LeverageAboveCapError) error {
	return venue.Refusal{Status: http.StatusUnprocessableEntity, Code: signer.CodeLeverageAboveCap, Message: above.Message, Transient: true}
}

// lowerLeverage sets the account's leverage on the refused market to the business's cap, keeping its margin mode; an
// unknown outcome is reported as an upstream error because the order itself was never sent.
func (c *Client) lowerLeverage(ctx context.Context, account string, above signer.LeverageAboveCapError) error {
	if above.Cap < 1 {
		return aboveCap(above)
	}
	a, err := c.assetByIndex(ctx, above.Asset)
	if err != nil {
		return err
	}
	_, isCross, err := c.activeLeverage(ctx, account, a)
	if err != nil {
		return err
	}
	return c.leverageBeforeOrder(ctx, account, a, min(above.Cap, a.MaxLeverage), isCross)
}

// activeLeverage reads the leverage an account has set on a perp and whether it is cross margin; a market that trades on isolated margin only is never cross.
func (c *Client) activeLeverage(ctx context.Context, account string, a asset) (int, bool, error) {
	var data struct {
		Leverage struct {
			Type  string `json:"type"`
			Value int    `json:"value"`
		} `json:"leverage"`
	}
	if err := c.info(ctx, map[string]any{"type": "activeAssetData", "user": account, "coin": a.Coin}, &data); err != nil {
		return 0, false, err
	}
	return data.Leverage.Value, data.Leverage.Type != "isolated" && !a.Isolated, nil
}

// leverageBeforeOrder sets the account's leverage on a market before an order is sent, reporting an unknown outcome as an upstream error because the order itself was never sent.
func (c *Client) leverageBeforeOrder(ctx context.Context, account string, a asset, leverage int, isCross bool) error {
	if err := c.UpdateLeverage(ctx, account, a.Symbol, leverage, isCross); err != nil {
		if errors.Is(err, venue.ErrUnconfirmed) {
			return fmt.Errorf("%w: setting leverage on %s had an unknown outcome; the order was not sent", venue.ErrUpstream, a.Symbol)
		}
		return err
	}
	return nil
}

// orderLeverage applies the leverage an order asks for, keeping the account's margin mode on that market; it sends nothing when the account already has it, so a retried order sets it once.
func (c *Client) orderLeverage(ctx context.Context, account string, a asset, requested string) error {
	if requested == "" {
		return nil
	}
	if a.Spot {
		return fmt.Errorf("%w: leverage on spot market %s", venue.ErrUnsupported, a.Symbol)
	}
	leverage, err := strconv.Atoi(requested)
	if err != nil || leverage < 1 || leverage > a.MaxLeverage {
		return fmt.Errorf("%w: leverage must be a whole number from 1 to %d for %s", venue.ErrInvalidOrder, a.MaxLeverage, a.Symbol)
	}
	current, isCross, err := c.activeLeverage(ctx, account, a)
	if err != nil {
		return err
	}
	if current == leverage {
		return nil
	}
	return c.leverageBeforeOrder(ctx, account, a, leverage, isCross)
}

// parseLeg reads Hyperliquid's result for one order or cancel into our shared result shape.
func parseLeg(raw json.RawMessage, symbol string) leg {
	l := leg{result: venue.OrderResult{Venue: venue.Hyperliquid, Symbol: symbol}, known: true}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		switch s {
		case "success":
			l.result.Status = venue.StatusCancelled
		case "waitingForFill", "waitingForTrigger":
			l.result.Status = venue.StatusPending
		default:
			l.known = false
		}
		return l
	}
	var os orderStatus
	if json.Unmarshal(raw, &os) != nil {
		l.known = false
		return l
	}
	switch {
	case os.Error != "":
		l.result.Status, l.reason = venue.StatusRejected, os.Error
	case os.Filled != nil:
		l.result.Status, l.result.OrderID, l.result.ClientID, l.result.Filled, l.result.FilledAvg = venue.StatusFilled, strconv.FormatInt(os.Filled.Oid, 10), os.Filled.Cloid, os.Filled.TotalSz, os.Filled.AvgPx
	case os.Resting != nil:
		l.result.Status, l.result.OrderID, l.result.ClientID = venue.StatusOpen, strconv.FormatInt(os.Resting.Oid, 10), os.Resting.Cloid
	default:
		l.known = false
	}
	return l
}

// legsOutcome combines the results of a main order and its attached orders, reporting any rejected or unclear parts.
func legsOutcome(statuses []json.RawMessage, names []string, symbol string) (venue.OrderResult, error) {
	parent := parseLeg(statuses[0], symbol)
	var rejected, unknown []string
	for i, raw := range statuses {
		l := parent
		if i > 0 {
			l = parseLeg(raw, symbol)
		}
		switch {
		case !l.known:
			unknown = append(unknown, names[i])
		case l.result.Status == venue.StatusRejected:
			rejected = append(rejected, names[i]+": "+l.reason)
		}
	}
	placed := ""
	if parent.result.OrderID != "" {
		placed = fmt.Sprintf(" (order oid %s %s)", parent.result.OrderID, parent.result.Status)
	}
	switch {
	case len(rejected) > 0:
		return parent.result, fmt.Errorf("%w: hyperliquid rejected %s%s", venue.ErrRejected, strings.Join(rejected, "; "), placed)
	case len(unknown) > 0:
		return parent.result, unconfirmed("unrecognised status for %s%s", strings.Join(unknown, ", "), placed)
	}
	return parent.result, nil
}

// tifToWire turns our order duration value into Hyperliquid's name for it, defaulting to good-till-cancelled.
func tifToWire(t venue.TimeInForce) (string, error) {
	switch t {
	case "", venue.GTC:
		return "Gtc", nil
	case venue.IOC:
		return "Ioc", nil
	case venue.ALO:
		return "Alo", nil
	}
	return "", fmt.Errorf("%w: unsupported tif %q", venue.ErrInvalidOrder, t)
}

// Mid returns the current middle price of the market named by our symbol or Hyperliquid's coin, so other venues can
// check their quotes against an independent price; a delisted market has none and answers ErrNotFound.
func (c *Client) Mid(ctx context.Context, symbol string) (*big.Rat, error) {
	a, err := c.resolve(ctx, symbol)
	if err != nil {
		return nil, err
	}
	if a.Delisted {
		return nil, fmt.Errorf("%w: hyperliquid %s is delisted", venue.ErrNotFound, a.Symbol)
	}
	return c.midPrice(ctx, a)
}

// midPrice fetches the current middle price for a market.
func (c *Client) midPrice(ctx context.Context, a asset) (*big.Rat, error) {
	var mids map[string]string
	if err := c.info(ctx, map[string]any{"type": "allMids", "dex": a.Dex}, &mids); err != nil {
		return nil, err
	}
	px, ok := mids[a.Coin]
	if !ok {
		return nil, fmt.Errorf("%w: no mid price for %s", venue.ErrNotFound, a.Symbol)
	}
	mid, err := parsePositive(px, "mid")
	if err != nil {
		return nil, fmt.Errorf("%w: hyperliquid mid price for %s", venue.ErrUpstream, a.Symbol)
	}
	return mid, nil
}

// slippageOf reads the requested slippage, using the maximum when none is given and rejecting values above it.
func (c *Client) slippageOf(s string) (*big.Rat, error) {
	if s == "" {
		return c.maxSlippage, nil
	}
	v, err := parseRat(s, "slippage")
	if err != nil {
		return nil, err
	}
	if v.Cmp(c.maxSlippage) > 0 {
		return nil, fmt.Errorf("%w: slippage must not exceed %s", venue.ErrInvalidOrder, ratString(c.maxSlippage))
	}
	return v, nil
}

// triggerOrder builds a take-profit or stop-loss order that closes the position at market once a price is hit; stopOrder reuses it for a standalone stop.
func triggerOrder(a asset, isBuy bool, size, trigger, tpsl string, slippage *big.Rat) (orderWire, error) {
	px, triggerPx, err := priceToWire(trigger, tpsl, a)
	if err != nil {
		return orderWire{}, err
	}
	limitPx := ratString(slippagePrice(px, isBuy, slippage, a))
	return orderWire{Asset: a.Index, IsBuy: isBuy, Price: limitPx, Size: size, ReduceOnly: true, OrderType: orderTypeWire{Trigger: &triggerWire{IsMarket: true, TriggerPx: triggerPx, Tpsl: tpsl}}}, nil
}

// stopOrder turns main into a stop that waits for the request's trigger price: a stop limit at the request's price, or without one a stop market whose limit is the trigger moved by the slippage.
func stopOrder(a asset, main orderWire, req venue.PlaceOrderRequest, slippage *big.Rat) (orderWire, error) {
	if req.TriggerPrice == "" {
		return orderWire{}, fmt.Errorf("%w: a stop order requires triggerPrice", venue.ErrInvalidOrder)
	}
	if req.TakeProfit != "" || req.StopLoss != "" {
		return orderWire{}, fmt.Errorf("%w: a stop order takes no takeProfit or stopLoss", venue.ErrInvalidOrder)
	}
	w, err := triggerOrder(a, main.IsBuy, main.Size, req.TriggerPrice, "sl", slippage)
	if err != nil {
		return orderWire{}, err
	}
	w.ReduceOnly, w.Cloid = main.ReduceOnly, main.Cloid
	if req.Price != "" {
		if _, w.Price, err = priceToWire(req.Price, "price", a); err != nil {
			return orderWire{}, err
		}
		w.OrderType.Trigger.IsMarket = false
	}
	return w, nil
}

// builtOrder is a ready-to-send order request with its market and the names of each part.
type builtOrder struct {
	asset  asset
	action orderAction
	legs   []string
}

// buildOrder checks a place-order request and turns it into a Hyperliquid order with any take-profit and stop-loss parts.
func (c *Client) buildOrder(ctx context.Context, req venue.PlaceOrderRequest) (builtOrder, error) {
	isBuy := req.Side == venue.Buy
	if !isBuy && req.Side != venue.Sell {
		return builtOrder{}, fmt.Errorf("%w: side must be buy or sell", venue.ErrInvalidOrder)
	}
	a, err := c.resolve(ctx, req.Symbol)
	if err != nil {
		return builtOrder{}, err
	}
	size, err := sizeToWire(req.Size, a)
	if err != nil {
		return builtOrder{}, err
	}
	slippage, err := c.slippageOf(req.Slippage)
	if err != nil {
		return builtOrder{}, err
	}
	main := orderWire{Asset: a.Index, IsBuy: isBuy, Size: size, ReduceOnly: req.ReduceOnly, Cloid: toCloid(req.ClientID)}
	switch req.Type {
	case venue.MarketOrder:
		mid, err := c.midPrice(ctx, a)
		if err != nil {
			return builtOrder{}, err
		}
		main.Price = ratString(slippagePrice(mid, isBuy, slippage, a))
		main.OrderType.Limit = &limitWire{Tif: "Ioc"}
	case venue.LimitOrder, "":
		if req.Price == "" {
			return builtOrder{}, fmt.Errorf("%w: limit order requires price", venue.ErrInvalidOrder)
		}
		if _, main.Price, err = priceToWire(req.Price, "price", a); err != nil {
			return builtOrder{}, err
		}
		tif, err := tifToWire(req.TIF)
		if err != nil {
			return builtOrder{}, err
		}
		main.OrderType.Limit = &limitWire{Tif: tif}
	case venue.StopOrder:
		if main, err = stopOrder(a, main, req, slippage); err != nil {
			return builtOrder{}, err
		}
	default:
		return builtOrder{}, fmt.Errorf("%w: unsupported order type %q", venue.ErrInvalidOrder, req.Type)
	}
	b := builtOrder{asset: a, action: orderAction{Type: "order", Orders: []orderWire{main}, Grouping: "na"}, legs: []string{"order"}}
	for _, t := range []struct{ px, kind, name string }{{req.TakeProfit, "tp", "takeProfit"}, {req.StopLoss, "sl", "stopLoss"}} {
		if t.px == "" {
			continue
		}
		w, err := triggerOrder(a, !isBuy, size, t.px, t.kind, slippage)
		if err != nil {
			return builtOrder{}, err
		}
		b.action.Orders = append(b.action.Orders, w)
		b.action.Grouping = "normalTpsl"
		b.legs = append(b.legs, t.name)
	}
	return b, nil
}

// PlaceOrder sets the leverage the order asks for, sends the order to Hyperliquid and returns what happened, keeping our order ID even on failure.
func (c *Client) PlaceOrder(ctx context.Context, req venue.PlaceOrderRequest) (venue.OrderResult, error) {
	b, err := c.buildOrder(ctx, req)
	if err != nil {
		return venue.OrderResult{}, err
	}
	if err := c.orderLeverage(ctx, req.Account, b.asset, req.Leverage); err != nil {
		return venue.OrderResult{}, err
	}
	statuses, err := c.exchange(ctx, req.Account, b.action, len(b.action.Orders))
	if err != nil {
		return venue.OrderResult{Venue: venue.Hyperliquid, Symbol: b.asset.Symbol, ClientID: b.action.Orders[0].Cloid}, err
	}
	res, err := legsOutcome(statuses, b.legs, b.asset.Symbol)
	if res.ClientID == "" {
		res.ClientID = b.action.Orders[0].Cloid
	}
	return res, err
}

// SpendUSD returns the most USD an order can move, its size times its limit price or a market order's worst price after slippage, so a perp counts its full position size whatever the leverage; a reduce-only order and a spot sell spend nothing.
func (c *Client) SpendUSD(ctx context.Context, req venue.PlaceOrderRequest) (string, error) {
	if req.ReduceOnly {
		return "0", nil
	}
	b, err := c.buildOrder(ctx, req)
	if err != nil {
		return "", err
	}
	if b.asset.Spot && req.Side == venue.Sell {
		return "0", nil
	}
	main := b.action.Orders[0]
	size, err := parsePositive(main.Size, "size")
	if err != nil {
		return "", err
	}
	price, err := parsePositive(main.Price, "price")
	if err != nil {
		return "", err
	}
	return ratString(size.Mul(size, price)), nil
}

// Quote estimates the average price and price impact of an order by walking the current order book.
func (c *Client) Quote(ctx context.Context, req venue.PlaceOrderRequest) (venue.Quote, error) {
	size, err := parsePositive(req.Size, "size")
	if err != nil {
		return venue.Quote{}, err
	}
	book, err := c.OrderBook(ctx, req.Symbol, 0)
	if err != nil {
		return venue.Quote{}, err
	}
	levels := book.Asks
	if req.Side == venue.Sell {
		levels = book.Bids
	}
	if len(levels) == 0 {
		return venue.Quote{}, fmt.Errorf("%w: empty book for %s", venue.ErrNotFound, book.Symbol)
	}
	remaining, notional := new(big.Rat).Set(size), new(big.Rat)
	var best *big.Rat
	for _, l := range levels {
		px, errPx := parsePositive(l.Price, "price")
		sz, errSz := parsePositive(l.Size, "size")
		if errPx != nil || errSz != nil {
			return venue.Quote{}, fmt.Errorf("%w: hyperliquid book level for %s", venue.ErrUpstream, book.Symbol)
		}
		if best == nil {
			best = px
		}
		take := sz
		if remaining.Cmp(sz) < 0 {
			take = remaining
		}
		notional.Add(notional, new(big.Rat).Mul(take, px))
		remaining = new(big.Rat).Sub(remaining, take)
		if remaining.Sign() == 0 {
			break
		}
	}
	if remaining.Sign() > 0 {
		return venue.Quote{}, fmt.Errorf("%w: insufficient liquidity in top %d levels for %s", venue.ErrInvalidOrder, len(levels), book.Symbol)
	}
	avg := new(big.Rat).Quo(notional, size)
	impact := new(big.Rat).Quo(new(big.Rat).Abs(new(big.Rat).Sub(avg, best)), best)
	q := venue.Quote{Venue: venue.Hyperliquid, Symbol: book.Symbol, Side: req.Side, Price: ratString(avg), PriceImpact: ratString(impact)}
	if req.Side == venue.Sell {
		q.InAmount, q.OutAmount = ratString(size), ratString(notional)
	} else {
		q.InAmount, q.OutAmount = ratString(notional), ratString(size)
	}
	return q, nil
}

// CancelOrder cancels one order by its Hyperliquid order number or by our own order ID.
func (c *Client) CancelOrder(ctx context.Context, req venue.CancelOrderRequest) (venue.OrderResult, error) {
	a, err := c.resolve(ctx, req.Symbol)
	if err != nil {
		return venue.OrderResult{}, err
	}
	var action any
	switch {
	case req.OrderID != "":
		oid, err := strconv.ParseInt(req.OrderID, 10, 64)
		if err != nil || len(req.OrderID) > maxNumericLen {
			return venue.OrderResult{}, fmt.Errorf("%w: invalid order id", venue.ErrInvalidOrder)
		}
		action = cancelAction{Type: "cancel", Cancels: []cancelWire{{Asset: a.Index, Oid: oid}}}
	case req.ClientID != "":
		action = cancelByCloidAction{Type: "cancelByCloid", Cancels: []cancelByCloidWire{{Asset: a.Index, Cloid: toCloid(req.ClientID)}}}
	default:
		return venue.OrderResult{}, fmt.Errorf("%w: order id or client id required", venue.ErrInvalidOrder)
	}
	statuses, err := c.exchange(ctx, req.Account, action, 1)
	if err != nil {
		return venue.OrderResult{}, err
	}
	res, err := legsOutcome(statuses, []string{"cancel"}, a.Symbol)
	res.OrderID, res.ClientID = req.OrderID, req.ClientID
	return res, err
}

// CancelAll cancels every open order for an account, or only those in one market when a symbol is given.
func (c *Client) CancelAll(ctx context.Context, account, symbol string) ([]venue.OrderResult, error) {
	u, err := c.assets(ctx)
	if err != nil {
		return nil, err
	}
	open, err := c.frontendOpenOrders(ctx, account, u)
	if err != nil {
		return nil, err
	}
	var cancels []cancelWire
	var symbols []string
	for _, o := range open {
		a, ok := u.byCoin[o.Coin]
		if !ok || (symbol != "" && a.Symbol != symbol && a.Coin != symbol) {
			continue
		}
		cancels = append(cancels, cancelWire{Asset: a.Index, Oid: o.Oid})
		symbols = append(symbols, a.Symbol)
	}
	if len(cancels) == 0 {
		return []venue.OrderResult{}, nil
	}
	statuses, err := c.exchange(ctx, account, cancelAction{Type: "cancel", Cancels: cancels}, len(cancels))
	if err != nil {
		return nil, err
	}
	out := make([]venue.OrderResult, len(cancels))
	var errs []error
	for i, cw := range cancels {
		oid := strconv.FormatInt(cw.Oid, 10)
		res, err := legsOutcome(statuses[i:i+1], []string{"cancel oid " + oid}, symbols[i])
		res.OrderID = oid
		out[i] = res
		errs = append(errs, err)
	}
	return out, errors.Join(errs...)
}

// UpdateLeverage changes the leverage and margin mode for an account in one futures market.
func (c *Client) UpdateLeverage(ctx context.Context, account, symbol string, leverage int, isCross bool) error {
	a, err := c.resolve(ctx, symbol)
	if err != nil {
		return err
	}
	if a.Spot {
		return fmt.Errorf("%w: leverage on spot market", venue.ErrUnsupported)
	}
	if leverage < 1 || leverage > a.MaxLeverage {
		return fmt.Errorf("%w: leverage must be between 1 and %d for %s", venue.ErrInvalidOrder, a.MaxLeverage, a.Symbol)
	}
	_, err = c.exchange(ctx, account, updateLeverageAction{Type: "updateLeverage", Asset: a.Index, IsCross: isCross, Leverage: leverage}, 0)
	return err
}

// modifyWire is one order change in a batchModify action: the order number it replaces and the whole new order.
type modifyWire struct {
	Oid   int64     `json:"oid" msgpack:"oid"`
	Order orderWire `json:"order" msgpack:"order"`
}

// batchModifyAction is the request that replaces open orders in place; Hyperliquid answers one status per change.
type batchModifyAction struct {
	Type     string       `json:"type" msgpack:"type"`
	Modifies []modifyWire `json:"modifies" msgpack:"modifies"`
}

// openOrder finds an account's open order on a market's dex by its order number or our own order ID.
func (c *Client) openOrder(ctx context.Context, account string, a asset, orderID, clientID string) (wireOrder, error) {
	var open []wireOrder
	if err := c.info(ctx, map[string]any{"type": "frontendOpenOrders", "user": account, "dex": a.Dex}, &open); err != nil {
		return wireOrder{}, err
	}
	cloid := toCloid(clientID)
	for _, o := range open {
		if o.Coin == a.Coin && ((orderID != "" && strconv.FormatInt(o.Oid, 10) == orderID) || (orderID == "" && cloid != "" && strings.EqualFold(o.Cloid, cloid))) {
			return o, nil
		}
	}
	return wireOrder{}, fmt.Errorf("%w: no open order %s on %s", venue.ErrNotFound, cmp.Or(orderID, clientID), a.Symbol)
}

// modifiedOrder builds the whole new order for a change: the open order as it stands with the requested price, size or trigger price put in; a stop market whose trigger moves gets its limit moved with it.
func (c *Client) modifiedOrder(a asset, o wireOrder, req venue.ModifyOrderRequest) (orderWire, error) {
	w := orderWire{Asset: a.Index, IsBuy: o.Side == "B", Price: o.LimitPx, Size: o.Sz, ReduceOnly: o.ReduceOnly, Cloid: o.Cloid}
	var err error
	if req.Size != "" {
		if w.Size, err = sizeToWire(req.Size, a); err != nil {
			return orderWire{}, err
		}
	}
	if !o.IsTrigger {
		if req.TriggerPrice != "" {
			return orderWire{}, fmt.Errorf("%w: order %d has no trigger price to change", venue.ErrInvalidOrder, o.Oid)
		}
		tif, err := tifToWire(tifFromWire(o.Tif))
		if err != nil {
			return orderWire{}, err
		}
		w.OrderType.Limit = &limitWire{Tif: tif}
		if req.Price != "" {
			_, w.Price, err = priceToWire(req.Price, "price", a)
		}
		return w, err
	}
	tpsl := "sl"
	if strings.Contains(o.OrderType, "Take Profit") {
		tpsl = "tp"
	}
	isMarket := strings.Contains(o.OrderType, "Market")
	trigger := cmp.Or(req.TriggerPrice, o.TriggerPx)
	if isMarket && req.TriggerPrice != "" && req.Price == "" {
		t, err := triggerOrder(a, w.IsBuy, w.Size, trigger, tpsl, c.maxSlippage)
		if err != nil {
			return orderWire{}, err
		}
		w.Price, w.OrderType = t.Price, t.OrderType
		return w, nil
	}
	if req.Price != "" {
		if _, w.Price, err = priceToWire(req.Price, "price", a); err != nil {
			return orderWire{}, err
		}
	}
	if _, trigger, err = priceToWire(trigger, "triggerPrice", a); err != nil {
		return orderWire{}, err
	}
	w.OrderType.Trigger = &triggerWire{IsMarket: isMarket, TriggerPx: trigger, Tpsl: tpsl}
	return w, nil
}

// amendedOrder describes the new order of a change as a new order would be placed: a limit at its price, or a stop at its trigger with a limit price unless it trades at market.
func amendedOrder(req venue.ModifyOrderRequest, w orderWire) venue.PlaceOrderRequest {
	side := venue.Sell
	if w.IsBuy {
		side = venue.Buy
	}
	out := venue.PlaceOrderRequest{Account: req.Account, Symbol: req.Symbol, Side: side, Size: w.Size, ReduceOnly: w.ReduceOnly}
	if t := w.OrderType.Trigger; t != nil {
		out.Type, out.TriggerPrice = venue.StopOrder, t.TriggerPx
		if !t.IsMarket {
			out.Price = w.Price
		}
		return out
	}
	out.Type, out.Price = venue.LimitOrder, w.Price
	if w.OrderType.Limit != nil {
		out.TIF = tifFromWire(w.OrderType.Limit.Tif)
	}
	return out
}

// ModifyOrder changes an open order's price, size or trigger price in place with Hyperliquid's batchModify, keeping its side, market, margin and our order ID; admit checks the new order first, and the wallet refuses a change that grows the order or moves it to another market or side while a builder fee is due.
func (c *Client) ModifyOrder(ctx context.Context, req venue.ModifyOrderRequest, admit venue.AdmitFunc) (venue.OrderResult, error) {
	if req.Price == "" && req.Size == "" && req.TriggerPrice == "" {
		return venue.OrderResult{}, fmt.Errorf("%w: give a new price, size or triggerPrice", venue.ErrInvalidOrder)
	}
	a, err := c.resolve(ctx, req.Symbol)
	if err != nil {
		return venue.OrderResult{}, err
	}
	o, err := c.openOrder(ctx, req.Account, a, req.OrderID, req.ClientID)
	if err != nil {
		return venue.OrderResult{}, err
	}
	w, err := c.modifiedOrder(a, o, req)
	if err != nil {
		return venue.OrderResult{}, err
	}
	if admit != nil {
		if err := admit(amendedOrder(req, w)); err != nil {
			return venue.OrderResult{}, err
		}
	}
	statuses, err := c.exchange(ctx, req.Account, batchModifyAction{Type: "batchModify", Modifies: []modifyWire{{Oid: o.Oid, Order: w}}}, 1)
	if err != nil {
		return venue.OrderResult{Venue: venue.Hyperliquid, Symbol: a.Symbol, OrderID: strconv.FormatInt(o.Oid, 10), ClientID: o.Cloid}, err
	}
	res, err := legsOutcome(statuses, []string{"modify"}, a.Symbol)
	res.OrderID = cmp.Or(res.OrderID, strconv.FormatInt(o.Oid, 10))
	res.ClientID = cmp.Or(res.ClientID, o.Cloid)
	return res, err
}

// This line makes the build fail if Client stops being able to change open orders.
var _ venue.Modifier = (*Client)(nil)
