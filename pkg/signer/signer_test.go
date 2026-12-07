// Checks what the signer package carries and refuses: the trade and collateral details a venue puts in the context
// for the signer, how a swap and a perp order describe themselves, and that the unconfigured signer signs nothing and
// is no spot fee source.

package signer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTradeContext checks a TradeInfo put in the context comes back unchanged, and an empty context carries none.
func TestTradeContext(t *testing.T) {
	_, ok := TradeFrom(context.Background())
	assert.False(t, ok)

	info := TradeInfo{Market: "SOL", NotionalUSDC: "301", Leverage: "5", ReduceOnly: false}
	got, ok := TradeFrom(WithTrade(context.Background(), info))
	require.True(t, ok)
	assert.Equal(t, info, got)

	_, ok = CollateralFrom(WithTrade(context.Background(), info))
	assert.False(t, ok, "a trade is not a collateral move")
}

// TestSwap checks a buy spends its whole size in USDC and a sell spends none, with no leverage either way.
func TestSwap(t *testing.T) {
	assert.Equal(t, TradeInfo{Market: "NVDAx/USDC", NotionalUSDC: "25.5"}, Swap("NVDAx/USDC", true, "25.5"))
	assert.Equal(t, TradeInfo{Market: "NVDAx/USDC", NotionalUSDC: "0"}, Swap("NVDAx/USDC", false, "25.5"))
}

// TestPerpOrder checks an opening perp order names its notional and leverage, and a reduce-only one may leave notional empty.
func TestPerpOrder(t *testing.T) {
	assert.Equal(t, TradeInfo{Market: "SOL", NotionalUSDC: "301", Leverage: "5"}, PerpOrder("SOL", "5", "301", false))
	closing := PerpOrder("SOL", "5", "", true)
	assert.Equal(t, TradeInfo{Market: "SOL", Leverage: "5", ReduceOnly: true}, closing)
	assert.Empty(t, closing.NotionalUSDC)
}

// TestCollateralContext checks a collateral move put in the context comes back unchanged and is not mistaken for a trade.
func TestCollateralContext(t *testing.T) {
	_, ok := CollateralFrom(context.Background())
	assert.False(t, ok)

	for _, move := range []Collateral{{Kind: CollateralDeposit, Amount: "1000000"}, {Kind: CollateralWithdraw, Amount: "5"}} {
		ctx := WithCollateral(context.Background(), move)
		got, ok := CollateralFrom(ctx)
		require.True(t, ok)
		assert.Equal(t, move, got)
		_, ok = TradeFrom(ctx)
		assert.False(t, ok, "a collateral move is not a trade")
	}
}

// fixedFee is a spot fee source that answers every account with the same fee.
type fixedFee int

// SpotFeeFor returns the fixed fee whatever the account.
func (f fixedFee) SpotFeeFor(context.Context, string) (int, error) {
	return int(f), nil
}

// TestSpotFeeSource checks a fee source answers in tenths of a basis point, and that Unconfigured is not one, so an
// unwired service passes a nil source and charges no spot fee rather than failing every swap.
func TestSpotFeeSource(t *testing.T) {
	var src SpotFeeSource = fixedFee(25)
	fee, err := src.SpotFeeFor(context.Background(), "acct")
	require.NoError(t, err)
	assert.Equal(t, 25, fee)

	_, isSource := any(Unconfigured{}).(SpotFeeSource)
	assert.False(t, isSource)
}

// TestUnconfigured checks the placeholder signer refuses every kind of signing with ErrNotConfigured.
func TestUnconfigured(t *testing.T) {
	ctx := context.Background()
	var (
		sol Solana      = Unconfigured{}
		evm EVM         = Unconfigured{}
		hl  Hyperliquid = Unconfigured{}
	)
	tx, err := sol.SignTransaction(ctx, "acct", []byte{1})
	assert.ErrorIs(t, err, ErrNotConfigured)
	assert.Nil(t, tx)
	sig, err := evm.SignTypedData(ctx, "acct", []byte("{}"))
	assert.ErrorIs(t, err, ErrNotConfigured)
	assert.Nil(t, sig)
	hsig, err := hl.SignHyperliquid(ctx, HyperliquidRequest{Account: "acct"})
	assert.ErrorIs(t, err, ErrNotConfigured)
	assert.Zero(t, hsig)
}
