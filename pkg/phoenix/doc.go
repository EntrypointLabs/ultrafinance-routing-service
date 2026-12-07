// Package phoenix is the routing service's client for the Phoenix perpetuals
// exchange on Solana.
//
// # How it works
//
// Client reads markets, leverage tiers and accounts from Phoenix's API and
// builds trading instructions, which the Solana client signs with a Solana
// signer and sends. Slippage, compute unit price, SOL spend and leverage
// (PHOENIX_MAX_LEVERAGE) are capped by its settings. Orders are still built by
// Phoenix's API, but before signing the place-order instruction is decoded and
// its side, size, price bound, reduce-only flag and market are compared with
// the request, any target leverage is capped, and any Phoenix instruction an
// order does not need is refused.
//
// A take-profit or stop-loss is sent leg by leg as greaterTrigger and
// lessTrigger (ConditionalTriggerRequest, never the deprecated tpSl), priced
// in ticks by us: the trigger rounded as order_price_to_ticks rounds the
// closing side, a take-profit as a limit at its trigger, and a stop-loss as an
// IOC exactly PHOENIX_MAX_SLIPPAGE past its trigger, rounded to the tick that
// stays within it. A limit order with legs goes to
// /v1/ix/place-isolated-limit-order-with-conditionals and comes back as one
// place_limit_order_with_conditionals (a reduce-only limit order with legs is
// refused, as that request has no reduce-only flag); a market order sends
// sizePercent 100. Every leg Phoenix returns must be one we sent, once, with
// the same side, trigger, order kind and execution ticks. Phoenix's server
// handling of these per-leg fields (the side being the leg's trade side, the
// "limit"/"ioc" kinds and the tick prices) is read from rise-public's request
// types only and must be confirmed on one small live order before release.
//
// A cancel's transaction may hold only the one
// cancel_conditional_order it asked for, on one of the wallet's own trader
// accounts. Orders carry a signer.TradeInfo (market,
// leverage, reduce-only); deposits and withdrawals carry a signer.Collateral
// (kind and base-unit amount) instead, and registration carries neither.
//
// Deposit and Withdraw build their instructions locally from the exchange's
// dynamic accounts at /v1/view/exchange/keys, checking the global config,
// global vault and trader index accounts against their derivations; Withdraw
// first requires a healthy, safe cross-margin account and at most its
// withdrawable collateral. Withdraw's policy allows its one SPL approval, of
// exactly the amount from the wallet's canonical-token account to the Ember
// state, and no other.
//
// Trader-state margin numbers arrive as rust/types/src/core.rs Decimal
// objects, {value, decimals, ui}; value and decimals are read exactly and ui
// is never read. A margin with a number missing or in another shape, an
// unknown risk state or tier, or a subaccount sent with marginError instead of
// margin fails AccountState and Withdraw rather than count as zero.
//
// # Source
//
// Program ids, PDA seeds, discriminators and instruction layouts are ported
// from github.com/Ellipsis-Labs/rise-public at commit
// eee611d22791bf56f88d9ec23f83815f387658fe:
//
//   - rust/ix/src/constants.rs: program ids, USDC mint, PDA seeds
//   - rust/ix/src/discriminants.rs: sha256("global:"+name)[:8] tags
//   - rust/accounts/src/pda.rs: trader, global trader index, active trader buffer
//   - rust/ix/src/deposit_funds.rs, withdraw_funds.rs, register_trader.rs
//   - rust/ix/src/ember_deposit.rs, ember_withdraw.rs (the Ember USDC conversion program)
//   - rust/ix/src/create_ata.rs, spl_approve.rs, order_packet.rs, transfer_collateral.rs
//   - rust/ix/src/conditional_order.rs: the conditional order and place_limit_order_with_conditionals accounts and data
//   - rust/types/src/ix.rs and ts/src/api/orders/types.ts: ConditionalTriggerRequest and the order requests' greaterTrigger, lessTrigger and sizePercent
//   - rust/core/src/order_tickets.rs: order_kind_api_string; rust/math/src/market_math.rs: order_price_to_ticks rounding
//   - rust/core/src/tx_builder.rs: build_deposit_funds, build_withdraw_funds_base_units, build_register_trader
//   - rust/ix/src/onboard_trader_delegated.rs, rust/api/src/routes/exchange.rs: the onboarder's capability grant and the registration routes
//   - rust/types/src/trader.rs and rust/accounts/src/trader/mod.rs: trader capabilities and the trader account's size
//   - ts/src/ixs/collateral.ts: buildDepositIxsResolved, buildWithdrawIxsResolved
//   - ts/src/core/constants.ts, ts/src/pdas.ts, ts/tests/pda-addresses.test.ts
//   - rust/types/src/exchange.rs and rust/api/src/routes/exchange.rs: exchange keys
//   - test-fixtures/sdk-instruction-fixtures.json, default-localnet.json and instructions.json: test vectors
//
// # Registration
//
// Register asks /v1/exchange/build-register-ixs for register_trader (when the
// account does not exist) and set_trader_capabilities_delegated, checks them
// against register_trader.rs and onboard_trader_delegated.rs (the wallet's own
// cross-margin account, paid for by the wallet, every capability granted by
// the configured PHOENIX_ONBOARDER, the exchange's trader index accounts, and
// nothing else but compute budget settings), has the wallet sign as fee payer
// and posts the transaction to /v1/exchange/send-register-ixs, where Phoenix's
// onboarder co-signs and sends it; the client then waits for it to confirm.
// An account whose trader state shows every capability is reported as
// registered and nothing is sent. Neither the docs nor rise-public publish the
// onboarder's key, so registration is refused until PHOENIX_ONBOARDER is set.
// The permission account the grant writes is not derived: the source does not
// say which authority it is derived from for this route.
package phoenix
