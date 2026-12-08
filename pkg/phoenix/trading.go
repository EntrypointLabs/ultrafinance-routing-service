package phoenix

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/signer"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// These are fixed values used when building orders and reporting their status.
const (
	quoteLotDecimals   = 6
	statusSubmitted    = "submitted"
	statusCancelSubmit = "cancel_submitted"
	directionGreater   = "greater_than"
	directionLess      = "less_than"
)

// limitWithConditionalsPath builds a limit order with its take-profit and stop-loss in one instruction; it answers
// with a bare list of instructions.
const limitWithConditionalsPath = "/v1/ix/place-isolated-limit-order-with-conditionals"

// minTargetLeverage is the smallest leverage an order may ask for.
var minTargetLeverage = big.NewRat(1, 10_000)

// bookSide returns the side of the book an order would trade against and its best price.
func bookSide(ob orderbookView, side venue.Side) ([][]json.Number, *big.Rat, error) {
	levels := ob.Asks
	if side == venue.Sell {
		levels = ob.Bids
	}
	if len(levels) == 0 || len(levels[0]) < 2 {
		return nil, nil, fmt.Errorf("%w: phoenix %s book side empty", venue.ErrInvalidOrder, ob.Symbol)
	}
	best, ok := new(big.Rat).SetString(levels[0][0].String())
	if !ok || best.Sign() <= 0 {
		return nil, nil, fmt.Errorf("%w: phoenix %s best price invalid", venue.ErrUpstream, ob.Symbol)
	}
	return levels, best, nil
}

// Quote estimates the average price, cost, price impact and fee of an order by walking the book.
func (c *Client) Quote(ctx context.Context, req venue.PlaceOrderRequest) (venue.Quote, error) {
	size, err := parsePositive("size", req.Size)
	if err != nil {
		return venue.Quote{}, err
	}
	if _, err := toSide(req.Side); err != nil {
		return venue.Quote{}, err
	}
	ob, err := c.orderbook(ctx, req.Symbol)
	if err != nil {
		return venue.Quote{}, err
	}
	levels, best, err := bookSide(ob, req.Side)
	if err != nil {
		return venue.Quote{}, err
	}
	remaining := new(big.Rat).Set(size)
	notional := new(big.Rat)
	for _, l := range levels {
		if remaining.Sign() == 0 || len(l) < 2 {
			break
		}
		px, ok1 := new(big.Rat).SetString(l[0].String())
		qty, ok2 := new(big.Rat).SetString(l[1].String())
		if !ok1 || !ok2 {
			continue
		}
		take := qty
		if remaining.Cmp(qty) < 0 {
			take = remaining
		}
		notional.Add(notional, new(big.Rat).Mul(take, px))
		remaining = new(big.Rat).Sub(remaining, take)
	}
	if remaining.Sign() > 0 {
		return venue.Quote{}, fmt.Errorf("%w: phoenix %s insufficient liquidity for size %s", venue.ErrInvalidOrder, ob.Symbol, ratString(size))
	}
	avg := new(big.Rat).Quo(notional, size)
	impact := new(big.Rat).Quo(new(big.Rat).Sub(avg, best), best)
	impact.Abs(impact)
	q := venue.Quote{
		Venue:       venue.Phoenix,
		Symbol:      ob.Symbol,
		Side:        req.Side,
		InAmount:    ratString(size),
		OutAmount:   ratString(notional),
		Price:       ratString(avg),
		PriceImpact: ratString(impact),
	}
	if req.Side == venue.Buy {
		q.InAmount, q.OutAmount = q.OutAmount, q.InAmount
	}
	if m, err := c.MarketConfig(ctx, req.Symbol); err == nil {
		if fee, ok := new(big.Rat).SetString(m.TakerFee.String()); ok {
			q.Fee = ratString(fee.Mul(fee, notional))
		}
	}
	return q, nil
}

// decimalNumber checks that a value is a positive number and returns it in JSON number form.
func decimalNumber(field, s string) (*json.Number, error) {
	v, err := parsePositive(field, s)
	if err != nil {
		return nil, err
	}
	n := json.Number(ratString(v))
	return &n, nil
}

