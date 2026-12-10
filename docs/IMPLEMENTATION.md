# Implementation notes

## Jupiter prediction markets

Venue `jupiter_pm`, package `pkg/jupiterpm`. Jupiter's binary YES/NO prediction markets on Solana (mostly mirrored from Polymarket), traded in USDC through the Prediction Market API (beta) at `https://api.jup.ag/prediction/v1`. It is a separate product from the spot venue `jupiter` and shares only its API key (`JUPITER_API_KEY`; one Jupiter key covers every Jupiter API) and the shared venue HTTP call (`venue.Endpoint.CallJSON`), which both packages now use.

### Endpoints used

| Call | Used for | Docs |
| --- | --- | --- |
| `GET /events?provider=polymarket&includeMarkets=true&sortBy=volume&sortDirection=desc&start&end` | cached catalog of the busiest events | https://developers.jup.ag/docs/api-reference/prediction/get-events.md |
| `GET /events/{eventId}` | event title for a market outside the catalog | https://developers.jup.ag/docs/api-reference/prediction/get-event.md |
| `GET /markets/{marketId}` | fresh price for ticker, quotes and orders; markets outside the catalog | https://developers.jup.ag/docs/api-reference/prediction/get-market.md |
| `GET /orderbook/{marketId}` | order book | https://developers.jup.ag/docs/api-reference/prediction/get-orderbook.md |
| `GET /trading-status` | refuse orders while trading is paused | https://developers.jup.ag/docs/api-reference/prediction/get-trading-status.md |
| `POST /orders` | build a buy or a sell transaction (also used by quotes, without sending) | https://developers.jup.ag/docs/api-reference/prediction/create-order.md |
| `GET /positions?ownerPubkey&marketId&isYes` | account positions; the position a sell names | https://developers.jup.ag/docs/api-reference/prediction/get-positions.md |
| `GET /orders?ownerPubkey` | open orders (status `pending`) | https://developers.jup.ag/docs/api-reference/prediction/get-orders.md |
| `POST /positions/{positionPubkey}/claim` | claim a resolved winning position's payout | https://developers.jup.ag/docs/openapi-spec/prediction/prediction.yaml |

Overview, fees and fractional contracts: https://developers.jup.ag/docs/prediction/index.md. Trading flow: https://developers.jup.ag/docs/prediction/trading-lifecycle.md, https://developers.jup.ag/docs/prediction/open-positions.md, https://developers.jup.ag/docs/prediction/manage-positions.md. OpenAPI spec: https://developers.jup.ag/docs/openapi-spec/prediction/prediction.yaml (its YAML 1.1 parse turns the order book keys `yes`/`no` into `true`/`false`; the live API answers `yes`, `no`, `yes_dollars`, `no_dollars`).

Not used: `POST /execute` (we send through our own RPC, as Jupiter allows), `DELETE /positions/{positionPubkey}` (a sell of the whole position; `POST /orders` with `isBuy: false` sells any size), `GET /history` (the wallet service books fills from it; see below), profiles, leaderboards, Jupiter Forecast (`provider=bisonfi`, which executes through `/execute` as an atomic swap).

### Shape

- Every market becomes two outcomes, `<marketId>:YES` and `<marketId>:NO`, the same shape World uses. `extra.eventTitle`, `extra.eventId` and `extra.marketTitle` let the frontend group questions under events; `title` is `<event title>: <market title>`.
- Status: a market with a `result` is `resolved`, `open` is `active`, anything else (`closed`, `cancelled`) is `closed`.
- Prices and dollar amounts arrive in micro USD (1000000 = $1) and contracts in micro contracts; both are shown as decimals. Bid and ask are Jupiter's `sell*PriceUsd` and `buy*PriceUsd`; a zero means no price.
- The order book lists bids on both sides; an ask for YES at p is a bid for NO at 1 - p.
- Jupiter gives no per-market volume or open interest, so those figures are null.
- The catalog is the `JUPITER_PM_MAX_CATALOG_EVENTS` busiest events (default 100, about 3,400 markets). Listing every event would mean hundreds of MB per refresh (100 events with markets are about 11 MB). Any market outside the catalog is still readable and tradable by symbol.

### Orders

