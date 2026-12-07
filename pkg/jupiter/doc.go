// Package jupiter is the routing service's client for spot trading through the
// Jupiter swap aggregator on Solana: crypto tokens and tokenized stocks
// (xStocks such as NVDAx and TSLAx), each traded against USDC.
//
// # How it works
//
// Markets come from the token catalog: the live list of Jupiter-verified tokens
// plus every xStock, refreshed every JUPITER_CATALOG_REFRESH (see
// livecatalog.go), the static fallback before the first fetch, or Config.Tokens
// when set. Prices come from Jupiter's Price API for the tokens asked about,
// cached for JUPITER_PRICE_TTL. A market order
// is one exact-in swap. With JUPITER_SWAP_API=v2, the default, one call to
// GET /swap/v2/build quotes it and returns its raw instructions, address lookup
// tables and blockhash, and we assemble the unsigned v0 transaction for the
// user ourselves (swapv2.go). The Solana client checks it against a Policy
// (only the Jupiter program plus the compute budget, token, Token-2022 and
// associated token programs; the input spent at most the order size and the
// output grown by at least the quote less slippage), then signs it through our
// signer, sends it through our own RPC and confirms it, using the build reply's
// lastValidBlockHeight to tell an expired send apart.
//
// # Which Jupiter swap API, and why
//
// Jupiter's current API is Swap V2 (https://api.jup.ag/swap/v2), which offers
// two paths (https://developers.jup.ag/docs/swap/build.md, "Router vs
// Meta-Aggregator"). The Meta-Aggregator (/order then /execute) is Jupiter's
// default, but Jupiter lands the transaction for us through /execute, JupiterZ
// RFQ routes need a market maker's co-signature added during /execute, Jupiter
// charges its own swap fee, and integrator fees only flow through referral
// accounts set up with Jupiter's referral program
// (https://developers.jup.ag/docs/swap/order-and-execute.md). The Router
// (/build) is the path Jupiter documents for integrators who build, sign and
// send the transaction themselves through their own RPC: it routes through
// Metis only, Jupiter charges no swap fee, and the integrator fee is the same
// platformFeeBps plus feeAccount pair as Swap V1, where the fee account may be
// any token account we control. Jupiter's migration guide sends Swap V1
// /quote and /swap users to /order or /build
// (https://developers.jup.ag/docs/swap/migration/metis-to-build.md), and Swap
// V1 itself is marked "no longer actively maintained" and superseded by Swap
// V2 (https://developers.jup.ag/docs/api-reference/swap/v1/quote.md). So we use
// /build: we keep custody and control of every byte we sign, and the fee model
// does not change.
//
// /build returns loose instructions, so we check every one before assembly: no
// tip, one swap instruction, every program on the swap's allowlist (the compute
// budget only through computeBudgetInstructions, which must be one
// SetComputeUnitPrice), the user the only signer, transaction version 0 (our
// Policy reads v0 and legacy messages), a 32-byte blockhash and a last valid
// block height. We ask for wrapAndUnwrapSol=false, the "high" compute unit
// price percentile and maxBytes 1168, leaving 64 bytes for our compute unit
// limit instruction and the fee account, which Jupiter does not count. Jupiter's
// price is capped at JUPITER_MAX_COMPUTE_UNIT_PRICE, the docs ask integrators
// to simulate for the compute unit limit, so we dry-run the swap at 1,400,000
// units and set 1.2 times what it used, and the price is capped again so the
// priority fee stays within JUPITER_MAX_PRIORITY_FEE_LAMPORTS. A transaction
// over Solana's 1232 bytes is refused. The lookup tables are taken from the
// reply to compile the message, and the Policy reads them again from the chain,
// so a reply that misstates a table's contents cannot hide an account.
//
// JUPITER_SWAP_API=v1 switches back to the deprecated Swap V1: GET
// /swap/v1/quote prices the swap and POST /swap/v1/swap returns a whole
// unsigned transaction (swapv1.go). It is a short-lived fallback in case Swap
// V2 misbehaves in production and is to be removed once V2 has run cleanly on
// mainnet. Both paths share every check on the quote, the route instruction,
// the fee and the Policy.
//
// Swap V2 transactions call the same Jupiter v6 swap aggregator program,
// JUP6LkbZbjS1jKKwapdHNy74zcZ3tLUZoi5QNyVTaV4, which Jupiter's docs name as
// the program Metis routes execute through
// (https://developers.jup.ag/docs/swap/routing/rfq/v2/streaming). Swap V2
// builds its V2 routing instructions by default
// (https://developers.jup.ag/docs/swap/migration/metis-to-build.md), which our
// decoder reads below.
//
// # Checking Jupiter's work
//
// Jupiter is not trusted to price or build the swap honestly. A quote must
// echo the request, pay a whole positive amount out, and have a price impact
// (Jupiter's priceImpactPct is a fraction) of at most
// JUPITER_MAX_PRICE_IMPACT_PCT percent. Its out amount, fee left out on both
// sides and USDC taken at one dollar, may be worth at most
// JUPITER_MAX_PRICE_DEVIATION_BPS less than its input at the token's cached
// Price API price; with no cached price, or one older than VENUE_PRICE_MAX_AGE,
// the order is refused. The same bound is then checked against a second price
// that does not come from Jupiter: Hyperliquid's mid for a crypto token
// Hyperliquid lists (cbBTC as BTC, BONK as kBONK per thousand), and for a stock
// the indicative share price the xStocks API publishes at
// /public/assets/{symbol}/price-data
// (https://docs.xstocks.fi/apis/openapi). A token with no second price is
// logged and checked against Jupiter alone; a source that fails refuses it.
//
// The balance checks only hold in simulation, so the route instruction is
// also decoded: the transaction must hold exactly one Jupiter instruction, an
// exact-in route, shared_accounts_route, route_v2 or shared_accounts_route_v2,
// whose in_amount is the order size, whose slippage_bps is at most ours, whose
// platform_fee_bps is our fee rate, whose positive_slippage_bps (v2 only) is
// zero, and whose quoted_out_amount less its
// slippage is at least our minimum out, which is what the program enforces on
// chain. Exact-out routes, token ledger routes, any other Jupiter instruction,
// a route plan step (v1 or v2) of a swap variant we do not know and data that
// does not decode exactly to its end are all refused. Discriminators are Anchor's first eight bytes
// of sha256("global:<instruction name>"). The argument layouts and the Swap and
// CandidateSwap enums come from Jupiter's published IDL and the decoder
// generated from the on-chain IDL:
//
//   - https://github.com/jup-ag/jupiter-cpi/blob/main/idl.json
//   - https://github.com/jup-ag/instruction-parser/blob/main/src/idl/jupiter.ts
//   - https://github.com/sevenlabs-hq/carbon/tree/main/decoders/jupiter-swap-decoder/src
//
// The unit of priceImpactPct follows Jupiter's own plugin, which shows it
// times 100 as a percentage:
// https://github.com/jup-ag/plugin/blob/main/src/components/PriceInfo/index.tsx
//
// # Platform fee
//
// Each swap carries the business's spot fee as Jupiter's platform fee, always
// in USDC: a buy takes it from the USDC paid in and a sell from the USDC paid
// out, which Jupiter allows for exact-in swaps because the fee account's mint
// may be either side of the pair. The fee comes from a signer.SpotFeeSource in
// tenths of a basis point and is rounded down to Jupiter's whole basis points
// (25.5 bps becomes 25), so we never overcharge; above JUPITER_MAX_FEE_BPS the
// order is refused. On Swap V2 it is sent as platformFeeBps with feeAccount,
// the classic USDC associated token account of JUPITER_FEE_OWNER, on the build
// call; the reply does not echo the fee, so its rate is checked in the route
// instruction. On Swap V1 platformFeeBps goes on the quote, whose platformFee
// must echo it, and feeAccount on the swap call. We work the
// fee out ourselves, on a buy from the USDC paid in and on a sell from the
// gross USDC out worked back from the quote's net out amount, and on Swap V1
// refuse a quote whose fee is zero or more than one unit below ours. Jupiter's
// /build docs do not say whether outAmount is net of the platform fee as Swap
// V1's is; we assume it is, and if it were not the Policy's minimum out and fee
// checks would refuse the swap rather than overpay, so the first live swap with
// a fee confirms it. The Policy then
// requires the fee account to be written and its USDC to grow by at least our
// fee less one unit of rounding, and on a sell less slippage too, but never
// less than one unit, so a fee sent anywhere else is refused. A zero fee,
// a fee under one basis point, no fee source or no JUPITER_FEE_OWNER sends
// neither field. Quotes show the fee in USDC and its basis points.
//
// # xStock units and multipliers
//
// Crypto amounts are raw token units divided by the token's decimals. xStocks
// are Token-2022 tokens with the Scaled UI Amount extension: they move on chain
// in raw units, and a share is raw units times a multiplier that changes with
// dividends and splits. Following xStocks' guidance
// (https://docs.xstocks.fi/developers/multipliers) callers see shares: a stock
// market's ticker price is Jupiter's per-share usdPrice, a sell size is shares,
// turned into raw units by dividing by the multiplier and rounding down, and
// quotes and balances come back in shares, raw times the multiplier cut to whole
// base units as Token-2022 does. Markets mark stocks with units "shares" and
// show the multiplier. A buy is sized in USDC, so it needs no conversion. Swap
// quotes, route checks and the Policy stay in raw units, and the price check
// prices a raw token at usdPrice times the multiplier.
//
// The multiplier is read from each mint's scaledUiAmountConfig over our own
// RPC: newMultiplier once newMultiplierEffectiveTimestamp has passed, the stored
// multiplier before (the stored field is not updated when the time passes). The
// reading is cached for JUPITER_MULTIPLIER_TTL and reread once a scheduled
// change takes effect. A stock whose multiplier cannot be read is not traded or
// quoted, nor is one whose Price API scaledUiConfig (sent only when the
// multiplier is not 1) differs from the chain by more than 1e-9 relative or in
// its effective time. Trading and quotes in a stock are paused from
// JUPITER_MULTIPLIER_PAUSE before to the same after its scheduled change.
package jupiter