// buildPlaceBody checks an order request and builds the Phoenix request body and endpoint for it.
func (c *Client) buildPlaceBody(req venue.PlaceOrderRequest) (placeOrderBody, string, error) {
	side, err := toSide(req.Side)
	if err != nil {
		return placeOrderBody{}, "", err
	}
	if req.Account == "" || req.Symbol == "" {
		return placeOrderBody{}, "", fmt.Errorf("%w: account and symbol required", venue.ErrInvalidOrder)
	}
	qty, err := decimalNumber("size", req.Size)
	if err != nil {
		return placeOrderBody{}, "", err
	}
	pda := c.cfg.TraderPDAIndex
	body := placeOrderBody{
		Authority: req.Account,
		Symbol:    baseSymbol(req.Symbol),
		Side:      side,
		PDAIndex:  &pda,
		Quantity:  *qty,
	}
	if req.ReduceOnly {
		t := true
		body.IsReduceOnly = &t
	}
	if body.TargetLeverage, err = c.targetLeverage(req.Leverage); err != nil {
		return placeOrderBody{}, "", err
	}
	for _, leg := range [][2]string{{"takeProfit", req.TakeProfit}, {"stopLoss", req.StopLoss}} {
		if leg[1] == "" {
			continue
		}
		if _, err := decimalNumber(leg[0], leg[1]); err != nil {
			return placeOrderBody{}, "", err
		}
	}
	bracket := req.TakeProfit != "" || req.StopLoss != ""
	switch req.Type {
	case venue.LimitOrder:
		if body.Price, err = decimalNumber("price", req.Price); err != nil {
			return placeOrderBody{}, "", err
		}
		switch req.TIF {
		case "", venue.GTC:
		case venue.ALO:
			t := true
			body.IsPostOnly = &t
		default:
			return placeOrderBody{}, "", fmt.Errorf("%w: phoenix limit tif %q", venue.ErrUnsupported, req.TIF)
		}
		if !bracket {
			return body, "/v1/ix/place-isolated-limit-order-enhanced", nil
		}
		if req.ReduceOnly {
			return placeOrderBody{}, "", fmt.Errorf("%w: phoenix cannot attach a take-profit or stop-loss to a reduce-only limit order", venue.ErrInvalidOrder)
		}
		return body, limitWithConditionalsPath, nil
	case venue.MarketOrder:
		return body, "/v1/ix/place-isolated-market-order-enhanced", nil
	}
	return placeOrderBody{}, "", fmt.Errorf("%w: order type %q", venue.ErrInvalidOrder, req.Type)
}

// slippage returns the allowed price slippage for an order, using the default and refusing anything over the max.
func (c *Client) slippage(requested string) (*big.Rat, error) {
	maxSlip, ok := parseDecimal(c.cfg.MaxSlippage)
	if !ok || maxSlip.Sign() <= 0 || maxSlip.Cmp(big.NewRat(1, 1)) >= 0 {
		return nil, fmt.Errorf("%w: phoenix max slippage must be in (0,1)", venue.ErrNotConfigured)
	}
	v, ok := parseDecimal(cmp.Or(strings.TrimSpace(requested), c.cfg.DefaultSlippage))
	if !ok || v.Sign() < 0 {
		return nil, fmt.Errorf("%w: slippage must be a non-negative decimal of at most %d characters", venue.ErrInvalidOrder, maxNumericLen)
	}
	if v.Cmp(maxSlip) > 0 {
		return nil, fmt.Errorf("%w: slippage %s exceeds max %s", venue.ErrInvalidOrder, ratString(v), ratString(maxSlip))
	}
	return v, nil
}

// marketPriceBound works out the worst price a market order may fill at, from the best price and slippage.
func (c *Client) marketPriceBound(ctx context.Context, req venue.PlaceOrderRequest, m MarketConfig) (uint64, error) {
	slip, err := c.slippage(req.Slippage)
	if err != nil {
		return 0, err
	}
	ob, err := c.orderbook(ctx, req.Symbol)
	if err != nil {
		return 0, err
	}
	_, best, err := bookSide(ob, req.Side)
	if err != nil {
		return 0, err
	}
	return priceBoundTicks(best, slip, req.Side, m)
}

// tickSize returns the market's tick size in quote lots per base unit, refusing a tick that is not a positive integer.
func tickSize(m MarketConfig) (*big.Int, error) {
	tick, ok := new(big.Int).SetString(m.TickSize.String(), 10)
	if !ok || tick.Sign() <= 0 {
		return nil, fmt.Errorf("%w: phoenix %s tick size invalid", venue.ErrUpstream, m.Symbol)
	}
	return tick, nil
}

// exactTicks turns a price into the market's ticks without rounding.
func exactTicks(price *big.Rat, m MarketConfig) (*big.Rat, error) {
	tick, err := tickSize(m)
	if err != nil {
		return nil, err
	}
	ticks := new(big.Rat).Mul(price, pow10(quoteLotDecimals-m.BaseLotsDecimals))
	return ticks.Quo(ticks, new(big.Rat).SetInt(tick)), nil
}

