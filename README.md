# ultrafinance-routing-service

One REST and WebSocket API that routes market data, account reads and orders to every trading venue UltraFinance supports.

## About the Project

Each venue speaks its own protocol. Routing hides that behind one set of endpoints, so a business places a Hyperliquid perp, a Jupiter swap and a World prediction trade the same way.

It covers World (world.xyz), Phoenix (phoenix.trade), Hyperliquid, Jupiter (jup.ag spot swaps on Solana, including xStocks) and Jupiter prediction markets (`jupiter_pm`). Routing never holds keys: Hyperliquid orders are signed by the wallet service, and Solana orders by a Solana signer.

Built with Go, Gin, Postgres 18 and Redis.

## Features

- **One API for every venue.** Markets, order books, trades, candles, tickers, accounts, quotes and orders share the same paths under `/v1/{venue}/...`.
- **Live streams.** One WebSocket at `/v1/ws` carries market and account channels.
- **Replay-safe writes.** Orders and cancels take an `Idempotency-Key`, so a retry never places a second order.
- **Account checks before any venue call.** A caller acts only on wallets its token names, or as a trusted service.
- **Upstream failover.** Each venue can list several endpoints, and reads fail over between them.
- **Generated API reference.** The service serves its OpenAPI spec and a reference page at `/docs`.

## Getting Started

### Prerequisites

