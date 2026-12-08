// Quotes and market orders. An order is one exact-in swap between USDC and the token, carrying the account's spot fee.
// The configured swap API quotes it and we check the quote against our fee, the price impact cap and the reference prices;
// the swap API then gives us the unsigned transaction, we decode its route instruction,
// and the Solana client checks it against the swap's Policy before signing, sending and confirming it.

package jupiter

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/url"
	"strconv"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/signer"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// The only swap mode used and the priority level asked of Jupiter's compute unit price estimate.
const (
	exactIn       = "ExactIn"
	priorityLevel = "high"
)

// quoteResponse is the part of a Jupiter quote that is checked, the same fields in Swap V1's quote reply and Swap V2's build reply; only Swap V1 echoes the platform fee.
type quoteResponse struct {
	InputMint      string             `json:"inputMint"`
	OutputMint     string             `json:"outputMint"`
	InAmount       venue.Num          `json:"inAmount"`
	OutAmount      venue.Num          `json:"outAmount"`
	SwapMode       string             `json:"swapMode"`
	SlippageBps    int                `json:"slippageBps"`
	PriceImpactPct venue.Num          `json:"priceImpactPct"`
	PlatformFee    *venue.PlatformFee `json:"platformFee"`
}

// swapPlan holds everything worked out for a swap before it is sent; raw is Swap V1's quote reply and build Swap V2's build reply, whichever swap API quoted it.
type swapPlan struct {
	symbol  string
	account string
	side    venue.Side
	in      Token
	out     Token
	rawIn   string
	bps     int
	feeBps  int
	rawFee  string
	mult    *big.Rat
	quote   quoteResponse
	raw     json.RawMessage
	build   *buildResponse
}

// usdc is the quote token of every market, described like a catalog token.
var usdc = Token{Symbol: quoteSymbol, Name: "USD Coin", Mint: USDCMint, Decimals: usdcDecimals, Kind: KindCrypto}

// planSwap works out which tokens to swap, how much in raw units and the allowed slippage for an order in t, whose multiplier is mult; a sell's size is in shares for a stock and is turned into raw units rounding down.
func (c *Client) planSwap(req venue.PlaceOrderRequest, t Token, mult *big.Rat) (swapPlan, error) {
	var err error
	p := swapPlan{symbol: req.Symbol, account: req.Account, side: req.Side, mult: mult}
	switch req.Side {
	case venue.Buy:
		if req.Price != "" {
			return swapPlan{}, fmt.Errorf("jupiter: buy size is USDC to spend, price must be empty: %w", venue.ErrInvalidOrder)
		}
		p.in, p.out = usdc, t
	case venue.Sell:
		p.in, p.out = t, usdc
	default:
		return swapPlan{}, fmt.Errorf("jupiter: side %q: %w", req.Side, venue.ErrInvalidOrder)
	}
	if p.rawIn, err = sharesToRaw(req.Size, p.in.Decimals, p.multOf(p.in)); err != nil {
		return swapPlan{}, fmt.Errorf("jupiter: %w", err)
	}
	if p.bps, err = venue.SlippageBps(req.Slippage, c.cfg.SlippageBps, c.cfg.MaxSlippageBps); err != nil {
		return swapPlan{}, fmt.Errorf("jupiter: %w", err)
	}
	return p, nil
}

// spotFeeBps returns the account's spot fee in Jupiter's whole basis points, rounding tenths of a basis point down so we never overcharge; it is 0 without a fee source or fee wallet, and an error above JUPITER_MAX_FEE_BPS.
func (c *Client) spotFeeBps(ctx context.Context, account string) (int, error) {
	if c.fees == nil || c.feeAccount == "" {
		return 0, nil
	}
	tenths, err := c.fees.SpotFeeFor(ctx, account)
	if err != nil {
		return 0, fmt.Errorf("jupiter: spot fee: %w", err)
	}
	if tenths < 0 {
		return 0, fmt.Errorf("jupiter: spot fee %d is negative: %w", tenths, venue.ErrUpstream)
	}
	bps := tenths / 10
	if bps > c.cfg.MaxFeeBps {
		return 0, fmt.Errorf("jupiter: spot fee %d bps exceeds the %d bps cap: %w", bps, c.cfg.MaxFeeBps, venue.ErrRejected)
	}
	return bps, nil
}

