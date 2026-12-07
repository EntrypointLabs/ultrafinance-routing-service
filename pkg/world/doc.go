// Package world is the routing service's client for the World prediction
// market on Solana.
//
// # How it works
//
// Client reads the market catalog (cached) from World's markets API, asks the
// order API for each trade's transaction, and has the Solana client sign and
// send it. Slippage, compute unit price and SOL spend are capped by its
// settings, and a quote that pays out more than WORLD_MAX_PRICE_DEVIATION_BPS
// short of the market's own ask (buy) or bid (sell), from a catalog no older
// than VENUE_PRICE_MAX_AGE, is refused. World sets its own platform fee per
// quote; it takes no fee of ours, so there is none of ours to check.
// WORLD_API_KEY, when set, goes on every markets and order request as the
// x-api-key header and is never logged; a key carried in the URL still works.
package world
