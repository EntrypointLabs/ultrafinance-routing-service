// Orders on Jupiter prediction markets: POST /orders builds a buy (size in USDC) or a sell (size in contracts) that
// Jupiter's order authority has co-signed; the reply must echo the request and keep its limit price within
// JUPITER_PM_MAX_SLIPPAGE_BPS of the market, and the Solana client checks it against a Policy before signing and
// sending. A sent order only opens an order account that Jupiter's keepers fill later; Jupiter documents no cancel.

package jupiterpm

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/jupiter"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/signer"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// codeInsufficientFunds is the code Jupiter answers an order with when the account holds too little.
const codeInsufficientFunds = "INSUFFICIENT_FUNDS"

var ErrSlippageExceeded = fmt.Errorf("jupiter pm: price moved beyond the slippage cap: %w", venue.ErrRejected)

// createOrderRequest is the body of POST /orders: a buy names the market and the USDC to deposit, a sell names the position and the micro contracts to sell.
type createOrderRequest struct {
	OwnerPubkey    string `json:"ownerPubkey"`
	MarketID       string `json:"marketId,omitempty"`
	PositionPubkey string `json:"positionPubkey,omitempty"`
	IsYes          bool   `json:"isYes"`
	IsBuy          bool   `json:"isBuy"`
	ContractsMicro string `json:"contractsMicro,omitempty"`
	DepositAmount  string `json:"depositAmount,omitempty"`
	DepositMint    string `json:"depositMint,omitempty"`
}

// createdOrder is the order POST /orders says its transaction opens, with prices and fees in micro USD.
type createdOrder struct {
	OrderPubkey          string    `json:"orderPubkey"`
	UserPubkey           string    `json:"userPubkey"`
	MarketID             string    `json:"marketId"`
	PositionPubkey       string    `json:"positionPubkey"`
	IsBuy                bool      `json:"isBuy"`
	IsYes                bool      `json:"isYes"`
	ContractsMicro       venue.Num `json:"contractsMicro"`
	MaxBuyPriceUsd       venue.Num `json:"maxBuyPriceUsd"`
	MinSellPriceUsd      venue.Num `json:"minSellPriceUsd"`
	EstimatedTotalFeeUsd venue.Num `json:"estimatedTotalFeeUsd"`
}

// txMeta is the last block height at which a transaction Jupiter built may still land.
type txMeta struct {
	LastValidBlockHeight uint64 `json:"lastValidBlockHeight"`
}

// createOrderResponse is the reply of POST /orders: the transaction to sign, its last valid block height, who must sign it and the order it opens.
type createOrderResponse struct {
	Transaction     string       `json:"transaction"`
	TxMeta          *txMeta      `json:"txMeta"`
	RequiredSigners []string     `json:"requiredSigners"`
	ExecutionModel  string       `json:"executionModel"`
	Order           createdOrder `json:"order"`
}

// orderPlan holds everything worked out for an order before it is sent.
type orderPlan struct {
	ref  outcome
	req  venue.PlaceOrderRequest
	raw  string
	resp createOrderResponse
}

// buy reports whether the planned order buys contracts.
func (p orderPlan) buy() bool { return p.req.Side == venue.Buy }

// planOrder reads the market fresh, asks Jupiter to build the order and checks the reply matches the request and the market price.
func (c *Client) planOrder(ctx context.Context, req venue.PlaceOrderRequest) (orderPlan, error) {
	if _, err := solana.ParseKey(req.Account); err != nil {
		return orderPlan{}, err
	}
	if req.Side != venue.Buy && req.Side != venue.Sell {
		return orderPlan{}, fmt.Errorf("jupiter pm: side %q: %w", req.Side, venue.ErrInvalidOrder)
	}
	if req.Price != "" {
		return orderPlan{}, fmt.Errorf("jupiter pm: only market orders are supported, price must be empty: %w", venue.ErrInvalidOrder)
	}
	raw, err := venue.ToUnits(req.Size, microDecimals)
	if err != nil {
		return orderPlan{}, fmt.Errorf("jupiter pm: %w", err)
	}
	ref, err := c.liveOutcome(ctx, req.Symbol)
	if err != nil {
		return orderPlan{}, err
	}
	if marketStatus(ref.market) != venue.MarketActive {
		return orderPlan{}, fmt.Errorf("jupiter pm: market %s is %s: %w", req.Symbol, ref.market.Status, venue.ErrInvalidOrder)
	}
	p := orderPlan{ref: ref, req: req, raw: raw}
	body := createOrderRequest{OwnerPubkey: req.Account, IsYes: ref.isYes(), IsBuy: p.buy()}
	if p.buy() {
		body.MarketID, body.DepositAmount, body.DepositMint = ref.market.MarketID, raw, jupiter.USDCMint
	} else {
		if body.PositionPubkey, err = c.positionFor(ctx, req.Account, ref); err != nil {
			return orderPlan{}, err
		}
		body.ContractsMicro = raw
	}
	if err := c.call(ctx, http.MethodPost, "/orders", nil, body, &p.resp); err != nil {
		return orderPlan{}, c.orderRefusal(err)
	}
	if err := p.checkReply(body); err != nil {
		return orderPlan{}, err
	}
	return p, c.checkLimit(p)
}

