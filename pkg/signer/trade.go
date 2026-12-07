// What a Solana venue transaction trades, carried in the context from the venue that builds the transaction to the
// signer that sends it to the wallet service, which checks it against the business's market rules. Market is our
// market symbol, the same one callers use in /v1/{venue}/markets/{symbol}, and the vendoring catalog's market.symbol
// must hold that same text: Jupiter "NVDAx/USDC", World the outcome symbol, Phoenix the perp symbol.

package signer

import "context"

// TradeInfo is the order behind a Solana transaction: its market, the USDC a swap spends or an opening perp order
// moves, a perp's leverage and whether it only closes; empty fields are left out, and a transaction with no TradeInfo
// is a cancel or collateral move.
type TradeInfo struct {
	Market       string
	NotionalUSDC string
	Leverage     string
	ReduceOnly   bool
}

// tradeKey is the context key TradeInfo is kept under.
type tradeKey struct{}

// WithTrade returns a copy of ctx that carries info for the signer of the transaction it builds.
func WithTrade(ctx context.Context, info TradeInfo) context.Context {
	return context.WithValue(ctx, tradeKey{}, info)
}

// TradeFrom returns the TradeInfo carried in ctx and whether there is one.
func TradeFrom(ctx context.Context) (TradeInfo, bool) {
	info, ok := ctx.Value(tradeKey{}).(TradeInfo)
	return info, ok
}

// Swap describes a spot or prediction swap on market: a buy spends its whole size in USDC, a sell spends none.
func Swap(market string, buy bool, size string) TradeInfo {
	if !buy {
		return TradeInfo{Market: market, NotionalUSDC: "0"}
	}
	return TradeInfo{Market: market, NotionalUSDC: size}
}

// PerpOrder describes a perp order on market at leverage moving notional USDC, which only closes a position when
// reduceOnly is set; a reduce-only order may leave notional empty.
func PerpOrder(market, leverage, notional string, reduceOnly bool) TradeInfo {
	return TradeInfo{Market: market, Leverage: leverage, NotionalUSDC: notional, ReduceOnly: reduceOnly}
}

// These are the kinds of collateral move a venue transaction can carry.
const (
	CollateralDeposit  = "deposit"
	CollateralWithdraw = "withdraw"
)

// Collateral is a collateral move behind a Solana transaction: a deposit or withdrawal of Amount, in the collateral's
// base units, which the wallet service pins any token approval the transaction gives to.
type Collateral struct {
	Kind   string
	Amount string
}

// collateralKey is the context key Collateral is kept under.
type collateralKey struct{}

// WithCollateral returns a copy of ctx that carries the collateral move for the signer of the transaction it builds.
func WithCollateral(ctx context.Context, c Collateral) context.Context {
	return context.WithValue(ctx, collateralKey{}, c)
}

// CollateralFrom returns the collateral move carried in ctx and whether there is one.
func CollateralFrom(ctx context.Context) (Collateral, bool) {
	c, ok := ctx.Value(collateralKey{}).(Collateral)
	return c, ok
}
