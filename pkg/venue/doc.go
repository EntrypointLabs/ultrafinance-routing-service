// Package venue defines what every trading venue client offers.
//
// # How it works
//
// Client is the full set of market data, account and trading calls the HTTP
// API needs. Hyperliquid, Jupiter, Phoenix and World each implement it, and the shared
// order, side, time-in-force and error types here keep their answers the same.
// Errors such as ErrUnsupported tell the API which status to answer with.
package venue