// orderRefusal turns Jupiter's 400 or 422 for an order it will not build into this service's own refusal, logging Jupiter's code instead of sending it to the caller; too little money is transient, since nothing was sent.
func (c *Client) orderRefusal(err error) error {
	apiErr, ok := errors.AsType[*venue.APIError](err)
	if !ok || (apiErr.Status != http.StatusBadRequest && apiErr.Status != http.StatusUnprocessableEntity) {
		return err
	}
	c.log.Info("jupiter pm refused to build an order", zap.Int("status", apiErr.Status), zap.String("code", apiErr.Code))
	if strings.EqualFold(apiErr.Code, codeInsufficientFunds) {
		return venue.Refusal{Status: http.StatusUnprocessableEntity, Code: venue.CodeInsufficientFunds, Message: "the account does not hold enough to place this order", Transient: true}
	}
	return venue.Refusal{Status: http.StatusUnprocessableEntity, Code: venue.CodeRejected, Message: "Jupiter could not build this order; check the market is open and the size is one it takes"}
}

// positionFor returns the account's position in the outcome, which a sell must name.
func (c *Client) positionFor(ctx context.Context, account string, ref outcome) (string, error) {
	filter := url.Values{"marketId": {ref.market.MarketID}, "isYes": {strconv.FormatBool(ref.isYes())}}
	ps, err := c.positions(ctx, account, filter)
	if err != nil {
		return "", err
	}
	for _, p := range ps {
		if p.Pubkey != "" && p.symbol() == ref.symbol() {
			return p.Pubkey, nil
		}
	}
	return "", fmt.Errorf("jupiter pm: account holds no %s position to sell: %w", ref.symbol(), venue.ErrInvalidOrder)
}

// checkReply refuses a reply that is not for this account, market, side and position, needs another signer, or must execute through Jupiter.
func (p orderPlan) checkReply(body createOrderRequest) error {
	o := p.resp.Order
	if o.UserPubkey != body.OwnerPubkey || o.MarketID != p.ref.market.MarketID || o.IsBuy != body.IsBuy || o.IsYes != body.IsYes {
		return fmt.Errorf("jupiter pm: order reply does not match the request: %w", venue.ErrUpstream)
	}
	if body.PositionPubkey != "" && o.PositionPubkey != body.PositionPubkey {
		return fmt.Errorf("jupiter pm: order reply sells another position: %w", venue.ErrUpstream)
	}
	if slices.ContainsFunc(p.resp.RequiredSigners, func(s string) bool { return s != body.OwnerPubkey }) {
		return fmt.Errorf("jupiter pm: order needs a signer other than the account: %w", venue.ErrUpstream)
	}
	if p.resp.ExecutionModel != "" {
		return fmt.Errorf("jupiter pm: %s orders must execute through Jupiter: %w", p.resp.ExecutionModel, venue.ErrUnsupported)
	}
	return nil
}

// checkLimit refuses with ErrSlippageExceeded an order whose fill price, the most a buy pays or the least a sell takes per contract, is more than JUPITER_PM_MAX_SLIPPAGE_BPS worse than the market's fresh ask or bid.
func (c *Client) checkLimit(p orderPlan) error {
	bid, ask := p.ref.bidAsk()
	market, limit := bid, price(p.resp.Order.MinSellPriceUsd)
	if p.buy() {
		market, limit = ask, price(p.resp.Order.MaxBuyPriceUsd)
	}
	px, ok := new(big.Rat).SetString(market)
	if !ok {
		return fmt.Errorf("jupiter pm: %s has no price to %s at: %w", p.req.Symbol, p.req.Side, venue.ErrInvalidOrder)
	}
	lim, ok := new(big.Rat).SetString(limit)
	if !ok {
		return fmt.Errorf("jupiter pm: order reply has no limit price: %w", venue.ErrUpstream)
	}
	worst := new(big.Rat).Mul(px, big.NewRat(int64(venue.BpsDenom-c.cfg.MaxSlippageBps), venue.BpsDenom))
	tooFar := lim.Cmp(worst) < 0
	if p.buy() {
		worst.Mul(px, big.NewRat(int64(venue.BpsDenom+c.cfg.MaxSlippageBps), venue.BpsDenom))
		tooFar = lim.Cmp(worst) > 0
	}
	if tooFar {
		return fmt.Errorf("fill price %s is more than %d bps from the market's %s for %s: %w", limit, c.cfg.MaxSlippageBps, market, p.req.Symbol, ErrSlippageExceeded)
	}
	return nil
}

