package world

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	sgo "github.com/gagliardetto/solana-go"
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
	q.Set("dynamicComputeUnitLimit", "true")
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

// SpendUSD returns the USD an order spends: a buy's whole size, and nothing for a sell.
func (c *Client) SpendUSD(_ context.Context, req venue.PlaceOrderRequest) (string, error) {
	return venue.SwapSpend(req), nil
}

// Quote returns the expected price and amounts for an order without placing it; it needs WORLD_API_KEY and WORLD_LANDER_SIGNERS.
func (c *Client) Quote(ctx context.Context, req venue.PlaceOrderRequest) (venue.Quote, error) {
	if err := c.requireOrderConfig(); err != nil {
		return venue.Quote{}, err
	}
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

// PlaceOrder checks the market, gets a transaction, has the user sign it, hands it to Lander, which adds World's
// signature and sends it to Solana, and reports the result; it needs WORLD_API_KEY and WORLD_LANDER_SIGNERS.
func (c *Client) PlaceOrder(ctx context.Context, req venue.PlaceOrderRequest) (venue.OrderResult, error) {
	if req.Type != venue.MarketOrder {
		return venue.OrderResult{}, fmt.Errorf("world: only market orders are supported: %w", venue.ErrInvalidOrder)
	}
	if err := c.requireOrderConfig(); err != nil {
		return venue.OrderResult{}, err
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
	cosigners, err := c.landerSigners(raw, req.Account)
	if err != nil {
		return venue.OrderResult{}, err
	}
	policy.AllowedSigners = append(policy.AllowedSigners, cosigners...)
	ctx = signer.WithTrade(ctx, signer.Swap(req.Symbol, venue.SwapSpend(req)))
	sig, err := c.sol.SendSerializedVia(ctx, req.Account, raw, policy, c.sendViaLander)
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

// landerSigners returns the co-signers the order transaction names besides the user, refusing any not in WORLD_LANDER_SIGNERS.
func (c *Client) landerSigners(raw []byte, user string) ([]string, error) {
	tx, err := sgo.TransactionFromBytes(raw)
	if err != nil {
		return nil, fmt.Errorf("world: parse order transaction: %w", venue.ErrUpstream)
	}
	n := int(tx.Message.Header.NumRequiredSignatures)
	if n == 0 || n > len(tx.Message.AccountKeys) {
		return nil, fmt.Errorf("world: order transaction has a malformed signer header: %w", venue.ErrUpstream)
	}
	var out []string
	for _, k := range tx.Message.AccountKeys[:n] {
		s := k.String()
		if s == user {
			continue
		}
		if !slices.Contains(c.cfg.LanderSigners, s) {
			return nil, fmt.Errorf("world: order transaction co-signer %s is not in WORLD_LANDER_SIGNERS: %w", s, venue.ErrUpstream)
		}
		out = append(out, s)
	}
	return out, nil
}

// landerReply is Lander's JSON-RPC reply to sendTransaction: the transaction's signature, or an error code.
type landerReply struct {
	Result string `json:"result"`
	Error  *struct {
		Code int `json:"code"`
	} `json:"error"`
}

// sendViaLander hands a transaction the user signed to Lander, which adds World's signature and sends it, and returns
// the transaction's signature. A refusal by Lander is an error; when the reply is lost, the signature is returned so the
// transaction is still watched until it lands or expires, never sent again under a new quote.
func (c *Client) sendViaLander(ctx context.Context, signed []byte) (string, error) {
	tx, err := sgo.TransactionFromBytes(signed)
	if err != nil || len(tx.Signatures) == 0 {
		return "", fmt.Errorf("world: decode signed transaction: %w", venue.ErrUpstream)
	}
	sig := tx.Signatures[0].String()
	body := map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "sendTransaction",
		"params": []any{base64.StdEncoding.EncodeToString(signed), map[string]any{"encoding": "base64", "skipPreflight": true}},
	}
	ep := venue.Endpoint{Base: c.lander.base, HTTP: c.lander.http, Key: c.lander.key, MaxBytes: c.cfg.MaxResponseBytes}
	var out landerReply
	err = ep.CallJSON(ctx, venue.World, c.cfg.Timeout, http.MethodPost, "", nil, body, &out, replyError)
	var apiErr *venue.APIError
	switch {
	case errors.Is(err, venue.ErrNotConfigured) || errors.As(err, &apiErr):
		return "", err
	case err != nil:
		c.log.Warn("world lander reply lost, watching the transaction", zap.String("signature", sig), zap.Error(err))
		return sig, nil
	case out.Error != nil:
		return "", fmt.Errorf("world: lander refused the transaction: rpc code %d: %w", out.Error.Code, venue.ErrRejected)
	}
	return out.Result, nil
}

// CancelOrder is not supported by World and always returns an unsupported error.
func (c *Client) CancelOrder(ctx context.Context, req venue.CancelOrderRequest) (venue.OrderResult, error) {
	return venue.OrderResult{}, venue.ErrUnsupported
}

// CancelAll is not supported by World and always returns an unsupported error.
func (c *Client) CancelAll(ctx context.Context, account, symbol string) ([]venue.OrderResult, error) {
	return nil, venue.ErrUnsupported
}