- Buy `size` is USDC to deposit (Jupiter's minimum is $5); sell `size` is contracts, sold from the account's position for that outcome. Only market orders; no price.
- `POST /orders` returns a v0 transaction that Jupiter's order authority has already signed; the user's slot is empty and the user pays the fee. We check that the reply echoes the account, market, side and position; that it names no other required signer; and that `executionModel` is empty (keeper-filled, not a Forecast swap). Jupiter sets the order's worst fill price itself (`maxBuyPriceUsd` for a buy, `minSellPriceUsd` for a sell, documented as the max / min fill price), allows up to `maxSlippageBps` 2500, and documents no parameter to tighten it (`slippageBps`, `maxSlippageBps` and `minSellPriceSlippageBps` on `POST /orders` were tried and ignored). In the replies seen the fill price sat at the book (a live buy came back with `maxBuyPriceUsd` equal to the ask and `slippageBps` 0). Before signing we compare that fill price with the fresh ask / bid from `GET /markets/{marketId}`; if it is more than `JUPITER_PM_MAX_SLIPPAGE_BPS` (default 300, 3%) worse, the order is refused with `ErrSlippageExceeded` (wraps `venue.ErrRejected`, so HTTP 422) and nothing is signed or sent. These limit prices are read from the JSON reply, not decoded from the instruction.
- Policy: only the prediction program, compute budget and associated token programs; only the user and `JUPITER_PM_AUTHORITY` as signers; on a buy the user's USDC may fall by at most the order size; on a sell no token account of the user may shrink. Compute unit price and SOL spend are capped.
- The transaction only creates an order account; Jupiter's keepers fill it later. A confirmed order is reported `open` with `orderId` = the order account and `txId` = the signature; it shows in open orders until filled.
- Region: Jupiter refuses buys from US, South Korean and Australian IPs (`unsupported_region`), so the server's region matters; production runs in the UK.
- Cancels are unsupported (501): the docs mention cancelling pending orders, but the OpenAPI spec (checked 2026-12-09) has no cancel route; its only order routes are `GET`/`POST /orders`, `GET /orders/{orderPubkey}` and `GET /orders/status/{orderPubkey}`.
- Claims: `POST /v1/jupiter_pm/accounts/{account}/claim` with the outcome `symbol` pays out a winning position. Only a position `GET /positions` marks `claimable` is claimed; an already claimed or not yet claimable one answers 422 and one not held 404, before Jupiter is asked. The reply must name the same position and owner; the Policy is the order Policy with no balance allowed to fall, and the wallet gets it as a sell of the outcome with no USDC spent. `orderId` is the position account and `filled` the contracts paid out at 1 USDC each.
- Order history and fills are the fills the wallet service booked from Jupiter's `GET /history` (see "Booked fills").
- Every write goes through the existing per-caller Idempotency-Key store on the `/v1/{venue}` write routes; nothing venue-specific was needed.

### Addresses read from mainnet, not from the docs

- Program `3ZZuTbwC6aJbvteyVxXUS7gtFYdf7AuXeitx6VyvjvUp`: the owner of the vault account `GET /vault-info` returns, and the program every CreateOrder2 transaction calls.
- Order authority `AJooF3xRkSx1PUC5Y9dNZHy9LMHcx5xKhPxj4iW4jepf`: the second signer on every CreateOrder/CreateOrder2 transaction, already signed in `POST /orders` replies.

Both are settings (`JUPITER_PM_PROGRAM_ID`, `JUPITER_PM_AUTHORITY`) so they can be corrected without a release.

## World

Source: World's official docs at https://docs.world.xyz (index `llms.txt`, OpenAPI specs `api/metadata-openapi.json` and `api/order-openapi.json`, the Positions page `api/portfolio/positions.md`, the Track Positions recipe and the Transaction Submission page), read 2026-12-07 and 2026-12-08, plus live calls to the public markets proxy.

### Endpoints used

| What | Endpoint | Key |
| --- | --- | --- |
| Market list | `GET /api/v1/markets?status=active&limit=200&cursor=` on `https://api.world.xyz` (`WORLD_MARKETS_URL`) with a key, on the public proxy `markets-api-proxy.world-xyz.workers.dev` (`WORLD_PUBLIC_MARKETS_URL`) without one | `api.world.xyz`: `x-api-key`; proxy: never |
| Event titles | `GET /api/v1/events?status=active&kind=all&limit=200&cursor=`, same host | as above |
| Positions | `GET /api/v1/positions?wallet=` on `api.world.xyz`, only with a key | `x-api-key` |
| Quote and order transaction | `GET /order` on `https://quote-api.world.xyz` with `dynamicComputeUnitLimit=true` | `x-api-key` |
| Send | JSON-RPC `sendTransaction` (`skipPreflight: true`) to `https://lander.world.xyz` | `x-api-key` |

The old order proxy `aggregator-api-proxy.world-xyz.workers.dev` answers 404 on every path, so the order fallback is now World's own Order API.

### Official host only

- `api.world.xyz` answers 403 to a keyless call (checked 2026-12-08), so keyless reads still need the public proxy. The proxy is therefore its own setting, `WORLD_PUBLIC_MARKETS_URL`, used only when `WORLD_API_KEY` is empty; it is never a fallback of the keyed host, so the key is never sent to it.
- With a key set, `Validate` refuses to start unless every markets, order and Lander URL (primaries and fallbacks) is `https` on `world.xyz` or a subdomain. `WORLD_MARKETS_FALLBACK_URLS` now defaults to empty.

### Without the key

- Market list, market, ticker and order book work through the public proxy. Account state works too: the CASH balance and positions are read from Solana, and only outcome tokens of markets in the active catalog are shown.
- Quote and place order fail with `venue.ErrNotConfigured` (503 `not_configured`) before any request. A 401 or 403 from World is reported the same way, because both mean the key is missing or refused.
- Cancels, trades and candles are unsupported (501). World orders fill at once and have nothing to cancel. Order history and fills are the fills the wallet service booked (see "Booked fills"). World pays winners itself (its operator redeems winning tokens for CASH), so there is no claim route.

### Shape

- `openTime` and `closeTime` are Unix seconds. Before this fix they were read as RFC 3339 text, so decoding any real page failed.
- The market list has no `id`; the market `ticker` is the symbol stem (`WXPRESWIN-28-ABES:YES`).
- The full list holds over 6,000 markets, most of them initialized or finalized, so only `status=active` is fetched. World returns active and inactive markets for it, about 2,200 markets in 11 pages. The page size is capped at 200 on World's side.
- Positions with a key come from `GET /api/v1/positions`: `{"positions":[...]}` with `marketTicker`, `outcome` (`yes`/`no`), `outcomeMint`, `size` (raw units), `avgEntryPrice` and `markPrice` (0..1, `markPrice` null without a quote), `unrealizedPnlUsd` (raw CASH units, nullable) and `status` (`active`, `inactive` or `determined`). There is no pagination. The docs list open positions in active, inactive and determined markets, so a resolved market awaiting payout still shows; finalized markets count as closed and a burned losing position drops out. A position is named by its catalog symbol when its mint is in the active catalog and `<marketTicker>:YES|NO` otherwise. The CASH balance is still read on-chain.
- `extra.eventTicker` is the market's `eventTicker`. `extra.eventTitle` is that event's `title` from `/api/v1/events`, such as "2028 US Presidential Election Winner". If the event list cannot be read, markets are still listed without titles.

### Orders

- World's transaction names a second signer that the client does not hold. Lander adds that signature, so World requires orders to go to Lander rather than to an RPC (changelog, 2026-10-26). The user's wallet signs through the wallet service, `solana.SendSerializedVia` hands the transaction to Lander, and our own RPC confirms it.
- The policy allows the user plus the co-signers the transaction names, and every co-signer must be listed in `WORLD_LANDER_SIGNERS`; one that is not stops the order before it is signed. While `WORLD_LANDER_SIGNERS` is empty, quotes and orders fail with `venue.ErrNotConfigured` (503 `not_configured`) before any request, like a missing key. The Transaction Submission page does not name Lander's signer key, so it has to be read from a real `/order` transaction and pinned.
- When Lander refuses a transaction (a JSON-RPC error, or HTTP 4xx or 5xx), the order fails. If Lander's reply is lost, the transaction's own signature is kept and watched until it lands or expires, so a retry never sends a second order under a new quote.
- Every write goes through the existing per-caller Idempotency-Key store on the `/v1/{venue}` write routes.
- Slippage, compute unit price and SOL spend are capped by settings. A quote that pays out more than `WORLD_MAX_PRICE_DEVIATION_BPS` short of the market's own ask (buy) or bid (sell), from a catalog no older than `VENUE_PRICE_MAX_AGE`, is refused.
- World sets its own platform fee per quote and takes no fee of ours, so there is none of ours to check.
- `WORLD_API_KEY`, when set, goes on every markets, order and Lander request as the `x-api-key` header and is never logged; a key carried in the URL still works.

## Jupiter spot

Venue `jupiter`, package `pkg/jupiter`. Spot trading through the Jupiter swap aggregator on Solana: crypto tokens and tokenized stocks (xStocks such as NVDAx and TSLAx), each traded against USDC.

### Catalog and prices

- Markets come from the live catalog (`livecatalog.go`): every Jupiter-verified token plus every xStock from xStocks' public asset list, each listed only if Jupiter gives it decimals, a price and liquidity. USDC itself is left out. Every Token-2022 mint is read on chain to see whether it carries the Scaled UI Amount extension.
- Symbols stay unique: on a clash the xStock wins, then a static fallback token, then the one with more liquidity. Static fallback mints keep their fallback symbol so market names never change. Dropped tokens are logged only when they first appear or change.
- The catalog refreshes every `JUPITER_CATALOG_REFRESH`. A failed refresh, or one that would drop more than 20% of the list, keeps the last good list. Past `JUPITER_CATALOG_MAX_AGE`, quotes and orders in tokens outside the static fallback fail closed and their markets show as closed. `JUPITER_TOKENS` replaces the catalog with a fixed JSON list and turns the live catalog off.
- Until the live catalog has loaded once after a restart, the market list answers `503` `market_data_unavailable` instead of the 32 static tokens, because vendoring's market sync reads that list as the whole venue and would count every other market as missing. Single-token reads, quotes and trades keep using the static fallback. A failed first load is retried after 5 seconds, doubling to at most 60 seconds, rather than after a full `JUPITER_CATALOG_REFRESH`; once loaded, refreshes run at the normal interval. The other venues load their lists on first request and fail the request, rather than serve a fallback, until that load succeeds.
- Prices come from Jupiter's Price API for the tokens asked about, cached for `JUPITER_PRICE_TTL`. Jupiter has no order book or trade history, so those calls are unsupported.

### Which Jupiter swap API, and why

Jupiter's current API is Swap V2 (https://api.jup.ag/swap/v2), with two paths (https://developers.jup.ag/docs/swap/build.md, "Router vs Meta-Aggregator").

- The Meta-Aggregator (`/order` then `/execute`) is Jupiter's default, but Jupiter lands the transaction through `/execute`, JupiterZ RFQ routes need a market maker's co-signature added during `/execute`, Jupiter charges its own swap fee, and integrator fees only flow through referral accounts (https://developers.jup.ag/docs/swap/order-and-execute.md).
- The Router (`/build`) is the path Jupiter documents for integrators who build, sign and send the transaction themselves through their own RPC. It routes through Metis only, Jupiter charges no swap fee, and the integrator fee is the same `platformFeeBps` plus `feeAccount` pair as Swap V1, where the fee account may be any token account we control.
- Jupiter's migration guide sends Swap V1 `/quote` and `/swap` users to `/order` or `/build` (https://developers.jup.ag/docs/swap/migration/metis-to-build.md), and Swap V1 is marked "no longer actively maintained" (https://developers.jup.ag/docs/api-reference/swap/v1/quote.md).

So we use `/build` (`JUPITER_SWAP_API=v2`, the default): we keep custody and control of every byte we sign, and the fee model does not change. One `GET /swap/v2/build` call quotes the swap and returns its raw instructions, lookup tables and blockhash, and we assemble the unsigned v0 transaction ourselves (`swapv2.go`).

`JUPITER_SWAP_API=v1` switches back to the deprecated Swap V1 (`GET /swap/v1/quote`, then `POST /swap/v1/swap` returns a whole unsigned transaction; `swapv1.go`). It is a short-lived fallback in case Swap V2 misbehaves in production, to be removed once V2 has run cleanly on mainnet. Both paths share every check on the quote, the route instruction, the fee and the Policy.

Swap V2 transactions call the same Jupiter v6 program, `JUP6LkbZbjS1jKKwapdHNy74zcZ3tLUZoi5QNyVTaV4`, which Jupiter names as the program Metis routes execute through (https://developers.jup.ag/docs/swap/routing/rfq/v2/streaming), and build V2 routing instructions by default.

### Building the transaction

- `/build` returns loose instructions, so each is checked before assembly: no tip, one swap instruction, every program on the swap's allowlist (compute budget only through `computeBudgetInstructions`, which must be one SetComputeUnitPrice), the user the only signer, version 0, a 32-byte blockhash and a last valid block height.
- We ask for `wrapAndUnwrapSol=false`, the "high" compute unit price percentile and `maxBytes` 1168, leaving 64 bytes for our compute unit limit instruction and the fee account. The price is capped at `JUPITER_MAX_COMPUTE_UNIT_PRICE`; the swap is dry-run at 1,400,000 units and the limit set to 1.2 times what it used, then the price is capped again so the priority fee stays within `JUPITER_MAX_PRIORITY_FEE_LAMPORTS`. A transaction over 1232 bytes is refused.
- The lookup tables from the reply compile the message, and the Policy reads them again from the chain, so a reply that misstates a table cannot hide an account.
- The Solana Policy allows only the Jupiter program plus the compute budget, token, Token-2022 and associated token programs; the input spent is at most the order size and the output grows by at least the quote less slippage. The build reply's `lastValidBlockHeight` tells an expired send apart.

### Checking Jupiter's work

- A quote must echo the request, pay a whole positive amount out, and have a price impact (`priceImpactPct` is a fraction) of at most `JUPITER_MAX_PRICE_IMPACT_PCT` percent. The unit follows Jupiter's own plugin, which shows it times 100: https://github.com/jup-ag/plugin/blob/main/src/components/PriceInfo/index.tsx
- Its out amount, fee left out and USDC taken at one dollar, may be worth at most `JUPITER_MAX_PRICE_DEVIATION_BPS` less than its input at the cached Price API price; with no cached price, or one older than `VENUE_PRICE_MAX_AGE`, the order is refused.
- The same bound is checked against a second price not from Jupiter: Hyperliquid's mid for a crypto token it lists (cbBTC as BTC, BONK as kBONK per thousand), and for a stock the xStocks API's `/public/assets/{symbol}/price-data` (https://docs.xstocks.fi/apis/openapi). A token with no second price is logged and checked against Jupiter alone; a source that fails refuses it.
- The route instruction is decoded (`route.go`): exactly one Jupiter instruction, an exact-in `route`, `shared_accounts_route`, `route_v2` or `shared_accounts_route_v2`, whose `in_amount` is the order size, `slippage_bps` at most ours, `platform_fee_bps` our fee rate, `positive_slippage_bps` (v2) zero, and `quoted_out_amount` less slippage at least our minimum out. Exact-out and token ledger routes, any other Jupiter instruction, an unknown swap variant and data that does not decode exactly to its end are refused.
- Discriminators are Anchor's first eight bytes of `sha256("global:<name>")`. Layouts come from https://github.com/jup-ag/jupiter-cpi/blob/main/idl.json, https://github.com/jup-ag/instruction-parser/blob/main/src/idl/jupiter.ts and https://github.com/sevenlabs-hq/carbon/tree/main/decoders/jupiter-swap-decoder/src

### Platform fee

- Each swap carries the business's spot fee as Jupiter's platform fee, always in USDC: a buy takes it from the USDC paid in, a sell from the USDC paid out. The fee comes from a `signer.SpotFeeSource` in tenths of a basis point and is rounded down to whole basis points (25.5 becomes 25); above `JUPITER_MAX_FEE_BPS` the order is refused.
- Swap V2 sends `platformFeeBps` with `feeAccount`, the USDC associated token account of `JUPITER_FEE_OWNER`, on the build call; the reply does not echo the fee, so its rate is checked in the route instruction. Swap V1 puts `platformFeeBps` on the quote, whose `platformFee` must echo it, and refuses a fee that is zero or more than one unit below ours.
- `/build`'s docs do not say whether `outAmount` is net of the fee as V1's is; we assume it is, and if not the Policy's minimum out and fee checks refuse rather than overpay. The first live swap with a fee confirms it.
- The Policy requires the fee account's USDC to grow by at least our fee less one unit (on a sell less slippage too, never less than one unit). A zero fee, a fee under one basis point, no fee source or no `JUPITER_FEE_OWNER` sends neither field.

### xStock units and multipliers

- xStocks are Token-2022 tokens with the Scaled UI Amount extension: raw units on chain, and a share is raw units times a multiplier that changes with dividends and splits. Following https://docs.xstocks.fi/developers/multipliers, callers see shares: prices per share, sell size in shares (divided by the multiplier and rounded down), quotes and balances in shares. A buy is sized in USDC. Quotes, route checks and the Policy stay in raw units.
- The multiplier is read from each mint's `scaledUiAmountConfig` over our RPC: `newMultiplier` once `newMultiplierEffectiveTimestamp` has passed, the stored one before. It is cached for `JUPITER_MULTIPLIER_TTL` and reread once a change takes effect.
- A stock whose multiplier cannot be read, or whose Price API `scaledUiConfig` differs from the chain by more than 1e-9 relative or in its effective time, is not traded or quoted. Trading pauses from `JUPITER_MULTIPLIER_PAUSE` before to the same after a scheduled change.

## Phoenix

Venue `phoenix`, package `pkg/phoenix`. Phoenix perpetuals on Solana.

- Markets, leverage tiers and accounts come from Phoenix's API, which also builds order instructions. Before signing, the place-order instruction is decoded and its side, size, price bound, reduce-only flag and market compared with the request; target leverage is capped at `PHOENIX_MAX_LEVERAGE`, and any Phoenix instruction the order does not need is refused. Slippage, compute unit price and SOL spend are capped.
- Take-profit and stop-loss go leg by leg as `greaterTrigger` and `lessTrigger` (`ConditionalTriggerRequest`, never the deprecated `tpSl`), priced in ticks by us: the trigger rounded as `order_price_to_ticks` rounds the closing side, a take-profit as a limit at its trigger, a stop-loss as an IOC exactly `PHOENIX_MAX_SLIPPAGE` past its trigger. A limit order with legs goes to `/v1/ix/place-isolated-limit-order-with-conditionals` and returns one `place_limit_order_with_conditionals` (reduce-only with legs is refused); a market order sends `sizePercent` 100. Every returned leg must be one we sent, once, unchanged. Phoenix's server handling of these per-leg fields is read from rise-public's request types only and must be confirmed on one small live order before release.
- Order ids. A resting limit order's id is its decimal order sequence number, the same value OpenOrders, OrderHistory and Fills show (a bid's has the top bit set, as Phoenix sends it). A trigger order's id is `cond:<index>:<greater_than|less_than>`. In cancel-all results, a conditional order is named by the trader state's `conditionalTakeProfitId` or `conditionalStopLossId`.
- Cancelling a trigger order goes through `/v1/ix/cancel-conditional-order`. The transaction may hold only the one `cancel_conditional_order` asked for, on one of the wallet's own trader accounts.
- Resting cancels and cancel-all are built here from `cancel_orders.rs`, as Deposit and Withdraw are. Each sends no request to an instruction builder.
  - The trader state is read first. It gives the subaccount that holds each order and the order's `priceTicks`; CancelId is the `priceTicks` and sequence number with a zero node pointer.
  - The market's orderbook and spline come from `/v1/view/exchange/market/{symbol}`. The spline must be the PDA `["spline", orderbook]`.
  - The perp asset map and trader index accounts come from the checked exchange keys.
- A resting cancel sends one `cancel_orders_by_id` on that subaccount's trader account. If the order is not in the trader state, the answer is 404 and nothing is sent, so a repeat cancel under a new Idempotency-Key cannot act twice. A repeat under the same key replays the stored answer.
- Cancel-all sends one transaction per subaccount and market that has something open.
  - It is `cancel_all` when the group has only resting orders.
  - It is `cancel_all_plus_conditional` when the group also has conditional orders. That instruction is the cancel-all accounts plus the `["conditional_orders", trader account]` PDA, as `CancelAllPlusConditional` in `rust/ix/src/cpi.rs` writes it.
  - The source does not show whether `cancel_all_plus_conditional` stays on one market. So when a symbol is given and the same subaccount also has conditional orders on another market, those conditional orders are left alone and reported as 501 legs. Its resting orders are still cancelled with `cancel_all`.
  - Legacy `place_stop_loss` triggers are not touched; routing never places them.
  - There is one result per order. A failed transaction leaves its orders without a status and joins its error, so a partial run answers 207.
- Every built cancel is checked before signing. It must carry exactly the expected tag and data, and only the wallet may sign. The trader account must be the expected one of the wallet's own, and writable. The orderbook must be the expected market's, and for `cancel_all_plus_conditional` the last account must be that trader account's conditional orders PDA.
- A stop order (`type: stop`, `triggerPrice`, optional `price`) closes part or all of an open position. It is built by `/v1/ix/place-position-conditional-order` as one `place_position_conditional_order`.
  - It goes on the one subaccount whose position the stop's side closes: a sell stop below the trigger for a long, a buy stop above it for a short. It is refused when no subaccount, or more than one, holds such a position, or when the size is larger than the position.
  - `numBaseLots` is the size. The single leg is priced in ticks here. With `price` it is a limit at that price; without it, an IOC at the order's slippage past the trigger.
  - Before signing, the instruction must be on that trader account, carry exactly that leg and size, and come with nothing but an optional `create_conditional_orders_account`.
  - A stop spends no USDC and carries a reduce-only `signer.TradeInfo`.
- Phoenix has no order-modify instruction in rise-public or the docs; only cancel and place again.
- Deposit and Withdraw build their instructions locally from `/v1/view/exchange/keys`, checking the global config, vault and trader index accounts against their derivations. Withdraw first requires a healthy, safe cross-margin account and at most its withdrawable collateral, and allows one SPL approval of exactly the amount to the Ember state.
- Trader-state margins arrive as `Decimal` objects `{value, decimals, ui}`; value and decimals are read exactly and `ui` never. A missing or odd number, an unknown risk state or tier, or a subaccount with `marginError` fails AccountState and Withdraw rather than count as zero.
- Display reads share `venue.Cache`: the market list for `PHOENIX_CATALOG_TTL`, the all-market stats and each listed market's order book for `PHOENIX_READ_TTL`, so many tickers, the stream pollers and the catalogue sync cost one upstream call per TTL. Order pricing reads the order book and market fresh. Order history and fills answer an empty list when Phoenix returns 404 for a wallet it has never seen.
- Orders carry a `signer.TradeInfo`; deposits and withdrawals a `signer.Collateral`; registration neither.

### Registration

Register asks `/v1/exchange/build-register-ixs` for `register_trader` (when the account does not exist) and `set_trader_capabilities_delegated`, checks them against `register_trader.rs` and `onboard_trader_delegated.rs` (the wallet's own cross-margin account, paid by the wallet, every capability granted by `PHOENIX_ONBOARDER`, the exchange's trader index accounts, nothing else but compute budget), has the wallet sign as fee payer and posts it to `/v1/exchange/send-register-ixs`, where Phoenix's onboarder co-signs and sends it. An account whose trader state shows every capability is reported registered and nothing is sent. Neither the docs nor rise-public publish the onboarder's key, so registration is refused until `PHOENIX_ONBOARDER` is set. The permission account the grant writes is not derived, as the source does not say which authority it derives from.

### Source

Program ids, PDA seeds, discriminators and instruction layouts (`program.go`, `orderpacket.go`) are ported from https://github.com/Ellipsis-Labs/rise-public at commit `eee611d22791bf56f88d9ec23f83815f387658fe`:

- `rust/ix/src/constants.rs`: program ids, USDC mint, PDA seeds
- `rust/ix/src/discriminants.rs`: `sha256("global:"+name)[:8]` tags
- `rust/accounts/src/pda.rs`: trader, global trader index, active trader buffer
- `rust/ix/src/deposit_funds.rs`, `withdraw_funds.rs`, `register_trader.rs`
- `rust/ix/src/ember_deposit.rs`, `ember_withdraw.rs` (the Ember USDC conversion program)
- `rust/ix/src/create_ata.rs`, `spl_approve.rs`, `order_packet.rs`, `transfer_collateral.rs`
- `rust/ix/src/conditional_order.rs`: conditional order and `place_limit_order_with_conditionals` accounts and data
- `rust/ix/src/cancel_orders.rs`, `rust/ix/src/types.rs` (`CancelId`, `FifoOrderId`), `rust/ix/src/cpi.rs` (`CancelAllPlusConditional`), `rust/ix/src/constants.rs` (`get_conditional_orders_address`, `get_spline_collection_address`); tags checked against `ts/src/generated/programMetadata.ts`
- `rust/types/src/trader.rs`: `priceTicks` on open orders and the conditional trigger rows
- `rust/types/src/ix.rs` and `ts/src/api/orders/types.ts`: `ConditionalTriggerRequest`, `greaterTrigger`, `lessTrigger`, `sizePercent`
- `rust/core/src/order_tickets.rs`: `order_kind_api_string`; `rust/math/src/market_math.rs`: `order_price_to_ticks` rounding
- `rust/core/src/tx_builder.rs`: `build_deposit_funds`, `build_withdraw_funds_base_units`, `build_register_trader`
- `rust/ix/src/onboard_trader_delegated.rs`, `rust/api/src/routes/exchange.rs`: the onboarder's capability grant and registration routes
- `rust/types/src/trader.rs`, `rust/accounts/src/trader/mod.rs`: trader capabilities and account size
- `ts/src/ixs/collateral.ts`: `buildDepositIxsResolved`, `buildWithdrawIxsResolved`
- `ts/src/core/constants.ts`, `ts/src/pdas.ts`, `ts/tests/pda-addresses.test.ts`
- `rust/types/src/exchange.rs`: exchange keys
- `test-fixtures/sdk-instruction-fixtures.json`, `default-localnet.json`, `instructions.json`: test vectors

## Hyperliquid

Venue `hyperliquid`, package `pkg/hyperliquid`. Markets (cached), prices, candles, order books and accounts come from the info API; orders are placed, changed and cancelled through the exchange API. Every action is packed with msgpack and signed by the wallet service with the customer's own wallet; this service holds no keys. Orders carry the business's builder fee when the wallet names one. Reads fail over across the configured hosts; a write fails over only when it never reached the previous host.

- Leverage: an order's `leverage` (a whole number up to the market's maximum) is applied with `updateLeverage` before the order, keeping the account's cross or isolated mode on that market (`activeAssetData`); a market that only trades isolated is always set isolated. Nothing is sent when the account already has that leverage, so a retried order sets it once. If setting it has an unknown outcome the order is not sent and the call answers 502. Leverage on a spot market answers 501.
- Stop orders: `type: stop` with `triggerPrice` is a trigger order (`tpsl: sl`, grouping `na`): with `price` a stop limit at that price, without one a stop market whose limit is the trigger moved by the slippage cap. `reduceOnly` is passed through.
- Modify: `PATCH /v1/hyperliquid/orders` replaces an open order with `batchModify` (one entry, because `modify` answers no status). The new order is the open one (from `frontendOpenOrders` on the market's dex) with the requested price, size or trigger price; a stop market whose trigger moves gets its limit moved with it. The wallet refuses a change that grows the order or moves it to another market or side while a builder fee is due, because a modify carries no builder.
- Builder-deployed perps (HIP-3): `perpDexs` names every dex; each one's markets and live figures come from `metaAndAssetCtxs` with `dex`, cached for `HYPERLIQUID_BUILDER_DEX_TTL` (default 5s, as each call weighs 20 of the 1200 per minute). Their symbol is Hyperliquid's coin (`xyz:TSLA`), the asset id is `100000 + dex index * 10000 + index in its universe`, the quote is the dex's collateral token, and `extra` carries `dex`, `assetClass` (from `perpCategories`, lowercased, e.g. `stocks`, `commodities`, `fx`) and `marginMode: isolated` when the market trades isolated only. Account state and open orders read `clearinghouseState` and `frontendOpenOrders` once per dex; fills and history already include them.

## Booked fills

Jupiter, World and `jupiter_pm` keep no per-account history the API can read, so their order history and fills come from the wallet service's `GET /internal/v1/venue-fills?venue&account&limit` (`wallet:read`), the fills it books when their trades settle. The clients embed `venue.Recorded`, which reads them through `venue.FillSource` (`pkg/wallet`) and shows each fill as a filled market order. Without a wallet service they answer 503 `not_configured`. The REST routes and the stream's `orders` and `fills` channels use the same path.

## Capabilities

`GET /v1/venues` returns `capabilities` next to the names: each venue client that implements `venue.Describer` reports the order types, time in force values and actions it takes (leverage, attached take profit and stop loss, reduce only, modify, cancel, cancel all, open orders, history, fills, collateral, claim). Frontends offer only those.

## Routed orders

The routing service picks a venue only between markets that are the same product. That list is code (`pkg/route/instruments.go`), not a runtime match on symbols, so a new venue listing never starts receiving orders unreviewed. The perp list was taken from the symbols both [Hyperliquid's `meta`](https://hyperliquid.gitbook.io/hyperliquid-docs/for-developers/api/info-endpoint/perpetuals) and [Phoenix's `/v1/view/exchange/markets`](https://perp-api.phoenix.trade/v1/view/exchange/markets) list as crypto, then checked against both books: every pair's mid was within 1.4% on 2026-12-09, and k-prefixed symbols are 1,000 tokens on both. Phoenix's stock and FX perps are left out, as are Hyperliquid's builder-deployed markets. Spot pairs SOL on Jupiter with [Unit](https://docs.hyperunit.xyz)'s USOL on Hyperliquid, which Unit backs one for one; other Unit tokens and Solana's wrapped BTC and ETH are different issuers, so they are not paired.

Book venues are priced from their own order book rather than their `Quote`, so the route can see the book's age and add fees the same way for each: Hyperliquid's per-account taker rate comes from [`userFees`](https://hyperliquid.gitbook.io/hyperliquid-docs/for-developers/api/info-endpoint#query-a-users-fees) (`userCrossRate` for perps, `userSpotCrossRate` for spot) and the builder fee from the wallet service; Phoenix's taker fee from its market config. Jupiter has no book; its quote already holds pool fees and the platform fee. As a last guard against a mislisted pair, venues whose prices before fees are more than 5% apart route nowhere.

## Solana transactions

Package `pkg/solana`. Every Solana venue transaction is checked against a Policy before it is signed: allowed programs and signers, accounts it must write, a compute unit price cap, expected balance changes in raw base units, no loss or change of hands on any other token account of the signer, and a SOL spend cap. Direct token instructions are refused apart from sync native and, when the Policy names it (`AllowedApprove`), one exact SPL approval.

The transaction is sent through the configured RPC (`SOLANA_RPC_FALLBACK_URLS` for failover), rebroadcast every `SOLANA_REBROADCAST_INTERVAL` and polled until confirmed or `SOLANA_CONFIRM_TIMEOUT` passes. A sent transaction is only reported expired once the finalized block height passes its last valid block height; otherwise it stays unconfirmed. `SendInstructionsVia` and `SendSerializedVia` are for a transaction someone else co-signs and sends (Phoenix's onboarder, World's Lander): it is signed, handed to a Relay, the returned signature checked, and only confirmation is polled.

## Signing and the wallet service

Packages `pkg/signer` and `pkg/wallet`. This service never holds customer keys.

- Solana transactions are signed by a Solana signer, Hyperliquid actions by the wallet service (which also names the builder fee through `BuilderSource`), and typed data by an EVM signer. A `SpotFeeSource`, which the wallet service is meant to become, gives the spot fee on Jupiter swaps. `Unconfigured` stands in until one is wired, so writes fail with `ErrNotConfigured` instead of signing.
- A venue puts what a transaction trades in the context with `WithTrade` (a `TradeInfo`: market, USDC spent, leverage, reduce-only) so the wallet service can check it against the business's market rules; a deposit or withdrawal uses `WithCollateral` instead. The market is our market symbol (Jupiter `NVDAx/USDC`, World the outcome symbol, Phoenix the perp symbol), and the vendoring catalog's `market.symbol` must hold the same text.
- The wallet client finds the business and customer behind an account once and keeps them, and keeps the builder or spot fee for a short time. Hyperliquid actions go with a `hyperliquid:sign` token and the signature must recover to the account. Solana transactions are signed per venue with a `solana:sign` token and a request id taken from the transaction's hash, and the signed transaction must be the same message signed by the account. Both resend the same body on a network error or 5xx (the wallet replays what it stored) and turn every refusal into a venue error.
- A wallet refusal (`422`, `423`, or a `503` that carries a code) becomes a `venue.Refusal`, which `publicError` sends on with the wallet's own status, code and message. Venue packages build one too when they know the reason (Jupiter prediction orders map `INSUFFICIENT_FUNDS` to `insufficient_funds` and any other order Jupiter will not build to `rejected`). `venue.StatusError` names the upstream call only for errors a caller never reads.

## API key login

Packages `internal/keyauth` and `pkg/vendoring`, plus `AccountOf` in `pkg/wallet`. Businesses integrate with their own API key instead of a user JWT; the JWT path is untouched.

- `keyauth.Authenticator.Middleware` wraps the kit's `RequireAnyJWT`: a bearer token that `apikey.KeyIDOf` recognises is an API key, anything else goes to the JWT guard as before. `httpapi.Guards.Auth` is this combined guard and `Guards.Keys` the authenticator, which the WebSocket route reuses (`VerifyToken` for first-message auth, `Caller.Allow`, `Caller.Authorize`, `RequireScope`).
- Keys are checked by the vendoring service (`POST /internal/v1/api-keys/verify`, service token with `vendoring:read`), which runs the kit's `apikey.Verifier` and records last use, so routing never sees the key table. The client never retries and trusts only clear answers: a 200 whose `key_id` is the token's key id, a known kind and `live`/`test` mode, a 401 `invalid_api_key` or `agent_expired`, or a 403 `ip_not_allowed`/`origin_not_allowed`. Anything else, including vendoring refusing our own token, is `ErrUnavailable` and the caller gets `503 auth_unavailable`.
- Two small in-process caches (`ttlCache`, 10,000 entries each, expired entries swept at most once a second, otherwise an arbitrary entry dropped when full): key answers by sha256(token, IP, Origin, bundle id), 30s for a pass and 5s for a refusal; ownership by app and account, 30s yes and 10s no, holding the customer's tier, country and trading policy from the same wallet answer (`Caller.Account` reads it back, so the policy check costs no second call). Outages are never cached. The kit had no keyed TTL cache and `venue.Cache` holds a single value, so this one lives in `keyauth`.
- Permissions per route are a gin guard in front of the handler (and in front of the Idempotency-Key guard on writes, so a refused write stores nothing): `markets:read` for venues and market data, `trading:read` for account reads and quotes, `trading:write` for orders, cancels and collateral moves. A test key on any `:write` permission is refused with `test_key_read_only` before the scope is looked at; a key counts as live only when vendoring says `live` and its key id has no `_test_`. A publishable key keeps only `apikey.ReadScopes`. JWT callers skip these checks, as before.
- `authorize` (path and body accounts) asks the wallet service `GET /internal/v1/apps/{app_id}/accounts/{address}` for a key caller; 404 is no, any other non-200 is `503`. Accounts longer than 128 bytes are refused without asking.
- The principal for rate limits and idempotency is `apikey|<app_id>`; config refuses an issuer named `apikey` so no JWT can share it.
- Without `VENDORING_URL` every API key gets `503`; without `WALLET_URL` key callers get `503` on account routes. Both log a warning at startup.

## WebSocket stream

Package `internal/stream`, on `github.com/coder/websocket` (gorilla is flagged by govulncheck, GO-2026-6278). `Hub.Handler` serves `GET /v1/ws`, registered in `cmd/routing` beside the REST routes behind the shared per-IP rate limit; `Hub.Close` runs before `http.Server.Shutdown`, which does not track hijacked connections. The protocol is in the README.

- Sign-in reuses API key login through `stream.KeyAuth`: an `Authorization` header goes through `Guards.Auth` (keys and JWTs) before the upgrade, so a refusal is a normal HTTP error; a first `auth` frame goes through `keyauth.Authenticator.VerifyToken` with the upgrade request's IP, `Origin` and bundle id. Channels check `Caller.Allow(markets:read | trading:read)` and, for account channels, `Caller.Authorize(account)`, so the stream has no permission rules of its own. A connection keeps the rights it had when it subscribed; ownership is checked once per subscribe (through keyauth's cache).
- One poller per (channel, venue, symbol or account, candle interval) per process, kept in `Hub.pollers` with its subscribers. The first subscriber starts it, the last one leaving (unsubscribe, disconnect, slow-consumer close) cancels it. Each poll calls the same `venue.Client` method as the REST route with the REST defaults (depth `ORDERBOOK_DEFAULT_DEPTH`, limit `PAGE_DEFAULT_LIMIT`), marshals the reply once and fans the same bytes out. Change detection compares the marshalled reply with its snapshot `time` zeroed (ticker, order book, account state), since venues stamp those with the time of the call. The latest frame is kept so a late subscriber gets it at once.
- Poll errors are mapped with the REST error mapper: `5xx` other than `501` is logged once per failure streak and retried; anything else (not found, bad request, unsupported) is sent as an `error` frame to every subscriber, whose subscription ends, and the poller stops.
- Each connection has a reader goroutine (ops, run in order, so a subscribe's ownership check never races its unsubscribe) and runs its writer on the handler goroutine. Pollers never block on a client: they put the frame on the client's bounded queue (`STREAM_SEND_BUFFER`) without waiting, and a full queue closes that client with `1008`, cutting off any write in progress. Auth refusals and the auth timeout flush their `error` frame before closing; shutdown sends `1001` and lets a write in progress finish.
- Lifetime: every blocking call takes a context derived from the hub's own context. `Hub.Close` refuses new upgrades with `503`, closes every client with `1001`, waits for connections and then pollers (`sync.WaitGroup`s, added under the hub mutex so no `Add` races the `Wait`), and if its context ends first cancels the hub context, which closes the sockets and stops the pollers. The package tests run under `goleak`.
- Pollers are per replica, not shared through the data Redis: each replica polls what its own clients asked for.

## Configuration

Package `internal/config`. `Load` fills every section (server, auth, upstream failover, the wallet and vendoring services, each venue and Solana) from environment variables with defaults and checks each; any missing or invalid setting stops the service before it starts. The README's Environment section lists every variable. `LoadDatabase` reads only the server and database settings, for the migrate command.

- Postgres (`POSTGRES_*`) is routing's own database, never the business database. It is required, holds Idempotency-Keys and is the source of truth for rate limits.
- There are two Redis instances. Business Redis (`REDIS_BUSINESS_*`) counts rate limits first and is required unless `IDEMPOTENCY_ALLOW_MEMORY` opts into in-process limits outside `GIN_MODE` release. Data Redis (`REDIS_DATA_*`) is reserved for websocket and market-data caching, never business state; it is parsed but not connected yet, and venue catalogs are cached in process.
- `GIN_MODE` release refuses to start without `IDEMPOTENCY_HASH_KEY`.

## Trading policy and agent allowances

Files `policy.go`, `spend.go` and `internal.go` in `internal/httpapi`, package `internal/spend`.

- `checkPolicy` is the one check `quote`, `placeOrder` and `modifyOrder` run, for API key callers only. It refuses in the `httperror.New(403, code, plain message)` style of the daily limit. Its inputs are already in memory: the key from the cached verify answer and `wallet.Account` from the cached ownership answer. The venue's market is read (`vc.Market`, served from the venue's own cache) only when something restricts the order, so a caller with no policy and no agent allowance costs nothing extra.
- An older wallet reply without `tier`, `country` or `trading` decodes to "both products allowed, no caps, not blocked, no pins"; an older verify reply without the agent fields to "no limits, both channels".
- Closing orders (`reduceOnly`, or a sell on a spot or prediction market) skip everything but the agent channel rule.
- Routed orders go through the same `place` path, so `checkPolicy` sees the chosen venue. Before that, `routeFor` reads the customer's venue pin for the instrument's product (`routePin`, from the same cached ownership answer of the first account) and `priceLeg` leaves every other venue out unasked with `venue_pinned`, so a pin turns best-price selection off rather than refusing a cheaper choice after the fact.
- The MCP channel is told apart by `X-UF-Channel-Token`. `Guards.Channel`, built in `NewGuards` from the same `auth.Verifier` and audience as the login guard, marks the request when the header holds a valid service-kind token for this service; the policy check reads the mark. `apikey.Row.AllowsChannel` from the kit decides, so vendoring and routing share one rule.
- Leverage: the policy cap is the lowest of the customer's `max_leverage` (the wallet has already taken the lower of the app's and the tier's), the cap of the market's asset class (`marketclass.Of` with the symbol and the venue's own class name from the market's `extra.assetClass`, which wins when the venue gives one, so a Phoenix stock perp gets the stocks cap) and the venue market's `MaxLeverage`. A venue that applies a leverage of its own to an order naming none says so through the optional `venue.DefaultLeverager`; only Phoenix implements it (`PHOENIX_MAX_LEVERAGE`), so `httpapi` names no venue. With no policy cap and no agent cap, leverage is left to the venue as before.
- `priceOrder` prices an order once with the venue's `SpendUSD`, only when an agent limit needs the figure, and `reserveSpend` reuses it. Nothing is priced when the policy refuses, and nothing is reserved when the per-order limit refuses.
- Order changes (`PATCH /v1/{venue}/orders`) pass `priceOrder`, the same policy check and per-order limit as a new order, on the order as it would stand. `venue.Modifier.ModifyOrder` takes a `venue.AdmitFunc`: the venue reads the open order once, builds the changed order (Hyperliquid's `amendedOrder`: side, size, price, trigger and reduce-only of the `batchModify` entry it is about to send) and calls it before signing, so a refusal sends nothing. A change is not reserved against the daily limit; the order was counted when it was placed. Leverage is not part of a change, so like a new Hyperliquid order naming none it is left to the wallet at signing.
- Orders have no `copyOf` field any more; copied volume comes from the vendoring copy trading engine alone. An order that still sends it answers `400` as an unknown field.
- The service reads under `/v1/internal` sit behind the normal login guard plus `requireService` (claims kind service). They are left out of the public API reference. `spend.Store.SpentToday` is one query on `agent_spend_day`.

## Idempotency

Package `internal/idempotency`. Write routes use the kit's Postgres key store on the `idempotency_key` table, so every replica sees the same keys and they keep working while the business Redis is down. Each row names its caller; a caller already holding the cap of live keys is refused a new one with `ErrCallerFull` (503) by a plain count of its rows, while its replays still pass. A key counts while its claim lock runs and for the full retry window once its answer is stored, and not at all once released. `Scope` puts the caller in the request context before the kit's middleware runs, because the store only sees that context. Writes never reach a venue unless they were signed, so every error is safe to retry with the same key. The kit decides what is kept: refusals marked transient (the wallet's `Idempotent-Transient` header, carried through `venue.Refusal.Transient`, plus `insufficient_funds` before a Jupiter prediction order is sent, leverage that could not be lowered, and `agent_daily_limit_exceeded`), `400`, `423`, `429` and `5xx` release the key; every one of them is raised before the order is sent, and lowering leverage first is safe to repeat. A venue's answer to a sent order is stored. The stored answer is kept in a `json` column, not `jsonb`, so a replay sends the same bytes as the first answer, key order included.

## Database and migrations

Package `migrations`. Every `.sql` file is embedded at build time and applied by the bun migrator in file name order, once per database, by the `migrate` command and by `internal/testdb`. Files are named `<14 digit timestamp>_<name>.up.sql`; to change the schema add a new file, never edit an applied one. The tables live in routing's own database: `idempotency_key` and `limit_counter` (rate limits while the business Redis is down), with the same schema as the vendoring service's copies, `agent_spend_day` and `agent_spend_order` (agent daily limits). `copy_order` (copied orders) was dropped by `20261211000000_drop_copy_order` once orders lost `copyOf`.

`internal/testdb` gives each test its own database on the server in `POSTGRES_TEST_DSN`, built from these migrations alone and dropped when the test ends. Without the variable the test is skipped. It is for tests only.
