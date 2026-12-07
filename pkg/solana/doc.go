// Package solana signs, sends and confirms Solana transactions for the routing
// service and reads account data over RPC.
//
// # How it works
//
// Client checks a transaction against its Policy (allowed programs and signers,
// accounts it must write, a compute unit price cap, expected balance changes in
// raw base units, no loss or change of hands on any other token account of the
// signer, and a SOL spend cap) before it is signed, sends it through the configured RPC (SOLANA_RPC_FALLBACK_URLS
// for failover), rebroadcasts it every SOLANA_REBROADCAST_INTERVAL and polls
// until it is confirmed or SOLANA_CONFIRM_TIMEOUT passes. A sent transaction is
// only reported expired once the finalized block height passes its last valid
// block height; otherwise it stays unconfirmed. Without a signer it
// refuses to sign. Direct token instructions are refused apart from sync native
// and, when the policy names it (AllowedApprove), one exact SPL approval.
// SendInstructionsVia is for a transaction someone else co-signs and sends:
// it signs, hands it to a Relay, checks the signature it gets back and only
// polls for confirmation.
package solana
