// Package signer names what needs signing and by whom.
//
// # How it works
//
// Solana transactions are signed by a Solana signer, a customer's Hyperliquid
// trading actions by the wallet service (which also says which builder fee the
// account's orders carry, through BuilderSource), and typed data by an EVM
// signer. A SpotFeeSource, which the wallet service is meant to become, says
// the spot fee a customer's Jupiter swaps carry. A venue puts the order behind
// a Solana transaction in the context with WithTrade (a TradeInfo: market,
// USDC spent, leverage, reduce-only) so the wallet service can check it
// against the business's market rules; a deposit or withdrawal puts its
// Collateral (kind and base-unit amount) there with WithCollateral instead.
// Unconfigured stands in for any of them until one is wired, so writes
// fail with ErrNotConfigured instead of signing anything.
package signer