- Go 1.27.4 or later
- Postgres 18
- Redis, for shared rate limits and lockouts (optional locally)
- [`ultrafinance-kit`](https://github.com/EntrypointLabs/ultrafinance-kit) checked out in the same parent folder; `go.mod` points at `../ultrafinance-kit`

### Installation

```sh
cp .env.example .env
set -a; . ./.env; set +a
make migrate   # or: go run ./cmd/routing migrate
go run ./cmd/routing
```

Routing has its own Postgres database, separate from the business database the wallet and vendoring services share; `POSTGRES_*` points at routing's own database. `make migrate` (the same binary run as `routing migrate`, as the other services do) creates its tables: `idempotency_key` and `limit_counter`. Run it before each release; replicas starting at once wait their turn on an advisory lock.

`AUTH_USER_ISSUER`, `AUTH_USER_JWKS_URL`, `POSTGRES_HOST`, `POSTGRES_USER`, `POSTGRES_DB` and `REDIS_BUSINESS_ADDRS` have no default and must be set, and so must `IDEMPOTENCY_HASH_KEY` with `GIN_MODE=release`, the default (with `GIN_MODE=debug` an empty one only logs a warning). Locally, `IDEMPOTENCY_ALLOW_MEMORY=true` with `GIN_MODE=debug` stands in for Redis by counting rate limits in process memory; Postgres is always needed. Startup fetches every configured JWKS and fails fast if any is unreachable. Signers are unconfigured by default, so write endpoints return `503` until one is wired in: Hyperliquid writes need `WALLET_URL` (see [Hyperliquid signing](#hyperliquid-signing)), Solana venues a Solana signer.

## Usage

### API Docs

```sh
make init   # installs the pinned swag, gofumpt, goimports and gci into $(go env GOPATH)/bin
make docs   # regenerates docs/docs.go and docs/swagger.yaml from the handler annotations
```

The running service serves the API reference at `/docs` and the spec at `/docs/openapi.json`. Both are public. Run `make docs` (or `make format`, which runs it first) after changing a route or its annotations.

### REST Endpoints

`{venue}` is one of `world`, `phoenix`, `hyperliquid`, `jupiter`, `jupiter_pm`. Symbols may contain `:` or `-`; URL-encode them (`xyz%3ATSLA`). Prices and sizes are decimal strings.

| Method | Path | Access | Notes |
| --- | --- | --- | --- |
| GET | `/healthz` | public | liveness |
| GET | `/docs` | public | API reference (Scalar UI); limited per client IP like `/healthz` |
| GET | `/docs/openapi.json` | public | generated API spec |
| GET | `/.well-known/jwks.json` | public | public keys of this service's own service tokens; only when `AUTH_SIGNING_KEY` is set; limited per client IP |
| GET | `/v1/venues` | token | configured venues and each one's `capabilities` (order types, time in force, actions). "token" is a JWT or an API key; see [API keys](#api-keys) for the permission each route needs |
| GET | `/v1/ws` | token (header, or first frame for API keys) | WebSocket stream of market and account data; see [WebSocket](#websocket) |
| GET | `/v1/{venue}/markets?limit=&cursor=` | token (any user or service token, read scope is enough) | sorted by symbol; whole list without `limit`, else pages of 1-1000 with `X-Next-Cursor`; see [Market listing](#market-listing) |
| GET | `/v1/{venue}/markets/{symbol}` | token | |
| GET | `/v1/{venue}/markets/{symbol}/orderbook?depth=` | token | depth 1-500, default 20 |
| GET | `/v1/{venue}/markets/{symbol}/trades?limit=` | token | limit 1-1000, default 100 |
| GET | `/v1/{venue}/markets/{symbol}/candles?interval=&from=&to=` | token | interval required and one the venue offers, else 400; from/to as unix seconds or RFC3339, default last 24h |
| GET | `/v1/{venue}/markets/{symbol}/ticker` | token | |
| GET | `/v1/{venue}/accounts/{account}` | token + account | balances and positions |
| GET | `/v1/{venue}/accounts/{account}/orders` | token + account | open orders |
| GET | `/v1/{venue}/accounts/{account}/orders/history?limit=` | token + account | |
| GET | `/v1/{venue}/accounts/{account}/fills?limit=` | token + account | |
| POST | `/v1/{venue}/quote` | token + body `account` | body: `PlaceOrderRequest`; read-only, no `Idempotency-Key` |
| POST | `/v1/{venue}/orders` | token + body `account` | body: `PlaceOrderRequest` |
| DELETE | `/v1/{venue}/orders` | token + body `account` | body: `CancelOrderRequest` |
| PATCH | `/v1/{venue}/orders` | token + body `account` | body: `ModifyOrderRequest`; Hyperliquid only, else 501 |
| POST | `/v1/{venue}/accounts/{account}/claim` | token + account | body: `{"symbol"}`; pays out a resolved winning position; `jupiter_pm` only, else 501 |
| DELETE | `/v1/{venue}/accounts/{account}/orders?symbol=` | token + account | cancel all, optionally for one symbol |
| GET | `/v1/route/instruments` | token | instruments more than one venue trades as the same product; see [Routed orders](#routed-orders) |
| POST | `/v1/route/quote` | token + body `accounts` | prices the order on every eligible venue at once and names the best; no `Idempotency-Key` |
| POST | `/v1/route/orders` | token + body `accounts` | routes, then places on the chosen venue through the `/v1/{venue}/orders` path; `X-UF-Venue` names it |
| GET | `/v1/internal/agent-spend?agent_id=` | service token | what agents counted against their daily limits today; see [Service reads](#service-reads) |

### Routed orders

`/v1/route/*` sends one order to the venue with the best all-in price. The instruments are a reviewed list in `pkg/route/instruments.go`: 47 crypto perps both Hyperliquid's main exchange and Phoenix list under the same symbol, and `SOL/USDC` spot on Jupiter (SOL) and Hyperliquid (Unit's USOL). Stocks, stock perps, prediction markets and builder-deployed markets are never routed. `route.Derive` groups catalogue markets into candidates for the list; a candidate joins only after review.

A routed request names the instrument, the customer's wallets (`accounts`, one per chain), the side, the size (base units for a perp, USDC to spend for a spot buy; routed spot orders are buys) and an optional `slippage`. Each venue is asked at once within `ROUTE_QUOTE_TIMEOUT`. A venue is considered only when an account on its chain is given and the customer can trade there: free collateral for a perp, enough USDC for a spot buy. Hyperliquid and Phoenix are priced by walking their order book for the full size (a book older than `ROUTE_MAX_BOOK_AGE` is left out) and adding the account's taker fee (Hyperliquid `userFees`, Phoenix's market `takerFee`) and the business's app fee (the Hyperliquid builder fee; Phoenix carries none). Jupiter's quote prices its pool fees and the business's spot fee in. The lowest all-in price wins a buy and the highest a sell; a tie goes to the venue listed first. A perp goes only to the venue where the customer already holds a position in that market, and venues whose prices are more than 5% apart route nowhere. Every venue's option comes back with a `code` when it was left out. When the business's trading policy pins the product to a venue, an API key's routed order asks only that venue and the others come back with `venue_pinned`; a pinned venue that cannot take the order is never swapped for another.

`POST /v1/route/orders` places a market order on the chosen venue through the same code as `POST /v1/{venue}/orders`: the wallet signing gate, agent limits and idempotency all apply, and the `Idempotency-Key` replay returns the first answer without routing again. One venue takes the whole order; nothing is split, and a refusal is not retried elsewhere. A Hyperliquid spot buy carries the base units `size` USDC bought on the book, rounded down to a lot, so it may spend up to `slippage` more.

#### Authentication

Every route except `/healthz` and `/docs` requires `Authorization: Bearer <jwt>` whose audience includes `AUTH_AUDIENCE`. User tokens are verified against `AUTH_USER_ISSUER`'s JWKS with the signing methods in `AUTH_USER_ALGORITHMS` (EdDSA and ES256 by default, for the local dev issuer); service tokens against the issuers in `AUTH_SERVICE_ISSUERS`, ML-DSA-65 only. A missing, malformed, expired or wrong-audience token returns `401`.

In production the user issuer is the Stytch staff project: `AUTH_USER_ISSUER=stytch.com/<project id>`, `AUTH_USER_JWKS_URL=https://api.stytch.com/v1/b2b/sessions/jwks/<project id>` (`https://test.stytch.com/...` for a test project), `AUTH_AUDIENCE=<project id>` (Stytch puts the project id in `aud`), and `AUTH_USER_ALGORITHMS=RS256`, because Stytch signs session JWTs with RS256. RS256 is then accepted for that issuer only, RSA keys under 2048 bits are ignored, and a token naming a key id the service has not seen fetches the key set again (at most once every 10 seconds), so Stytch's key rotation needs no restart. Stytch session JWTs carry no `wallets` claim, so a Stytch user can read market data but cannot act on an account; account access stays with trusted service issuers.

Routes marked "token + account" also require the principal to be allowed to act on the account named in the path or in the body's `account` field: a user must carry that wallet in its `wallets` claim (EVM addresses compare case-insensitively), and a service must be listed in `AUTH_TRUSTED_SERVICE_ISSUERS`. Anything else returns `403` before any venue is called. Market data needs a valid token only.

##### API Keys

A business's API key works in place of a JWT: `Authorization: Bearer uf_sk_live_...` (secret), `uf_pk_live_...` (publishable) or a test key (`uf_sk_test_...`). Any bearer token kit `apikey.KeyIDOf` recognises is an API key; everything else takes the JWT path above, unchanged. The key is checked with `POST {VENDORING_URL}/internal/v1/api-keys/verify` (body `token`, `ip`, `origin`, `bundle_id`; this service's own token with the `vendoring:read` scope), so expiry, revocation and the app's and key's address and website lists all apply. Answers are cached in process by sha256 of token, client IP, `Origin` and `X-UF-Bundle-Id`: 30 seconds for an accepted key, 5 seconds for a refused one. Then:

| Routes | Permission |
| --- | --- |
| `GET /v1/venues`, `GET /v1/{venue}/markets*` | `markets:read` |
| `GET /v1/{venue}/accounts/*`, `POST /v1/{venue}/quote` | `trading:read` |
| orders, modifies, cancels, `register`, `deposit`, `withdraw`, `claim` | `trading:write`; test keys are refused with `403 test_key_read_only` |

A publishable key keeps only the read permissions it may hold (`markets:read`). A key acts only on wallets of its own business's customers: the account is checked with `GET {WALLET_URL}/internal/v1/apps/{app_id}/accounts/{account}`, cached 30 seconds for yes and 10 seconds for no; any other account returns `403 forbidden` before the venue is called. The rate limit and `Idempotency-Key` principal of a key is `apikey|<app_id>`, so all keys of one app share one allowance and one key space.

| Status | Code | When |
| --- | --- | --- |
| `401` | `invalid_api_key` | unknown, wrong, expired or revoked key, or an app that does not accept it |
| `401` | `agent_expired` | an agent key whose agent's access has expired |
| `403` | `ip_not_allowed`, `origin_not_allowed` | the key or app does not allow this address or website |
| `403` | `insufficient_scope` | the key lacks the route's permission |
| `403` | `test_key_read_only` | a test key on a `trading:write` route |
| `403` | `forbidden` | the account is not one of the business's customers' wallets |
| `503` | `auth_unavailable` | vendoring or the wallet could not answer, or `VENDORING_URL` / `WALLET_URL` is not set; never let through |

#### Rate Limiting

Each principal (token issuer and subject, or `apikey|<app_id>` for an API key) gets `RATE_LIMIT_RPS` requests per second with bursts up to `RATE_LIMIT_BURST`; `/healthz` and `/docs` are limited per client IP. Over the limit the response is `429` with `Retry-After`. Limits are counted on the business Redis so every replica shares one allowance; while Redis is down they are counted in the `limit_counter` table in routing's own Postgres database instead, `/healthz` answers `{"status":"degraded"}` and an error is logged about once a minute. If Postgres is down too the request gets `503`; a limit is never skipped. The client IP is the TCP peer unless `TRUSTED_PROXIES` lists the proxies whose forwarded-for headers may be trusted.

Numeric fields (`size`, `price`, `triggerPrice`, `leverage`, `slippage`, `takeProfit`, `stopLoss`) must be plain positive decimals matching `^\d{1,20}(\.\d{1,18})?$`; exponents, signs, fractions and longer values are rejected with `400`.

On World, `size` means different things by side: for a buy it is the amount of cash to spend, for a sell it is the number of outcome shares to sell. The signed transaction is simulated first and refused unless the user receives at least the quoted output less slippage and spends no more than `size` of the input mint. A confirmed World order returns `status: filled` with `filled` and `filledAvg` empty, because only the minimum output is guaranteed; read the actual amounts from the account balances. World orders are signed by the user and handed to World's Lander, which adds World's co-signature and sends them; we confirm them on our own RPC. The catalog lists World's active markets, each carrying `extra.eventTicker` and, when World's event list gives one, `extra.eventTitle`.

On Jupiter, the catalog mirrors what Jupiter offers: every token Jupiter's Tokens API tags `verified`, plus every xStock in xStocks' public asset list (`GET /public/assets?network=Solana`) that Jupiter knows. xStocks are kind `stock` and everything else `crypto`; USDC itself, tokens without decimals and tokens Jupiter gives no price or no liquidity (no USDC route) are left out, as are symbols unsafe in a market name. Every Token-2022 mint is read on chain, and any token with the Scaled UI Amount extension is shown in shares like a stock. Symbols are unique: on a clash the xStock wins, then a static fallback token, then the more liquid token, and the clash is logged; the 32 static fallback tokens keep their symbols (`WIF`, not Jupiter's `$WIF`). The list is refetched every `JUPITER_CATALOG_REFRESH`; a failed refresh, or one that would drop more than 20% of the list, is logged and the last good list kept. Until the first fetch succeeds the static fallback answers single-token lookups, quotes and trades, while `GET /v1/jupiter/markets` answers `503` with code `market_data_unavailable` so a partial list is never served as the whole venue (a failed first fetch is retried after 5 seconds, doubling to at most 60); once the last good list is older than `JUPITER_CATALOG_MAX_AGE` only static fallback tokens can be quoted or traded. `JUPITER_TOKENS` fixes the catalog instead. Every market is a catalog token against USDC (`NVDAx/USDC`) and only market orders are accepted; limit orders and cancels return `501`. As on World, a buy `size` is USDC to spend and a sell `size` is tokens to sell, and the swap is simulated and refused unless the user receives at least the quoted output less slippage and spends no more than `size`. Crypto amounts are raw token units over decimals. xStocks are shown in shares, as xStocks advise: the ticker price is per share, a sell `size` is shares (turned into raw units by dividing by the mint's Scaled UI Amount multiplier, rounding down), and quotes and balances come back in shares; stock markets carry `extra.units` `shares` and `extra.multiplier`. The multiplier is read from the mint on chain (the new multiplier once its effective time has passed), cached for `JUPITER_MULTIPLIER_TTL`, and checked against the Price API's `scaledUiConfig`; a stock whose multiplier cannot be read or disagrees is refused, and stock trades and quotes are refused with `422` from `JUPITER_MULTIPLIER_PAUSE` before to the same after a scheduled multiplier change. Ledger quantities the wallet service records from chain balance changes stay in raw units. Each swap carries the business's spot fee as Jupiter's platform fee in USDC (taken from the USDC paid in on a buy, from the USDC paid out on a sell), rounded down to whole basis points and paid to the USDC account of `JUPITER_FEE_OWNER`; quotes show it as `fee` (USDC) and `feeBps`. The fee comes from a spot fee source per account, which nothing provides yet, so swaps carry no fee until the wallet service names one.

Swaps go through Jupiter's Swap V2 router path by default (`JUPITER_SWAP_API=v2`): one `GET /swap/v2/build` call quotes the swap and returns its raw instructions, lookup tables and blockhash, and the routing service assembles the transaction itself, signs it through the wallet service and sends it through its own Solana RPC, so Jupiter never lands or holds anything. Every returned instruction must call an allowed program with the user as the only signer, a tip or any compute budget instruction other than one compute unit price is refused, the price is capped at `JUPITER_MAX_COMPUTE_UNIT_PRICE`, the compute unit limit is 1.2 times what a dry run of the swap uses, and the price is capped again so the priority fee stays within `JUPITER_MAX_PRIORITY_FEE_LAMPORTS`. The Meta-Aggregator path (`/order` and `/execute`) is not used because Jupiter lands those transactions itself and pays integrators only through its referral program. The fee model is unchanged: `platformFeeBps` with `feeAccount`, the USDC account of `JUPITER_FEE_OWNER`. `JUPITER_SWAP_API=v1` switches back to the deprecated Swap V1 (`/swap/v1/quote` and `/swap/v1/swap`); it is a short-lived fallback to be removed once V2 has run cleanly on mainnet. Both paths run the same quote, price, fee, route instruction and Policy checks.

On Jupiter prediction markets (`jupiter_pm`), markets have World's shape: each binary market is a `<marketId>:YES` and a `<marketId>:NO` outcome priced in USDC, with `extra.eventId`, `extra.eventTitle` and `extra.marketTitle` to group questions under events. `GET /markets` lists the `JUPITER_PM_MAX_CATALOG_EVENTS` busiest Polymarket events; any other market is still readable and tradable by symbol. A buy `size` is USDC to deposit (Jupiter's minimum is $5), a sell `size` is contracts sold from the account's position; only market orders. Quotes need `account`, because Jupiter builds the order to price it. The transaction only opens an order account that Jupiter's keepers fill later, so a confirmed order returns `status: open` with `orderId` set to the order account, and it shows in open orders until filled. `POST /accounts/{account}/claim` pays out a winning position once its market resolves. Cancels, trades and candles return `501` (Jupiter's API has no cancel). Order history and fills are the fills the wallet service booked. Endpoints, checks and the on-chain addresses are in `docs/IMPLEMENTATION.md`.

On Hyperliquid, `leverage` on an order (a whole number up to the market's maximum) is set on the account's position in that market first, keeping cross or isolated margin; nothing extra is sent when it already matches. `type: stop` with `triggerPrice` places a stop (a stop limit with `price`, a stop market without), and `PATCH /orders` changes an open order's price, size or trigger price in place; an API key's change passes the same checks as a new order (below). Builder-deployed perps such as `xyz:TSLA` are listed and traded by that symbol.

#### Market Listing

`GET /v1/{venue}/markets` is what the vendoring sync reads to mirror each venue's markets. Any valid user or service token passes, so a service token holding only a read scope is enough. Markets are sorted by symbol; without `limit` the whole list comes back, and with `limit` (1 to `PAGE_MAX_LIMIT`) at most that many come back after `cursor`, with the next page's cursor in the `X-Next-Cursor` header (absent on the last page). Each market carries:

| Field | Meaning |
| --- | --- |
| `status` | `active`, `reduce_only`, `closed` or `resolved`; the venue's own word is in `extra.venueStatus` |
| `volume24hUsd` | 24h traded value in dollars: Jupiter buy plus sell volume, Hyperliquid `dayNtlVlm`, Phoenix `day_volume_usd` |
| `liquidityUsd` | dollar liquidity: Jupiter's token liquidity |
| `openInterestUsd` | perps: open interest times the mark price (Hyperliquid `openInterest` x `markPx`, Phoenix `open_interest` x `mark_price`) |
| `volume24hContracts`, `openInterestContracts` | World prediction markets, which report these in contracts (`volume24hFp`, `openInterestFp`) and give no dollar figures |
| `listedAt` | Jupiter's first pool time; World's `openTime` when sent |

A figure the venue does not give is `null`, never `0`. Status mapping: Hyperliquid delisted is `closed`; Phoenix `active` and `postOnly` are `active` and `uninitialized`, `paused`, `closed` and `tombstoned` are `closed`; World `active` is `active`, `determined`, `disputed`, `amended`, `finalized` and `settled` are `resolved`, anything else is `closed`; a Jupiter token that may not trade because the live catalog is too old is `closed`, and a halted xStock carries `extra.tradingHalted`. If Phoenix's stats call fails the markets are still listed, with null figures.

#### Hyperliquid Signing

Customers trade from their own Privy wallet, which only the wallet service can use; this service holds no keys and creates no agent keys. For every Hyperliquid action it:

1. Finds the business and customer behind the account with `GET {WALLET_URL}/internal/v1/hyperliquid/accounts/{account}`, once per account (kept in memory; an account never changes owner). The same answer carries the account's business trading fee as `builder` (`address`, `fee` in tenths of a basis point), which is kept for 30 seconds and put on every order as `builder: {"b": address, "f": fee}`; no `builder` means orders carry none.
2. Sends `POST {WALLET_URL}/internal/v1/apps/{app_id}/customers/{customer_id}/hyperliquid/sign` with `{"action": base64(msgpack action), "nonce": <ms>}`, using a 60-second service token signed with `AUTH_SIGNING_KEY` that carries the `wallet:read` and `hyperliquid:sign` scopes. No vault address is ever signed.
3. Checks the returned `r`, `s`, `v` recover to the account before sending anything to Hyperliquid.

The wallet service enforces each business's rules (enabled markets, leverage caps, price band, signing rate, pauses, and the exact builder fee) and answers:

| Wallet answer | What this service does | Caller sees |
| --- | --- | --- |
| network error or `5xx` | resends the identical body up to `WALLET_RETRIES` times; the wallet replays the signature it stored for that nonce | `502 upstream_error` if it never clears |
| `409` (nonce used for another action) | takes a new nonce and asks once more | `502 upstream_error` if it happens twice |
| `422 leverage_above_cap` | sets the account's leverage on that market to the cap from `X-Leverage-Cap` (keeping cross or isolated), then signs the order again, once per market | `422 leverage_above_cap` if still refused |
| `422 builder_fee_mismatch` | puts on the builder and fee from `X-Builder-Address` and `X-Builder-Fee` (or takes the builder off when they are absent), keeps them for the account, and signs the order again, once | `502 upstream_error` if refused twice |
| `422`, `423` | nothing is sent | the wallet's own status, code and message, see [Errors](#errors) |
| `503` with a code | resent like any `5xx`; nothing is sent to the venue | the wallet's `503`, code and message |
| `404` | nothing is sent | `422 rejected`: the account is not a customer account with a live wallet |
| `429` | nothing is sent | `502 upstream_error` (retry later) |
| `401`, `403` | nothing is sent | `503 not_configured` |

Nothing reaches Hyperliquid unless the wallet signed it, so every error above is safe to retry with the same `Idempotency-Key`. A new customer's Hyperliquid account usually starts above the business's leverage cap; the first opening order on each market lowers it as described, so no separate step is needed.

The wallet service must trust this service's tokens: add `ultrafinance-routing-service=https://<routing>/.well-known/jwks.json` to its `AUTH_SERVICE_ISSUERS`. The issuer name is `SERVICE_NAME`.

Release this service together with the wallet, after it: vendoring migrations, wallet migrations, the wallet, then this service's own migrations (`make migrate` against routing's database) and this service, all before any business saves a trading fee (the wallet's PRODUCTION.md, section 9).

When `clientId` is omitted on `POST /orders`, it is derived from the `Idempotency-Key` as `0x` followed by the first 16 bytes of `sha256(key)` in hex. A replay after a restart therefore carries the same client ID, so venues that dedupe on it (Hyperliquid `cloid`) reject the duplicate.

Every response carries an `X-Request-ID` header, echoing the request's own when it is at most 64 characters of `[A-Za-z0-9._-]`. Responses of `GZIP_THRESHOLD_BYTES` or more are gzip-compressed for clients that send `Accept-Encoding: gzip`.

#### Solana Signing

Jupiter, Jupiter prediction market (venue `jupiter_pm`), World and Phoenix transactions are signed through `POST {WALLET_URL}/internal/v1/apps/{app_id}/customers/{customer_id}/solana/sign`, which checks each order against the business's market rules. Besides the transaction, the body names the order: `market` is our market symbol, the same one used in `/v1/{venue}/markets/{symbol}` (Jupiter `NVDAx/USDC`, World and Jupiter prediction markets the outcome symbol such as `POLY-559661:YES`, Phoenix the perp symbol), so the vendoring catalog's `market.symbol` must hold exactly that text for the venue. A Jupiter, Jupiter prediction market or World buy sends `notional_usdc` as the USDC (or CASH) it spends, a sell `"0"`; a Phoenix order sends `leverage`, plus `reduce_only: true` when it only closes. Cancels and collateral moves send none of these.

##### Trading Policy and Agent Allowances

A quote, a new order or an order change (`PATCH /orders`) sent with an API key is checked before anything is priced, counted or sent. A change is checked on the order as it would stand afterwards, its new size and price, as if it were placed new. The customer's side comes with the wallet's account answer above (`tier`, `country` and `trading`, cached with it); the agent's side comes with the key check (`agent_order_limit_usd`, `agent_max_leverage`, `agent_allowed_markets`, `agent_access`). A wallet or vendoring answer without these fields means no policy. Login tokens are not checked.

An order that only closes a position, `reduceOnly` or a sell of spot or prediction shares, skips every rule except the agent's channel, so a customer can always exit. The checks run in this order:

| Status | Code | When |
| --- | --- | --- |
| `403` | `agent_access_denied` | an agent key limited to MCP used directly, or one limited to the API used through MCP |
| `403` | `agent_market_not_allowed` | the symbol is not in the agent's allowed markets (compared without case) |
| `403` | `product_not_allowed_for_tier` | the customer's tier may not trade perps, or spot |
| `403` | `region_blocked` | the customer's country is blocked, for everything or for perps |
| `403` | `venue_pinned` | perps, or spot, are pinned to another venue; the message names it |
| `403` | `leverage_cap_exceeded` | a perp order's leverage is above the lowest of the customer's cap, the cap of the market's asset class (the venue's own class in `extra.assetClass` when it names one, else read from the symbol) and the venue's own maximum |
| `403` | `agent_leverage_exceeded` | a perp order's leverage is above the agent's |
| `403` | `agent_order_limit_exceeded` | orders and changes only: the order, or the changed order, is priced above the agent's per-order limit |
| `403` | `agent_daily_limit_exceeded` | new orders only: the order would take the agent's UTC day past its daily limit; a change is not counted again |

A call counts as made through MCP when it carries `X-UF-Channel-Token`, a service token for `AUTH_AUDIENCE` from one of `AUTH_SERVICE_ISSUERS`; the vendoring service's MCP tools send it, and an invalid one counts as absent. A Phoenix order that names no `leverage` is sent at `PHOENIX_MAX_LEVERAGE` (or the market's maximum when that is lower), so that figure is what the caps are checked against. Hyperliquid orders cannot name leverage; the wallet enforces the account's leverage when it signs. An order is priced in USD once, by its venue, and the same figure is used for the per-order limit and the daily limit. These refusals are not transient: a retry with the same `Idempotency-Key` replays the stored `403`.

##### Copied Orders

Orders carry no copy marker. Copied volume is counted by the vendoring service's copy trading engine from its own copied orders. The old `copyOf` field is gone: an order that still sends it is refused with `400 bad_request` like any unknown field, and the unused `copy_order` table is dropped.

##### Service Reads

One read for other UltraFinance services. It needs a service token; an API key or a user token gets `403 forbidden`.

`GET /v1/internal/agent-spend?agent_id=<uuid>&agent_id=<uuid>` (at most 200 ids) answers what each agent's orders counted on the current UTC day. Agents with nothing counted are left out.

```json
{"day": "2026-12-09", "items": [{"agent_id": "0193f6a2-0000-7000-8000-000000000001", "spent_usd": "12.50"}]}
```

#### Errors

Errors are `{"error": {"code": "...", "message": "..."}, "requestId": "..."}`. The `401` and `403` returned by the token check itself are `{"error": "unauthorized"}` and `{"error": "forbidden"}`.

| Status | Code | Meaning |
| --- | --- | --- |
| `400` | `bad_request` | invalid input |
| `401` | `unauthorized` | missing or invalid token |
| `403` | `forbidden` | the principal may not act on that account |
| `404` | `not_found` | venue, market or order not found |
| `409` | `conflict` | a request with the same `Idempotency-Key` is still running |
| `422` | `rejected` | the venue definitively rejected the order; the message says why |
| `422` | `insufficient_funds` | the account does not hold enough to place the order |
| `422` | `trade_refused`, `order_above_cap`, `daily_turnover_exceeded`, `price_outside_band`, `leverage_above_cap` | the order is outside the business's trading rules or one of its limits; the message says which |
| `422` | `builder_missing` | the business charges a trading fee but has no active builder wallet to collect it |
| `423` | `signing_paused`, `customer_inactive`, `signing_refused` | trading is paused for the business, the customer is not active, or the wallet is on hold |
| `422` | `unprocessable` | `Idempotency-Key` reused with a different body |
| `429` | `rate_limited` | rate limit exceeded |
| `501` | `unsupported` | operation unsupported by the venue |
| `503` | `not_configured` | venue or signer not configured |
| `503` | `market_data_unavailable`, `prediction_venues_unavailable` | the wallet could not check the order against the business's rules; nothing was signed, retry |
| `503` | `unavailable` | the idempotency or rate limit store is unreachable, or the principal holds `IDEMPOTENCY_MAX_KEYS_PER_CALLER` live keys |
| `502` | `upstream_error` | upstream failure before anything was submitted (including a venue answering `401` or `403`, which refuses our access, not the caller's request), or a Solana transaction whose blockhash expired without landing (safe to retry) |
| `500` | `internal` | internal error |

Every `5xx` body carries only the generic status text as its message, plus the code and the `requestId`; the one exception is a `503` the wallet wrote for the caller, which keeps its message. The full error, which can contain upstream URLs or raw venue bodies, is logged server-side under the same `requestId`. No message, at any status, names an upstream URL or path, and a venue's own error codes are never passed through.

#### Unknown Outcomes (`202`)

A write that was submitted but whose outcome cannot be determined returns `202` with:

```json
{"error": {"code": "outcome_unknown", "message": "..."}, "requestId": "..."}
```

Do not retry it. Reconcile by querying open orders, history or fills. A Solana transaction that was sent but not yet confirmed is not unknown: it returns `200` with an order result whose `status` is `pending` and whose `txId` is set.

#### Cancel All

If some legs of a cancel-all succeed and others fail, the response is `207` with `{"results": [...], "errors": [{"status": 422, "error": {"code": "rejected", "message": "..."}}], "requestId": "..."}`. Per-leg `5xx` errors are redacted the same way. If nothing succeeded, the normal error status is returned.

#### Idempotency

`POST /orders`, `DELETE /orders` and `DELETE /accounts/{account}/orders` require an `Idempotency-Key` header of at most 255 bytes (`400` without it); their bodies are capped at 1 MiB (`413`). `POST /quote` does not. The check runs after authentication, and keys are scoped by principal (token issuer and subject), method and request path including the query, so the same key from two principals, or for two different paths, never collides. Keys live in the `idempotency_key` table in routing's own Postgres database for `IDEMPOTENCY_TTL`, so every replica shares them and they keep working while Redis is down; a running request holds its key for `IDEMPOTENCY_LOCK`, so a key whose server died frees up after that. One principal may hold at most `IDEMPOTENCY_MAX_KEYS_PER_CALLER` live keys, counted in Postgres; past that its new keys get `503` until some expire or are released, while replays of its existing keys still answer. Requests racing for a principal's last slot may each get one, so the cap can be passed by the number running at once. Stored request fingerprints are keyed with `IDEMPOTENCY_HASH_KEY`.

- A replay of the same request returns the stored response with `Idempotent-Replayed: true`.
- The same key with a different method, path or body returns `422`.
- A duplicate sent while the original is still running returns `409`.
- `2xx` (including `pending` results and `207`) and `4xx` other than `400`, `423`, `429` and transient refusals are stored and replayed; they depend only on the request, or came after the order reached the venue.
- A refusal that rests on state or time that can change carries `Idempotent-Transient: true` and releases the key, so the same key is checked afresh once the condition clears: `423` (`signing_paused`, `customer_inactive`, `signing_refused`), `429`, the business's trading rules (`trade_refused`, `order_above_cap`, `daily_turnover_exceeded`, `price_outside_band`, `leverage_above_cap`, `builder_missing`), `insufficient_funds` found before sending, and `agent_daily_limit_exceeded`. Each is made before anything is sent to the venue; a venue's own `rejected` answer to a sent order stays stored.
- `400` validation failures release the key, so the corrected request can reuse it.
- Every `5xx` releases the key. Adapters guarantee that a `5xx` means nothing was submitted, so the same key can be retried.
- `202` locks the key as unknown: replays return the same `202`. Reconcile, then retry with a new key.
- If the handler panics, the key is locked as unknown and replays return `500` with code `outcome_unknown`.

#### Timeouts

Read routes and `/quote` are cut off after `REQUEST_TIMEOUT` with `504`. Write routes are exempt: the venue call runs detached from the client connection, so a client disconnect does not cancel an order in flight, and is bounded by `WRITE_TIMEOUT` instead. `HTTP_WRITE_TIMEOUT` must exceed both, and `SHUTDOWN_TIMEOUT` must be at least `REQUEST_TIMEOUT` + `SOLANA_CONFIRM_TIMEOUT` and at least `WRITE_TIMEOUT`, so in-flight writes finish on shutdown. Startup fails if these do not hold, or if any venue config (for example `HYPERLIQUID_API_URL`) fails validation.

### WebSocket

`GET /v1/ws` upgrades to a WebSocket that pushes the same data as the REST reads. Frames are JSON text.

**Sign in** with `Authorization: Bearer <api key or jwt>` on the upgrade (a refused header answers the usual `401`/`403` before upgrading), or, from a browser that cannot set headers, send `{"op":"auth","token":"uf_pk_..."}` as the first frame within `STREAM_AUTH_TIMEOUT` (5s). First-frame sign-in takes API keys only and checks the key's allowed IPs and websites against the upgrade request's address and `Origin`. A wrong token, any other first frame, or no frame in time gets an `error` frame and close code `1008`.

**Client ops**

```json
{"op":"subscribe","id":"1","channel":"ticker","venue":"hyperliquid","symbol":"BTC"}
{"op":"subscribe","id":"2","channel":"candles","venue":"hyperliquid","symbol":"BTC","interval":"1m"}
{"op":"subscribe","id":"3","channel":"orders","venue":"hyperliquid","account":"0x..."}
{"op":"unsubscribe","id":"4","channel":"ticker","venue":"hyperliquid","symbol":"BTC"}
{"op":"ping"}
```

`channel` is `ticker`, `orderbook`, `trades`, `candles` (need `symbol`; candles also `interval`) or `orders`, `fills`, `account` (need `account`). Subscribing twice to the same thing is one subscription; unsubscribing from one that is not open still answers `unsubscribed`.

**Server frames**

```json
{"type":"subscribed","id":"1"}
{"type":"unsubscribed","id":"4"}
{"type":"error","id":"1","code":"insufficient_scope","message":"..."}
{"type":"pong"}
{"type":"ticker","venue":"hyperliquid","symbol":"BTC","data":{...},"ts":1765190000000}
{"type":"orders","venue":"hyperliquid","account":"0x...","data":[...],"ts":1765190000000}
```

`data` is exactly the JSON of the matching REST reply: `ticker`, `orderbook` (depth `ORDERBOOK_DEFAULT_DEPTH`), `trades` and `fills` (`PAGE_DEFAULT_LIMIT` newest), `candles` (the last `STREAM_CANDLE_LOOKBACK`), `orders` (open orders), `account` (account state). A new subscriber gets the latest snapshot straight away; after that a frame goes out only when the data changes (the snapshot's own `time` is ignored when comparing). An error the venue will keep giving (unknown market, unsupported) arrives as an `error` frame with the subscription's `id`, `venue` and `symbol` or `account` and ends that subscription (`not_found` says which, e.g. `symbol BTC-X was not found on hyperliquid`); upstream outages are retried quietly.

**Permissions** are the REST ones: market channels need `markets:read`; `orders`, `fills` and `account` need `trading:read` and an account of the key's own business's customers (a JWT: its own wallets). Error codes are the REST codes (`unauthorized`, `insufficient_scope`, `forbidden`, `bad_request`, `not_found`, `auth_unavailable`, ...) plus `too_many_subscriptions`, `too_many_connections`, `auth_timeout` and `shutting_down`.

**Limits**: `STREAM_MAX_SUBSCRIPTIONS` (50) per connection; `STREAM_MAX_CONNECTIONS_PER_PRINCIPAL` (10) per caller (`429` on the upgrade, or close `1013` after first-frame sign-in); `STREAM_MAX_CONNECTIONS` per replica (`503`); client frames up to `STREAM_READ_LIMIT_BYTES` (close `1009` past it). The server pings every `STREAM_PING_INTERVAL` (20s) and closes a client that does not answer within `STREAM_WRITE_TIMEOUT`. Each client has a send queue of `STREAM_SEND_BUFFER` frames; a client that lets it fill is closed with `1008` rather than buffered. On shutdown every client gets `1001`. The upgrade is rate limited per client IP like every route.

### Environment

Every variable has a default except `AUTH_USER_ISSUER` and `AUTH_USER_JWKS_URL`. `.env.example` lists exactly these variables and a test keeps the two in sync.

#### Upstream Failover

Each upstream (Solana RPC, World markets API, World order API, Phoenix API, Hyperliquid API, Jupiter API, Jupiter prediction market API) has a `*_URL` primary and a `*_FALLBACK_URLS` list that defaults to the public endpoint. When the primary is unset, unreachable or answers `429`, `502`, `503` or `504`, the request moves to the next endpoint, and a failed endpoint is skipped for `UPSTREAM_COOLDOWN`. `HTTP_CLIENT_TIMEOUT` bounds the whole attempt across endpoints. Reads are additionally cut off per endpoint after `UPSTREAM_ATTEMPT_TIMEOUT`, so a primary that accepts the connection and then hangs fails over within the same request; writes are not, so an order is never cut off mid-flight. An empty `*_FALLBACK_URLS` falls back to the public default; to run without a public fallback, set it to the primary. `WORLD_MARKETS_FALLBACK_URLS` has no default, because the public World proxy never receives the key; it is `WORLD_PUBLIC_MARKETS_URL`, used only without a key.

- URLs may carry a base path and query, so provider URLs with keys work (Helius `https://mainnet.helius-rpc.com/?api-key=...`, Alchemy `https://solana-mainnet.g.alchemy.com/v2/<key>`). Request paths are appended to the base path and the base query is sent with every request. Userinfo and fragments are rejected at startup.
- Errors and logs never contain the full upstream URL: transport errors are reduced to the operation plus scheme and host, so keys in the path or query are not leaked.
- Reads fail over even after the request was sent: GETs, Hyperliquid `/info` and the Solana read RPCs (`getAccountInfo`, `getMultipleAccounts`, `getTokenAccountsByOwner`, `getLatestBlockhash`, `getSignatureStatuses`, `getBlockHeight`, `isBlockhashValid`, `simulateTransaction`).
- Writes (`sendTransaction`, Hyperliquid `/exchange`, Phoenix instruction builders) fail over only when the request was never written to the previous endpoint, so an order is never submitted twice.
- On Hyperliquid, every endpoint host must appear in exactly one of `HYPERLIQUID_MAINNET_HOSTS` or `HYPERLIQUID_TESTNET_HOSTS`, and all endpoints must be on the same network; the network used for signing is derived from them. To use testnet, set both `HYPERLIQUID_API_URL` and `HYPERLIQUID_API_FALLBACK_URLS` to testnet hosts. Add private or provider nodes to the matching host list.

#### Server

| Variable | Default | Notes |
| --- | --- | --- |
| `HTTP_ADDR` | `:8080` |  |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error`, `dpanic`, `panic` or `fatal` |
| `LOG_FORMAT` | `json` | `json` or `console` |
| `SERVICE_NAME` | `ultrafinance-routing-service` | `service` field on every log line |
| `SERVICE_VERSION` | `dev` | `version` field on every log line |
| `GIN_MODE` | `release` | `debug`, `release` or `test` |
| `TRUSTED_PROXIES` | (empty) | comma-separated proxy IPs or CIDRs whose forwarded-for headers are trusted; empty trusts none |
| `RATE_LIMIT_RPS` | `20` | sustained requests per second per principal |
| `RATE_LIMIT_BURST` | `40` |  |
| `HTTP_CLIENT_TIMEOUT` | `15s` | per-request timeout of every upstream HTTP client |
| `UPSTREAM_COOLDOWN` | `30s` | how long a failed upstream endpoint is skipped before it is tried first again |
| `UPSTREAM_ATTEMPT_TIMEOUT` | `5s` | per-endpoint timeout for reads before failing over; at most `HTTP_CLIENT_TIMEOUT` |
| `REQUEST_TIMEOUT` | `30s` |  |
| `WRITE_TIMEOUT` | `90s` |  |
| `READ_TIMEOUT` | `15s` |  |
| `READ_HEADER_TIMEOUT` | `10s` |  |
| `HTTP_WRITE_TIMEOUT` | `100s` |  |
| `IDLE_TIMEOUT` | `120s` |  |
| `MAX_HEADER_BYTES` | `65536` |  |
| `MAX_BODY_BYTES` | `1048576` | request body cap for writes and `/quote` |
| `GZIP_THRESHOLD_BYTES` | `5120` | responses at least this large are gzip-compressed |
| `SHUTDOWN_TIMEOUT` | `90s` |  |
| `ORDERBOOK_DEFAULT_DEPTH` | `20` | `depth` when omitted |
| `ORDERBOOK_MAX_DEPTH` | `500` | largest accepted `depth` |
| `ROUTE_QUOTE_TIMEOUT` | `4s` | how long a routed quote or order waits for every venue's price; shorter than `REQUEST_TIMEOUT` |
| `ROUTE_MAX_BOOK_AGE` | `15s` | an order book older than this is left out of a route as `stale_book` |
| `PAGE_DEFAULT_LIMIT` | `100` | `limit` when omitted |
| `PAGE_MAX_LIMIT` | `1000` | largest accepted `limit` |
| `CANDLE_DEFAULT_LOOKBACK` | `24h` | window of `/candles` when `from` is omitted |
| `IDEMPOTENCY_TTL` | `24h` |  |
| `IDEMPOTENCY_LOCK` | `120s` | how long a running request holds its key; above `WRITE_TIMEOUT`, at most `IDEMPOTENCY_TTL` |
| `IDEMPOTENCY_MAX_KEYS_PER_CALLER` | `1000` | live keys one principal may hold |
| `IDEMPOTENCY_HASH_KEY` | (empty) | secret keying stored request fingerprints; required with `GIN_MODE=release` (startup is refused without it), only warned about with `GIN_MODE=debug` |
| `IDEMPOTENCY_ALLOW_MEMORY` | `false` | local development only: count rate limits in process memory when `REDIS_BUSINESS_ADDRS` is empty; refused with `GIN_MODE=release` |

#### Postgres

Routing's own Postgres 18 database, not the business database the wallet and vendoring services share, with TLS through the kit (`pqtls`). Its `idempotency_key` and `limit_counter` tables are created by routing's own migrations (`make migrate`); `POSTGRES_USER` is routing's own user on that database.

| Variable | Default | Notes |
| --- | --- | --- |
| `POSTGRES_HOST` | (empty) | required |
| `POSTGRES_PORT` | `5432` |  |
| `POSTGRES_USER` | (empty) | required |
| `POSTGRES_PASSWORD` | (empty) |  |
| `POSTGRES_DB` | (empty) | required |
| `POSTGRES_SSLMODE` | `require` |  |
| `POSTGRES_MAX_OPEN_CONNS` | `25` |  |
| `POSTGRES_MAX_IDLE_CONNS` | `10` |  |
| `POSTGRES_LOG_QUERIES` | `false` |  |

#### Redis

Two separate instances, each with its own settings. Business counts rate limits, shared by every replica, with Postgres as the source of truth behind it, and is required unless `IDEMPOTENCY_ALLOW_MEMORY` is set; data is reserved for upcoming websocket and market-data caching, never business state: its settings are parsed but routing does not connect to it yet, and venue catalogs are cached in process for now. Keys are namespaced by `SERVICE_NAME`.

| Variable | Default | Notes |
| --- | --- | --- |
| `REDIS_BUSINESS_ADDRS` | (empty) | comma-separated `host:port`; more than one means a cluster |
| `REDIS_BUSINESS_USERNAME` | (empty) |  |
| `REDIS_BUSINESS_PASSWORD` | (empty) |  |
| `REDIS_BUSINESS_DB` | `0` |  |
| `REDIS_BUSINESS_TLS` | `false` |  |
| `REDIS_DATA_ADDRS` | (empty) | comma-separated `host:port` |
| `REDIS_DATA_USERNAME` | (empty) |  |
| `REDIS_DATA_PASSWORD` | (empty) |  |
| `REDIS_DATA_DB` | `0` |  |
| `REDIS_DATA_TLS` | `false` |  |

#### Auth

| Variable | Default | Notes |
| --- | --- | --- |
| `AUTH_AUDIENCE` | `ultrafinance-routing-service` | required token audience |
| `AUTH_USER_ISSUER` | (required) | issuer of user tokens |
| `AUTH_USER_JWKS_URL` | (required) | JWKS of the user issuer; `https`, or `http` on localhost |
| `AUTH_USER_ALGORITHMS` | `EdDSA,ES256` | comma-separated signing methods user tokens may use; `RS256` for the Stytch staff project. Only `EdDSA`, `ES256`, `RS256` and `ML-DSA-65` are accepted |
| `AUTH_SERVICE_ISSUERS` | (empty) | comma-separated `name=jwksURL` service issuers |
| `AUTH_TRUSTED_SERVICE_ISSUERS` | (empty) | comma-separated service issuer names allowed to act on any account |
| `AUTH_CLOCK_SKEW` | `30s` | tolerated clock skew on token times |
| `AUTH_SIGNING_KEY` | (empty) | ML-DSA-65 key (base64 32-byte seed or PKCS #8 PEM) for this service's own service tokens; required with `WALLET_URL` or `VENDORING_URL`. Generate it with `go run github.com/EntrypointLabs/ultrafinance-kit/cmd/authkey ultrafinance-routing-service` |
| `AUTH_SIGNING_KEY_ID` | (empty) | key id published in the JWKS; set together with `AUTH_SIGNING_KEY` |

#### Wallet

| Variable | Default | Notes |
| --- | --- | --- |
| `WALLET_URL` | (empty) | wallet service base URL; `https`, or `http` on localhost. Empty leaves Hyperliquid writes unconfigured (`503`) |
| `WALLET_AUDIENCE` | `ultrafinance-wallet-service` | audience of the tokens sent to the wallet; must match its `AUTH_AUDIENCE` |
| `WALLET_TIMEOUT` | `10s` | per-request timeout; `WALLET_TIMEOUT × (WALLET_RETRIES + 1)` must be under `WRITE_TIMEOUT` |
| `WALLET_RETRIES` | `2` | resends after a network error or `5xx`, 0 to 5 |
| `WALLET_RETRY_BACKOFF` | `200ms` | wait before the first resend, doubling each time up to 5s |

#### Vendoring

| Variable | Default | Notes |
| --- | --- | --- |
| `VENDORING_URL` | (empty) | vendoring service base URL, which checks API keys; `https`, or `http` on localhost. Empty answers every API key `503`; JWTs still work. Needs `AUTH_SIGNING_KEY`, and vendoring must list this service in its `AUTH_SERVICE_ISSUERS` |
| `VENDORING_AUDIENCE` | `ultrafinance-vendoring-service` | audience of the tokens sent to vendoring; must match its `AUTH_AUDIENCE` |
| `VENDORING_TIMEOUT` | `5s` | per-check timeout; a check is never retried, the caller gets `503` |

API keys also need `WALLET_URL` to act on accounts; without it account routes answer an API key `503`.

#### Solana

| Variable | Default | Notes |
| --- | --- | --- |
| `SOLANA_RPC_URL` | (empty) | primary RPC; empty means use the fallbacks only |
| `SOLANA_RPC_FALLBACK_URLS` | `https://api.mainnet-beta.solana.com` | comma-separated, tried in order when the primary is unset or failing |
| `SOLANA_CONFIRM_TIMEOUT` | `60s` | how long a sent transaction is polled before the order is reported `pending` |
| `SOLANA_POLL_INTERVAL` | `500ms` |  |
| `SOLANA_REBROADCAST_INTERVAL` | `2s` |  |
| `SOLANA_MAX_TOKEN_ACCOUNTS` | `2000` |  |
| `SOLANA_MAX_RESPONSE_BYTES` | `8388608` |  |

#### World

| Variable | Default | Notes |
| --- | --- | --- |
| `WORLD_MARKETS_URL` | `https://api.world.xyz` | World's Metadata API, used for markets, events and positions when `WORLD_API_KEY` is set |
| `WORLD_MARKETS_FALLBACK_URLS` | (empty) | further keyed markets hosts; with a key every one must be on `world.xyz` |
| `WORLD_PUBLIC_MARKETS_URL` | `https://markets-api-proxy.world-xyz.workers.dev` | public markets proxy, used only when `WORLD_API_KEY` is empty and never sent the key; empty means keyless reads go to `WORLD_MARKETS_URL`, which answers 403 without a key |
| `WORLD_ORDER_URL` | (empty) | primary order API; empty means use the fallbacks only |
| `WORLD_ORDER_FALLBACK_URLS` | `https://quote-api.world.xyz` | World's Order API; the old `aggregator-api-proxy` answers 404 |
| `WORLD_LANDER_URL` | `https://lander.world.xyz` | World's Lander, which adds World's co-signature and sends every order |
| `WORLD_LANDER_SIGNERS` | (empty) | comma-separated Lander co-signer keys an order may name. Required for orders: while it is empty, quotes and orders answer `503 not_configured`, and a co-signer not listed refuses the order before it is signed |
| `WORLD_ORIGIN` | `https://world.xyz` |  |
| `WORLD_API_KEY` | (empty) | sent as `x-api-key` on markets, order and Lander requests, and only to hosts on `world.xyz`: with a key set, the service refuses to start if any markets, order or Lander URL is elsewhere. With it, account state reads positions from World's `GET /api/v1/positions`, which includes resolved positions awaiting payout. Without it quotes and orders answer `503 not_configured`, markets, ticker and order book come from `WORLD_PUBLIC_MARKETS_URL`, and account state reads positions from the wallet's on-chain outcome tokens in the active catalog; a 401 or 403 from World is also `503 not_configured`. A key already carried in `WORLD_*_URL` still works, but prefer this |
| `WORLD_CASH_MINT` | `CASHx9KJUStyftLFWGvEVf59SGeG9sh5FfcnZMVPCASH` |  |
| `WORLD_PREDICT_PROGRAM_ID` | `prediCtPZCttYMvm2W3PtxmMxLmT1dtN7riU6Cxh6tM` |  |
| `WORLD_DFLOW_PROGRAM_ID` | `DF1ow4tspfHX9JwWJsAb9epbkA8hmpSEAtxXy1V27QBH` |  |
| `WORLD_CATALOG_TTL` | `5s` |  |
| `WORLD_MAX_CATALOG_PAGES` | `50` |  |
| `WORLD_MAX_CATALOG_MARKETS` | `20000` |  |
| `WORLD_MAX_RESPONSE_BYTES` | `2097152` |  |
| `WORLD_SLIPPAGE_BPS` | `200` | default slippage when the order sets none |
| `WORLD_MAX_SLIPPAGE_BPS` | `300` |  |
| `WORLD_MAX_COMPUTE_UNIT_PRICE` | `2000000` |  |
| `WORLD_MAX_SOL_SPEND_LAMPORTS` | `50000000` |  |
| `WORLD_HTTP_TIMEOUT` | `10s` |  |

#### Phoenix

| Variable | Default | Notes |
| --- | --- | --- |
| `PHOENIX_API_URL` | (empty) | primary API; empty means use the fallbacks only |
| `PHOENIX_API_FALLBACK_URLS` | `https://perp-api.phoenix.trade` |  |
| `PHOENIX_CATALOG_TTL` | `60s` | how long the market list is kept |
| `PHOENIX_READ_TTL` | `2s` | how long market stats and display order books are kept, so polling stays under Phoenix's rate limit; order pricing always reads fresh |
| `PHOENIX_PROGRAM_ID` | `EtrnLzgbS7nMMy5fbD42kXiUzGg8XQzJ972Xtk1cjWih` |  |
| `PHOENIX_TRADER_PDA_INDEX` | `0` |  |
| `PHOENIX_DEFAULT_SLIPPAGE` | `0.01` | default slippage when the order sets none |
| `PHOENIX_MAX_SLIPPAGE` | `0.03` |  |
| `PHOENIX_MAX_COMPUTE_UNIT_PRICE` | `2000000` |  |
| `PHOENIX_MAX_SOL_SPEND_LAMPORTS` | `50000000` |  |
| `PHOENIX_MAX_RESPONSE_BYTES` | `33554432` |  |

#### Jupiter

| Variable | Default | Notes |
| --- | --- | --- |
| `JUPITER_API_URL` | (empty) | primary API; empty means use the fallbacks only |
| `JUPITER_API_FALLBACK_URLS` | `https://api.jup.ag` |  |
| `JUPITER_API_KEY` | (empty) | sent as `x-api-key` |
| `JUPITER_SWAP_API` | `v2` | `v2` uses Swap V2 `/build`; `v1` falls back to the deprecated Swap V1 quote and swap calls, kept only until V2 has run cleanly in production |
| `JUPITER_PROGRAM_ID` | `JUP6LkbZbjS1jKKwapdHNy74zcZ3tLUZoi5QNyVTaV4` | the only non-token program a swap may call; the Jupiter v6 aggregator program Swap V1 and V2 routes both use |
| `JUPITER_TOKENS` | (live catalog) | JSON list that fixes the catalog and turns the live catalog off, e.g. `[{"symbol":"NVDAx","name":"NVIDIA xStock","mint":"...","decimals":8,"kind":"stock"}]` |
| `JUPITER_CATALOG_REFRESH` | `10m` | how often the live catalog is refetched from Jupiter's Tokens API and the xStocks asset list |
| `JUPITER_CATALOG_MAX_AGE` | `6h` | past this age of the last good live list, quotes and orders in tokens outside the static fallback are refused (`502`) and their markets show `closed` |
| `JUPITER_CATALOG_MAX_BYTES` | `33554432` | reply size cap for the token and xStocks lists |
| `JUPITER_XSTOCKS_URL` | `https://api.xstocks.fi/api/v2` | xStocks public API (asset list and second price source) |
| `JUPITER_PRICE_TTL` | `5s` |  |
| `JUPITER_MAX_RESPONSE_BYTES` | `2097152` |  |
| `JUPITER_SLIPPAGE_BPS` | `50` | default slippage when the order sets none |
| `JUPITER_MAX_SLIPPAGE_BPS` | `300` |  |
| `JUPITER_MAX_PRIORITY_FEE_LAMPORTS` | `200000` | cap on a swap's priority fee: on V2 the compute unit price is lowered to fit it once the limit is sized, on V1 it is Jupiter's `maxLamports` |
| `JUPITER_MAX_COMPUTE_UNIT_PRICE` | `5000000` | micro-lamports; V2 lowers Jupiter's price to this, and the Policy refuses any transaction above it |
| `JUPITER_MAX_SOL_SPEND_LAMPORTS` | `50000000` |  |
| `JUPITER_HTTP_TIMEOUT` | `10s` |  |
| `JUPITER_FEE_OWNER` | (empty) | public key of the UltraFinance fee wallet; the spot fee goes to its classic USDC token account, which must already exist. Empty means swaps carry no platform fee |
| `JUPITER_MAX_FEE_BPS` | `100` | hard cap on the platform fee in whole basis points; an account whose fee rounds above it is refused |
| `JUPITER_MAX_PRICE_IMPACT_PCT` | `1` | largest quoted price impact, in percent, a swap may have |
| `JUPITER_MAX_PRICE_DEVIATION_BPS` | `200` | how far below the cached Price API value a quote may pay out; a token with no cached price cannot be swapped |
| `JUPITER_MULTIPLIER_TTL` | `30s` | how long xStock multipliers read from chain are reused; they are reread as soon as a scheduled change takes effect |
| `JUPITER_MULTIPLIER_PAUSE` | `15m` | xStock trades and quotes are refused from this long before to this long after a scheduled multiplier change |

#### Jupiter Prediction Markets

| Variable | Default | Notes |
| --- | --- | --- |
| `JUPITER_PM_API_URL` | (empty) | primary Prediction Market API; empty means use the fallbacks only. The key is `JUPITER_API_KEY` |
| `JUPITER_PM_API_FALLBACK_URLS` | `https://api.jup.ag/prediction/v1` |  |
| `JUPITER_PM_PROGRAM_ID` | `3ZZuTbwC6aJbvteyVxXUS7gtFYdf7AuXeitx6VyvjvUp` | the prediction program, read from mainnet; the only non-token program an order may call |
| `JUPITER_PM_AUTHORITY` | `AJooF3xRkSx1PUC5Y9dNZHy9LMHcx5xKhPxj4iW4jepf` | Jupiter's order authority that co-signs every order, read from mainnet; the only signer allowed besides the user |
| `JUPITER_PM_CATALOG_TTL` | `60s` |  |
| `JUPITER_PM_CATALOG_PAGE_EVENTS` | `20` | events per catalog page; 20 events with their markets are about 2 MB |
| `JUPITER_PM_MAX_CATALOG_EVENTS` | `100` | how many of the busiest events `GET /markets` lists |
| `JUPITER_PM_MAX_POSITIONS` | `500` | an account with more positions or orders is refused rather than shown in part |
| `JUPITER_PM_MAX_RESPONSE_BYTES` | `8388608` |  |
| `JUPITER_PM_MAX_SLIPPAGE_BPS` | `300` | an order whose fill price (`maxBuyPriceUsd` / `minSellPriceUsd` in Jupiter's reply) is more than this worse than the fresh ask / bid is refused with a 422 before signing |
| `JUPITER_PM_MAX_COMPUTE_UNIT_PRICE` | `2000000` |  |
| `JUPITER_PM_MAX_SOL_SPEND_LAMPORTS` | `50000000` |  |
| `JUPITER_PM_HTTP_TIMEOUT` | `10s` |  |

#### Hyperliquid

| Variable | Default | Notes |
| --- | --- | --- |
| `HYPERLIQUID_API_URL` | (empty) | primary API; empty means use the fallbacks only |
| `HYPERLIQUID_API_FALLBACK_URLS` | `https://api.hyperliquid.xyz` |  |
| `HYPERLIQUID_MAINNET_HOSTS` | `api.hyperliquid.xyz` | comma-separated hosts treated as mainnet |
| `HYPERLIQUID_TESTNET_HOSTS` | `api.hyperliquid-testnet.xyz` | comma-separated hosts treated as testnet |
| `HYPERLIQUID_MAX_SLIPPAGE` | `0.03` |  |
| `HYPERLIQUID_UNIVERSE_TTL` | `60s` |  |
| `HYPERLIQUID_BUILDER_DEX_TTL` | `5s` | How long builder-deployed perp markets and their figures are cached |
| `HYPERLIQUID_MAX_RESPONSE_BYTES` | `33554432` |  |
| `HYPERLIQUID_DEFAULT_CANDLE_INTERVAL` | `1m` | used when a candle request has no interval |
| `HYPERLIQUID_CANDLE_LOOKBACK` | `24h` | used when a candle request has no start time |

#### Stream

The WebSocket at `/v1/ws`; see [WebSocket](#websocket). Pollers are shared by every connection on a replica.

| Variable | Default | Notes |
| --- | --- | --- |
| `STREAM_TICKER_INTERVAL` | `1s` | how often a ticker poller asks the venue |
| `STREAM_ORDERBOOK_INTERVAL` | `1s` |  |
| `STREAM_TRADES_INTERVAL` | `2s` |  |
| `STREAM_CANDLES_INTERVAL` | `2s` |  |
| `STREAM_ACCOUNT_INTERVAL` | `2s` | orders, fills and account |
| `STREAM_CANDLE_LOOKBACK` | `1h` | window of each candles snapshot |
| `STREAM_CALL_TIMEOUT` | `10s` | longest a venue poll, a first-frame key check or an ownership check may take |
| `STREAM_AUTH_TIMEOUT` | `5s` | time to send the `auth` frame when the upgrade had no `Authorization` header |
| `STREAM_PING_INTERVAL` | `20s` |  |
| `STREAM_WRITE_TIMEOUT` | `10s` | per frame and per ping |
| `STREAM_READ_LIMIT_BYTES` | `4096` | largest client frame |
| `STREAM_SEND_BUFFER` | `64` | frames queued per client before it counts as too slow |
| `STREAM_MAX_SUBSCRIPTIONS` | `50` | per connection |
| `STREAM_MAX_CONNECTIONS_PER_PRINCIPAL` | `10` | per caller (`apikey\|<app_id>` or JWT issuer and subject), per replica |
| `STREAM_MAX_CONNECTIONS` | `10000` | per replica, signed in or not |

## Contributing

This is a private EntrypointLabs repository and does not take outside contributions.

Team members push to `main` only after the checks CI runs pass locally. Run them from this folder, with `ultrafinance-kit` beside it:

```sh
make swagger                 # docs/ must be unchanged afterwards
go build ./...
go vet ./...
POSTGRES_TEST_DSN='postgres://postgres:postgres@127.0.0.1:55432/postgres?sslmode=disable' go test -count=1 -p 1 ./...
go run golang.org/x/vuln/cmd/govulncheck@latest ./...
(cd .. && docker build -f ultrafinance-routing-service/Dockerfile -t ultrafinance-routing-service:ci .)
```

## License

Proprietary. Copyright (c) 2026 EntrypointLabs. All rights reserved.

UltraFinance is a commercial product. You may not copy, modify, distribute or reuse this code, in whole or in part, without written permission from EntrypointLabs. See [LICENSE](LICENSE) for the full terms.