// multOf returns the multiplier of one side of the swap: the market token's, or 1 for USDC.
func (p swapPlan) multOf(t Token) *big.Rat {
	if t.Mint == USDCMint {
		return unitMultiplier
	}
	return p.mult
}

// prepare finds the token's multiplier, which pauses or refuses a stock when it cannot be trusted, plans the order, finds the account's spot fee and fetches a checked quote for it.
func (c *Client) prepare(ctx context.Context, req venue.PlaceOrderRequest) (swapPlan, error) {
	t, err := c.token(req.Symbol)
	if err != nil {
		return swapPlan{}, err
	}
	mult, err := c.tradeMultiplier(ctx, t)
	if err != nil {
		return swapPlan{}, err
	}
	p, err := c.planSwap(req, t, mult)
	if err != nil {
		return swapPlan{}, err
	}
	if p.feeBps, err = c.spotFeeBps(ctx, req.Account); err != nil {
		return swapPlan{}, err
	}
	if err := c.fetchQuote(ctx, &p); err != nil {
		return swapPlan{}, err
	}
	if err := c.checkPrice(ctx, p); err != nil {
		return swapPlan{}, err
	}
	return p, nil
}

// fetchQuote has the swap API quote the order exact-in and checks the quote matches the request, pays a whole positive amount out, stays under the price impact cap and charges our platform fee.
func (c *Client) fetchQuote(ctx context.Context, p *swapPlan) error {
	if err := c.api.quote(ctx, p); err != nil {
		return err
	}
	r := p.quote
	matches := r.InputMint == p.in.Mint && r.OutputMint == p.out.Mint && string(r.InAmount) == p.rawIn
	if !matches || r.SwapMode != exactIn || r.SlippageBps != p.bps {
		return fmt.Errorf("jupiter: quote does not match the request: %w", venue.ErrUpstream)
	}
	if out, ok := new(big.Int).SetString(string(r.OutAmount), 10); !ok || out.Sign() <= 0 {
		return fmt.Errorf("jupiter: quote out amount is not a positive integer: %w", venue.ErrUpstream)
	}
	if err := c.checkPriceImpact(r.PriceImpactPct); err != nil {
		return err
	}
	return p.checkFee(c.api.echoesFee())
}

// quoteQuery is the query both swap APIs take for a quote: the mints, the raw amount in, the slippage and, when we charge one, the platform fee rate.
func (p swapPlan) quoteQuery() url.Values {
	q := url.Values{}
	q.Set("inputMint", p.in.Mint)
	q.Set("outputMint", p.out.Mint)
	q.Set("amount", p.rawIn)
	q.Set("slippageBps", strconv.Itoa(p.bps))
	if p.feeBps > 0 {
		q.Set("platformFeeBps", strconv.Itoa(p.feeBps))
	}
	return q
}

// checkPriceImpact refuses a quote whose price impact, which Jupiter gives as a fraction, is missing or above JUPITER_MAX_PRICE_IMPACT_PCT percent.
func (c *Client) checkPriceImpact(impact venue.Num) error {
	r, ok := new(big.Rat).SetString(string(impact))
	if !ok {
		return fmt.Errorf("jupiter: quote price impact %q is not a number: %w", impact, venue.ErrUpstream)
	}
	limit := new(big.Rat).SetFloat64(c.cfg.MaxPriceImpactPct)
	if limit == nil || r.Mul(r, big.NewRat(100, 1)).Cmp(limit) > 0 {
		return fmt.Errorf("jupiter: quote price impact %s%% exceeds the %v%% cap: %w", r.FloatString(4), c.cfg.MaxPriceImpactPct, venue.ErrRejected)
	}
	return nil
}