// priceBoundTicks turns the best price plus slippage into a price limit counted in the market's ticks.
func priceBoundTicks(best, slip *big.Rat, side venue.Side, m MarketConfig) (uint64, error) {
	ticks, err := exactTicks(best, m)
	if err != nil {
		return 0, err
	}
	return boundTicks(ticks, slip, side, m)
}

// boundTicks moves a price in ticks by slip against a buy (up) or a sell (down) and rounds it to a whole tick so the
// bound stays within slip: down for a buy, up for a sell, as market_math.rs's order_price_to_ticks rounds a bid and an ask.
func boundTicks(ticks, slip *big.Rat, side venue.Side, m MarketConfig) (uint64, error) {
	factor := new(big.Rat).Add(big.NewRat(1, 1), slip)
	if side == venue.Sell {
		factor.Sub(big.NewRat(1, 1), slip)
	}
	moved := new(big.Rat).Mul(ticks, factor)
	q, r := new(big.Int).QuoRem(moved.Num(), moved.Denom(), new(big.Int))
	if side == venue.Sell && r.Sign() > 0 {
		q.Add(q, big.NewInt(1))
	}
	if q.Sign() <= 0 || !q.IsUint64() {
		return 0, fmt.Errorf("%w: phoenix %s price bound out of range", venue.ErrInvalidOrder, m.Symbol)
	}
	return q.Uint64(), nil
}

// targetLeverage checks a requested leverage against the minimum and PHOENIX_MAX_LEVERAGE; an empty request uses the cap.
func (c *Client) targetLeverage(requested string) (*json.Number, error) {
	maxLev, ok := parseDecimal(c.cfg.MaxLeverage)
	if !ok || maxLev.Cmp(minTargetLeverage) < 0 {
		return nil, fmt.Errorf("%w: phoenix max leverage must be at least 0.0001", venue.ErrNotConfigured)
	}
	if requested == "" {
		n := json.Number(ratString(maxLev))
		return &n, nil
	}
	n, err := decimalNumber("leverage", requested)
	if err != nil {
		return nil, err
	}
	lev, _ := new(big.Rat).SetString(n.String())
	if lev.Cmp(minTargetLeverage) < 0 {
		return nil, fmt.Errorf("%w: leverage must be at least 0.0001", venue.ErrInvalidOrder)
	}
	if lev.Cmp(maxLev) > 0 {
		return nil, fmt.Errorf("%w: leverage %s exceeds max %s", venue.ErrInvalidOrder, n, ratString(maxLev))
	}
	return n, nil
}

// planOrder reads the order's market and works out the order the built transaction must match, pricing a market order at its worst fill after slippage and setting that bound on body.
func (c *Client) planOrder(ctx context.Context, req venue.PlaceOrderRequest, body *placeOrderBody) (MarketConfig, orderExpectation, error) {
	m, err := c.MarketConfig(ctx, req.Symbol)
	if err != nil {
		return MarketConfig{}, orderExpectation{}, err
	}
	want, err := c.expectedOrder(req, *body, m)
	if err != nil {
		return MarketConfig{}, orderExpectation{}, err
	}
	if req.Type == venue.MarketOrder {
		ticks, err := c.marketPriceBound(ctx, req, m)
		if err != nil {
			return MarketConfig{}, orderExpectation{}, err
		}
		body.MaxPriceInTicks = &ticks
		want.priceTicks = ticks
	}
	return m, want, nil
}

// SpendUSD returns the most USDC an opening order can move, its full notional at its limit price or a market order's worst price, whatever the leverage; a reduce-only order spends nothing.
func (c *Client) SpendUSD(ctx context.Context, req venue.PlaceOrderRequest) (string, error) {
	if req.ReduceOnly {
		return "0", nil
	}
	body, _, err := c.buildPlaceBody(req)
	if err != nil {
		return "", err
	}
	m, want, err := c.planOrder(ctx, req, &body)
	if err != nil {
		return "", err
	}
	return orderNotional(want, m)
}