// quote turns a planned order into a quote at the market's fresh price with Jupiter's estimated fee; a sell's out amount is its contracts at the bid less that fee.
func (p orderPlan) quote() venue.Quote {
	bid, ask := p.ref.bidAsk()
	fee := micro(p.resp.Order.EstimatedTotalFeeUsd)
	q := venue.Quote{Venue: venue.JupiterPM, Symbol: p.req.Symbol, Side: p.req.Side, InAmount: venue.FromUnits(p.raw, microDecimals), Price: bid, Fee: fee}
	if p.buy() {
		q.Price, q.OutAmount = ask, micro(p.resp.Order.ContractsMicro)
		if q.OutAmount == "" {
			q.OutAmount = venue.Ratio(q.InAmount, ask)
		}
		return q
	}
	out, _ := new(big.Rat).SetString(q.InAmount)
	px, ok := new(big.Rat).SetString(bid)
	if !ok {
		return q
	}
	out.Mul(out, px)
	if f, ok := new(big.Rat).SetString(fee); ok {
		out.Sub(out, f)
	}
	if out.Sign() < 0 {
		out.SetInt64(0)
	}
	q.OutAmount = venue.TrimDecimal(out.FloatString(microDecimals))
	return q
}

// SpendUSD returns the USD an order spends: a buy's whole size, and nothing for a sell.
func (c *Client) SpendUSD(_ context.Context, req venue.PlaceOrderRequest) (string, error) {
	return venue.SwapSpend(req), nil
}

// Quote builds the order without sending it and returns its expected amounts, price and fee; Jupiter needs the account to build it.
func (c *Client) Quote(ctx context.Context, req venue.PlaceOrderRequest) (venue.Quote, error) {
	p, err := c.planOrder(ctx, req)
	if err != nil {
		return venue.Quote{}, err
	}
	return p.quote(), nil
}

// tradingStatus is the reply of GET /trading-status.
type tradingStatus struct {
	TradingActive bool `json:"trading_active"`
}

// PlaceOrder checks trading is open, builds the order, sends its transaction to Solana and reports the order account it opened.
func (c *Client) PlaceOrder(ctx context.Context, req venue.PlaceOrderRequest) (venue.OrderResult, error) {
	if req.Type != venue.MarketOrder {
		return venue.OrderResult{}, fmt.Errorf("jupiter pm: only market orders are supported: %w", venue.ErrInvalidOrder)
	}
	if c.sol == nil {
		return venue.OrderResult{}, fmt.Errorf("jupiter pm: solana client: %w", venue.ErrNotConfigured)
	}
	var st tradingStatus
	if err := c.call(ctx, http.MethodGet, "/trading-status", nil, nil, &st); err != nil {
		return venue.OrderResult{}, err
	}
	if !st.TradingActive {
		return venue.OrderResult{}, fmt.Errorf("jupiter pm: trading is paused: %w", venue.ErrRejected)
	}
	p, err := c.planOrder(ctx, req)
	if err != nil {
		return venue.OrderResult{}, err
	}
	raw, err := solana.DecodeUnsigned(p.resp.Transaction, req.Account)
	if err != nil {
		return venue.OrderResult{}, fmt.Errorf("jupiter pm: %w", err)
	}
	ctx = signer.WithTrade(ctx, signer.Swap(req.Symbol, venue.SwapSpend(req)))
	sig, err := c.sol.SendSerialized(ctx, req.Account, raw, c.orderPolicy(p))
	res, err := solana.SwapOutcome(venue.OrderResult{Venue: venue.JupiterPM, Symbol: req.Symbol, ClientID: req.ClientID}, sig, err)
	if err != nil {
		return res, fmt.Errorf("jupiter pm: %w", err)
	}
	if res.Status == venue.StatusFilled {
		res.Status = venue.StatusOpen
	}
	if p.resp.Order.OrderPubkey != "" {
		res.OrderID = p.resp.Order.OrderPubkey
	}
	return res, nil
}

// orderPolicy sets the rules the transaction must pass before signing: the prediction programs, the account and Jupiter's authority as signers, and on a buy at most the order size in USDC spent.
func (c *Client) orderPolicy(p orderPlan) solana.Policy {
	policy := solana.Policy{
		AllowedPrograms:     []string{c.cfg.ProgramID, solana.ComputeBudgetProgram, solana.AssociatedTokenProgram},
		AllowedSigners:      []string{p.req.Account, c.cfg.Authority},
		MaxComputeUnitPrice: c.cfg.MaxComputeUnitPrice,
		MaxSOLSpend:         c.cfg.MaxSOLSpendLamports,
	}
	if p.resp.TxMeta != nil {
		policy.LastValidBlockHeight = p.resp.TxMeta.LastValidBlockHeight
	}
	if p.buy() {
		policy.Expect = []solana.BalanceChange{{Owner: p.req.Account, Mint: jupiter.USDCMint, MaxDecrease: p.raw}}
	}
	return policy
}

// CancelOrder is not supported because Jupiter documents no way to cancel an order.
func (c *Client) CancelOrder(ctx context.Context, req venue.CancelOrderRequest) (venue.OrderResult, error) {
	return venue.OrderResult{}, fmt.Errorf("jupiter pm: cancel is not offered by the prediction market api: %w", venue.ErrUnsupported)
}

// CancelAll is not supported because Jupiter documents no way to cancel an order.
func (c *Client) CancelAll(ctx context.Context, account, symbol string) ([]venue.OrderResult, error) {
	return nil, fmt.Errorf("jupiter pm: cancel is not offered by the prediction market api: %w", venue.ErrUnsupported)
}
