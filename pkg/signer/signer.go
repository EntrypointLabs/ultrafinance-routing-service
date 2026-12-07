// Package signer names what needs signing and by whom: Solana transactions by a Solana signer, a customer's
// Hyperliquid trading actions by the wallet service, which holds the customer's wallet and says which builder fee
// the customer's orders carry, and typed data by an EVM signer, which the wallet service uses for its own wallets. A SpotFeeSource
// names the spot fee a customer's swaps carry. Unconfigured stands in for any of them until one is
// wired, so writes fail with ErrNotConfigured instead of signing anything.

package signer

import (
	"context"
	"errors"
	"fmt"
)

var ErrNotConfigured = errors.New("signer: not configured")

var ErrNonceReused = errors.New("signer: nonce already signed for a different action")

// Solana signs Solana transactions for an account.
type Solana interface {
	SignTransaction(ctx context.Context, account string, unsignedTx []byte) ([]byte, error)
}

// EVM signs structured messages for an Ethereum-style account; the wallet service uses it for its own wallets.
type EVM interface {
	SignTypedData(ctx context.Context, account string, typedDataJSON []byte) ([]byte, error)
}

// HyperliquidSignature is a Hyperliquid action signature split into the r, s and v parts the exchange expects.
type HyperliquidSignature struct {
	R string
	S string
	V int
}

// Hyperliquid has a customer's Hyperliquid trading action signed by the customer's own wallet.
type Hyperliquid interface {
	SignHyperliquid(ctx context.Context, req HyperliquidRequest) (HyperliquidSignature, error)
}

// HyperliquidRequest is one action to sign: the account, the action packed as Hyperliquid hashes it, its nonce and
// the typed data the signature must verify against.
type HyperliquidRequest struct {
	Account   string
	Action    []byte
	Nonce     int64
	TypedData []byte
}

// LeverageAboveCapError refuses an opening order because the account's leverage on a market is above the
// business's cap; lowering leverage to Cap and trying again lets the order through.
type LeverageAboveCapError struct {
	Asset   int
	Cap     int
	Message string
}

// Error says what the wallet service refused and why.
func (e LeverageAboveCapError) Error() string {
	return fmt.Sprintf("signer: leverage on asset %d is above the %dx cap: %s", e.Asset, e.Cap, e.Message)
}

// BuilderFee is the builder an order must name and the fee it charges, in tenths of a basis point.
type BuilderFee struct {
	Address string
	Fee     int
}

// BuilderSource tells which builder and fee a customer account's orders must carry now; nil means none.
type BuilderSource interface {
	BuilderFor(ctx context.Context, account string) (*BuilderFee, error)
}

// SpotFeeSource tells the spot trading fee a customer account's swaps must carry now, in tenths of a basis point; 0 means none.
type SpotFeeSource interface {
	SpotFeeFor(ctx context.Context, account string) (int, error)
}

// BuilderFeeMismatchError refuses an order whose builder fee is not the account's; Want is what it must carry, nil for none.
type BuilderFeeMismatchError struct {
	Want    *BuilderFee
	Message string
}

// Error says what the wallet service refused and why.
func (e BuilderFeeMismatchError) Error() string {
	return "signer: the order's builder fee is not the account's: " + e.Message
}

// Unconfigured is a placeholder signer that always says signing is not set up.
type Unconfigured struct{}

// SignTransaction always fails because no Solana signer is set up.
func (Unconfigured) SignTransaction(context.Context, string, []byte) ([]byte, error) {
	return nil, ErrNotConfigured
}

// SignTypedData always fails because no Ethereum signer is set up.
func (Unconfigured) SignTypedData(context.Context, string, []byte) ([]byte, error) {
	return nil, ErrNotConfigured
}

// SignHyperliquid always fails because no wallet service is set up.
func (Unconfigured) SignHyperliquid(context.Context, HyperliquidRequest) (HyperliquidSignature, error) {
	return HyperliquidSignature{}, ErrNotConfigured
}