// PlaceOrder asks Phoenix to build an order, checks the returned order matches the request, then signs and sends it on Solana.
func (c *Client) PlaceOrder(ctx context.Context, req venue.PlaceOrderRequest) (venue.OrderResult, error) {
	body, path, err := c.buildPlaceBody(req)
	if err != nil {
		return venue.OrderResult{}, err
	}
	if c.sol == nil {
		return venue.OrderResult{}, fmt.Errorf("%w: phoenix solana client", venue.ErrNotConfigured)
	}
	m, want, err := c.planOrder(ctx, req, &body)
	if err != nil {
		return venue.OrderResult{}, err
	}
	body.GreaterTrigger, body.LessTrigger = want.triggerRequests()
	if req.Type == venue.MarketOrder && (body.GreaterTrigger != nil || body.LessTrigger != nil) {
		whole := fullPosition
		body.SizePercent = &whole
	}
	var res enhancedResponse
	if path == limitWithConditionalsPath {
		err = c.post(ctx, path, body, &res.Instructions)
	} else {
		err = c.post(ctx, path, body, &res)
	}
	if err != nil {
		return venue.OrderResult{}, err
	}
	ixs, err := c.toInstructions(req.Account, res.Instructions)
	if err != nil {
		return venue.OrderResult{}, err
	}
	if err := c.verifyOrder(req.Account, ixs, want); err != nil {
		return venue.OrderResult{}, err
	}
	notional := ""
	if !req.ReduceOnly {
		if notional, err = orderNotional(want, m); err != nil {
			return venue.OrderResult{}, err
		}
	}
	ctx = signer.WithTrade(ctx, signer.PerpOrder(baseSymbol(req.Symbol), body.TargetLeverage.String(), notional, req.ReduceOnly))
	return c.send(ctx, req.Account, ixs, c.policy(req.Account), venue.OrderResult{
		Venue:    venue.Phoenix,
		Symbol:   baseSymbol(req.Symbol),
		ClientID: req.ClientID,
		Status:   statusSubmitted,
	})
}

// orderNotional is the most USDC an order can move, its lots times its price bound in ticks (the limit price, or a
// market order's worst price), rounded up to whole USDC as the wallet service counts an order's notional.
func orderNotional(want orderExpectation, m MarketConfig) (string, error) {
	tick, err := tickSize(m)
	if err != nil {
		return "", err
	}
	quoteLots := new(big.Int).SetUint64(want.baseLots)
	quoteLots.Mul(quoteLots, new(big.Int).SetUint64(want.priceTicks))
	quoteLots.Mul(quoteLots, tick)
	usdc := new(big.Rat).Mul(new(big.Rat).SetInt(quoteLots), pow10(-quoteLotDecimals))
	return strconv.FormatUint(ceilUint(usdc), 10), nil
}

// policy returns the safety rules a Phoenix transaction must pass before it is signed.
func (c *Client) policy(authority string) solana.Policy {
	return solana.Policy{
		AllowedPrograms:     c.allowedPrograms(),
		AllowedSigners:      []string{authority},
		MaxComputeUnitPrice: c.cfg.MaxComputeUnitPrice,
		MaxSOLSpend:         c.cfg.MaxSOLSpendLamports,
	}
}

// allowedPrograms lists the only Solana programs a Phoenix transaction may call.
func (c *Client) allowedPrograms() []string {
	return []string{c.cfg.ProgramID, solana.ComputeBudgetProgram}
}

// send signs and sends instructions on Solana under a policy and fills in the transaction id and status.
func (c *Client) send(ctx context.Context, authority string, ixs []solana.Instruction, pol solana.Policy, res venue.OrderResult) (venue.OrderResult, error) {
	sig, err := c.sol.SendInstructions(ctx, authority, ixs, pol)
	return sendOutcome(res, sig, err)
}

// sendOutcome fills in a sent transaction's id and status: as given when it confirmed, pending while unconfirmed, else an error.
func sendOutcome(res venue.OrderResult, sig string, err error) (venue.OrderResult, error) {
	res.TxID = sig
	switch {
	case err == nil:
		return res, nil
	case sig != "" && errors.Is(err, venue.ErrUnconfirmed):
		res.Status = venue.StatusPending
		return res, nil
	case sig != "":
		res.Status = ""
		return res, fmt.Errorf("phoenix send %s: %w", sig, err)
	}
	return venue.OrderResult{}, fmt.Errorf("phoenix send: %w", err)
}

