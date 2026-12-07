package world

import (
	"context"
	"fmt"
	"math/big"
	"net/url"
	"strconv"

	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/signer"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// orderResponse is the order backend's reply with amounts, fee, the transaction to sign and its last valid block height.
type orderResponse struct {
	InputMint            string             `json:"inputMint"`
	OutputMint           string             `json:"outputMint"`
	InAmount             venue.Num          `json:"inAmount"`
	OutAmount            venue.Num          `json:"outAmount"`
	PriceImpactPct       venue.Num          `json:"priceImpactPct"`
	PlatformFee          *venue.PlatformFee `json:"platformFee"`
	Transaction          string             `json:"transaction"`
	LastValidBlockHeight uint64             `json:"lastValidBlockHeight"`
}

// orderPlan holds everything worked out for an order before it is sent.
type orderPlan struct {
	ref   outcomeRef
	side  venue.Side
	in    string
	out   string
	rawIn string
	bps   int
	resp  orderResponse
}

// planOrder works out which tokens to swap, how much and the allowed slippage for an order.
func (c *Client) planOrder(ctx context.Context, req venue.PlaceOrderRequest) (orderPlan, error) {
	ref, err := c.outcome(ctx, req.Symbol)
	if err != nil {
		return orderPlan{}, err
	}
	if ref.mint == "" {
		return orderPlan{}, fmt.Errorf("world: %s has no outcome mint: %w", req.Symbol, venue.ErrNotFound)
	}
	p := orderPlan{ref: ref, side: req.Side}
	switch req.Side {
	case venue.Buy:
		if req.Price != "" {
			return orderPlan{}, fmt.Errorf("world: buy size is CASH to spend, price must be empty: %w", venue.ErrInvalidOrder)
		}
		p.in, p.out = c.cfg.CashMint, ref.mint
	case venue.Sell:
		p.in, p.out = ref.mint, c.cfg.CashMint
	default:
		return orderPlan{}, fmt.Errorf("world: side %q: %w", req.Side, venue.ErrInvalidOrder)
	}
	if p.rawIn, err = venue.ToUnits(req.Size, tokenDecimals); err != nil {
		return orderPlan{}, fmt.Errorf("world: %w", err)
	}
	if p.bps, err = venue.SlippageBps(req.Slippage, c.cfg.SlippageBps, c.cfg.MaxSlippageBps); err != nil {
		return orderPlan{}, fmt.Errorf("world: %w", err)
	}
	return p, nil
}

// fetchOrder asks the order backend for a price and transaction and checks the reply matches the request.
func (c *Client) fetchOrder(ctx context.Context, p *orderPlan, user string) error {
	q := url.Values{}
	q.Set("inputMint", p.in)
	q.Set("outputMint", p.out)
	q.Set("amount", p.rawIn)
	q.Set("slippageBps", strconv.Itoa(p.bps))
	if user != "" {
		q.Set("userPublicKey", user)
	}
	if err := c.getJSON(ctx, c.orders, "/order", q, &p.resp); err != nil {
		return err
	}
	r := p.resp
	if r.OutAmount == "" {
		return fmt.Errorf("world: order response missing outAmount: %w", venue.ErrUpstream)
	}
	if (r.InputMint != "" && r.InputMint != p.in) || (r.OutputMint != "" && r.OutputMint != p.out) || (r.InAmount != "" && string(r.InAmount) != p.rawIn) {
		return fmt.Errorf("world: order response does not match the request: %w", venue.ErrUpstream)
	}
	return nil
}

// checkPrice refuses an order whose quote pays out more than WORLD_MAX_PRICE_DEVIATION_BPS less than its input is
// worth at the market's own best price, its ask for a buy and its bid for a sell, read from a catalog no older than
// VENUE_PRICE_MAX_AGE; World's platform fee, which it takes from the output, is left out, and a better quote is let
// through. A market with no price on that side is only logged. CASH and outcome tokens share their decimals, so raw
// units compare directly.
func (c *Client) checkPrice(ctx context.Context, p orderPlan) error {
	cat, err := c.cat.GetFresh(ctx, c.maxAge)
	if err != nil {
		return fmt.Errorf("world: no fresh price for %s: %w", p.ref.symbol(), err)
	}
	o, ok := cat.bySymbol[p.ref.symbol()]
	if !ok {
		return fmt.Errorf("world: market %q: %w", p.ref.symbol(), venue.ErrNotFound)
	}
	bid, ask := o.bidAsk()
	best := ask
	if p.side == venue.Sell {
		best = bid
	}
	px, ok := new(big.Rat).SetString(best)
	if !ok || px.Sign() <= 0 {
		c.log.Warn("no market price to check world quote against", zap.String("symbol", p.ref.symbol()), zap.String("side", string(p.side)))
		return nil
	}
	in, _ := new(big.Rat).SetString(p.rawIn)
	got, ok := new(big.Rat).SetString(string(p.resp.OutAmount))
	if !ok {
		return fmt.Errorf("world: order out amount is not a number: %w", venue.ErrUpstream)
	}
	if f := p.resp.PlatformFee; f != nil && f.Amount != "" {
		fee, ok := new(big.Rat).SetString(string(f.Amount))
		if !ok || fee.Sign() < 0 {
			return fmt.Errorf("world: order platform fee is not a number: %w", venue.ErrUpstream)
		}
		got.Add(got, fee)
	}
	if p.side == venue.Buy {
		got.Mul(got, px)
	} else {
		in.Mul(in, px)
	}
	if err := venue.CheckPrice(in, got, c.cfg.MaxPriceDeviationBps); err != nil {
		return fmt.Errorf("world: quote for %s at its best price %s %w", p.ref.symbol(), best, err)
	}
	return nil
}

// quote turns a planned order into a price quote with amounts, price and fee.
func (p orderPlan) quote() venue.Quote {
	q := venue.Quote{
		Venue:       venue.World,
		Symbol:      p.ref.symbol(),
		Side:        p.side,
		InAmount:    venue.FromUnits(p.rawIn, tokenDecimals),
		OutAmount:   venue.FromUnits(string(p.resp.OutAmount), tokenDecimals),
		PriceImpact: string(p.resp.PriceImpactPct),
	}
	if p.side == venue.Buy {
		q.Price = venue.Ratio(p.rawIn, string(p.resp.OutAmount))
	} else {
		q.Price = venue.Ratio(string(p.resp.OutAmount), p.rawIn)
	}
	if p.resp.PlatformFee != nil && p.resp.PlatformFee.Amount != "" {
		q.Fee = venue.FromUnits(string(p.resp.PlatformFee.Amount), tokenDecimals)
	}
	return q
}

// Quote returns the expected price and amounts for an order without placing it.
func (c *Client) Quote(ctx context.Context, req venue.PlaceOrderRequest) (venue.Quote, error) {
	p, err := c.planOrder(ctx, req)
	if err != nil {
		return venue.Quote{}, err
	}
	if err := c.fetchOrder(ctx, &p, req.Account); err != nil {
		return venue.Quote{}, err
	}
	if err := c.checkPrice(ctx, p); err != nil {
		return venue.Quote{}, err
	}
	return p.quote(), nil
}

// PlaceOrder checks the market, gets a transaction, sends it to Solana and reports the result.
func (c *Client) PlaceOrder(ctx context.Context, req venue.PlaceOrderRequest) (venue.OrderResult, error) {
	if req.Type != venue.MarketOrder {
		return venue.OrderResult{}, fmt.Errorf("world: only market orders are supported: %w", venue.ErrInvalidOrder)
	}
	if c.sol == nil {
		return venue.OrderResult{}, fmt.Errorf("world: solana client: %w", venue.ErrNotConfigured)
	}
	if _, err := solana.ParseKey(req.Account); err != nil {
		return venue.OrderResult{}, err
	}
	p, err := c.planOrder(ctx, req)
	if err != nil {
		return venue.OrderResult{}, err
	}
	if err := c.verifyMarket(ctx, p.ref); err != nil {
		return venue.OrderResult{}, err
	}
	if err := c.fetchOrder(ctx, &p, req.Account); err != nil {
		return venue.OrderResult{}, err
	}
	if err := c.checkPrice(ctx, p); err != nil {
		return venue.OrderResult{}, err
	}
	policy, err := c.orderPolicy(req.Account, p)
	if err != nil {
		return venue.OrderResult{}, err
	}
	raw, err := solana.DecodeUnsigned(p.resp.Transaction, req.Account)
	if err != nil {
		return venue.OrderResult{}, fmt.Errorf("world: %w", err)
	}
	ctx = signer.WithTrade(ctx, signer.Swap(req.Symbol, req.Side == venue.Buy, req.Size))
	sig, err := c.sol.SendSerialized(ctx, req.Account, raw, policy)
	res, err := solana.SwapOutcome(venue.OrderResult{Venue: venue.World, Symbol: req.Symbol, ClientID: req.ClientID}, sig, err)
	if err != nil {
		return res, fmt.Errorf("world: %w", err)
	}
	return res, nil
}

// orderPolicy sets the safety rules the transaction must pass before it is signed and sent, with balance changes in raw base units.
func (c *Client) orderPolicy(user string, p orderPlan) (solana.Policy, error) {
	minOut, ok := venue.MinAfterSlippage(string(p.resp.OutAmount), p.bps)
	if !ok {
		return solana.Policy{}, fmt.Errorf("world: order out amount is not a positive integer: %w", venue.ErrUpstream)
	}
	if minOut == "0" {
		return solana.Policy{}, fmt.Errorf("world: order too small to bound slippage: %w", venue.ErrInvalidOrder)
	}
	return solana.Policy{
		AllowedPrograms:     []string{c.cfg.DFlowProgramID, c.cfg.PredictProgramID, solana.ComputeBudgetProgram, solana.AssociatedTokenProgram},
		AllowedSigners:      []string{user},
		MaxComputeUnitPrice: c.cfg.MaxComputeUnitPrice,
		Expect: []solana.BalanceChange{
			{Owner: user, Mint: p.out, MinDelta: minOut},
			{Owner: user, Mint: p.in, MaxDecrease: p.rawIn},
		},
		MaxSOLSpend:          c.cfg.MaxSOLSpendLamports,
		LastValidBlockHeight: p.resp.LastValidBlockHeight,
	}, nil
}

// CancelOrder is not supported by World and always returns an unsupported error.
func (c *Client) CancelOrder(ctx context.Context, req venue.CancelOrderRequest) (venue.OrderResult, error) {
	return venue.OrderResult{}, venue.ErrUnsupported
}

// CancelAll is not supported by World and always returns an unsupported error.
func (c *Client) CancelAll(ctx context.Context, account, symbol string) ([]venue.OrderResult, error) {
	return nil, venue.ErrUnsupported
}