// checkPrice refuses a quote that pays out more than JUPITER_MAX_PRICE_DEVIATION_BPS less than its input is worth at the token's cached Jupiter price, and then at the token's second price where it has one; a quote for a token with no cached price, or a cached price older than VENUE_PRICE_MAX_AGE, is refused too.
func (c *Client) checkPrice(ctx context.Context, p swapPlan) error {
	t := p.traded()
	prices, err := c.prices.GetFresh(ctx, c.priceMaxAge)
	if err != nil {
		return fmt.Errorf("jupiter: no fresh price for %s: %w", t.Symbol, err)
	}
	usd, ok := new(big.Rat).SetString(string(prices[t.Mint].USDPrice))
	if !ok || usd.Sign() <= 0 {
		return fmt.Errorf("jupiter: no cached price for %s: %w", t.Symbol, venue.ErrUpstream)
	}
	if err := c.checkAgainst(p, usd, "cached jupiter"); err != nil {
		return err
	}
	ref, source, err := c.referencePrice(ctx, t)
	if err != nil || ref == nil {
		return err
	}
	return c.checkAgainst(p, ref, source)
}

// traded returns the token the swap buys or sells, the side of it that is not USDC.
func (p swapPlan) traded() Token {
	if p.side == venue.Sell {
		return p.in
	}
	return p.out
}

// checkAgainst refuses a quote that pays out more than JUPITER_MAX_PRICE_DEVIATION_BPS less than its input is worth at usdPerShare from source, taking USDC at one dollar and leaving the platform fee out on both sides; a better quote is let through. Prices are per share, so a stock's price per raw token is that price times its multiplier, and every amount stays in raw units.
func (c *Client) checkAgainst(p swapPlan, usdPerShare *big.Rat, source string) error {
	t := p.traded()
	usd := new(big.Rat).Mul(usdPerShare, p.mult)
	fee := "0"
	if p.rawFee != "" {
		fee = p.rawFee
	}
	in, _ := new(big.Int).SetString(p.rawIn, 10)
	out, _ := new(big.Int).SetString(string(p.quote.OutAmount), 10)
	feeUnits, _ := new(big.Int).SetString(fee, 10)
	var paid, got *big.Rat
	if p.side == venue.Buy {
		paid = units(new(big.Int).Sub(in, feeUnits), usdcDecimals)
		got = units(out, t.Decimals)
		got.Mul(got, usd)
	} else {
		paid = units(in, t.Decimals)
		paid.Mul(paid, usd)
		got = units(new(big.Int).Add(out, feeUnits), usdcDecimals)
	}
	if err := venue.CheckPrice(paid, got, c.cfg.MaxPriceDeviationBps); err != nil {
		return fmt.Errorf("jupiter: quote at the %s %s price %w", source, t.Symbol, err)
	}
	return nil
}

// units turns a raw token amount into whole tokens.
func units(raw *big.Int, decimals int) *big.Rat {
	return new(big.Rat).SetFrac(raw, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil))
}

// checkFee works out our platform fee and keeps it as the fee in raw USDC, refusing an order too small to carry it; when the swap API echoes the fee, as Swap V1 does, the quote must also charge our rate and a fee that is not zero and not more than one unit of rounding below ours. Swap V2 echoes no fee, so its rate is checked in the route instruction and its amount by the Policy. A quote that charges a fee we did not ask for is always refused.
func (p *swapPlan) checkFee(echoed bool) error {
	f := p.quote.PlatformFee
	if p.feeBps == 0 {
		if f != nil && f.FeeBps != "" && f.FeeBps != "0" {
			return fmt.Errorf("jupiter: quote charges a platform fee we did not ask for: %w", venue.ErrUpstream)
		}
		return nil
	}
	want := p.expectedFee()
	if echoed {
		if f == nil || string(f.FeeBps) != strconv.Itoa(p.feeBps) {
			return fmt.Errorf("jupiter: quote platform fee does not match the requested %d bps: %w", p.feeBps, venue.ErrUpstream)
		}
		quoted, ok := new(big.Int).SetString(string(f.Amount), 10)
		if !ok || quoted.Sign() < 0 {
			return fmt.Errorf("jupiter: quote platform fee amount is not a whole number: %w", venue.ErrUpstream)
		}
		if want.Sign() > 0 && (quoted.Sign() == 0 || new(big.Int).Sub(want, quoted).Cmp(big.NewInt(1)) > 0) {
			return fmt.Errorf("jupiter: quote platform fee %s is below our %s: %w", quoted, want, venue.ErrUpstream)
		}
	}
	if want.Sign() == 0 {
		return fmt.Errorf("jupiter: order too small to carry the %d bps platform fee: %w", p.feeBps, venue.ErrInvalidOrder)
	}
	p.rawFee = want.String()
	return nil
}

