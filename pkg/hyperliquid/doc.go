// Package hyperliquid is the routing service's Hyperliquid venue client.
//
// # How it works
//
// Client reads markets (cached), prices, candles, order books and accounts from
// the info API, and places, changes and cancels orders through the exchange
// API. Every action is packed with msgpack and signed by the wallet service with
// the customer's own wallet (package wallet, through signer.Hyperliquid); this
// package holds no keys. Orders carry the business's builder fee when the wallet
// names one. Reads fail over across the configured hosts; a write fails over
// only when it never reached the previous host.
package hyperliquid
