// Package httpapi serves the routing service's REST API.
//
// # How it works
//
// NewEngine builds the Gin server with request ids, crash recovery, request
// logs and gzip. NewGuards adds the sign-in check, the rate limits and the
// Idempotency-Key replay store. API maps each route to the right venue client,
// checks the request, and turns venue errors into the JSON error shape through
// the ErrorMapper. Writes never reach a venue unless they were signed, so every
// error is safe to retry with the same Idempotency-Key.
package httpapi