// expectedFee works out the platform fee in raw USDC from the amounts and fee rate alone: the fee share of the USDC paid in on a buy, and on a sell the fee share of the gross USDC out, worked back from the quote's out amount, which Jupiter gives net of the fee.
func (p swapPlan) expectedFee() *big.Int {
	denom := big.NewInt(venue.BpsDenom)
	base, _ := new(big.Int).SetString(p.rawIn, 10)
	if p.side == venue.Sell {
		base, _ = new(big.Int).SetString(string(p.quote.OutAmount), 10)
		base.Mul(base, denom).Quo(base, big.NewInt(int64(venue.BpsDenom-p.feeBps)))
	}
	return base.Mul(base, big.NewInt(int64(p.feeBps))).Quo(base, denom)
}

// minFee is the least our fee account must receive: our fee less one unit of rounding, and on a sell, where the fee moves with the output, less slippage as well; a buy's fee comes from the fixed input, so slippage never applies. Whenever we expect a fee it is at least one unit, so a fee account left unpaid is always refused.
func (p swapPlan) minFee() string {
	want, ok := new(big.Int).SetString(p.rawFee, 10)
	if !ok || want.Sign() <= 0 {
		return "0"
	}
	fee := p.rawFee
	if p.side == venue.Sell {
		fee, _ = venue.MinAfterSlippage(p.rawFee, p.bps)
	}
	n, ok := new(big.Int).SetString(fee, 10)
	if !ok || n.Cmp(big.NewInt(1)) <= 0 {
		return "1"
	}
	return n.Sub(n, big.NewInt(1)).String()
}

// toQuote turns a quoted swap into the shared quote format, with a stock's amounts in shares, pricing it in USDC per token or share and showing the fee in USDC.
func (p swapPlan) toQuote() venue.Quote {
	q := venue.Quote{
		Venue:       venue.Jupiter,
		Symbol:      p.symbol,
		Side:        p.side,
		InAmount:    rawToShares(p.rawIn, p.in.Decimals, p.multOf(p.in)),
		OutAmount:   rawToShares(string(p.quote.OutAmount), p.out.Decimals, p.multOf(p.out)),
		PriceImpact: string(p.quote.PriceImpactPct),
	}
	if p.feeBps > 0 {
		q.Fee, q.FeeBps = venue.FromUnits(p.rawFee, usdcDecimals), p.feeBps
	}
	if p.side == venue.Buy {
		q.Price = venue.Ratio(q.InAmount, q.OutAmount)
	} else {
		q.Price = venue.Ratio(q.OutAmount, q.InAmount)
	}
	return q
}

// SpendUSD returns the USD an order spends: a buy's whole size, and nothing for a sell.
func (c *Client) SpendUSD(_ context.Context, req venue.PlaceOrderRequest) (string, error) {
	return venue.SwapSpend(req), nil
}

// Quote returns the expected price and amounts for a market order without placing it.
func (c *Client) Quote(ctx context.Context, req venue.PlaceOrderRequest) (venue.Quote, error) {
	p, err := c.prepare(ctx, req)
	if err != nil {
		return venue.Quote{}, err
	}
	return p.toQuote(), nil
}

