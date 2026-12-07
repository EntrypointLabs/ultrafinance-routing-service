// Package wallet has the wallet service sign customers' Hyperliquid trading
// actions and Solana venue transactions with the customer's own wallet.
//
// # How it works
//
// It finds the business and customer behind an account once and keeps them,
// and keeps the builder fee (Hyperliquid) or spot fee (Solana) the account's
// orders carry for a short time. Hyperliquid actions are sent with a token
// holding hyperliquid:sign, and the signature must recover to the account.
// Solana transactions are signed per venue: Client.Solana returns a signer for
// one venue, the request carries that venue and a request id taken from the
// transaction's hash, and the signed transaction must be the same message
// signed by the account. Both resend the same body on a network error or 5xx
// (the wallet replays what it stored) and turn every refusal into a venue
// error.
package wallet