// toInstructions checks the instructions Phoenix returned and converts them for sending, refusing anything unsafe.
func (c *Client) toInstructions(authority string, in []apiInstruction) ([]solana.Instruction, error) {
	if len(in) == 0 {
		return nil, fmt.Errorf("%w: phoenix returned no instructions", venue.ErrUpstream)
	}
	pdas, err := newTraderPDAs(authority, c.cfg.ProgramID, c.cfg.TraderPDAIndex)
	if err != nil {
		return nil, err
	}
	allowed := c.allowedPrograms()
	out := make([]solana.Instruction, 0, len(in))
	for _, ix := range in {
		if !slices.Contains(allowed, ix.ProgramID) {
			return nil, fmt.Errorf("%w: phoenix instruction targets disallowed program %s", venue.ErrUpstream, ix.ProgramID)
		}
		data := make([]byte, len(ix.Data))
		for i, b := range ix.Data {
			if b < 0 || b > 255 {
				return nil, fmt.Errorf("%w: phoenix instruction byte %d out of range", venue.ErrUpstream, b)
			}
			data[i] = byte(b)
		}
		metas := make([]solana.AccountMeta, 0, len(ix.Keys))
		for _, k := range ix.Keys {
			if k.IsSigner && k.Pubkey != authority {
				return nil, fmt.Errorf("%w: phoenix instruction requires unexpected signer %s", venue.ErrUpstream, k.Pubkey)
			}
			metas = append(metas, solana.AccountMeta{Pubkey: k.Pubkey, IsSigner: k.IsSigner, IsWritable: k.IsWritable})
		}
		if ix.ProgramID == c.cfg.ProgramID && !pdas.referenced(ix.Keys) {
			return nil, fmt.Errorf("%w: phoenix instruction references no trader account of the authority", venue.ErrUpstream)
		}
		out = append(out, solana.Instruction{ProgramID: ix.ProgramID, Accounts: metas, Data: data})
	}
	return out, nil
}

// cancelRequest reads a trigger order id of the form cond:index:direction and builds the cancel request.
func (c *Client) cancelRequest(req venue.CancelOrderRequest) (cancelConditionalBody, error) {
	parts := strings.Split(req.OrderID, ":")
	if len(parts) != 3 || parts[0] != "cond" {
		return cancelConditionalBody{}, fmt.Errorf("%w: phoenix exposes no REST builder for cancelling resting limit orders; use cond:<index>:<greater_than|less_than>", venue.ErrUnsupported)
	}
	idx, err := strconv.ParseUint(parts[1], 10, 31)
	if err != nil {
		return cancelConditionalBody{}, fmt.Errorf("%w: conditional order index must be a non-negative integer", venue.ErrInvalidOrder)
	}
	if parts[2] != directionGreater && parts[2] != directionLess {
		return cancelConditionalBody{}, fmt.Errorf("%w: execution direction must be %s or %s", venue.ErrInvalidOrder, directionGreater, directionLess)
	}
	return cancelConditionalBody{
		Authority:             req.Account,
		TraderPDAIndex:        c.cfg.TraderPDAIndex,
		Symbol:                baseSymbol(req.Symbol),
		ConditionalOrderIndex: int(idx),
		ExecutionDirection:    parts[2],
		IsIsolated:            true,
	}, nil
}

// CancelOrder cancels a trigger order with Phoenix's instructions, after checking they cancel only that order.
func (c *Client) CancelOrder(ctx context.Context, req venue.CancelOrderRequest) (venue.OrderResult, error) {
	if req.Account == "" || req.Symbol == "" {
		return venue.OrderResult{}, fmt.Errorf("%w: account and symbol required", venue.ErrInvalidOrder)
	}
	body, err := c.cancelRequest(req)
	if err != nil {
		return venue.OrderResult{}, err
	}
	if c.sol == nil {
		return venue.OrderResult{}, fmt.Errorf("%w: phoenix solana client", venue.ErrNotConfigured)
	}
	var res []apiInstruction
	if err := c.post(ctx, "/v1/ix/cancel-conditional-order", body, &res); err != nil {
		return venue.OrderResult{}, err
	}
	ixs, err := c.toInstructions(req.Account, res)
	if err != nil {
		return venue.OrderResult{}, err
	}
	if err := c.verifyCancel(req.Account, ixs, uint64(body.ConditionalOrderIndex)); err != nil {
		return venue.OrderResult{}, err
	}
	return c.send(ctx, req.Account, ixs, c.policy(req.Account), venue.OrderResult{
		Venue:    venue.Phoenix,
		Symbol:   baseSymbol(req.Symbol),
		OrderID:  req.OrderID,
		ClientID: req.ClientID,
		Status:   statusCancelSubmit,
	})
}

// CancelAll is not supported on Phoenix and always returns an error.
func (c *Client) CancelAll(ctx context.Context, account, symbol string) ([]venue.OrderResult, error) {
	return nil, fmt.Errorf("%w: phoenix exposes no REST cancel-all builder", venue.ErrUnsupported)
}