// PlaceOrder quotes a market order, has the swap API give us the unsigned swap, checks its route instruction, and sends it to Solana under the swap's Policy.
func (c *Client) PlaceOrder(ctx context.Context, req venue.PlaceOrderRequest) (venue.OrderResult, error) {
	if req.Type != venue.MarketOrder {
		return venue.OrderResult{}, fmt.Errorf("jupiter: only market orders are supported: %w", venue.ErrUnsupported)
	}
	if c.sol == nil {
		return venue.OrderResult{}, fmt.Errorf("jupiter: solana client: %w", venue.ErrNotConfigured)
	}
	if _, err := solana.ParseKey(req.Account); err != nil {
		return venue.OrderResult{}, fmt.Errorf("jupiter: %w", err)
	}
	p, err := c.prepare(ctx, req)
	if err != nil {
		return venue.OrderResult{}, err
	}
	policy, err := c.swapPolicy(req.Account, p)
	if err != nil {
		return venue.OrderResult{}, err
	}
	raw, lastValid, err := c.api.transaction(ctx, p)
	if err != nil {
		return venue.OrderResult{}, err
	}
	if err := c.checkRoute(raw, p, policy.Expect[0].MinDelta); err != nil {
		return venue.OrderResult{}, err
	}
	policy.LastValidBlockHeight = lastValid
	ctx = signer.WithTrade(ctx, signer.Swap(req.Symbol, venue.SwapSpend(req)))
	sig, err := c.sol.SendSerialized(ctx, req.Account, raw, policy)
	res, err := solana.SwapOutcome(venue.OrderResult{Venue: venue.Jupiter, Symbol: req.Symbol, ClientID: req.ClientID}, sig, err)
	if err != nil {
		return res, fmt.Errorf("jupiter: %w", err)
	}
	return res, nil
}

// allowedPrograms lists the only programs a swap may call: Jupiter's, the compute budget, the associated token and both token programs.
func (c *Client) allowedPrograms() []string {
	return []string{
		c.cfg.ProgramID,
		solana.ComputeBudgetProgram,
		solana.AssociatedTokenProgram,
		solana.TokenProgram,
		solana.Token2022Program,
	}
}

// swapPolicy sets the rules the swap must pass before it is signed: allowed programs and signer, fee caps and balance changes in raw units. The user's checks already include the platform fee, since a buy's fee comes out of the USDC paid in and a sell's quoted out amount is net of it; with a fee, the swap must also write our fee account and grow its USDC by at least minFee, so a fee sent anywhere else is refused.
func (c *Client) swapPolicy(user string, p swapPlan) (solana.Policy, error) {
	minOut, ok := venue.MinAfterSlippage(string(p.quote.OutAmount), p.bps)
	if !ok {
		return solana.Policy{}, fmt.Errorf("jupiter: quote out amount is not a positive integer: %w", venue.ErrUpstream)
	}
	if minOut == "0" {
		return solana.Policy{}, fmt.Errorf("jupiter: order too small to bound slippage: %w", venue.ErrInvalidOrder)
	}
	policy := solana.Policy{
		AllowedPrograms:     c.allowedPrograms(),
		AllowedSigners:      []string{user},
		MaxComputeUnitPrice: c.cfg.MaxComputeUnitPrice,
		Expect: []solana.BalanceChange{
			{Owner: user, Mint: p.out.Mint, MinDelta: minOut},
			{Owner: user, Mint: p.in.Mint, MaxDecrease: p.rawIn},
		},
		MaxSOLSpend: c.cfg.MaxSOLSpendLamports,
	}
	if p.feeBps > 0 {
		minFee := p.minFee()
		policy.RequiredWritable = []string{c.feeAccount}
		policy.Expect = append(policy.Expect, solana.BalanceChange{Owner: c.cfg.FeeOwner, Mint: USDCMint, MinDelta: minFee})
	}
	return policy, nil
}

// CancelOrder is not supported because Jupiter swaps fill at once and never rest.
func (c *Client) CancelOrder(ctx context.Context, req venue.CancelOrderRequest) (venue.OrderResult, error) {
	return venue.OrderResult{}, venue.ErrUnsupported
}

// CancelAll is not supported because Jupiter swaps fill at once and never rest.
func (c *Client) CancelAll(ctx context.Context, account, symbol string) ([]venue.OrderResult, error) {
	return nil, venue.ErrUnsupported
}
